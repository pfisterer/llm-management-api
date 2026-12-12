package webserver

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/pfisterer/cloud-self-service-golib/promtext"
	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
	"github.com/pfisterer/llm-management-api/internal/llm/keys"
	"github.com/pfisterer/llm-management-api/internal/llm/litellm"
	"github.com/pfisterer/llm-management-api/internal/roleprovider"
)

// The pass makes a team per project with the project's tokens (0 for an ended project), deletes the team of a deleted project with its keys, sets every person's budget to 0 (the pools pay), moves a member's keys into their project and takes the keys of somebody without a project out of every team; a user without email is not touched.
func TestBudgetSyncPass(t *testing.T) {
	f, srv := newFakeLite(t)
	f.users["kc-member"] = map[string]any{"user_id": "kc-member", "user_email": "member@dhbw.de", "max_budget": 8.0, "budget_duration": "30d"}
	f.users["kc-gone"] = map[string]any{"user_id": "kc-gone", "user_email": "gone@dhbw.de", "max_budget": 0.0, "budget_duration": "30d"}
	f.users["service"] = map[string]any{"user_id": "service", "max_budget": 5.0}
	f.keys["old"] = map[string]any{"token": "old", "user_id": "kc-member", "rpm_limit": 60.0}  // from before the pools, with a limit of its own
	f.keys["stale"] = map[string]any{"token": "stale", "user_id": "kc-gone", "team_id": "t-x"} // in a team LiteLLM no longer knows
	f.keys["svc"] = map[string]any{"token": "svc", "user_id": "service"}
	f.keys["deleted"] = map[string]any{"token": "deleted", "user_id": "kc-member", "team_id": "t-y"} // in a project that was deleted
	f.teams["t-y"] = map[string]any{"team_id": "t-y", "team_alias": "Gelöscht", "max_budget": 3.0, "budget_duration": "30d", "metadata": map[string]any{"source": "llm-management-api", "project": "t-y"}}

	acc := accessFor(t, &roleprovider.Mock{}, nil, nil)
	ws := workspace.NewService(workspace.NewMemoryStore(), workspace.Config{Profiles: []workspace.Profile{{Slug: "cpu", Name: "CPU"}}},
		func(context.Context) ([]workspace.Running, error) { return nil, nil })
	ctx := context.Background()
	if _, err := ws.UpsertFromTree(ctx, "p_1", workspace.TreeProject{Name: "Kurs", Members: []workspace.Member{{Token: "user:member@dhbw.de"}}, LLMMTokens: 30}); err != nil {
		t.Fatal(err)
	}
	ended := time.Now().AddDate(0, 0, -10)
	if _, err := ws.UpsertFromTree(ctx, "p_2", workspace.TreeProject{Name: "Vorbei", Members: []workspace.Member{{Token: "user:gone@dhbw.de"}}, LLMMTokens: 50, EndsAt: &ended}); err != nil {
		t.Fatal(err)
	}
	f.teams["t-2"] = map[string]any{"team_id": "t-2", "team_alias": "Vorbei", "max_budget": 5.0, "budget_duration": "30d", "spend": 4.0, "metadata": map[string]any{"source": "llm-management-api"}}
	client := litellm.New(srv.URL, "master", 5*time.Second)
	b := NewBudgetSync(BudgetSync{Lite: client, Keys: keys.NewService(client, 5, keys.KeyBudget{Share: 0.05, Window: "4h"}), Access: acc, Interval: time.Hour, Log: zap.NewNop().Sugar(),
		Quota: LLMQuota{DefaultRPM: 60, DefaultTPM: 200000, BaseModels: []string{"chat-default"}, Projects: ws}})

	// Teams: t-1 new, t-2 to 0 (and gets its limits), t-y deleted with its key. Quotas: the member's budget back to 0. Keys: old moved and given its budget (its own limit cleared), stale detached and given a budget of 0.
	n, err := b.Pass(ctx)
	if err != nil || n != 8 {
		t.Fatalf("pass: %d %v", n, err)
	}
	// The keys come from one list, not from /user/info per person (which cost LiteLLM's backend a CPU spike every pass).
	if f.calls["/user/info"] != 0 || f.calls["/key/list"] == 0 {
		t.Fatalf("pass read the keys per person: %v", f.calls)
	}
	if tm := f.teams["t-1"]; tm["max_budget"] != 30*keys.DollarsPerMTokens || tm["rpm_limit"] != 60.0 || tm["tpm_limit"] != 200000.0 || fmt.Sprint(tm["models"]) != "[chat-default]" {
		t.Fatalf("project team: %v", tm)
	}
	if f.teams["t-2"]["max_budget"] != 0.0 || f.teams["t-2"]["spend"] != 4.0 {
		t.Fatalf("ended team: %v", f.teams["t-2"])
	}
	if _, ok := f.teams["t-y"]; ok || f.keys["deleted"] != nil {
		t.Fatalf("deleted project's team or key kept: %v %v", f.teams["t-y"], f.keys["deleted"])
	}
	if got := f.users["kc-member"]["max_budget"]; got != 0.0 {
		t.Fatalf("member budget: %v", got)
	}
	if f.keys["old"]["team_id"] != "t-1" || !f.member("t-1", "kc-member") {
		t.Fatalf("member's key not moved: %v", f.keys["old"])
	}
	if f.keys["stale"]["team_id"] != nil {
		t.Fatalf("key of somebody without project still in %v", f.keys["stale"]["team_id"])
	}
	if old := f.keys["old"]; old["rpm_limit"] != nil || math.Abs(old["max_budget"].(float64)-3*0.05) > 1e-9 || old["budget_duration"] != "4h" {
		t.Fatalf("key not given its pool's budget: %v", old)
	}
	if f.users["service"]["max_budget"] != 5.0 || f.keys["svc"]["team_id"] != nil {
		t.Fatalf("service user touched: %v %v", f.users["service"], f.keys["svc"])
	}
	// The pass counted the people's keys as they are now (the service user's not), and the people by access.
	var w promtext.Writer
	b.WriteMetrics(&w)
	for _, want := range []string{`aiaas_llm_keys{kind="own",state="pool"} 1` + "\n", `aiaas_llm_keys{kind="own",state="none"} 1` + "\n", `aiaas_llm_keys{kind="chat",state="pool"} 0` + "\n",
		`aiaas_llm_people{access="with_access"} 1` + "\n", `aiaas_llm_people{access="without_access"} 1` + "\n", "aiaas_llm_budget_sync_timestamp_seconds "} {
		if !strings.Contains(string(w.Bytes()), want) {
			t.Errorf("missing %q in\n%s", want, w.Bytes())
		}
	}
	// Nothing changed: the next pass writes nothing.
	if n, err := b.Pass(ctx); err != nil || n != 0 {
		t.Fatalf("second pass: %d %v", n, err)
	}
}
