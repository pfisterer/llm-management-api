package webserver

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
	"github.com/pfisterer/llm-management-api/internal/llm/keys"
	"github.com/pfisterer/llm-management-api/internal/llm/litellm"
	"github.com/pfisterer/llm-management-api/internal/roleprovider"
)

// fakeTree is the budget tree's POST /v1/areas/llm/auto-project: per bearer an answer; "created" pushes the person's project here (as the tree's provider sync does) a little later, so the caller has to wait for it.
type fakeTree struct {
	mu      sync.Mutex
	ws      *workspace.Service
	calls   []string
	answers map[string]treeAnswer
}

type treeAnswer struct {
	status int
	body   string
	// person and node: the project pushed here after the answer, for created and exists.
	person, node string
}

func newFakeTree(t *testing.T, ws *workspace.Service) (*fakeTree, *httptest.Server) {
	f := &fakeTree{ws: ws, answers: map[string]treeAnswer{}}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeTree) answer(bearer string, a treeAnswer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers[bearer] = a
}

func (f *fakeTree) callsOf(bearer string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == bearer {
			n++
		}
	}
	return n
}

func (f *fakeTree) total() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

func (f *fakeTree) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/v1/areas/llm/auto-project" {
		http.NotFound(w, r)
		return
	}
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	f.mu.Lock()
	f.calls = append(f.calls, bearer)
	a, ok := f.answers[bearer]
	f.mu.Unlock()
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"unauthenticated"}`)
		return
	}
	if a.node != "" {
		go func() {
			time.Sleep(150 * time.Millisecond)
			_, _ = f.ws.UpsertFromTree(context.Background(), a.node, workspace.TreeProject{Name: "LLM persönlich", Members: []workspace.Member{{Token: "user:" + a.person, Role: "manager"}}, LLMMTokens: 10})
		}()
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(a.status)
	_, _ = io.WriteString(w, a.body)
}

// autoServer runs in production mode with the fake sign-in ("oidc:<email>", sub "sub-<email>"), member@dhbw.de in a project with LLM tokens, an API token service, and the personal LLM project at the fake tree.
func autoServer(t *testing.T) (http.Handler, *fakeLite, *fakeTree, *workspace.Service) {
	t.Helper()
	ws := workspace.NewService(workspace.NewMemoryStore(), workspace.Config{}, func(context.Context) ([]workspace.Running, error) { return nil, nil })
	if _, err := ws.UpsertFromTree(context.Background(), "p_1", workspace.TreeProject{Name: "Kurs", Members: []workspace.Member{{Token: "user:member@dhbw.de"}}, LLMMTokens: 80}); err != nil {
		t.Fatal(err)
	}
	f, srv := newFakeLite(t)
	tree, treeSrv := newFakeTree(t, ws)
	quota := testQuota
	quota.Projects = ws
	k := testKeys(srv.URL)
	auto := NewLLMAutoProject(LLMAutoProjectOptions{URL: treeSrv.URL + "/", Wait: 3 * time.Second, Poll: 20 * time.Millisecond, Quota: quota, Keys: k, Log: zap.NewNop().Sugar()})
	if auto == nil {
		t.Fatal("auto project off")
	}
	h := New(Options{Verifier: fakeVerifier{}, Access: accessFor(t, &roleprovider.Mock{}, nil, nil), Log: zap.NewNop().Sugar(), Keys: k, Quota: quota, Workspaces: ws, AutoProject: auto}).Router()
	return h, f, tree, ws
}

const (
	createdBody  = `{"status":"created","project":{"id":"p_auto","kind":"project","name":"LLM persönlich"}}`
	declinedBody = `{"status":"declined"}`
	noOfferBody  = `{"status":"no_offer"}`
)

// Creating an API key without any pool asks the tree with the person's own sign-in, waits for the project, brings its team in step, makes it the default and puts the key there; declined, no offer and errors of the tree answer as before, and nobody is asked again at once.
func TestAutoProjectOnCreateKey(t *testing.T) {
	h, f, tree, _ := autoServer(t)
	tree.answer("oidc:new@dhbw.de", treeAnswer{status: http.StatusCreated, body: createdBody, person: "new@dhbw.de", node: "p_auto"})
	tree.answer("oidc:declined@dhbw.de", treeAnswer{status: http.StatusOK, body: declinedBody})
	tree.answer("oidc:nooffer@dhbw.de", treeAnswer{status: http.StatusOK, body: noOfferBody})
	tree.answer("oidc:broken@dhbw.de", treeAnswer{status: http.StatusInternalServerError, body: `{"error":"boom"}`})

	var created CreateKeyResponse
	code, body := call(t, h, "POST", "/v1/keys", "oidc:new@dhbw.de", "", CreateKeyRequest{Name: "laptop"})
	if _ = json.Unmarshal(body, &created); code != http.StatusCreated || created.Project != "t-auto" || created.ProjectName != "LLM persönlich" {
		t.Fatalf("key with the personal project: %d %s", code, body)
	}
	f.mu.Lock()
	team, user := f.teams["t-auto"], f.users["kc-sub-new@dhbw.de"]
	f.mu.Unlock()
	if team == nil || team["max_budget"] != 1.0 {
		t.Errorf("team of the personal project: %v", team)
	}
	if meta, _ := user["metadata"].(map[string]any); meta["default_project"] != "t-auto" {
		t.Errorf("default project: %v", user)
	}
	// Now there is a pool: no more questions to the tree.
	if code, body := call(t, h, "POST", "/v1/keys", "oidc:new@dhbw.de", "", CreateKeyRequest{Name: "vscode"}); code != http.StatusCreated {
		t.Fatalf("second key: %d %s", code, body)
	}
	if n := tree.callsOf("oidc:new@dhbw.de"); n != 1 {
		t.Errorf("tree asked %d times, want 1", n)
	}

	for _, who := range []string{"declined@dhbw.de", "nooffer@dhbw.de", "broken@dhbw.de"} {
		for range 2 {
			if code, body := call(t, h, "POST", "/v1/keys", "oidc:"+who, "", CreateKeyRequest{Name: "x"}); code != http.StatusForbidden || !strings.Contains(string(body), "no_quota") {
				t.Errorf("%s: %d %s", who, code, body)
			}
		}
		// The second request comes within the quiet time: asked once.
		if n := tree.callsOf("oidc:" + who); n != 1 {
			t.Errorf("%s: tree asked %d times, want 1", who, n)
		}
	}
}

// Only a key creation by the person themself asks the tree: not reading the usage or the keys, not an admin acting on somebody's behalf (their token names the admin), not an API token (the tree does not take it).
func TestAutoProjectOnlyWithOwnSignIn(t *testing.T) {
	h, _, tree, _ := autoServer(t)
	tree.answer("oidc:admin@dhbw.de", treeAnswer{status: http.StatusCreated, body: createdBody, person: "admin@dhbw.de", node: "p_admin"})
	for _, path := range []string{"/v1/usage", "/v1/keys"} {
		if code, _ := call(t, h, "GET", path, "oidc:nobody@dhbw.de", "", nil); code != http.StatusForbidden {
			t.Errorf("%s: %d", path, code)
		}
	}
	if code, body := call(t, h, "POST", "/v1/keys", "oidc:admin@dhbw.de", "nobody@dhbw.de", CreateKeyRequest{Name: "x"}); code != http.StatusForbidden {
		t.Errorf("on behalf: %d %s", code, body)
	}
	if n := tree.total(); n != 0 {
		t.Errorf("tree asked %d times, want 0", n)
	}
}

// The chat asks the tree with the ID token LibreChat sends (X-LibreChat-User-Id-Token), which never reaches the gateway; without it, nothing is asked and the answer is as before.
func TestAutoProjectOnChat(t *testing.T) {
	var leaked bool
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(hdrLCIDToken) != "" {
			leaked = true
		}
		_, _ = io.WriteString(w, "data: {}\n\n")
	}))
	defer gateway.Close()
	ws := workspace.NewService(workspace.NewMemoryStore(), workspace.Config{}, func(context.Context) ([]workspace.Running, error) { return nil, nil })
	f, srv := newFakeLite(t)
	tree, treeSrv := newFakeTree(t, ws)
	tree.answer("id-token-of-new", treeAnswer{status: http.StatusCreated, body: createdBody, person: "new@dhbw.de", node: "p_auto"})
	tree.answer("id-token-of-declined", treeAnswer{status: http.StatusOK, body: declinedBody})
	tree.answer("id-token-of-nooffer", treeAnswer{status: http.StatusOK, body: noOfferBody})
	quota := LLMQuota{DefaultRPM: 60, DefaultTPM: 200000, BaseModels: []string{"chat-default"}, Projects: ws, SelfServiceURL: "https://portal.example/"}
	k := keys.NewService(litellm.New(srv.URL, "master", 5*time.Second), 5, keys.KeyBudget{Share: 0.05, Window: "4h"})
	h := ChatRouter(ChatOptions{Access: accessFor(t, &roleprovider.Mock{}, nil, nil), Keys: k, Quota: quota, Gateway: gateway.URL, MasterKey: "master", Token: "chat-secret", Log: zap.NewNop().Sugar(),
		AutoProject: NewLLMAutoProject(LLMAutoProjectOptions{URL: treeSrv.URL, Wait: 3 * time.Second, Poll: 20 * time.Millisecond, Quota: quota, Keys: k})})
	post := func(sub, email, idToken string) (int, string) {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"chat-default","messages":[{"role":"user","content":"hallo"}]}`))
		r.Header.Set("Authorization", "Bearer chat-secret")
		r.Header.Set("X-Librechat-User-Openid", sub)
		r.Header.Set("X-Librechat-User-Email", email)
		if idToken != "" {
			r.Header.Set("X-LibreChat-User-Id-Token", idToken)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code, rec.Body.String()
	}
	const notice = "Für den Chat fehlt noch ein LLM-Projekt. Hier mit einem Klick anlegen: https://portal.example/?llm-auto-project=1"
	if code, body := post("sub-o", "other@dhbw.de", ""); code != http.StatusOK || !strings.Contains(body, notice) {
		t.Errorf("without an ID token: %d %s", code, body)
	}
	if code, body := post("sub-p", "placeholder@dhbw.de", "{{LIBRECHAT_OPENID_ID_TOKEN}}"); code != http.StatusOK || !strings.Contains(body, notice) {
		t.Errorf("placeholder: %d %s", code, body)
	}
	if n := tree.total(); n != 0 {
		t.Errorf("tree asked %d times without a token", n)
	}
	// With the tree's answer known, the notice tells declined and no offer apart.
	if code, body := post("sub-d", "declined@dhbw.de", "id-token-of-declined"); code != http.StatusOK || !strings.Contains(body, "wieder automatisch anlegen") || !strings.Contains(body, "https://portal.example/?llm-auto-project=1") {
		t.Errorf("declined: %d %s", code, body)
	}
	if code, body := post("sub-f", "nooffer@dhbw.de", "id-token-of-nooffer"); code != http.StatusOK || !strings.Contains(body, "beantragen: https://portal.example/\"") {
		t.Errorf("no offer: %d %s", code, body)
	}
	if code, body := post("sub-n", "new@dhbw.de", "id-token-of-new"); code != http.StatusOK {
		t.Fatalf("with the ID token: %d %s", code, body)
	}
	if k := f.keyBy(keys.ChatKey("master", "kc-sub-n")); k == nil || k["team_id"] != "t-auto" {
		t.Errorf("chat key: %v", k)
	}
	if leaked {
		t.Error("ID token passed on to the gateway")
	}
}

// An app with oidc_client_id gets the key of a person without any pool after the tree created their project with the person's ID token of the app's client; the app token alone never asks.
func TestAutoProjectOnAppUserKey(t *testing.T) {
	r := newRealm(t)
	var tree *fakeTree
	h, f := oidcUserKeyServer(t, r, func(o *Options) {
		var treeSrv *httptest.Server
		tree, treeSrv = newFakeTree(t, o.Workspaces)
		o.AutoProject = NewLLMAutoProject(LLMAutoProjectOptions{URL: treeSrv.URL, Wait: 3 * time.Second, Poll: 20 * time.Millisecond, Quota: o.Quota, Keys: o.Keys})
	})
	tok := r.idToken(t, r.key, map[string]any{"email": "new@dhbw.de", "sub": "s-new"})
	tree.answer(tok, treeAnswer{status: http.StatusCreated, body: createdBody, person: "new@dhbw.de", node: "p_auto"})
	got := userKey(t, h, `{"user":"new@dhbw.de","subject":"s-new","id_token":"`+tok+`"}`)
	if got.Key == "" || got.LLMProject != "t-auto" {
		t.Fatalf("key after the personal project: %+v", got)
	}
	if k := f.keyBy(got.Key); k == nil || k["team_id"] != "t-auto" {
		t.Errorf("key: %v", k)
	}
	if n := tree.callsOf(tok); n != 1 {
		t.Errorf("tree asked %d times", n)
	}
}

// An app without oidc_client_id has no person's token: nothing is asked, the answer is as before.
func TestAutoProjectNotForAppToken(t *testing.T) {
	var tree *fakeTree
	h, _ := userKeyServer(t, func(o *Options) {
		var treeSrv *httptest.Server
		tree, treeSrv = newFakeTree(t, o.Workspaces)
		o.AutoProject = NewLLMAutoProject(LLMAutoProjectOptions{URL: treeSrv.URL, Wait: time.Second, Quota: o.Quota, Keys: o.Keys})
	})
	if got := userKey(t, h, `{"user":"none@dhbw.de","subject":"s-none"}`); got.Key != "" || got.Reason == "" {
		t.Errorf("without a pool: %+v", got)
	}
	if n := tree.total(); n != 0 {
		t.Errorf("tree asked %d times", n)
	}
}

// A project the tree reports but that does not arrive here in time is no grant: the answer is as before.
func TestAutoProjectDoesNotArrive(t *testing.T) {
	ws := workspace.NewService(workspace.NewMemoryStore(), workspace.Config{}, func(context.Context) ([]workspace.Running, error) { return nil, nil })
	_, srv := newFakeLite(t)
	tree, treeSrv := newFakeTree(t, ws)
	tree.answer("tok", treeAnswer{status: http.StatusOK, body: `{"status":"exists","project":{"id":"p_elsewhere"}}`})
	quota := testQuota
	quota.Projects = ws
	a := NewLLMAutoProject(LLMAutoProjectOptions{URL: treeSrv.URL, Wait: 100 * time.Millisecond, Poll: 20 * time.Millisecond, Quota: quota, Keys: testKeys(srv.URL)})
	if _, ok := a.Grant(context.Background(), "tok", keys.Person{Subject: "s", Email: "late@dhbw.de"}, []string{"user:late@dhbw.de"}); ok {
		t.Error("grant without the project")
	}
	var off *LLMAutoProject
	if _, ok := off.Grant(context.Background(), "tok", keys.Person{Subject: "s", Email: "late@dhbw.de"}, nil); ok {
		t.Error("grant while off")
	}
	if NewLLMAutoProject(LLMAutoProjectOptions{Quota: quota, Keys: testKeys(srv.URL)}) != nil {
		t.Error("on without a URL")
	}
}

// A default the person chose among their pools stays; a stale one gives way to the personal project.
func TestEnsureDefaultProject(t *testing.T) {
	f, srv := newFakeLite(t)
	k := testKeys(srv.URL)
	ctx := context.Background()
	p := keys.Person{Subject: "s", Email: "p@dhbw.de"}
	g := keys.Grant{Pools: []keys.Pool{{Slug: "t-a", Name: "A", MTokens: 10}, {Slug: "t-b", Name: "B", MTokens: 10}}}
	f.users["kc-s"] = map[string]any{"user_id": "kc-s", "user_email": "p@dhbw.de", "max_budget": 0.0, "budget_duration": "30d", "metadata": map[string]any{"default_project": "t-b"}}
	if set, err := k.EnsureDefaultProject(ctx, p, g, "t-a"); err != nil || set {
		t.Errorf("chosen default: %v %v", set, err)
	}
	f.users["kc-s"]["metadata"] = map[string]any{"default_project": "t-gone"}
	if set, err := k.EnsureDefaultProject(ctx, p, g, "t-a"); err != nil || !set {
		t.Errorf("stale default: %v %v", set, err)
	}
	if meta, _ := f.users["kc-s"]["metadata"].(map[string]any); meta["default_project"] != "t-a" {
		t.Errorf("metadata: %v", f.users["kc-s"])
	}
	if _, err := k.EnsureDefaultProject(ctx, p, g, "t-other"); err == nil {
		t.Error("a project not in the grant")
	}
}
