package usageprofiles

import (
	"math"
	"slices"
	"sort"
	"strings"
	"time"
)

// The in-memory computation of before (0.2.102), kept as the reference the SQL is checked against: it reads every request, which is what a large LiteLLM database does not fit.

// spendRow is one row of LiteLLM_SpendLogs, the columns the profiles read.
type spendRow struct {
	Key, ModelGroup, Model string
	Input, Output          int
	Start, End             time.Time
	Status, TeamAlias      string
	// UATag goes into request_tags as "User-Agent: …", UAHeader into metadata.headers.
	UATag, UAHeader string
}

// Row is one request as the reference counts it.
type Row struct {
	Key       string
	Alias     string
	Input     int
	Output    int
	Start     time.Time
	End       time.Time
	UserAgent string
}

// rowsOf filters and maps spend rows as the service did before: successful requests of a key under a model alias, without health checks.
func rowsOf(spend []spendRow) []Row {
	var out []Row
	for _, l := range spend {
		if l.Status != "" && !strings.EqualFold(l.Status, "success") {
			continue
		}
		if l.TeamAlias == "litellm-internal-health-check" {
			continue
		}
		alias := l.ModelGroup
		if alias == "" {
			alias = l.Model
		}
		ua := l.UATag
		if ua == "" {
			ua = l.UAHeader
		}
		out = append(out, Row{Key: l.Key, Alias: alias, Input: l.Input, Output: l.Output, Start: l.Start, End: l.End, UserAgent: ua})
	}
	return out
}

type bucket struct {
	key  string
	slot int64
}

// sample collects values with the key each came from.
type sample struct {
	values []float64
	keys   map[string]bool
}

func (s *sample) add(key string, v float64) {
	if s.keys == nil {
		s.keys = map[string]bool{}
	}
	s.values = append(s.values, v)
	s.keys[key] = true
}

func (s *sample) dist() Dist {
	v := slices.Clone(s.values)
	slices.Sort(v)
	if len(v) == 0 {
		return Dist{}
	}
	return Dist{Median: quantile(v, 0.5), P90: quantile(v, 0.9), Samples: len(v), Keys: len(s.keys)}
}

// quantile of sorted values, linearly interpolated (as percentile_cont).
func quantile(v []float64, q float64) float64 {
	if len(v) == 1 {
		return v[0]
	}
	pos := q * float64(len(v)-1)
	lo := int(math.Floor(pos))
	hi := min(lo+1, len(v)-1)
	return v[lo] + (v[hi]-v[lo])*(pos-float64(lo))
}

// aggregate is the reference of Source.Aggregate over rows in memory.
func aggregate(rows []Row, from, to time.Time, windowHours int) Aggregates {
	a := Aggregates{Aliases: map[string]AliasAgg{}}
	byAlias := map[string][]Row{}
	for _, r := range rows {
		if r.Key == "" || r.Alias == "" || r.Start.Before(from) || !r.Start.Before(to) {
			continue
		}
		a.Requests++
		if r.UserAgent != "" {
			a.WithUserAgent++
		}
		byAlias[r.Alias] = append(byAlias[r.Alias], r)
	}
	for alias, rs := range byAlias {
		a.Aliases[alias] = aggregateAlias(rs, windowHours)
	}
	return a
}

func aggregateAlias(rows []Row, windowHours int) AliasAgg {
	keys := map[string]bool{}
	in, out := sample{}, sample{}
	hourTokens := map[bucket]float64{}
	hourRequests := map[bucket]float64{}
	minuteTokens := map[bucket]float64{}
	windowTokens := map[bucket]float64{}
	byHour := map[bucket][]Row{}
	uaKeys := map[string]map[string]bool{}
	uaCount := map[string]int{}
	for _, r := range rows {
		keys[r.Key] = true
		in.add(r.Key, float64(r.Input))
		out.add(r.Key, float64(r.Output))
		h := bucket{r.Key, r.Start.Unix() / 3600}
		tok := float64(r.Input + r.Output)
		hourTokens[h] += tok
		hourRequests[h]++
		byHour[h] = append(byHour[h], r)
		minuteTokens[bucket{r.Key, r.Start.Unix() / 60}] += tok
		windowTokens[bucket{r.Key, r.Start.Unix() / int64(3600*windowHours)}] += tok
		if kind := userAgentKind(r.UserAgent); kind != "" {
			if uaKeys[kind] == nil {
				uaKeys[kind] = map[string]bool{}
			}
			uaKeys[kind][r.Key] = true
			uaCount[kind]++
		}
	}
	ag := AliasAgg{Requests: len(rows), Keys: len(keys), KeyHours: len(hourTokens), Figures: map[string]Dist{}, UserAgents: map[string]Count{}}
	perHour, reqHour, peak, conc, window := sample{}, sample{}, sample{}, sample{}, sample{}
	for h, v := range hourTokens {
		perHour.add(h.key, v)
		reqHour.add(h.key, hourRequests[h])
	}
	peakOfHour := map[bucket]float64{}
	for m, v := range minuteTokens {
		h := bucket{m.key, m.slot / 60}
		peakOfHour[h] = max(peakOfHour[h], v)
	}
	for h, rs := range byHour {
		peak.add(h.key, peakOfHour[h])
		conc.add(h.key, float64(maxOverlap(rs)))
	}
	for w, v := range windowTokens {
		window.add(w.key, v)
	}
	ag.Figures[FigInput] = in.dist()
	ag.Figures[FigOutput] = out.dist()
	ag.Figures[FigTokensPerHour] = perHour.dist()
	ag.Figures[FigReqPerHour] = reqHour.dist()
	ag.Figures[FigPeakTPM] = peak.dist()
	ag.Figures[FigConcurrency] = conc.dist()
	ag.Figures[FigWindow] = window.dist()
	for kind, ks := range uaKeys {
		ag.UserAgents[kind] = Count{Requests: uaCount[kind], Keys: len(ks)}
	}
	return ag
}

// maxOverlap is the most requests running at the same time: a request runs from Start to End (End missing: an instant).
func maxOverlap(rs []Row) int {
	type ev struct {
		t     time.Time
		delta int
	}
	evs := make([]ev, 0, 2*len(rs))
	for _, r := range rs {
		end := r.End
		if end.Before(r.Start) {
			end = r.Start
		}
		evs = append(evs, ev{r.Start, 1}, ev{end, -1})
	}
	// At the same instant an end comes before a start: back-to-back requests do not overlap.
	sort.Slice(evs, func(i, j int) bool {
		if evs[i].t.Equal(evs[j].t) {
			return evs[i].delta < evs[j].delta
		}
		return evs[i].t.Before(evs[j].t)
	})
	cur, top := 0, 0
	for _, e := range evs {
		cur += e.delta
		top = max(top, cur)
	}
	return max(top, 1)
}

// compute is the report of the reference.
func compute(rows []Row, from, to time.Time, minKeys, windowHours int, now time.Time) Report {
	return Build(aggregate(rows, from, to, windowHours), from, to, minKeys, windowHours, now)
}
