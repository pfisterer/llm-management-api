// Package usageprofiles computes how the LLM gateway is used, per model alias, from LiteLLM's spend logs: tokens per request, per active key-hour and per key in a 4-hour window, requests per key-hour, the busiest minute and the requests at once of an active key. The spend logs are reduced where they are, in LiteLLM's database (SQLSource): only distributions per alias and figure reach the service, a few hundred rows however many requests the range holds. Only aggregates leave the package, and only those over enough distinct keys (MinKeys): nothing per person, key, team or project. The resource estimator of openstack-management-api reads them (GET /v1/usage-profiles) to replace its assumed profiles where enough was measured.
package usageprofiles

import (
	"context"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
)

// Stat is a distribution: its median and 90th percentile, over Samples values from Keys distinct keys.
type Stat struct {
	Median  float64 `json:"median"`
	P90     float64 `json:"p90"`
	Samples int     `json:"samples"`
	Keys    int     `json:"keys"`
}

// Profile is what was measured of one model alias. A figure is missing when fewer than MinKeys keys stand behind it.
type Profile struct {
	Alias    string `json:"alias" example:"code"`
	Requests int    `json:"requests"`
	Keys     int    `json:"keys"`
	KeyHours int    `json:"key_hours"`
	// Per request.
	InputTokensPerRequest  *Stat `json:"input_tokens_per_request,omitempty"`
	OutputTokensPerRequest *Stat `json:"output_tokens_per_request,omitempty"`
	// Per hour in which a key sent at least one request.
	TokensPerKeyHour   *Stat `json:"tokens_per_key_hour,omitempty"`
	RequestsPerKeyHour *Stat `json:"requests_per_key_hour,omitempty"`
	// The busiest minute (input and output tokens) and the most requests running at once, of a key in an active hour.
	PeakTPMPerKey     *Stat `json:"peak_tpm_per_key,omitempty"`
	ConcurrencyPerKey *Stat `json:"concurrency_per_key,omitempty"`
	// Tokens of a key in a 4-hour window it was active in (the key budget's window).
	TokensPerKeyWindow *Stat `json:"tokens_per_key_window,omitempty"`
	// UserAgents are the shares of the requests by kind of client, where the spend logs name the user agent; only kinds used by at least MinKeys keys.
	UserAgents map[string]float64 `json:"user_agents,omitempty"`
}

// Report is the profiles of one time range.
type Report struct {
	From       time.Time `json:"from"`
	To         time.Time `json:"to"`
	ComputedAt time.Time `json:"computed_at"`
	MinKeys    int       `json:"min_keys"`
	// WindowHours is the window of TokensPerKeyWindow.
	WindowHours int `json:"window_hours"`
	// Requests is every request counted; UserAgentCoverage the share of them whose user agent the spend logs carry.
	Requests          int       `json:"requests"`
	UserAgentCoverage float64   `json:"user_agent_coverage"`
	Models            []Profile `json:"models"`
}

// The figures of an alias, by the name the source reports them under.
const (
	FigInput         = "input_tokens_per_request"
	FigOutput        = "output_tokens_per_request"
	FigTokensPerHour = "tokens_per_key_hour"
	FigReqPerHour    = "requests_per_key_hour"
	FigPeakTPM       = "peak_tpm_per_key"
	FigConcurrency   = "concurrency_per_key"
	FigWindow        = "tokens_per_key_window"
)

// Dist is a distribution as the source computed it, unrounded: median and P90 interpolated linearly between the sorted values (percentile_cont), over Samples values from Keys distinct keys.
type Dist struct {
	Median, P90   float64
	Samples, Keys int
}

// Count is how many requests, and from how many distinct keys.
type Count struct {
	Requests, Keys int
}

// AliasAgg is what the source measured of one alias, before any key threshold.
type AliasAgg struct {
	Requests, Keys, KeyHours int
	// Figures by name (Fig…).
	Figures map[string]Dist
	// UserAgents by kind of client (userAgentKind).
	UserAgents map[string]Count
}

// Aggregates is everything the source hands over for a time range: totals and distributions per alias, never a request or a key.
type Aggregates struct {
	// Requests is every request counted, WithUserAgent those whose user agent the spend logs carry.
	Requests, WithUserAgent int
	Aliases                 map[string]AliasAgg
}

// Build turns the aggregates of [from, to) into the report: aliases with fewer than minKeys keys are left out, and so is any figure or kind of client with fewer; values are rounded.
func Build(a Aggregates, from, to time.Time, minKeys, windowHours int, now time.Time) Report {
	minKeys = max(minKeys, 1)
	if windowHours < 1 {
		windowHours = 4
	}
	rep := Report{From: from, To: to, ComputedAt: now, MinKeys: minKeys, WindowHours: windowHours, Requests: a.Requests, Models: []Profile{}}
	if a.Requests > 0 {
		rep.UserAgentCoverage = round(float64(a.WithUserAgent)/float64(a.Requests), 3)
	}
	aliases := make([]string, 0, len(a.Aliases))
	for alias := range a.Aliases {
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)
	for _, alias := range aliases {
		ag := a.Aliases[alias]
		if alias == "" || ag.Keys < minKeys {
			continue
		}
		stat := func(name string) *Stat {
			d, ok := ag.Figures[name]
			if !ok || d.Keys < minKeys || d.Samples == 0 {
				return nil
			}
			return &Stat{Median: round(d.Median, 1), P90: round(d.P90, 1), Samples: d.Samples, Keys: d.Keys}
		}
		p := Profile{Alias: alias, Requests: ag.Requests, Keys: ag.Keys, KeyHours: ag.KeyHours,
			InputTokensPerRequest: stat(FigInput), OutputTokensPerRequest: stat(FigOutput),
			TokensPerKeyHour: stat(FigTokensPerHour), RequestsPerKeyHour: stat(FigReqPerHour),
			PeakTPMPerKey: stat(FigPeakTPM), ConcurrencyPerKey: stat(FigConcurrency), TokensPerKeyWindow: stat(FigWindow)}
		for kind, c := range ag.UserAgents {
			if kind == "" || c.Keys < minKeys || ag.Requests == 0 {
				continue
			}
			if p.UserAgents == nil {
				p.UserAgents = map[string]float64{}
			}
			p.UserAgents[kind] = round(float64(c.Requests)/float64(ag.Requests), 3)
		}
		rep.Models = append(rep.Models, p)
	}
	return rep
}

// uaKinds are the coarse kinds of client, tried in order, each by substrings of the lower-cased user agent; userAgentKind and the SQL of SQLSource both read them, so the two agree.
var uaKinds = []struct {
	kind    string
	needles []string
}{
	{"positron", []string{"positron"}},
	{"vscode", []string{"vscode", "continue", "cline", "roo", "copilot"}},
	{"chat", []string{"librechat", "mozilla"}},
	{"script", []string{"openai/", "openai-python", "python", "node", "curl", "go-http"}},
}

// userAgentKind is a coarse kind of client from a user agent, never the string itself: Positron, VS Code (with Continue, Cline and the like), a browser chat, the OpenAI SDKs, other.
func userAgentKind(ua string) string {
	ua = strings.ToLower(strings.TrimSpace(ua))
	if ua == "" {
		return ""
	}
	for _, k := range uaKinds {
		for _, n := range k.needles {
			if strings.Contains(ua, n) {
				return k.kind
			}
		}
	}
	return "other"
}

func round(v float64, places int) float64 {
	f := math.Pow(10, float64(places))
	return math.Round(v*f) / f
}

// Source aggregates the spend logs of a time range, with key windows of windowHours hours.
type Source interface {
	Aggregate(ctx context.Context, from, to time.Time, windowHours int) (Aggregates, error)
}

// Service keeps the last report and computes a new one on Refresh (nightly).
type Service struct {
	Source      Source
	Days        int
	MinKeys     int
	WindowHours int
	Now         func() time.Time

	mu   sync.RWMutex
	last *Report
}

// Refresh aggregates the last Days days and replaces the report; on an error the previous one stays.
func (s *Service) Refresh(ctx context.Context) error {
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	to := now().UTC().Truncate(time.Hour)
	from := to.AddDate(0, 0, -max(s.Days, 1))
	window := s.WindowHours
	if window < 1 {
		window = 4
	}
	agg, err := s.Source.Aggregate(ctx, from, to, window)
	if err != nil {
		return err
	}
	rep := Build(agg, from, to, s.MinKeys, window, now().UTC())
	s.mu.Lock()
	s.last = &rep
	s.mu.Unlock()
	return nil
}

// Report is the last report; false before the first one.
func (s *Service) Report() (Report, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.last == nil {
		return Report{}, false
	}
	return *s.last, true
}
