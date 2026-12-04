package webserver

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
	"github.com/pfisterer/llm-management-api/internal/llm/keys"
	"github.com/pfisterer/llm-management-api/internal/llm/litellm"
	"github.com/pfisterer/llm-management-api/internal/roleprovider"
)

const appTok = "overleaf-token-0123456789abcdef0123456789"

// appServer is the API with the app overleaf for p_1 (LLM tokens), p_2 (none) and p_3 (not known here); p_4 has tokens but is not the app's.
func appServer(t *testing.T) (http.Handler, *fakeLite, *workspace.Service, string) {
	t.Helper()
	f, srv := newFakeLite(t)
	ws := workspace.NewService(workspace.NewMemoryStore(), workspace.Config{Profiles: []workspace.Profile{{Slug: "cpu", Name: "CPU"}}},
		func(context.Context) ([]workspace.Running, error) { return nil, nil })
	ctx := context.Background()
	for node, tp := range map[string]workspace.TreeProject{
		"p_1": {Name: "Overleaf-Pilot", LLMMTokens: 50, LLMRPM: 120, LLMTPM: 400000},
		"p_2": {Name: "Ohne LLM"},
		"p_4": {Name: "Fremd", LLMMTokens: 10},
	} {
		if _, err := ws.UpsertFromTree(ctx, node, tp); err != nil {
			t.Fatal(err)
		}
	}
	client := litellm.New(srv.URL, "master", 5*time.Second)
	h := New(Options{DevMode: true, DevAuthUser: testDevUser, Workspaces: ws, MasterKey: "master-key", APIURL: "https://api.llm.example/v1",
		Keys:  keys.NewService(client, 5, keys.KeyBudget{Share: 0.05, Window: "4h"}),
		Quota: LLMQuota{DefaultRPM: 60, DefaultTPM: 200000, BaseModels: []string{"chat-default"}, Projects: ws},
		Apps:  map[string]AppConfig{"overleaf": {Token: appTok, Projects: []string{"p_1", "p_2", "p_3"}}},
		Log:   zap.NewNop().Sugar()}).Router()
	return h, f, ws, srv.URL
}

// Only the app's own token gets a key, only for the app's projects, and only for one with LLM tokens; the key is the derived one, in the project's pool, owned by the app's service user, and the same on every call.
func TestAppKey(t *testing.T) {
	h, f, _, _ := appServer(t)
	for _, tc := range []struct {
		name, path, token, body string
		want                    int
	}{
		{"no token", "/v1/apps/overleaf/key", "", `{"project":"p_1"}`, http.StatusUnauthorized},
		{"wrong token", "/v1/apps/overleaf/key", "wrong", `{"project":"p_1"}`, http.StatusUnauthorized},
		{"unknown app", "/v1/apps/other/key", appTok, `{"project":"p_1"}`, http.StatusUnauthorized},
		{"no project", "/v1/apps/overleaf/key", appTok, `{}`, http.StatusBadRequest},
		{"another project", "/v1/apps/overleaf/key", appTok, `{"project":"p_4"}`, http.StatusForbidden},
		{"without LLM tokens", "/v1/apps/overleaf/key", appTok, `{"project":"p_2"}`, http.StatusConflict},
		{"not known here", "/v1/apps/overleaf/key", appTok, `{"project":"p_3"}`, http.StatusNotFound},
	} {
		if code, out := treeDo(h, "POST", tc.path, tc.token, tc.body); code != tc.want {
			t.Errorf("%s: %d %s, want %d", tc.name, code, out, tc.want)
		}
	}
	if code, _ := treeDo(h, "GET", "/v1/apps/overleaf/key", appTok, ""); code == http.StatusOK {
		t.Errorf("GET answered 200")
	}
	if len(f.keys) != 0 || len(f.users) != 0 {
		t.Fatalf("refused requests made something: %v %v", f.users, f.keys)
	}

	want := keys.AppKey("master-key", "overleaf", "t-1")
	for i := range 2 {
		code, out := treeDo(h, "POST", "/v1/apps/overleaf/key", appTok, `{"project":"p_1"}`)
		var r AppKeyResponse
		if code != http.StatusOK || json.Unmarshal([]byte(out), &r) != nil {
			t.Fatalf("call %d: %d %s", i, code, out)
		}
		if r.Key != want || !strings.HasPrefix(r.Key, "sk-app-") || r.Project != "p_1" || r.LLMProject != "t-1" || r.BaseURL != "https://api.llm.example/v1" {
			t.Fatalf("call %d: %+v", i, r)
		}
	}
	if len(f.keys) != 1 {
		t.Fatalf("keys = %v, want one", f.keys)
	}
	for _, k := range f.keys {
		if k["key"] != want || k["team_id"] != "t-1" || k["user_id"] != "app-overleaf" || k["max_budget"] != 50*keys.DollarsPerMTokens*0.05 {
			t.Fatalf("key = %v", k)
		}
	}
	if u := f.users["app-overleaf"]; u == nil || u["user_email"] != "" || u["max_budget"] != 0.0 {
		t.Fatalf("service user = %v", u)
	}
	if tm := f.teams["t-1"]; tm == nil || tm["rpm_limit"] != 120.0 || tm["tpm_limit"] != 400000.0 {
		t.Fatalf("team = %v", tm)
	}
}

// The budget sync leaves the app's key where it is: its user has no e-mail, so it belongs to no person whose projects could take it out of the pool.
func TestAppKeySurvivesBudgetSync(t *testing.T) {
	h, f, ws, url := appServer(t)
	if code, out := treeDo(h, "POST", "/v1/apps/overleaf/key", appTok, `{"project":"p_1"}`); code != http.StatusOK {
		t.Fatalf("key: %d %s", code, out)
	}
	client := litellm.New(url, "master", 5*time.Second)
	b := NewBudgetSync(BudgetSync{Lite: client, Keys: keys.NewService(client, 5, keys.KeyBudget{Share: 0.05, Window: "4h"}), Access: accessFor(t, &roleprovider.Mock{}, nil, nil), Interval: time.Hour, Log: zap.NewNop().Sugar(),
		Quota: LLMQuota{DefaultRPM: 60, DefaultTPM: 200000, BaseModels: []string{"chat-default"}, Projects: ws}})
	if _, err := b.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.keys) != 1 {
		t.Fatalf("keys = %v", f.keys)
	}
	for _, k := range f.keys {
		if k["team_id"] != "t-1" {
			t.Fatalf("app key moved: %v", k)
		}
	}
}

// All requests together and each app on its own are rate-limited: a flood with a wrong token is cut off as well.
func TestAppKeyRateLimit(t *testing.T) {
	h, _, _, _ := appServer(t)
	limited := 0
	for range 15 {
		if code, _ := treeDo(h, "POST", "/v1/apps/overleaf/key", appTok, `{"project":"p_1"}`); code == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited == 0 {
		t.Fatalf("15 calls of one app, none limited")
	}
	h, _, _, _ = appServer(t)
	limited = 0
	for range 30 {
		if code, _ := treeDo(h, "POST", "/v1/apps/overleaf/key", "wrong", `{"project":"p_1"}`); code == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited == 0 {
		t.Fatalf("30 calls with a wrong token, none limited")
	}
}

// Without apps there is no route.
func TestAppKeyOff(t *testing.T) {
	h := New(Options{DevMode: true, DevAuthUser: testDevUser, Log: zap.NewNop().Sugar()}).Router()
	if code, _ := treeDo(h, "POST", "/v1/apps/overleaf/key", appTok, `{"project":"p_1"}`); code != http.StatusNotFound {
		t.Errorf("without apps: %d", code)
	}
}

func TestParseApps(t *testing.T) {
	if apps, err := ParseApps(""); err != nil || apps != nil {
		t.Fatalf("empty: %v %v", apps, err)
	}
	apps, err := ParseApps(`{"overleaf": {"token": " ` + appTok + ` ", "projects": ["p_1", " "]}}`)
	if err != nil || apps["overleaf"].Token != appTok || len(apps["overleaf"].Projects) != 1 {
		t.Fatalf("valid: %v %v", apps, err)
	}
	for name, raw := range map[string]string{
		"no JSON":        `overleaf=x`,
		"bad name":       `{"Over leaf": {"token": "` + appTok + `", "projects": ["p_1"]}}`,
		"short token":    `{"overleaf": {"token": "short", "projects": ["p_1"]}}`,
		"no projects":    `{"overleaf": {"token": "` + appTok + `", "projects": []}}`,
		"shared token":   `{"a": {"token": "` + appTok + `", "projects": ["p_1"]}, "b": {"token": "` + appTok + `", "projects": ["p_2"]}}`,
		"empty projects": `{"overleaf": {"token": "` + appTok + `", "projects": [""]}}`,
	} {
		if _, err := ParseApps(raw); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
