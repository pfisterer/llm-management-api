package webserver

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
	"github.com/pfisterer/llm-management-api/internal/llm/litellm"
)

const hookSecret = "webhook-secret-0123456789abcdef0123456789"

// Only the tree's webhook secret gets through; a call answers 202 and hands project and kind on (an unknown kind as changed); without a secret the route is off.
func TestProjectWebhookRoute(t *testing.T) {
	var mu sync.Mutex
	var got [][2]string
	h := New(Options{Log: zap.NewNop().Sugar(), Quota: testQuota, ProjectWebhookSecret: hookSecret, OnProjectChanged: func(node, kind string) {
		mu.Lock()
		got = append(got, [2]string{node, kind})
		mu.Unlock()
	}}).Router()
	for _, tc := range []struct {
		name, token, body string
		want              int
	}{
		{"no token", "", `{"project_id":"p_1","kind":"changed"}`, http.StatusUnauthorized},
		{"wrong token", "wrong", `{"project_id":"p_1","kind":"changed"}`, http.StatusUnauthorized},
		{"no project", hookSecret, `{"kind":"changed"}`, http.StatusBadRequest},
		{"no JSON", hookSecret, `nope`, http.StatusBadRequest},
		{"created", hookSecret, `{"project_id":"p_1","kind":"created","source":"openstack-management-api"}`, http.StatusAccepted},
		{"deleted", hookSecret, `{"project_id":"p_2","kind":"deleted"}`, http.StatusAccepted},
		{"unknown kind", hookSecret, `{"project_id":"p_3","kind":"renamed"}`, http.StatusAccepted},
	} {
		if code, body := treeDo(h, "POST", "/v1/hooks/project-changed", tc.token, tc.body); code != tc.want {
			t.Errorf("%s: %d %s", tc.name, code, body)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	want := [][2]string{{"p_1", "created"}, {"p_2", "deleted"}, {"p_3", "changed"}}
	if len(got) != len(want) {
		t.Fatalf("handed on: %v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("call %d: %v, want %v", i, got[i], want[i])
		}
	}

	off := New(Options{Log: zap.NewNop().Sugar(), Quota: testQuota, OnProjectChanged: func(string, string) {}}).Router()
	if code, _ := treeDo(off, "POST", "/v1/hooks/project-changed", "", `{"project_id":"p_1"}`); code != http.StatusNotFound {
		t.Errorf("without a secret: %d", code)
	}
}

// The webhook brings the project's team in step at once and nudges a pass, as often as it comes; a deleted project or one not here yet only nudges.
func TestBudgetSyncProjectChanged(t *testing.T) {
	ctx := context.Background()
	ws := workspace.NewService(workspace.NewMemoryStore(), workspace.Config{}, func(context.Context) ([]workspace.Running, error) { return nil, nil })
	if _, err := ws.UpsertFromTree(ctx, "p_1", workspace.TreeProject{Name: "Kurs", Members: []workspace.Member{{Token: "user:m@dhbw.de"}}, LLMMTokens: 40, LLMRPM: 30}); err != nil {
		t.Fatal(err)
	}
	f, srv := newFakeLite(t)
	quota := testQuota
	quota.Projects = ws
	b := NewBudgetSync(BudgetSync{Lite: litellm.New(srv.URL, "master", 5*time.Second), Keys: testKeys(srv.URL), Quota: quota, Log: zap.NewNop().Sugar()})

	nudged := func() bool {
		select {
		case <-b.nudge:
			return true
		case <-time.After(2 * time.Second):
			return false
		}
	}
	team := func() map[string]any {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.teams["t-1"]
	}
	for range 2 {
		b.ProjectChanged("p_1", ProjectChanged)
		if !nudged() {
			t.Fatal("no pass nudged")
		}
		if tm := team(); tm == nil || tm["max_budget"] != 4.0 || tm["rpm_limit"] != 30.0 {
			t.Fatalf("team: %v", tm)
		}
	}
	f.mu.Lock()
	delete(f.teams, "t-1")
	f.mu.Unlock()
	for _, tc := range []struct{ node, kind string }{{"p_1", ProjectDeleted}, {"p_unknown", ProjectCreated}} {
		b.ProjectChanged(tc.node, tc.kind)
		if !nudged() {
			t.Errorf("%s %s: no pass nudged", tc.node, tc.kind)
		}
	}
	if tm := team(); tm != nil {
		t.Errorf("team made for a deleted project: %v", tm)
	}
}
