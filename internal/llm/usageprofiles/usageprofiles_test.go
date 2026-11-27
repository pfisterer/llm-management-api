package usageprofiles

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 11, 23, 8, 0, 0, 0, time.UTC)

// course is n keys of the alias code, each with reqs requests a minute apart from 08:00 on, input in and output out tokens, each request 10 s long.
func course(n, reqs, in, out int, alias, ua string) []Row {
	var rows []Row
	for k := 0; k < n; k++ {
		for i := 0; i < reqs; i++ {
			s := t0.Add(time.Duration(i) * time.Minute)
			rows = append(rows, Row{Key: fmt.Sprintf("hash-%s-%d", alias, k), Alias: alias, Input: in, Output: out, Start: s, End: s.Add(10 * time.Second), UserAgent: ua})
		}
	}
	return rows
}

func TestComputeFigures(t *testing.T) {
	rows := course(6, 10, 13000, 200, "code", "Positron/2026.11 (darwin)")
	rep := compute(rows, t0.Add(-time.Hour), t0.Add(24*time.Hour), 5, 4, t0)
	if len(rep.Models) != 1 || rep.Requests != 60 || rep.UserAgentCoverage != 1 {
		t.Fatalf("report = %+v", rep)
	}
	p := rep.Models[0]
	if p.Alias != "code" || p.Keys != 6 || p.KeyHours != 6 || p.Requests != 60 {
		t.Errorf("profile = %+v", p)
	}
	check := func(name string, s *Stat, median float64, samples int) {
		t.Helper()
		if s == nil || s.Median != median || s.Samples != samples || s.Keys != 6 {
			t.Errorf("%s = %+v, want median %v over %d", name, s, median, samples)
		}
	}
	check("input per request", p.InputTokensPerRequest, 13000, 60)
	check("output per request", p.OutputTokensPerRequest, 200, 60)
	check("tokens per key-hour", p.TokensPerKeyHour, 132000, 6)
	check("requests per key-hour", p.RequestsPerKeyHour, 10, 6)
	check("peak per minute", p.PeakTPMPerKey, 13200, 6)
	check("concurrency", p.ConcurrencyPerKey, 1, 6)
	check("tokens per 4-hour window", p.TokensPerKeyWindow, 132000, 6)
	if p.UserAgents["positron"] != 1 {
		t.Errorf("user agents = %v", p.UserAgents)
	}
	// Nothing names a key.
	raw, _ := json.Marshal(rep)
	if strings.Contains(string(raw), "hash-") {
		t.Errorf("a key left the package: %s", raw)
	}
}

func TestTooFewKeysAndRange(t *testing.T) {
	rows := append(course(4, 10, 1000, 100, "agent", ""), course(5, 2, 4000, 800, "chat-default", "")...)
	// A request outside the range does not count.
	rows = append(rows, Row{Key: "hash-x", Alias: "chat-default", Input: 1, Output: 1, Start: t0.Add(-48 * time.Hour)})
	rep := compute(rows, t0.Add(-time.Hour), t0.Add(time.Hour), 5, 4, t0)
	if len(rep.Models) != 1 || rep.Models[0].Alias != "chat-default" || rep.Models[0].Requests != 10 {
		t.Fatalf("an alias with 4 keys is left out: %+v", rep.Models)
	}
	if rep.UserAgentCoverage != 0 || rep.Models[0].UserAgents != nil {
		t.Errorf("no user agents: %+v", rep)
	}
}

func TestPercentilesConcurrencyAndPeak(t *testing.T) {
	var rows []Row
	for k := 0; k < 5; k++ {
		key := fmt.Sprintf("k%d", k)
		// three requests at once, then one more in the same minute
		for i := 0; i < 3; i++ {
			rows = append(rows, Row{Key: key, Alias: "agent", Input: 1000 * (k + 1), Output: 0, Start: t0, End: t0.Add(30 * time.Second)})
		}
		rows = append(rows, Row{Key: key, Alias: "agent", Input: 1000 * (k + 1), Start: t0.Add(40 * time.Second), End: t0.Add(50 * time.Second)})
	}
	p := compute(rows, t0.Add(-time.Hour), t0.Add(time.Hour), 5, 4, t0).Models[0]
	if p.ConcurrencyPerKey.Median != 3 {
		t.Errorf("concurrency = %+v", p.ConcurrencyPerKey)
	}
	// peaks 4000, 8000, …, 20000: median 12000, P90 between 16000 and 20000
	if p.PeakTPMPerKey.Median != 12000 || p.PeakTPMPerKey.P90 != 18400 {
		t.Errorf("peak = %+v", p.PeakTPMPerKey)
	}
}

func TestUserAgentKinds(t *testing.T) {
	cases := map[string]string{
		"": "", "Positron/2026.11": "positron", "Continue/1.2 VSCode": "vscode", "Mozilla/5.0 (X11)": "chat",
		"OpenAI/Python 1.55.0": "script", "curl/8.0": "script", "SomethingElse/1": "other",
	}
	for ua, want := range cases {
		if got := userAgentKind(ua); got != want {
			t.Errorf("userAgentKind(%q) = %q, want %q", ua, got, want)
		}
	}
}

type fakeSource struct {
	rows   []Row
	err    error
	from   time.Time
	window int
}

func (f *fakeSource) Aggregate(_ context.Context, from, to time.Time, windowHours int) (Aggregates, error) {
	f.from, f.window = from, windowHours
	return aggregate(f.rows, from, to, windowHours), f.err
}

func TestServiceKeepsTheLastReport(t *testing.T) {
	src := &fakeSource{rows: course(5, 1, 10, 1, "code", "")}
	s := &Service{Source: src, Days: 14, MinKeys: 5, WindowHours: 4, Now: func() time.Time { return t0.Add(90 * time.Minute) }}
	if _, ok := s.Report(); ok {
		t.Fatal("no report before the first computation")
	}
	if err := s.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !src.from.Equal(t0.Add(time.Hour).AddDate(0, 0, -14)) || src.window != 4 {
		t.Errorf("from = %v, window = %d", src.from, src.window)
	}
	src.err = errors.New("litellm down")
	if err := s.Refresh(context.Background()); err == nil {
		t.Fatal("the error is reported")
	}
	if rep, ok := s.Report(); !ok || len(rep.Models) != 1 {
		t.Errorf("the previous report stays: %+v", rep)
	}
}

// Build applies the thresholds and rounds: an alias, a figure and a kind of client each need minKeys keys.
func TestBuildThresholdsAndRounding(t *testing.T) {
	a := Aggregates{Requests: 300, WithUserAgent: 150, Aliases: map[string]AliasAgg{
		"code": {Requests: 200, Keys: 6, KeyHours: 30,
			Figures: map[string]Dist{
				FigInput:       {Median: 12345.678, P90: 20000.04, Samples: 200, Keys: 6},
				FigOutput:      {Median: 100, P90: 300, Samples: 200, Keys: 4},
				FigConcurrency: {Samples: 0, Keys: 6},
			},
			UserAgents: map[string]Count{"positron": {Requests: 100, Keys: 5}, "other": {Requests: 20, Keys: 2}}},
		"agent": {Requests: 100, Keys: 4, Figures: map[string]Dist{FigInput: {Median: 1, Samples: 100, Keys: 4}}},
		"":      {Requests: 5, Keys: 9},
	}}
	rep := Build(a, t0, t0.Add(time.Hour), 5, 0, t0)
	if rep.WindowHours != 4 || rep.Requests != 300 || rep.UserAgentCoverage != 0.5 || len(rep.Models) != 1 {
		t.Fatalf("report = %+v", rep)
	}
	p := rep.Models[0]
	if p.Alias != "code" || p.Keys != 6 || p.KeyHours != 30 || p.Requests != 200 {
		t.Errorf("profile = %+v", p)
	}
	if s := p.InputTokensPerRequest; s == nil || s.Median != 12345.7 || s.P90 != 20000 || s.Samples != 200 || s.Keys != 6 {
		t.Errorf("input = %+v", s)
	}
	if p.OutputTokensPerRequest != nil || p.ConcurrencyPerKey != nil || p.PeakTPMPerKey != nil {
		t.Errorf("figures under the threshold, without values or missing are left out: %+v", p)
	}
	if len(p.UserAgents) != 1 || p.UserAgents["positron"] != 0.5 {
		t.Errorf("user agents = %v", p.UserAgents)
	}
}

// collect maps the query's rows: the totals, an alias's totals and key-hours, its figures and kinds of client.
func TestCollect(t *testing.T) {
	f := func(v float64) sql.NullFloat64 { return sql.NullFloat64{Float64: v, Valid: true} }
	a := collect([]aggRow{
		{figure: "requests", n: 70, keys: 7},
		{alias: "code", figure: "alias", n: 60, keys: 6},
		{alias: "code", figure: "key_hours", n: 6, keys: 6},
		{alias: "code", figure: FigPeakTPM, median: f(13200), p90: f(14000.5), n: 6, keys: 6},
		{alias: "code", figure: "user_agent", kind: "vscode", n: 30, keys: 5},
		{alias: "agent", figure: "alias", n: 10, keys: 1},
	})
	if a.Requests != 70 || a.WithUserAgent != 7 || len(a.Aliases) != 2 {
		t.Fatalf("aggregates = %+v", a)
	}
	c := a.Aliases["code"]
	if c.Requests != 60 || c.Keys != 6 || c.KeyHours != 6 || c.Figures[FigPeakTPM] != (Dist{Median: 13200, P90: 14000.5, Samples: 6, Keys: 6}) || c.UserAgents["vscode"] != (Count{Requests: 30, Keys: 5}) {
		t.Errorf("code = %+v", c)
	}
}

// The query takes the range as its only two parameters, the key window in seconds, and every kind of client of userAgentKind.
func TestAggregateQuery(t *testing.T) {
	q := aggregateQuery(4)
	if strings.Count(q, "?") != 2 || !strings.Contains(q, "floor(s / 14400)") || !strings.Contains(q, `"LiteLLM_SpendLogs"`) {
		t.Errorf("query:\n%s", q)
	}
	if !strings.Contains(aggregateQuery(0), "floor(s / 14400)") || !strings.Contains(aggregateQuery(24), "floor(s / 86400)") {
		t.Error("key window")
	}
	for _, k := range uaKinds {
		for _, n := range k.needles {
			if !strings.Contains(q, "'"+n+"'") {
				t.Errorf("needle %q missing", n)
			}
		}
		if !strings.Contains(q, "THEN '"+k.kind+"'") {
			t.Errorf("kind %q missing", k.kind)
		}
	}
	if strings.Contains(q, "messages") || strings.Contains(q, "response") {
		t.Error("the query reads no content")
	}
}
