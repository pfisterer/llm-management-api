package usageprofiles

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"strings"
	"testing"
	"time"
)

// The columns of LiteLLM's "LiteLLM_SpendLogs" (schema.prisma of LiteLLM) the query reads, plus content it must not need.
const spendLogsDDL = `CREATE TABLE "LiteLLM_SpendLogs" (
  request_id text PRIMARY KEY,
  call_type text NOT NULL DEFAULT 'acompletion',
  api_key text NOT NULL DEFAULT '',
  prompt_tokens integer NOT NULL DEFAULT 0,
  completion_tokens integer NOT NULL DEFAULT 0,
  "startTime" timestamp(3) NOT NULL,
  "endTime" timestamp(3) NOT NULL,
  model text NOT NULL DEFAULT '',
  model_group text DEFAULT '',
  metadata jsonb DEFAULT '{}',
  request_tags jsonb DEFAULT '[]',
  status text,
  messages jsonb DEFAULT '{}',
  response jsonb DEFAULT '{}'
)`

// spendFixture is a mix of what the spend logs hold: several aliases, keys over hours and key windows, parallel and back-to-back requests, user agents in the tags, in the headers or nowhere, failures, health checks, requests without a model group or key and outside the range.
func spendFixture(from, to time.Time) []spendRow {
	r := rand.New(rand.NewPCG(7, 11))
	uas := []string{"", "", "Positron/2026.11", "Continue/1.2 VSCode", "Mozilla/5.0 (X11)", "OpenAI/Python 1.55.0", "Something/1"}
	var out []spendRow
	span := to.Sub(from)
	for i := 0; i < 2500; i++ {
		alias := []string{"code", "agent", "chat-default", "embedding"}[r.IntN(4)]
		keys := map[string]int{"code": 9, "agent": 6, "chat-default": 4, "embedding": 7}[alias]
		start := from.Add(time.Duration(r.Int64N(int64(span)))).Truncate(time.Millisecond)
		if r.IntN(3) == 0 {
			// Bursts: requests a few seconds apart of the same key, so minutes and overlaps fill.
			start = from.Add(time.Duration(r.IntN(6))*time.Hour + time.Duration(r.IntN(120))*time.Second).Truncate(time.Millisecond)
		}
		row := spendRow{
			Key: fmt.Sprintf("hash-%s-%d", alias, r.IntN(keys)), ModelGroup: alias, Model: "hosted_vllm/" + alias,
			Input: r.IntN(40000), Output: r.IntN(2000), Start: start, End: start.Add(time.Duration(r.IntN(90000)) * time.Millisecond),
		}
		if r.IntN(10) == 0 {
			row.End = row.Start // an instant
		}
		ua := uas[r.IntN(len(uas))]
		if r.IntN(2) == 0 {
			row.UATag = ua
		} else {
			row.UAHeader = ua
		}
		switch r.IntN(40) {
		case 0:
			row.Status = "failure"
		case 1:
			row.Status = "Success"
		case 2:
			row.TeamAlias = "litellm-internal-health-check"
		case 3:
			row.ModelGroup = "" // counted under the model
		case 4:
			row.Key = ""
		case 5:
			row.Start, row.End = from.Add(-time.Minute), from
		case 6:
			row.Start, row.End = to, to.Add(time.Second)
		}
		out = append(out, row)
	}
	return out
}

func insertSpend(t *testing.T, s *SQLSource, rows []spendRow) {
	t.Helper()
	const layout = "2006-01-02 15:04:05.000"
	for lo := 0; lo < len(rows); lo += 400 {
		hi := min(lo+400, len(rows))
		var vals []string
		var args []any
		for i, l := range rows[lo:hi] {
			tags := []string{"some-tag"}
			if l.UATag != "" {
				tags = append(tags, "User-Agent: "+l.UATag)
			}
			meta := map[string]any{"user_api_key_team_alias": l.TeamAlias}
			if l.UAHeader != "" {
				meta["headers"] = map[string]any{"user-agent": l.UAHeader, "x-other": 3}
			}
			tj, _ := json.Marshal(tags)
			mj, _ := json.Marshal(meta)
			var status any
			if l.Status != "" {
				status = l.Status
			}
			vals = append(vals, "(?, ?, ?, ?, ?::timestamp, ?::timestamp, ?, ?, ?::jsonb, ?::jsonb, ?)")
			args = append(args, fmt.Sprintf("req-%d", lo+i), l.Key, l.Input, l.Output, l.Start.UTC().Format(layout), l.End.UTC().Format(layout), l.Model, l.ModelGroup, string(mj), string(tj), status)
		}
		q := `INSERT INTO "LiteLLM_SpendLogs" (request_id, api_key, prompt_tokens, completion_tokens, "startTime", "endTime", model, model_group, metadata, request_tags, status) VALUES ` + strings.Join(vals, ", ")
		if err := s.DB.Exec(q, args...).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func near(a, b float64) bool { return math.Abs(a-b) <= 1e-6*math.Max(1, math.Abs(b)) }

// The query in Postgres gives what the in-memory reference gives on the same spend logs: totals, every figure of every alias and the kinds of client. Needs a Postgres (TEST_POSTGRES_DSN), skipped without one; it creates and drops the table "LiteLLM_SpendLogs" there.
func TestSQLSourceMatchesReference(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set")
	}
	s, err := OpenSQLSource(dsn, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	s.DB.Exec(`DROP TABLE IF EXISTS "LiteLLM_SpendLogs"`)
	if err := s.DB.Exec(spendLogsDDL).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.DB.Exec(`DROP TABLE IF EXISTS "LiteLLM_SpendLogs"`) })
	from := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	to := from.Add(30 * time.Hour)
	spend := spendFixture(from, to)
	insertSpend(t, s, spend)

	for _, window := range []int{4, 24} {
		got, err := s.Aggregate(context.Background(), from, to, window)
		if err != nil {
			t.Fatal(err)
		}
		want := aggregate(rowsOf(spend), from, to, window)
		if got.Requests != want.Requests || got.WithUserAgent != want.WithUserAgent || len(got.Aliases) != len(want.Aliases) {
			t.Fatalf("window %d: totals %d/%d aliases %d, want %d/%d %d", window, got.Requests, got.WithUserAgent, len(got.Aliases), want.Requests, want.WithUserAgent, len(want.Aliases))
		}
		for alias, w := range want.Aliases {
			g := got.Aliases[alias]
			if g.Requests != w.Requests || g.Keys != w.Keys || g.KeyHours != w.KeyHours {
				t.Errorf("window %d, %s: %d/%d/%d, want %d/%d/%d", window, alias, g.Requests, g.Keys, g.KeyHours, w.Requests, w.Keys, w.KeyHours)
			}
			for name, wd := range w.Figures {
				gd := g.Figures[name]
				if gd.Samples != wd.Samples || gd.Keys != wd.Keys || !near(gd.Median, wd.Median) || !near(gd.P90, wd.P90) {
					t.Errorf("window %d, %s %s = %+v, want %+v", window, alias, name, gd, wd)
				}
			}
			if len(g.UserAgents) != len(w.UserAgents) {
				t.Errorf("window %d, %s user agents = %v, want %v", window, alias, g.UserAgents, w.UserAgents)
			}
			for kind, wc := range w.UserAgents {
				if g.UserAgents[kind] != wc {
					t.Errorf("window %d, %s %s = %+v, want %+v", window, alias, kind, g.UserAgents[kind], wc)
				}
			}
		}
		// And so the report the estimator reads.
		now := to.Add(time.Hour)
		gj, _ := json.Marshal(Build(got, from, to, 5, window, now))
		wj, _ := json.Marshal(Build(want, from, to, 5, window, now))
		if string(gj) != string(wj) {
			t.Errorf("window %d: report\n%s\nwant\n%s", window, gj, wj)
		}
		if !strings.Contains(string(gj), `"alias":"code"`) || strings.Contains(string(gj), `"alias":"chat-default"`) || strings.Contains(string(gj), "hash-") {
			t.Errorf("an alias with 4 keys is left out, no key leaves: %s", gj)
		}
	}
}
