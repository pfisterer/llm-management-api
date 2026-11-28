package usageprofiles

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// SQLSource aggregates LiteLLM's spend logs in LiteLLM's own database (table "LiteLLM_SpendLogs"): one read-only query with GROUP BY per alias, key and hour, minute or key window and percentile_cont per alias, so only the distributions reach the service (a few rows per alias), however many requests the range holds. The sorting and grouping is the database's (work_mem, spilling to disk), never this process's memory.
type SQLSource struct {
	DB *gorm.DB
	// Timeout bounds the query (statement_timeout); 0 = 10 minutes.
	Timeout time.Duration
}

// OpenSQLSource connects to LiteLLM's database with dsn lazily (no ping at start: the service starts without it) and with at most one connection, which it does not keep idle: LiteLLM's own pools fill that database's connections. GORM's own logger stays silent: the query takes seconds by design, and its "SLOW SQL" would put the whole query as plain text into the JSON log; errors come back from Aggregate, and the caller logs the run with its duration.
func OpenSQLSource(dsn string, timeout time.Duration) (*SQLSource, error) {
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{DisableAutomaticPing: true, Logger: logger.Discard})
	if err != nil {
		return nil, err
	}
	raw, err := db.DB()
	if err != nil {
		return nil, err
	}
	raw.SetMaxOpenConns(1)
	raw.SetMaxIdleConns(0)
	return &SQLSource{DB: db, Timeout: timeout}, nil
}

// spendTimeLayout is how the bounds go to Postgres: LiteLLM's columns are timestamp without time zone, in UTC.
const spendTimeLayout = "2006-01-02 15:04:05.000"

// Aggregate runs the query for [from, to) in a read-only transaction.
func (s *SQLSource) Aggregate(ctx context.Context, from, to time.Time, windowHours int) (Aggregates, error) {
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout+30*time.Second)
	defer cancel()
	var out Aggregates
	err := s.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(fmt.Sprintf("SET LOCAL statement_timeout = %d", timeout.Milliseconds())).Error; err != nil {
			return err
		}
		rows, err := tx.Raw(aggregateQuery(windowHours), from.UTC().Format(spendTimeLayout), to.UTC().Format(spendTimeLayout)).Rows()
		if err != nil {
			return err
		}
		defer rows.Close()
		var scanned []aggRow
		for rows.Next() {
			var r aggRow
			if err := rows.Scan(&r.alias, &r.figure, &r.kind, &r.median, &r.p90, &r.n, &r.keys); err != nil {
				return err
			}
			scanned = append(scanned, r)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		out = collect(scanned)
		return nil
	}, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return Aggregates{}, fmt.Errorf("usage profiles from LiteLLM_SpendLogs: %w", err)
	}
	return out, nil
}

// aggRow is one row of aggregateQuery: a total ("requests" with alias "", WithUserAgent in keys), an alias's totals ("alias": requests and keys; "key_hours": n), a figure (Fig…) or a kind of client ("user_agent", kind).
type aggRow struct {
	alias, figure, kind string
	median, p90         sql.NullFloat64
	n, keys             int64
}

// collect maps the rows of the query onto Aggregates.
func collect(rows []aggRow) Aggregates {
	a := Aggregates{Aliases: map[string]AliasAgg{}}
	for _, r := range rows {
		if r.figure == "requests" {
			a.Requests, a.WithUserAgent = int(r.n), int(r.keys)
			continue
		}
		ag, ok := a.Aliases[r.alias]
		if !ok {
			ag = AliasAgg{Figures: map[string]Dist{}, UserAgents: map[string]Count{}}
		}
		switch r.figure {
		case "alias":
			ag.Requests, ag.Keys = int(r.n), int(r.keys)
		case "key_hours":
			ag.KeyHours = int(r.n)
		case "user_agent":
			ag.UserAgents[r.kind] = Count{Requests: int(r.n), Keys: int(r.keys)}
		default:
			ag.Figures[r.figure] = Dist{Median: r.median.Float64, P90: r.p90.Float64, Samples: int(r.n), Keys: int(r.keys)}
		}
		a.Aliases[r.alias] = ag
	}
	return a
}

// sqlLiteral quotes s as a string literal (the constants of uaKinds only).
func sqlLiteral(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// uaKindSQL is userAgentKind in SQL, over the column ua, from the same table uaKinds.
func uaKindSQL() string {
	var b strings.Builder
	b.WriteString("CASE WHEN btrim(ua) = '' THEN ''")
	for _, k := range uaKinds {
		conds := make([]string, len(k.needles))
		for i, n := range k.needles {
			conds[i] = "strpos(lower(btrim(ua)), " + sqlLiteral(n) + ") > 0"
		}
		b.WriteString(" WHEN " + strings.Join(conds, " OR ") + " THEN " + sqlLiteral(k.kind))
	}
	b.WriteString(" ELSE 'other' END")
	return b.String()
}

// aggregateQuery is the one query of SQLSource, with the range as its two parameters (UTC, timestamp without time zone). It counts what the in-memory reading counted before: successful requests of a key under a model alias (model_group, else model), without LiteLLM's own health checks; the user agent from the request tag "User-Agent: …", else from the header in the metadata. A request belongs to the hour, minute and key window it started in (epoch seconds of the UTC timestamp, divided down); it runs from startTime to endTime, and at the same instant an end comes before a start.
func aggregateQuery(windowHours int) string {
	if windowHours < 1 {
		windowHours = 4
	}
	window := windowHours * 3600
	return `WITH raw AS (
  SELECT api_key AS k,
    coalesce(nullif(model_group, ''), model, '') AS a,
    coalesce(prompt_tokens, 0)::bigint AS i,
    coalesce(completion_tokens, 0)::bigint AS o,
    extract(epoch FROM "startTime")::float8 AS s,
    extract(epoch FROM greatest(coalesce("endTime", "startTime"), "startTime"))::float8 AS e,
    coalesce(
      (SELECT substr(t, 13) FROM jsonb_array_elements_text(CASE WHEN jsonb_typeof(request_tags) = 'array' THEN request_tags ELSE '[]'::jsonb END) AS t WHERE left(t, 12) = 'User-Agent: ' LIMIT 1),
      (SELECT h.value #>> '{}' FROM jsonb_each(CASE WHEN jsonb_typeof(metadata -> 'headers') = 'object' THEN metadata -> 'headers' ELSE '{}'::jsonb END) AS h WHERE lower(h.key) = 'user-agent' AND jsonb_typeof(h.value) = 'string' LIMIT 1),
      '') AS ua
  FROM "LiteLLM_SpendLogs"
  WHERE "startTime" >= ?::timestamp AND "startTime" < ?::timestamp
    AND coalesce(api_key, '') <> ''
    AND (coalesce(status, '') = '' OR lower(status) = 'success')
    AND (metadata ->> 'user_api_key_team_alias') IS DISTINCT FROM 'litellm-internal-health-check'
),
base AS MATERIALIZED (
  SELECT k, a, i, o, s, e, ua, ` + uaKindSQL() + ` AS kind,
    floor(s / 3600)::bigint AS h
  FROM raw WHERE a <> ''
),
hours AS (
  SELECT a, k, h, sum(i + o)::float8 AS tok, count(*)::float8 AS req FROM base GROUP BY a, k, h
),
minutes AS (
  SELECT a, k, floor(s / 60)::bigint AS m, sum(i + o)::float8 AS tok FROM base GROUP BY a, k, floor(s / 60)
),
peaks AS (
  SELECT a, k, floor(m / 60.0)::bigint AS h, max(tok) AS tok FROM minutes GROUP BY a, k, floor(m / 60.0)
),
windows AS (
  SELECT a, k, sum(i + o)::float8 AS tok FROM base GROUP BY a, k, floor(s / ` + fmt.Sprint(window) + `)
),
events AS (
  SELECT a, k, h, s AS t, 1 AS d FROM base
  UNION ALL
  SELECT a, k, h, e AS t, -1 AS d FROM base
),
running AS (
  SELECT a, k, h, sum(d) OVER (PARTITION BY a, k, h ORDER BY t, d ROWS UNBOUNDED PRECEDING) AS c FROM events
),
conc AS (
  SELECT a, k, h, greatest(max(c), 1)::float8 AS c FROM running GROUP BY a, k, h
)
SELECT '' AS alias, 'requests' AS figure, '' AS kind, NULL::float8 AS median, NULL::float8 AS p90, count(*) AS n, count(*) FILTER (WHERE ua <> '') AS keys FROM base
UNION ALL
SELECT a, 'alias', '', NULL, NULL, count(*), count(DISTINCT k) FROM base GROUP BY a
UNION ALL
SELECT a, 'key_hours', '', NULL, NULL, count(*), count(DISTINCT k) FROM hours GROUP BY a
UNION ALL
SELECT a, '` + FigInput + `', '', percentile_cont(0.5) WITHIN GROUP (ORDER BY i), percentile_cont(0.9) WITHIN GROUP (ORDER BY i), count(*), count(DISTINCT k) FROM base GROUP BY a
UNION ALL
SELECT a, '` + FigOutput + `', '', percentile_cont(0.5) WITHIN GROUP (ORDER BY o), percentile_cont(0.9) WITHIN GROUP (ORDER BY o), count(*), count(DISTINCT k) FROM base GROUP BY a
UNION ALL
SELECT a, '` + FigTokensPerHour + `', '', percentile_cont(0.5) WITHIN GROUP (ORDER BY tok), percentile_cont(0.9) WITHIN GROUP (ORDER BY tok), count(*), count(DISTINCT k) FROM hours GROUP BY a
UNION ALL
SELECT a, '` + FigReqPerHour + `', '', percentile_cont(0.5) WITHIN GROUP (ORDER BY req), percentile_cont(0.9) WITHIN GROUP (ORDER BY req), count(*), count(DISTINCT k) FROM hours GROUP BY a
UNION ALL
SELECT a, '` + FigPeakTPM + `', '', percentile_cont(0.5) WITHIN GROUP (ORDER BY tok), percentile_cont(0.9) WITHIN GROUP (ORDER BY tok), count(*), count(DISTINCT k) FROM peaks GROUP BY a
UNION ALL
SELECT a, '` + FigConcurrency + `', '', percentile_cont(0.5) WITHIN GROUP (ORDER BY c), percentile_cont(0.9) WITHIN GROUP (ORDER BY c), count(*), count(DISTINCT k) FROM conc GROUP BY a
UNION ALL
SELECT a, '` + FigWindow + `', '', percentile_cont(0.5) WITHIN GROUP (ORDER BY tok), percentile_cont(0.9) WITHIN GROUP (ORDER BY tok), count(*), count(DISTINCT k) FROM windows GROUP BY a
UNION ALL
SELECT a, 'user_agent', kind, NULL, NULL, count(*), count(DISTINCT k) FROM base WHERE kind <> '' GROUP BY a, kind`
}
