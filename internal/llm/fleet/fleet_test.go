package fleet

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const key1 = "MQPtG7EOhnJh3azU3T1lmwx9A92KygkRcwH9n2j1zCc="
const key2 = "BkA4Tm1BshkuDPg5E2Lw//2lzCQVSubR8buKJlLHkhQ="
const key0 = "yg3IflBmWkteWyrjIJ0P/IIcqQAk6Wqb8VzJ5HLZUG0=" // ends in "0=": valid (broker lesson)

func testService(t *testing.T, mutate func(*Config)) (*Service, *MemoryStore, string) {
	t.Helper()
	dir := t.TempDir()
	for _, n := range fleetScripts {
		_ = os.WriteFile(filepath.Join(dir, n), []byte("#!/bin/sh\n# "+n+" @@ENROLL_URL@@\n"), 0o644)
	}
	cfg, wg, err := ParseConfig(`{"enabled":true,"pool":"10.90.4.0/22","enrollHostname":"enroll.example","enrollToken":"et",
		"adminToken":"at","selfUpdate":true,"port":11434,"reenrollSeconds":3600,"apiKey":"",
		"litellmParams":{"extra_body":{"reasoning_effort":"none"}},
		"overrides":{"OFF00001":{"enabled":false}},
		"profiles":[{"name":"s","minRamMb":22000,"model":"small","wiredLimitMb":14336,"context":16384,"weight":1},
		            {"name":"l","minRamMb":46000,"model":"big","wiredLimitMb":30720,"context":32768,"weight":3}]}`,
		`{"hubPublicKey":"HUB=","listenPort":51820,"network":"10.90.0.0/16","hubAddress":"10.90.0.1","endpointHostV6":"wg6.example"}`)
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(&cfg)
	}
	st := NewMemoryStore()
	svc := NewService(cfg, wg, st, NewScripts(dir))
	svc.lookup = fakeDNS
	return svc, st, dir
}

// dns is what fakeDNS answers; tests change it to rebind a name.
var dns = map[string][]string{"gpu.example": {"141.72.1.10", "2001:7c7:2000::10"}, "inner.example": {"141.72.1.11", "10.43.0.10"}}

func fakeDNS(_ context.Context, host string) ([]netip.Addr, error) {
	var out []netip.Addr
	for _, a := range dns[host] {
		out = append(out, netip.MustParseAddr(a))
	}
	if len(out) == 0 {
		return nil, errors.New("no such host")
	}
	return out, nil
}

// join enrols a new machine and approves it, as an admin would, and returns the answer of its first enrolment after the approval.
func join(t *testing.T, svc *Service, req EnrollRequest) EnrollResponse {
	t.Helper()
	ctx := context.Background()
	if r, err := svc.Enroll(ctx, req); err != nil || !r.Pending {
		t.Fatalf("first enrolment of %v must be pending: %+v %v", req["serial"], r, err)
	}
	if err := svc.SetBlocked(ctx, req.str("serial"), false); err != nil {
		t.Fatal(err)
	}
	r, err := svc.Enroll(ctx, req)
	if err != nil {
		t.Fatalf("enrolment after approval: %v", err)
	}
	return r
}

func mac(serial, key, host string, ram int) EnrollRequest {
	return EnrollRequest{"serial": serial, "publicKey": key, "hostname": host, "ramMb": float64(ram),
		"osVersion": "26.7.1", "os": "darwin", "models": []any{"big"}, "scripts": "dhbw-llm-enroll.sh:" + strings.Repeat("a", 64)}
}

func status(err error) int {
	var e *EnrollError
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

func TestEnrollNewAndIdempotent(t *testing.T) {
	ctx := context.Background()
	svc, st, _ := testService(t, nil)
	r := join(t, svc, mac("XL45R9YKW7", key1, "wimac02.local", 49152))
	if r.Address != "10.90.4.1" || r.Name != "wimac02" || r.Profile.Name != "l" || r.Profile.Model != "big" ||
		r.Endpoint != "wg6.example:51820" || r.HubPublicKey != "HUB=" || r.PresharedKey == "" ||
		r.ScriptBaseURL != "https://enroll.example/scripts/" || !strings.Contains(r.ScriptManifest, "dhbw-llm-enroll.sh:") {
		t.Fatalf("unexpected response: %+v", r)
	}
	r2, err := svc.Enroll(ctx, mac("XL45R9YKW7", key1, "wimac02", 49152))
	if err != nil || r2.Address != r.Address || r2.PresharedKey != r.PresharedKey {
		t.Fatalf("re-enrolment changed identity: %+v %v", r2, err)
	}
	peers, _ := st.List(ctx)
	if len(peers) != 1 || peers[0].LastSeen == nil || peers[0].Profile != "l" {
		t.Fatalf("registry: %+v", peers)
	}
}

func TestEnrollRules(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := testService(t, nil)
	if _, err := svc.Enroll(ctx, mac("A1", key1, "x", 49152)); status(err) != 400 {
		t.Fatalf("short serial: %v", err)
	}
	if _, err := svc.Enroll(ctx, mac("SERIAL0001", "notakey", "x", 49152)); status(err) != 400 {
		t.Fatalf("bad key: %v", err)
	}
	if r := join(t, svc, mac("SERIAL0001", key0, "x", 49152)); r.Address == "" {
		t.Fatalf("key ending in 0= must be accepted: %+v", r)
	}
	if _, err := svc.Enroll(ctx, mac("SERIAL0002", key0, "y", 49152)); status(err) != 409 {
		t.Fatalf("key of another machine: %v", err)
	}
	if _, err := svc.Enroll(ctx, mac("SERIAL0003", key2, "z", 8000)); status(err) != 400 {
		t.Fatalf("too little memory: %v", err)
	}
	if err := svc.SetBlocked(ctx, "SERIAL0001", true); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Enroll(ctx, mac("SERIAL0001", key0, "x", 49152)); status(err) != 403 {
		t.Fatalf("blocked machine: %v", err)
	}
	// Direct transport: API key mandatory, no tunnel address.
	direct := EnrollRequest{"serial": "LINUXBOX01", "transport": "direct", "apiBase": "https://gpu.example/v1/", "ramMb": 64000.0, "contact": "it@dhbw.de", "controls": false}
	if _, err := svc.Enroll(ctx, direct); status(err) != 400 {
		t.Fatalf("direct without api key: %v", err)
	}
	direct["apiKey"] = "secret"
	if r := join(t, svc, direct); r.Address != "" || r.Endpoint != "" || r.Transport != "direct" {
		t.Fatalf("direct: %+v", r)
	}
	// Foreign hardware needs a contact on first enrolment.
	if _, err := svc.Enroll(ctx, EnrollRequest{"serial": "LINUXBOX02", "publicKey": key2, "ramMb": 64000.0, "controls": false}); status(err) != 400 {
		t.Fatalf("foreign hardware without contact: %v", err)
	}
}

func TestOllamaVersionOverride(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := testService(t, func(c *Config) {
		c.OllamaVersion = "0.32.5"
		v := "0.40.16"
		c.Overrides["CANARY0001"] = Override{OllamaVersion: &v}
	})
	if r := join(t, svc, mac("CANARY0001", key1, "a", 49152)); r.OllamaVersion != "0.40.16" {
		t.Fatalf("override: %q", r.OllamaVersion)
	}
	if r := join(t, svc, mac("SERIAL0001", key2, "b", 49152)); r.OllamaVersion != "0.32.5" {
		t.Fatalf("fleet default: %q", r.OllamaVersion)
	}
	if _, err := svc.Enroll(ctx, mac("CANARY0001", key1, "a", 49152)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{`{"ollamaVersion":"0.40.16;rm"}`, `{"overrides":{"X":{"ollamaVersion":"latest"}}}`} {
		if _, _, err := ParseConfig(bad, ""); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}

func TestParallelOverride(t *testing.T) {
	svc, _, _ := testService(t, func(c *Config) {
		one := 1
		c.Overrides["LONGCTX001"] = Override{Parallel: &one}
	})
	if r := join(t, svc, mac("LONGCTX001", key1, "a", 49152)); r.Profile.Parallel != 1 {
		t.Fatalf("override: %d", r.Profile.Parallel)
	}
	if r := join(t, svc, mac("SERIAL0001", key2, "b", 49152)); r.Profile.Parallel != 0 {
		t.Fatalf("default must stay absent (script default): %d", r.Profile.Parallel)
	}
	for _, bad := range []string{`{"overrides":{"X":{"parallel":0}}}`, `{"overrides":{"X":{"parallel":9}}}`} {
		if _, _, err := ParseConfig(bad, ""); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}

func TestNamesAndPool(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := testService(t, func(c *Config) { c.Pool = "10.90.4.0/30" }) // two host addresses
	a := join(t, svc, mac("SERIAL0001", key1, "wimac", 49152))
	b := join(t, svc, mac("SERIAL0002", key2, "WIMAC", 49152))
	if a.Name != "wimac" || b.Name != "wimac-2" || a.Address != "10.90.4.1" || b.Address != "10.90.4.2" {
		t.Fatalf("names/addresses: %+v %+v", a, b)
	}
	// A pending machine takes no address; the pool runs out at its approval.
	if _, err := svc.Enroll(ctx, mac("SERIAL0003", key0, "c", 49152)); err != nil {
		t.Fatalf("pending with a full pool: %v", err)
	}
	_ = svc.SetBlocked(ctx, "SERIAL0003", false)
	if _, err := svc.Enroll(ctx, mac("SERIAL0003", key0, "c", 49152)); status(err) != 507 {
		t.Fatalf("pool exhaustion: %v", err)
	}
}

func TestSitesHubAndModels(t *testing.T) {
	ctx := context.Background()
	svc, st, _ := testService(t, nil)
	join(t, svc, mac("SERIAL0001", key1, "ok", 49152))
	busy := mac("SERIAL0002", key2, "busy", 49152)
	busy["busy"] = true
	join(t, svc, busy)
	join(t, svc, mac("OFF00001", key0, "off", 49152)) // override enabled:false
	join(t, svc, EnrollRequest{"serial": "LINUXBOX01", "transport": "direct", "apiBase": "https://gpu.example/v1", "apiKey": "k", "ramMb": 64000.0})

	sites, _ := svc.Sites(ctx)
	names := map[string]Site{}
	for _, s := range sites {
		names[s.Name] = s
	}
	if _, ok := names["ok"]; !ok || len(sites) != 2 {
		t.Fatalf("sites: %+v", sites)
	}
	if names["ok"].Port != 11434 || names["ok"].WGAddress == "" || names["ok"].Weight != 3 || names["ok"].LiteLLMParams["extra_body"] == nil {
		t.Fatalf("site shape: %+v", names["ok"])
	}
	// The context of the machine's profile (l: 32768) goes to the discovery job, which turns it into LiteLLM's max_input_tokens.
	if names["ok"].Context != 32768 {
		t.Fatalf("context: %d", names["ok"].Context)
	}
	// A Linux machine runs its own inference service: its context is unknown here, whatever its memory.
	for _, s := range sites {
		if s.Name != "ok" && s.Context != 0 {
			t.Fatalf("linux context: %+v", s)
		}
	}
	hub, _ := svc.HubPeers(ctx)
	if n := len(hub["peers"].([]HubPeer)); n != 3 {
		t.Fatalf("hub peers must exclude direct machines: %d", n)
	}
	// An empty model list does not overwrite what was reported before.
	empty := mac("SERIAL0001", key1, "ok", 49152)
	empty["models"] = []any{}
	_, _ = svc.Enroll(ctx, empty)
	peers, _ := st.List(ctx)
	for _, p := range peers {
		if p.Serial == "SERIAL0001" && len(p.Models()) != 1 {
			t.Fatalf("models overwritten: %v", p.Models())
		}
	}
}

// An override of the inventory changes the context the machine runs with, and so the one reported to the discovery job.
func TestSiteContextOverride(t *testing.T) {
	ctx := context.Background()
	big := 65536
	svc, _, _ := testService(t, func(c *Config) { c.Overrides["SERIAL0001"] = Override{Context: &big} })
	join(t, svc, mac("SERIAL0001", key1, "xl", 49152))
	join(t, svc, mac("SERIAL0002", key2, "small", 24000))
	sites, _ := svc.Sites(ctx)
	got := map[string]int{}
	for _, s := range sites {
		got[s.Name] = s.Context
	}
	if got["xl"] != 65536 || got["small"] != 16384 {
		t.Fatalf("contexts: %v", got)
	}
}

// The context the machine reports to run with caps the assigned one: a raised context waits until the machine runs it, a lowered one applies at once, and a script that does not send the field leaves the stored value alone.
func TestSiteRunningContext(t *testing.T) {
	ctx := context.Background()
	big := 65536
	svc, _, _ := testService(t, func(c *Config) { c.Overrides["SERIAL0001"] = Override{Context: &big} })
	req := mac("SERIAL0001", key1, "xl", 49152)
	req["context"] = 32768.0
	join(t, svc, req)
	siteContext := func() int {
		sites, _ := svc.Sites(ctx)
		for _, s := range sites {
			if s.Name == "xl" {
				return s.Context
			}
		}
		return -1
	}
	if got := siteContext(); got != 32768 {
		t.Fatalf("raised context before the machine runs it: %d", got)
	}
	req["context"] = 65536.0
	_, _ = svc.Enroll(ctx, req)
	if got := siteContext(); got != 65536 {
		t.Fatalf("after the machine reports it: %d", got)
	}
	req["context"] = 131072.0
	_, _ = svc.Enroll(ctx, req)
	if got := siteContext(); got != 65536 {
		t.Fatalf("lowered assignment must apply at once: %d", got)
	}
	req["context"] = 32768.0
	_, _ = svc.Enroll(ctx, req)
	delete(req, "context")
	_, _ = svc.Enroll(ctx, req)
	if got := siteContext(); got != 32768 {
		t.Fatalf("older script must keep the stored value: %d", got)
	}
	req["context"] = 0.0
	_, _ = svc.Enroll(ctx, req)
	if got := siteContext(); got != 65536 {
		t.Fatalf("unknown running context falls back to the assignment: %d", got)
	}
}

func TestExtraSites(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := testService(t, nil)
	join(t, svc, mac("SERIAL0001", key1, "ok", 49152))
	svc.AddSites(func(context.Context) ([]Site, error) {
		return []Site{{Name: "gpu-gap-node", Weight: 1, Transport: "direct", APIBase: "https://inference.example/gap-node/v1", APIKey: "k"}}, nil
	})
	sites, err := svc.Sites(ctx)
	if err != nil || len(sites) != 2 {
		t.Fatalf("sites: %+v %v", sites, err)
	}
	// Reported like fleet machines, so the discovery job deregisters a replica that is gone.
	if g := sites[1]; g.Name != "gpu-gap-node" || !g.Fleet || g.LiteLLMParams["extra_body"] == nil {
		t.Fatalf("extra site: %+v", g)
	}
	// A failing source fails the whole list instead of returning one without it.
	svc.AddSites(func(context.Context) ([]Site, error) { return nil, errors.New("kubernetes down") })
	if _, err := svc.Sites(ctx); err == nil {
		t.Fatal("expected an error")
	}
}

func TestPrimaryIP(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := testService(t, nil)
	view := func() PeerView {
		v, err := svc.View(ctx, nil, Material{})
		if err != nil || len(v.Peers) != 1 {
			t.Fatalf("view: %+v %v", v.Peers, err)
		}
		return v.Peers[0]
	}
	m := mac("SERIAL0001", key1, "ok", 49152)
	m["primaryIp"] = "141.72.16.102"
	_, _ = svc.Enroll(ctx, m)
	if p := view(); p.PrimaryIP != "141.72.16.102" {
		t.Fatalf("primary ip: %q", p.PrimaryIP)
	}
	if v, _ := svc.View(ctx, nil, Material{}); v.Endpoint != "wg6.example" {
		t.Fatalf("endpoint without an IPv4 name: %q", v.Endpoint)
	}
	// An older script sends none, a broken one garbage: the known address stays.
	for _, v := range []any{nil, "", "not-an-ip"} {
		m := mac("SERIAL0001", key1, "ok", 49152)
		if v != nil {
			m["primaryIp"] = v
		}
		_, _ = svc.Enroll(ctx, m)
		if p := view(); p.PrimaryIP != "141.72.16.102" {
			t.Fatalf("after %v: %q", v, p.PrimaryIP)
		}
	}
}

func TestScriptsAndCanary(t *testing.T) {
	svc, _, _ := testService(t, func(c *Config) { c.SelfUpdateCanary = []string{"CANARY0001"} })
	if m := svc.scripts.Manifest(svc.cfg, "OTHER00001"); m != "" {
		t.Fatalf("non-canary must get no manifest: %q", m)
	}
	if m := svc.scripts.Manifest(svc.cfg, "CANARY0001"); strings.Count(m, ":") != 3 {
		t.Fatalf("canary manifest: %q", m)
	}
	b, err := svc.scripts.Read(svc.cfg, "dhbw-llm-agent.sh")
	if err != nil || !strings.Contains(string(b), "https://enroll.example") {
		t.Fatalf("agent url not filled in: %q %v", b, err)
	}
	if _, err := svc.scripts.Read(svc.cfg, "../../etc/passwd"); !errors.Is(err, ErrScriptNotFound) {
		t.Fatalf("path traversal: %v", err)
	}
}

func TestImportFromBroker(t *testing.T) {
	ctx := context.Background()
	svc, st, dir := testService(t, nil)
	file := filepath.Join(dir, "peers.json")
	_ = os.WriteFile(file, []byte(`{"version":1,"peers":[
	 {"address":"10.90.4.1","blocked":false,"enabled":true,"enrolledAt":"2026-07-30T13:07:37+00:00","gate":"idle-only",
	  "hostname":"wimac02","lastSeen":"2026-10-06T06:56:24+00:00","model":"big","name":"wimac02","profile":"l",
	  "ramMb":49152,"serial":"XL45R9YKW7","weight":3,"transport":"wireguard","os":"darwin","models":["big"],
	  "controls":true,"busy":false,"publicKey":"`+key1+`","presharedKey":"psk="},
	 {"address":"10.90.4.2","serial":"ZWR-KI-VLLM-LARGE","name":"ki-vllm-large","ramMb":32094,"os":"linux",
	  "models":["Qwen3.6-27B"],"controls":false,"weight":2,"enabled":true,"publicKey":"`+key2+`"}]}`), 0o644)
	n, err := svc.Import(ctx, file)
	if err != nil || n != 2 {
		t.Fatalf("import: %d %v", n, err)
	}
	peers, _ := st.List(ctx) // sorted by serial: XL… before ZWR…
	p := peers[0]
	if p.Serial != "XL45R9YKW7" || p.LastSeen == nil || !p.LastSeen.Equal(time.Date(2026, 10, 6, 6, 56, 24, 0, time.UTC)) ||
		p.PresharedKey != "psk=" || p.Models()[0] != "big" || !p.Controls {
		t.Fatalf("imported peer: %+v", p)
	}
	if peers[1].Controls || peers[1].Transport != "wireguard" {
		t.Fatalf("linux peer: %+v", peers[1])
	}
	// The imported machine re-enrols and keeps its address.
	r, err := svc.Enroll(ctx, mac("XL45R9YKW7", key1, "wimac02", 49152))
	if err != nil || r.Address != "10.90.4.1" || r.PresharedKey != "psk=" {
		t.Fatalf("re-enrol after import: %+v %v", r, err)
	}
}

func TestMobileconfig(t *testing.T) {
	svc, _, dir := testService(t, nil)
	tmpl := filepath.Join(dir, "p.tmpl")
	_ = os.WriteFile(tmpl, []byte("<url>__ENROLL_URL__</url><tok>__ENROLL_TOKEN__</tok><u>__UUID_TOP__</u><i>__UUID_INNER__</i>\n    <!-- __OPTIONAL_KEYS__ -->\n</dict>"), 0o644)
	m := Material{ProfileTemplate: tmpl}
	a, err := m.Mobileconfig(svc.cfg, ProfileOptions{Location: "DHBW <MA>"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := m.Mobileconfig(svc.cfg, ProfileOptions{Location: "DHBW <MA>"})
	s := string(a)
	if string(a) != string(b) || !strings.Contains(s, "https://enroll.example") || !strings.Contains(s, "<tok>et</tok>") ||
		!strings.Contains(s, "DHBW &lt;MA&gt;") || strings.Contains(s, "__") {
		t.Fatalf("mobileconfig:\n%s", s)
	}
}

func TestSetModel(t *testing.T) {
	ctx := context.Background()
	svc, st, _ := testService(t, nil)
	sizes := map[string]int64{"qwen3.5:9b": 7 << 30, "qwen3.6:35b-a3b": 23 << 30}
	svc.SetModelSize(func(_ context.Context, m string) (int64, error) {
		if n, ok := sizes[m]; ok {
			return n, nil
		}
		return 0, ErrUnknownModel
	})
	join(t, svc, mac("SERIAL0001", key1, "a", 49152))
	join(t, svc, mac("SERIAL0002", key2, "b", 24000))
	if _, err := svc.SetModel(ctx, []string{"SERIAL0001"}, "typo:9b"); !errors.Is(err, ErrUnknownModel) {
		t.Errorf("unknown model accepted: %v", err)
	}
	// 23 GB do not fit the 14 GB limit of the small class: nothing is set, the misfit is named.
	var misfit *MisfitError
	if _, err := svc.SetModel(ctx, []string{"SERIAL0001", "SERIAL0002"}, "qwen3.6:35b-a3b"); !errors.As(err, &misfit) || len(misfit.Machines) != 1 || !strings.HasSuffix(misfit.Machines[0], "(14 GB)") {
		t.Errorf("misfit: %v", err)
	}
	if peers, _ := st.List(ctx); peers[0].ModelOverride != "" {
		t.Errorf("set despite a misfit")
	}
	if _, err := svc.SetModel(ctx, []string{"SERIAL0001"}, "no spaces allowed"); !errors.Is(err, ErrBadModel) {
		t.Errorf("bad name accepted: %v", err)
	}
	if _, err := svc.SetModel(ctx, []string{"NOPE"}, "qwen3.5:9b"); !errors.Is(err, ErrPeerNotFound) {
		t.Errorf("unknown serial: %v", err)
	}
	// Set for both: shown at once, and the next enrolment hands it out.
	if n, err := svc.SetModel(ctx, []string{"SERIAL0001", "SERIAL0002", "NOPE"}, "qwen3.5:9b"); err != nil || n != 2 {
		t.Fatalf("set: %d %v", n, err)
	}
	peers, _ := st.List(ctx)
	if peers[0].Model != "qwen3.5:9b" || peers[1].ModelOverride != "qwen3.5:9b" {
		t.Errorf("not stored: %+v", peers)
	}
	failed := mac("SERIAL0002", key2, "b", 24000)
	failed["modelError"] = "pull: file does not exist"
	r, _ := svc.Enroll(ctx, failed)
	if r.Profile.Model != "qwen3.5:9b" || r.Profile.Name != "s" || r.Profile.Context != 16384 {
		t.Errorf("enrolment: %+v", r.Profile)
	}
	if peers, _ := st.List(ctx); peers[1].ModelError != "pull: file does not exist" {
		t.Errorf("model error not kept")
	}
	// Back to the profile: a new attempt, the error goes.
	_, _ = svc.SetModel(ctx, []string{"SERIAL0002"}, "")
	if peers, _ := st.List(ctx); peers[1].ModelError != "" {
		t.Errorf("model error stays")
	}
	if r, _ := svc.Enroll(ctx, mac("SERIAL0002", key2, "b", 24000)); r.Profile.Model != "small" {
		t.Errorf("profile model not back: %+v", r.Profile)
	}
}
