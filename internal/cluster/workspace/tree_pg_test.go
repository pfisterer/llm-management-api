package workspace

import (
	"context"
	"encoding/json"
	"os"
	"testing"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// The tree sends every project every 5 minutes, and only a project that was written nudges the budget sync (UpsertTreeProject). So a project sent again unchanged must read back from Postgres exactly as written, by this replica and by another one: end and deletion days, budgets, GPUs, LLM tokens, limits and models, profiles, release times, batch jobs. Payloads as openstack-management-api builds them (internal/provider/aiaas). Needs a Postgres (TEST_POSTGRES_DSN), skipped without one.
func TestGormTreeUnchangedIsNotWritten(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set")
	}
	open := func() *Service {
		db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
		if err != nil {
			t.Fatal(err)
		}
		st, err := NewGormStore(db)
		if err != nil {
			t.Fatal(err)
		}
		s := NewService(st, Config{Profiles: []Profile{{Slug: "cpu", Name: "CPU"}, {Slug: "cpu-gpukernel", Name: "CPU mit GPU-Kernel", GPU: true}, {Slug: "gpu", Name: "GPU", GPU: true}}}, nil)
		s.SetGPUClasses(func(context.Context) ([]GPUClass, error) { return []GPUClass{{ID: "l4-3q"}, {ID: "gb10"}}, nil })
		return s
	}
	payloads := map[string]string{
		// A course with GPUs, workspaces, storage, LLM tokens, extra models, release times, batch jobs and an end with its deletion day.
		"p_pgtest-full": `{"name": "Machine Learning WWI23SEB", "members": [{"token": "user:o@dhbw.de", "role": "manager"}, {"token": "group:wwi23seb", "role": "member"}, {"token": "user:r@dhbw.de", "role": "reader"}],
			"ends_at": "2027-03-31T00:00:00Z", "delete_at": "2027-05-01T00:00:00Z",
			"budgets": [{"unit": "gpu_hours", "gpu_class": "l4-3q", "window": "30d", "amount": 500}, {"unit": "server_hours", "window": "7d", "amount": 1000}],
			"gpus_by_class": {"l4-3q": 2, "gb10": 1}, "llm_mtokens": 80, "llm_rpm": 120, "llm_tpm": 400000, "llm_models": ["code", "all-proxy-models"],
			"profiles": ["cpu", "cpu-gpukernel", "gpu"], "storage_gb": 50, "workspaces": true,
			"release": {"cpu": {"idle_open_minutes": 120, "idle_closed_minutes": 30, "max_hours": 12}, "gpu": {"idle_open_minutes": 60, "max_hours": 0}},
			"workspace_scratch_gb": 5, "batch_priority": "guaranteed", "batch_jobs": {"jobs_per_person": 2, "max_hours": 4}}`,
		// LLM tokens only: no workspaces, no profiles, no budgets of the other areas, no end.
		"p_pgtest-llm": `{"name": "LLM persönlich", "members": [{"token": "user:m@dhbw.de", "role": "manager"}], "budgets": [], "gpus_by_class": {}, "llm_mtokens": 10, "llm_rpm": 0, "llm_tpm": 0, "llm_models": [],
			"profiles": [], "storage_gb": 0, "workspaces": false, "release": {"cpu": {}, "gpu": {}}, "workspace_scratch_gb": 0, "batch_jobs": {"jobs_per_person": 0, "max_hours": 0}}`,
		// Retired: ended yesterday, kept with its usage; a tree without profiles and release in its catalogue.
		"p_pgtest-ended": `{"name": "Vorbei", "members": [{"token": "user:x@dhbw.de", "role": "manager"}], "ends_at": "2026-12-11T00:00:00Z", "budgets": [{"unit": "vcpu_hours", "window": "24h", "amount": 96.5}],
			"gpus_by_class": {}, "llm_mtokens": 0, "llm_models": [], "storage_gb": 10, "workspaces": true, "batch_jobs": {"jobs_per_person": 1, "max_hours": 2.5}}`,
	}
	ctx := context.Background()
	a, b := open(), open()
	for node, body := range payloads {
		var tp TreeProject
		if err := json.Unmarshal([]byte(body), &tp); err != nil {
			t.Fatalf("%s: %v", node, err)
		}
		if p, ok, _ := a.byNode(ctx, node); ok {
			_ = a.store.Delete(ctx, p.Slug)
		}
		t.Cleanup(func() {
			if p, ok, _ := a.byNode(ctx, node); ok {
				_ = a.store.Delete(ctx, p.Slug)
			}
		})
		if _, changed, err := a.UpsertTreeProject(ctx, node, tp); err != nil || !changed {
			t.Fatalf("%s first push: changed=%v %v", node, changed, err)
		}
		for i, s := range []*Service{a, b, a} {
			var again TreeProject
			_ = json.Unmarshal([]byte(body), &again)
			if _, changed, err := s.UpsertTreeProject(ctx, node, again); err != nil || changed {
				cur, _, _ := s.byNode(ctx, node)
				t.Fatalf("%s push %d unchanged but written (changed=%v, %v); read back: %+v", node, i+2, changed, err, cur)
			}
		}
		// And a push that does change something is written.
		var more TreeProject
		_ = json.Unmarshal([]byte(body), &more)
		more.LLMMTokens++
		if _, changed, err := b.UpsertTreeProject(ctx, node, more); err != nil || !changed {
			t.Fatalf("%s changed push not written: changed=%v %v", node, changed, err)
		}
	}
}
