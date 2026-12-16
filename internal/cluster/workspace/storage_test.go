package workspace

import (
	"context"
	"math"
	"slices"
	"testing"
	"time"
)

// The fileserver's usage: the projects' totals for the admins' storage view and the tree, the group folders of removed groups in the plan.
func TestStorageReport(t *testing.T) {
	ctx := context.Background()
	s := service()
	st, err := s.UpsertFromTree(ctx, "p_abc", TreeProject{Name: "Kurs", StorageGB: 50})
	if err != nil {
		t.Fatal(err)
	}
	dir := StoragePVCPrefix + st.Slug
	totals, plan, err := s.SetFileserverUsage(ctx, map[string]int64{dir + "/homes/a": 2 << 30, dir + "/" + ProjectAreaDir: 1 << 29, dir + "/groups/0000ffff": 1 << 30, "other": 5}, true)
	if err != nil || len(totals) != 1 || math.Abs(totals[dir]-3.5) > 1e-9 {
		t.Fatalf("totals %v %v", totals, err)
	}
	if !slices.Equal(plan, []string{"remove " + dir + "/groups/0000ffff"}) {
		t.Errorf("plan %v", plan)
	}
	r, err := s.StorageReport(ctx)
	if err != nil || len(r.Dirs) != 1 || r.Dirs[0].Project != st.Slug || r.Dirs[0].Name != "Kurs" || r.Dirs[0].QuotaGiB != 50 || r.Dirs[0].Backend != BackendSMB || math.Abs(r.UsedGiB-3.5) > 1e-9 || r.DirsAt == nil {
		t.Fatalf("report %+v %v", r, err)
	}
	// The tree sees what the project's directory holds.
	got, _ := s.TreeProjects(ctx)
	if len(got) != 1 || len(got[0].Used) != 1 || got[0].Used[0].Unit != "storage_gb" || got[0].Used[0].Amount != 50 || got[0].Used[0].Used != 3.5 {
		t.Fatalf("tree status %+v", got)
	}
}

// A project's directory on the fileserver is named for removal only after its project has been missing for StorageGrace; a project that is back keeps it.
func TestFileserverOrphans(t *testing.T) {
	ctx := context.Background()
	s := service()
	now := time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	st, _ := s.UpsertFromTree(ctx, "p_keep", TreeProject{Name: "Bleibt", StorageGB: 10})
	keep := StoragePVCPrefix + st.Slug
	used := map[string]int64{keep + "/homes/a": 1, keep + "/project-shared": 1, "ws-t-gone/homes/b": 1, "other/x": 1}
	if o, _ := s.FileserverOrphans(ctx, used); len(o) != 0 {
		t.Fatalf("first pass removes %v", o)
	}
	now = now.Add(5 * time.Minute)
	if o, _ := s.FileserverOrphans(ctx, used); len(o) != 0 {
		t.Fatalf("too early: %v", o)
	}
	now = now.Add(5 * time.Minute)
	if o, _ := s.FileserverOrphans(ctx, used); !slices.Equal(o, []string{"ws-t-gone"}) {
		t.Fatalf("after two passes: %v", o)
	}
	// Deleting the kept project names its directory only after the grace as well.
	if err := s.DeleteFromTree(ctx, "p_keep"); err != nil {
		t.Fatal(err)
	}
	only := map[string]int64{keep + "/homes/a": 1}
	if o, _ := s.FileserverOrphans(ctx, only); len(o) != 0 {
		t.Fatalf("right after deleting: %v", o)
	}
	now = now.Add(StorageGrace)
	if o, _ := s.FileserverOrphans(ctx, only); !slices.Equal(o, []string{keep}) {
		t.Fatalf("after the grace: %v", o)
	}
}
