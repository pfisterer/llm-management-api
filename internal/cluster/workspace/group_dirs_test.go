package workspace

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

// The plan removes the folders of groups a project no longer has, and nothing else: archived groups keep theirs, an unknown or ended project or one without storage is left alone; switched off it only says what would go.
func TestGroupDirPlan(t *testing.T) {
	now := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	ended := now.AddDate(0, 0, -3)
	projects := []Project{
		{Slug: "kurs", StorageGB: 10, Groups: []Group{{ID: "0000aaaa", Name: "g1"}, {ID: "0000bbbb", Name: "alt", Archived: true}}},
		{Slug: "vorbei", StorageGB: 10, EndsAt: &ended},
		{Slug: "ohne", StorageGB: 0},
	}
	dirs := []GroupDir{
		{Path: "ws-kurs/groups/0000aaaa"}, // a group of the project
		{Path: "ws-kurs/groups/0000bbbb"}, // archived: kept
		{Path: "ws-kurs/groups/0000cccc"}, // removed: goes
		{Path: "ws-kurs/groups/0000cccc"}, // twice: once
		{Path: "ws-vorbei/groups/0000dddd"},
		{Path: "ws-ohne/groups/0000dddd"},
		{Path: "ws-fremd/groups/0000dddd"},
		{Path: "ws-kurs/homes/x"},
		{Path: "ws-kurs/project-shared"},
		{Path: "ws-kurs"},
		{Path: "ws-kurs/groups/0000eeee/../../homes"},
	}
	if got := GroupDirPlan(projects, dirs, true, now); !slices.Equal(got, []string{"remove ws-kurs/groups/0000cccc"}) {
		t.Errorf("plan: %v", got)
	}
	if got := GroupDirPlan(projects, dirs, false, now); !slices.Equal(got, []string{"would-remove ws-kurs/groups/0000cccc"}) {
		t.Errorf("switched off: %v", got)
	}
	if got := GroupDirPlan(nil, dirs, true, now); len(got) != 0 {
		t.Errorf("no projects known: %v", got)
	}
}

// failingStore cannot read its projects.
type failingStore struct{ *MemoryStore }

func (failingStore) List(context.Context) ([]Project, error) { return nil, errors.New("database down") }

// Through the fileserver's usage: the sizes are kept for the managers, and when the projects cannot be read there is no plan at all.
func TestGroupDirSizes(t *testing.T) {
	ctx := context.Background()
	s := service()
	mgr := []Member{{Token: "user:m@dhbw.de", Role: RoleManager}, {Token: "user:a@dhbw.de"}}
	_, _ = s.create(ctx, Project{Slug: "kurs", Members: mgr, StorageGB: 10, Groups: []Group{{ID: "0000aaaa", Name: "g1", Members: []string{"user:a@dhbw.de"}}}}, "admin")
	_, plan, err := s.SetFileserverUsage(ctx, map[string]int64{"ws-kurs/groups/0000aaaa": 2 << 30, "ws-kurs/groups/0000ffff": 10 << 10}, true)
	if err != nil || !slices.Equal(plan, []string{"remove ws-kurs/groups/0000ffff"}) {
		t.Fatalf("plan %v %v", plan, err)
	}
	mine, _ := s.ForPerson(ctx, []string{"user:m@dhbw.de"}, "m@dhbw.de", false)
	if g := mine[0].Groups[0]; g.UsedGiB == nil || *g.UsedGiB != 2 {
		t.Fatalf("manager sees no size: %+v", g)
	}
	member, _ := s.ForPerson(ctx, []string{"user:a@dhbw.de"}, "a@dhbw.de", false)
	if g := member[0].Groups[0]; g.UsedGiB != nil {
		t.Fatalf("member sees the size: %+v", g)
	}
	// Who else is in the project is the managers' to see: a member gets only their own entry.
	if len(member[0].Members) != 1 || member[0].Members[0].Token != "user:a@dhbw.de" {
		t.Fatalf("member sees the other members: %+v", member[0].Members)
	}
	if len(mine[0].Members) != 2 {
		t.Fatalf("manager misses members: %+v", mine[0].Members)
	}
	// A size a client sends is never stored.
	p, _ := s.Get(ctx, "kurs")
	x := 99.0
	p.Groups[0].UsedGiB = &x
	if out, err := s.Update(ctx, p, "admin", true); err != nil || out.Groups[0].UsedGiB != nil {
		t.Fatalf("stored a size: %+v %v", out.Groups, err)
	}
	broken := NewService(failingStore{NewMemoryStore()}, Config{}, nil)
	if _, plan, err := broken.SetFileserverUsage(ctx, map[string]int64{"ws-kurs/groups/0000ffff": 1}, true); err == nil || plan != nil {
		t.Fatalf("plan without projects: %v %v", plan, err)
	}
}
