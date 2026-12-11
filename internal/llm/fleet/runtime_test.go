package fleet

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func ptr[T any](v T) *T { return &v }

// A pilot runtime is opt-in per serial: only that Mac gets the runtime part and its own key, discovery offers it under its pilot name only; every other machine is answered exactly as before.
func TestPilotRuntime(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := testService(t, func(c *Config) {
		c.APIKey = "fleet-key"
		c.Overrides["PILOT0001"] = Override{Runtime: ptr(RuntimeOMLX), Context: ptr(131072)}
		c.Overrides["PILOT0002"] = Override{Runtime: ptr(RuntimeOMLX), RuntimeVersion: ptr("0.8.6rc1"), RuntimeModel: ptr("mlx-community/Qwen3.6-35B-A3B-nvfp4"), RuntimePort: ptr(11435), Parallel: ptr(2)}
	})
	plain := join(t, svc, mac("SERIAL0001", key0, "plain", 49152))
	r := join(t, svc, mac("PILOT0001", key1, "pilot", 49152))
	r2 := join(t, svc, mac("PILOT0002", key2, "pilot-two", 49152))

	if r.Runtime == nil || *r.Runtime != (EnrollRuntime{Name: "omlx", Version: "0.8.5", Model: runtimes[RuntimeOMLX].Model, Port: 11434, MaxConcurrent: 4, Alias: "pilot-omlx"}) {
		t.Fatalf("runtime: %+v", r.Runtime)
	}
	if r.Profile.Context != 131072 || r.Port != 11434 {
		t.Errorf("context or fleet port changed: %+v %d", r.Profile, r.Port)
	}
	key := svc.cfg.runtimeKey("PILOT0001")
	if r.APIKey != key || !strings.HasPrefix(key, "pilot-") || key == svc.cfg.strataKey("PILOT0001") || key == svc.cfg.runtimeKey("PILOT0002") {
		t.Errorf("api key: %q", r.APIKey)
	}
	if rt := r2.Runtime; rt == nil || rt.Version != "0.8.6rc1" || rt.Model != "mlx-community/Qwen3.6-35B-A3B-nvfp4" || rt.Port != 11435 || rt.MaxConcurrent != 2 || r2.Port != 11434 {
		t.Errorf("overridden runtime: %+v (port %d)", rt, r2.Port)
	}

	// Without an override nothing in the answer mentions a runtime or a key.
	if plain.Runtime != nil || plain.APIKey != "" {
		t.Errorf("machine without override got %+v %q", plain.Runtime, plain.APIKey)
	}
	b, _ := json.Marshal(plain)
	if strings.Contains(string(b), "runtime") || strings.Contains(string(b), "apiKey") {
		t.Errorf("answer without override carries runtime fields: %s", b)
	}

	sites, err := svc.Sites(ctx)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]Site{}
	for _, s := range sites {
		by[s.Name] = s
	}
	p := by["pilot"]
	if !p.Pilot || len(p.Aliases) != 1 || p.Aliases[0] != "pilot-omlx" || p.APIKey != key || p.Port != 11434 || p.Context != 131072 || p.Slots != 4 || p.Overflow {
		t.Errorf("pilot site: %+v", p)
	}
	if p2 := by["pilot-two"]; p2.Port != 11435 || p2.Slots != 2 || !p2.Pilot {
		t.Errorf("second pilot site: %+v", p2)
	}
	if o := by["plain"]; o.Pilot || len(o.Aliases) != 0 || o.APIKey != "fleet-key" || o.Port != 11434 || o.Slots != 0 {
		t.Errorf("plain site changed: %+v", o)
	}
	b, _ = json.Marshal(by["plain"])
	if strings.Contains(string(b), "pilot") {
		t.Errorf("plain site carries the pilot field: %s", b)
	}
}

// A runtime only applies to a Mac whose inference service the script controls: a Linux machine or a direct site with the override keeps its own service.
func TestPilotRuntimeOnlyForFleetMacs(t *testing.T) {
	svc, _, _ := testService(t, func(c *Config) {
		c.APIKey = "fleet-key"
		c.Overrides["LINUX0001"] = Override{Runtime: ptr(RuntimeOMLX)}
	})
	linux := mac("LINUX0001", key0, "box", 131072)
	linux["os"], linux["osVersion"] = "linux", "Ubuntu 24.04"
	if r := join(t, svc, linux); r.Runtime != nil || r.APIKey != "" {
		t.Errorf("linux machine got a runtime: %+v", r.Runtime)
	}
	sites, _ := svc.Sites(context.Background())
	for _, s := range sites {
		if s.Pilot {
			t.Errorf("linux site marked pilot: %+v", s)
		}
	}
}

func TestPilotRuntimeConfigChecks(t *testing.T) {
	wg := `{"hubPublicKey":"HUB=","network":"10.90.0.0/16","hubAddress":"10.90.0.1"}`
	for name, override := range map[string]string{
		"unknown runtime":     `{"runtime":"vllm-metal"}`,
		"version in url":      `{"runtime":"omlx","runtimeVersion":"0.8.5/../../x"}`,
		"model no repo":       `{"runtime":"omlx","runtimeModel":"Qwen3.6"}`,
		"model traversal":     `{"runtime":"omlx","runtimeModel":"mlx-community/..x"}`,
		"model short rev":     `{"runtime":"omlx","runtimeModel":"mlx-community/Qwen3.6-35B-A3B-4bit@abc"}`,
		"privileged port":     `{"runtime":"omlx","runtimePort":80}`,
		"fields w/o runtime":  `{"runtimeModel":"mlx-community/Qwen3.6-35B-A3B-4bit"}`,
		"runtime with strata": `{"runtime":"omlx","model":"strata:gyro-s"}`,
	} {
		if _, _, err := ParseConfig(`{"overrides":{"PILOT0001":`+override+`}}`, wg); err == nil {
			t.Errorf("%s: accepted %s", name, override)
		}
	}
	if _, _, err := ParseConfig(`{"overrides":{"PILOT0001":{"runtime":"omlx","runtimeVersion":"0.8.6rc1","runtimeModel":"mlx-community/Qwen3.6-35B-A3B-4bit@38740b847e4cb78f352aba30aa41c76e08e6eb46","runtimePort":11435,"parallel":2}}}`, wg); err != nil {
		t.Errorf("valid override refused: %v", err)
	}
}

// A strata model set in the portal wins over the runtime of the override, at enrolment and in the site list.
func TestPilotRuntimeYieldsToStrata(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := testService(t, func(c *Config) {
		c.APIKey = "fleet-key"
		c.Overrides["PILOT0001"] = Override{Runtime: ptr(RuntimeOMLX)}
	})
	join(t, svc, mac("PILOT0001", key1, "pilot", 49152))
	if _, err := svc.SetModel(ctx, []string{"PILOT0001"}, "strata:gyro-s"); err != nil {
		t.Fatal(err)
	}
	r, err := svc.Enroll(ctx, mac("PILOT0001", key1, "pilot", 49152))
	if err != nil || r.Runtime != nil || r.APIKey != svc.cfg.strataKey("PILOT0001") {
		t.Fatalf("strata machine got the runtime: %+v %v", r.Runtime, err)
	}
	sites, _ := svc.Sites(ctx)
	if len(sites) != 1 || sites[0].Pilot || sites[0].Aliases[0] != "chat-large" {
		t.Errorf("site: %+v", sites)
	}
}
