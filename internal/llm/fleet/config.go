package fleet

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"regexp"
	"sort"
	"strings"
)

// Profile is a machine class by memory: the first profile a machine's RAM
// reaches decides its model.
type Profile struct {
	Name         string  `json:"name"`
	MinRAMMb     int     `json:"minRamMb"`
	Model        string  `json:"model"`
	WiredLimitMb int     `json:"wiredLimitMb"`
	Context      int     `json:"context"`
	Weight       float64 `json:"weight"`
}

// Override changes the assignment for one serial number.
type Override struct {
	Model        *string  `json:"model"`
	Context      *int     `json:"context"`
	WiredLimitMb *int     `json:"wiredLimitMb"`
	Weight       *float64 `json:"weight"`
	Gate         *string  `json:"gate"`
	Enabled      *bool    `json:"enabled"`
	// OllamaVersion pins this machine to another Ollama version than the fleet's, to try a new one on a test machine first (its GPU detection as a system service has to be checked by hand, see README-FLOTTE.md).
	OllamaVersion *string `json:"ollamaVersion"`
	// Parallel is Ollama's OLLAMA_NUM_PARALLEL on this machine (1 to 8; absent = the script's default 2). Memory grows with parallel x context, so a long context on a 48 GB Mac needs 1 (Qwen4 with 256k, 04.12.2026).
	Parallel *int `json:"parallel"`
	// Runtime replaces Ollama on this Mac by a pilot runtime (RuntimeOMLX), see runtime.go; RuntimeVersion, RuntimeModel and RuntimePort change its defaults, Parallel is its number of concurrent requests and Context its context. Absent = Ollama, exactly as before.
	Runtime        *string `json:"runtime"`
	RuntimeVersion *string `json:"runtimeVersion"`
	RuntimeModel   *string `json:"runtimeModel"`
	RuntimePort    *int    `json:"runtimePort"`
}

// Config is the `fleet` block of the aiaas-deployment inventory, unchanged (env FLEET).
type Config struct {
	Enabled          bool                `json:"enabled"`
	Pool             string              `json:"pool"`
	EnrollHostname   string              `json:"enrollHostname"`
	EnrollToken      string              `json:"enrollToken"`
	AdminToken       string              `json:"adminToken"`
	AllowedSerials   []string            `json:"allowedSerials"`
	SelfUpdate       bool                `json:"selfUpdate"`
	SelfUpdateCanary []string            `json:"selfUpdateCanary"`
	OllamaVersion    string              `json:"ollamaVersion"`
	ReenrollSeconds  int                 `json:"reenrollSeconds"`
	Port             int                 `json:"port"`
	APIKey           string              `json:"apiKey"`
	LiteLLMParams    map[string]any      `json:"litellmParams"`
	Overrides        map[string]Override `json:"overrides"`
	Profiles         []Profile           `json:"profiles"`
	// Strata: alias, weight, context and overflow of machines that run a strata model (see StrataPrefix), and how they share the model download within their network (sourcePort, sourcePrefix, sourceWaitHours); all optional.
	Strata StrataConfig `json:"strata"`
}

// WireGuard is the `wireguard` block of the inventory (env WIREGUARD).
type WireGuard struct {
	HubPublicKey   string `json:"hubPublicKey"`
	ListenPort     int    `json:"listenPort"`
	Network        string `json:"network"`
	HubAddress     string `json:"hubAddress"`
	EndpointHostV6 string `json:"endpointHostV6"`
	EndpointHostV4 string `json:"endpointHostV4"`
}

// EndpointHost is the name machines dial: the IPv4 name when it is set (the hub has IPv4 only since it moved into the GPU cluster), otherwise the IPv6 name.
func (w WireGuard) EndpointHost() string {
	if w.EndpointHostV4 != "" {
		return w.EndpointHostV4
	}
	return w.EndpointHostV6
}

// ParseConfig reads both JSON blocks and checks the address pool against the
// WireGuard network — the same start-up checks the broker made.
func ParseConfig(fleetJSON, wgJSON string) (Config, WireGuard, error) {
	var c Config
	var w WireGuard
	if fleetJSON != "" {
		if err := json.Unmarshal([]byte(fleetJSON), &c); err != nil {
			return c, w, fmt.Errorf("FLEET: %w", err)
		}
	}
	if wgJSON != "" {
		if err := json.Unmarshal([]byte(wgJSON), &w); err != nil {
			return c, w, fmt.Errorf("WIREGUARD: %w", err)
		}
	}
	if c.Pool == "" {
		c.Pool = "10.90.4.0/22"
	}
	if c.Port == 0 {
		c.Port = 11434
	}
	if c.ReenrollSeconds == 0 {
		c.ReenrollSeconds = 3600
	}
	if w.ListenPort == 0 {
		w.ListenPort = 51820
	}
	if w.HubAddress == "" {
		w.HubAddress = "10.90.0.1"
	}
	if w.Network == "" {
		w.Network = "10.90.0.0/16"
	}
	sort.SliceStable(c.Profiles, func(i, j int) bool { return c.Profiles[i].MinRAMMb > c.Profiles[j].MinRAMMb })
	// The version ends up in the download URL a machine fetches Ollama from as root, so nothing but x.y.z.
	if c.OllamaVersion != "" && !ollamaVersionRE.MatchString(c.OllamaVersion) {
		return c, w, fmt.Errorf("fleet ollamaVersion %q is not x.y.z", c.OllamaVersion)
	}
	for serial, o := range c.Overrides {
		if o.OllamaVersion != nil && !ollamaVersionRE.MatchString(*o.OllamaVersion) {
			return c, w, fmt.Errorf("fleet override %s: ollamaVersion %q is not x.y.z", serial, *o.OllamaVersion)
		}
		if o.Parallel != nil && (*o.Parallel < 1 || *o.Parallel > 8) {
			return c, w, fmt.Errorf("fleet override %s: parallel %d is not between 1 and 8", serial, *o.Parallel)
		}
		if problem := runtimeProblem(o); problem != "" {
			return c, w, fmt.Errorf("fleet override %s: %s", serial, problem)
		}
		if o.Model != nil && IsStrata(*o.Model) {
			if _, ok := strataModels[*o.Model]; !ok {
				return c, w, fmt.Errorf("fleet override %s: %q is no strata model the fleet script knows (%s)", serial, *o.Model, strings.Join(StrataModels(), ", "))
			}
		}
	}
	if p := c.Strata.SourcePrefix; p != 0 && (p < 8 || p > 32) {
		return c, w, fmt.Errorf("fleet strata.sourcePrefix %d is no IPv4 prefix length between 8 and 32", p)
	}
	if p := c.Strata.SourcePort; p != 0 && (p < 1024 || p > 65535) {
		return c, w, fmt.Errorf("fleet strata.sourcePort %d is not between 1024 and 65535 (the server runs unprivileged)", p)
	}
	if c.Strata.SourceWaitHours < 0 {
		return c, w, fmt.Errorf("fleet strata.sourceWaitHours %d is negative", c.Strata.SourceWaitHours)
	}
	if !c.Enabled {
		return c, w, nil
	}
	pool, err := netip.ParsePrefix(c.Pool)
	if err != nil || pool.Masked() != pool || !pool.Addr().Is4() {
		return c, w, fmt.Errorf("fleet pool %q is not an IPv4 network without host bits", c.Pool)
	}
	outer, err := netip.ParsePrefix(w.Network)
	if err != nil {
		return c, w, fmt.Errorf("wireguard network %q: %w", w.Network, err)
	}
	if !outer.Contains(pool.Addr()) || pool.Bits() < outer.Bits() {
		return c, w, fmt.Errorf("fleet pool %s lies outside the WireGuard network %s", pool, outer)
	}
	hub, err := netip.ParseAddr(w.HubAddress)
	if err != nil {
		return c, w, fmt.Errorf("hub address %q: %w", w.HubAddress, err)
	}
	hub24 := netip.PrefixFrom(hub, 24).Masked()
	if pool.Overlaps(hub24) {
		return c, w, fmt.Errorf("fleet pool %s overlaps the curated /24 around the hub (%s)", pool, hub24)
	}
	return c, w, nil
}

func (c Config) profileFor(ramMb int) (Profile, bool) {
	for _, p := range c.Profiles { // sorted high to low
		if ramMb >= p.MinRAMMb {
			return p, true
		}
	}
	return Profile{}, false
}

// Assignment is what a machine is told to run.
type Assignment struct {
	Profile      string
	Model        string
	Context      int
	WiredLimitMb int
	Weight       float64
	Gate         string
	Enabled      bool
	// Parallel: 0 = the script's default.
	Parallel int
}

var ollamaVersionRE = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+$`)

// ollamaVersion is the Ollama version a machine is told to run: its override, else the fleet's ("" = the script's own minimum).
func (c Config) ollamaVersion(serial string) string {
	if o, ok := c.Overrides[serial]; ok && o.OllamaVersion != nil {
		return *o.OllamaVersion
	}
	return c.OllamaVersion
}

// assignment applies the per-serial override of the inventory and then the model an admin set (modelOverride, empty = none) on top of the profile. A strata model (StrataPrefix) passes through unchanged as the model; it runs with the fleet's strata context (the profile's and the override's are Ollama's) and the strata weight unless the override sets a weight for the serial.
func (c Config) assignment(p Profile, serial, modelOverride string) Assignment {
	a := Assignment{Profile: p.Name, Model: p.Model, Context: p.Context, WiredLimitMb: p.WiredLimitMb,
		Weight: p.Weight, Gate: "idle-only", Enabled: true}
	if a.Weight == 0 {
		a.Weight = 1
	}
	if o, ok := c.Overrides[serial]; ok {
		if o.Model != nil {
			a.Model = *o.Model
		}
		if o.Context != nil {
			a.Context = *o.Context
		}
		if o.WiredLimitMb != nil {
			a.WiredLimitMb = *o.WiredLimitMb
		}
		if o.Weight != nil {
			a.Weight = *o.Weight
		}
		if o.Gate != nil {
			a.Gate = *o.Gate
		}
		if o.Enabled != nil {
			a.Enabled = *o.Enabled
		}
		if o.Parallel != nil {
			a.Parallel = *o.Parallel
		}
	}
	if modelOverride != "" {
		a.Model = modelOverride
	}
	if IsStrata(a.Model) {
		a.Context = c.Strata.context()
		if o, ok := c.Overrides[serial]; !ok || o.Weight == nil {
			a.Weight = c.Strata.weight()
		}
	}
	return a
}
