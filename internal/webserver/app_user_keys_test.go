package webserver

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
	"github.com/pfisterer/llm-management-api/internal/llm/keys"
	"github.com/pfisterer/llm-management-api/internal/llm/litellm"
	"github.com/pfisterer/llm-management-api/internal/roleprovider"
)

const otherAppTok = "projects-only-token-0123456789abcdef012345"

// userKeyServer is the API with the app overleaf (user_keys) and the app reports (projects only); member@dhbw.de draws from p_1 (LLM tokens), kurs@dhbw.de from p_1 through a group, none@dhbw.de is a member of p_2 only (none).
func userKeyServer(t *testing.T, mods ...func(*Options)) (http.Handler, *fakeLite) {
	t.Helper()
	f, srv := newFakeLite(t)
	ws := workspace.NewService(workspace.NewMemoryStore(), workspace.Config{Profiles: []workspace.Profile{{Slug: "cpu", Name: "CPU"}}},
		func(context.Context) ([]workspace.Running, error) { return nil, nil })
	ctx := context.Background()
	for node, tp := range map[string]workspace.TreeProject{
		"p_1": {Name: "Kurs", LLMMTokens: 40, LLMRPM: 30, Members: []workspace.Member{{Token: "user:member@dhbw.de"}, {Token: "group:kurs"}}},
		"p_2": {Name: "Ohne LLM", Members: []workspace.Member{{Token: "user:none@dhbw.de"}}},
	} {
		if _, err := ws.UpsertFromTree(ctx, node, tp); err != nil {
			t.Fatal(err)
		}
	}
	client := litellm.New(srv.URL, "master", 5*time.Second)
	o := Options{DevMode: true, DevAuthUser: testDevUser, Workspaces: ws, MasterKey: "master-key", APIURL: "https://api.llm.example/v1",
		Access: accessFor(t, &roleprovider.Mock{Memberships: map[string][]string{"kurs@dhbw.de": {"group:kurs"}}}, nil, nil),
		Keys:   keys.NewService(client, 5, keys.KeyBudget{Share: 0.05, Window: "4h"}),
		Quota:  LLMQuota{DefaultRPM: 60, DefaultTPM: 200000, BaseModels: []string{"chat-default"}, Projects: ws},
		Apps: map[string]AppConfig{
			"overleaf": {Token: appTok, UserKeys: true},
			"reports":  {Token: otherAppTok, Projects: []string{"p_1"}},
		},
		Log: zap.NewNop().Sugar()}
	for _, m := range mods {
		m(&o)
	}
	return New(o).Router(), f
}

func userKey(t *testing.T, h http.Handler, body string) AppUserKeyResponse {
	t.Helper()
	code, out := treeDo(h, "POST", "/v1/apps/overleaf/user-key", appTok, body)
	var r AppUserKeyResponse
	if code != http.StatusOK || json.Unmarshal([]byte(out), &r) != nil {
		t.Fatalf("%s: %d %s", body, code, out)
	}
	return r
}

// Only an app with user_keys and its own token gets a person's key; the key is the person's, in their default pool, the same on every call, with or without the sub.
func TestAppUserKey(t *testing.T) {
	h, f := userKeyServer(t)
	for _, tc := range []struct {
		name, path, token, body string
		want                    int
	}{
		{"no token", "/v1/apps/overleaf/user-key", "", `{"user":"member@dhbw.de","subject":"s-1"}`, http.StatusUnauthorized},
		{"wrong token", "/v1/apps/overleaf/user-key", "wrong", `{"user":"member@dhbw.de","subject":"s-1"}`, http.StatusUnauthorized},
		{"another app's token", "/v1/apps/overleaf/user-key", otherAppTok, `{"user":"member@dhbw.de","subject":"s-1"}`, http.StatusUnauthorized},
		{"unknown app", "/v1/apps/other/user-key", appTok, `{"user":"member@dhbw.de","subject":"s-1"}`, http.StatusUnauthorized},
		{"app without user_keys", "/v1/apps/reports/user-key", otherAppTok, `{"user":"member@dhbw.de","subject":"s-1"}`, http.StatusForbidden},
		{"no user", "/v1/apps/overleaf/user-key", appTok, `{"subject":"s-1"}`, http.StatusBadRequest},
		{"no e-mail", "/v1/apps/overleaf/user-key", appTok, `{"user":"member"}`, http.StatusBadRequest},
		{"no project key for a user_keys app", "/v1/apps/overleaf/key", appTok, `{"project":"p_1"}`, http.StatusForbidden},
	} {
		if code, out := treeDo(h, "POST", tc.path, tc.token, tc.body); code != tc.want {
			t.Errorf("%s: %d %s, want %d", tc.name, code, out, tc.want)
		}
	}
	if len(f.keys) != 0 || len(f.users) != 0 {
		t.Fatalf("refused requests made something: %v %v", f.users, f.keys)
	}

	// With the sub: the person is made in LiteLLM if need be (first use), like by the chat.
	want := keys.AppUserKey("master-key", "overleaf", "kc-s-1")
	for i := range 2 {
		r := userKey(t, h, `{"user":" Member@DHBW.de ","subject":"s-1"}`)
		if r.Key != want || r.LLMProject != "t-1" || r.BaseURL != "https://api.llm.example/v1" || r.Reason != "" {
			t.Fatalf("call %d: %+v", i, r)
		}
	}
	if len(f.keys) != 1 {
		t.Fatalf("keys = %v, want one", f.keys)
	}
	k := f.keyBy(want)
	if k["team_id"] != "t-1" || k["user_id"] != "kc-s-1" || k["max_budget"] != 40*keys.DollarsPerMTokens*0.05 {
		t.Fatalf("key = %v", k)
	}
	if u := f.users["kc-s-1"]; u == nil || u["user_email"] != "member@dhbw.de" {
		t.Fatalf("user = %v", u)
	}
	// Without the sub: found by e-mail, the same key.
	if r := userKey(t, h, `{"user":"member@dhbw.de"}`); r.Key != want {
		t.Fatalf("by e-mail: %+v", r)
	}
	// A member through a group: their own key.
	if r := userKey(t, h, `{"user":"kurs@dhbw.de","subject":"s-2"}`); r.Key != keys.AppUserKey("master-key", "overleaf", "kc-s-2") || r.LLMProject != "t-1" {
		t.Fatalf("group member: %+v", r)
	}
}

// No key is an answer, not an error: a person without LLM tokens, one the LLM service does not know (without a sub), and a sub that belongs to another person's e-mail.
func TestAppUserKeyNone(t *testing.T) {
	h, f := userKeyServer(t)
	for name, body := range map[string]string{
		"without LLM tokens":    `{"user":"none@dhbw.de","subject":"s-9"}`,
		"in no project":         `{"user":"stranger@dhbw.de","subject":"s-8"}`,
		"unknown without a sub": `{"user":"member@dhbw.de"}`,
	} {
		if r := userKey(t, h, body); r.Key != "" || r.Reason == "" {
			t.Errorf("%s: %+v", name, r)
		}
	}
	for _, k := range f.keys {
		t.Fatalf("a key was made: %v", k)
	}
	userKey(t, h, `{"user":"member@dhbw.de","subject":"s-1"}`)
	if r := userKey(t, h, `{"user":"member@dhbw.de","subject":"s-other"}`); r.Key != "" || r.Reason == "" {
		t.Fatalf("sub of another person: %+v", r)
	}
	if r := userKey(t, h, `{"user":"kurs@dhbw.de","subject":"s-1"}`); r.Key != "" || r.Reason == "" {
		t.Fatalf("e-mail of another person: %+v", r)
	}
	if len(f.keys) != 1 {
		t.Fatalf("keys = %v", f.keys)
	}
}

// The route is rate-limited, more loosely than the app's own key (one call per person, not per rollout), and still cut off for a flood.
func TestAppUserKeyRateLimit(t *testing.T) {
	h, _ := userKeyServer(t)
	limited := 0
	for range 200 {
		if code, _ := treeDo(h, "POST", "/v1/apps/overleaf/user-key", "wrong", `{"user":"member@dhbw.de"}`); code == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited == 0 {
		t.Fatalf("200 calls with a wrong token, none limited")
	}
	h, _ = userKeyServer(t)
	for i := range 30 {
		if code, out := treeDo(h, "POST", "/v1/apps/overleaf/user-key", appTok, `{"user":"none@dhbw.de","subject":"s-9"}`); code != http.StatusOK {
			t.Fatalf("call %d of 30: %d %s", i, code, out)
		}
	}
}

func TestParseAppsUserKeys(t *testing.T) {
	apps, err := ParseApps(`{"overleaf": {"token": "` + appTok + `", "user_keys": true}}`)
	if err != nil || !apps["overleaf"].UserKeys || len(apps["overleaf"].Projects) != 0 {
		t.Fatalf("user_keys without projects: %v %v", apps, err)
	}
	if _, err := ParseApps(`{"overleaf": {"token": "` + appTok + `", "user_keys": false}}`); err == nil {
		t.Fatal("neither projects nor user_keys accepted")
	}
}
