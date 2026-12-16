package workspace

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestAutoHomeGB(t *testing.T) {
	for _, c := range []struct{ storage, homes, want int }{
		{20, 32, 2},  // 2*20/32 = 1.25 -> 2
		{100, 32, 7}, // 6.25 -> 7
		{10, 1, 0},   // one home: no limit
		{10, 0, 0},
		{10, 2, 0},  // twice the share is the volume
		{10, 3, 7},  // 6.67 -> 7
		{1, 50, 0},  // at least 1 GB = the volume
		{0, 10, 0},  // no volume
		{3, 100, 1}, // at least 1 GB
	} {
		if got := AutoHomeGB(c.storage, c.homes); got != c.want {
			t.Errorf("AutoHomeGB(%d, %d) = %d, want %d", c.storage, c.homes, got, c.want)
		}
	}
	if got := (Project{StorageGB: 20, StorageHomeGB: 5}).HomeLimitGB(32); got != 5 {
		t.Errorf("own limit: %d", got)
	}
	if got := (Project{StorageGB: 4, StorageHomeGB: 5}).HomeLimitGB(32); got != 4 {
		t.Errorf("own limit above the volume: %d", got)
	}
}

// What the fileserver should hold: the project's size as its limit, the homes of its members and of the people who used it with the project's home limit (none for a manager), the shared folder and the groups with their own limits (0 = none); a project without storage or ended has nothing there.
func TestFileserverProjects(t *testing.T) {
	ctx := context.Background()
	s := service()
	ended := time.Now().AddDate(0, 0, -3)
	for _, p := range []Project{
		{Slug: "t-kurs", StorageGB: 20, StorageProjectGB: 8, Members: []Member{{Token: "group:kurs-leitung", Role: RoleManager}, {Token: "user:a@dhbw.de"}},
			Groups: []Group{{ID: "0000aaaa", Name: "g1", StorageGB: 3}, {ID: "0000bbbb", Name: "g2"}}},
		{Slug: "t-ohne"},
		{Slug: "t-alt", StorageGB: 5, EndsAt: &ended},
	} {
		if err := s.store.Create(ctx, &p); err != nil {
			t.Fatal(err)
		}
	}
	tokens := map[string][]string{"a@dhbw.de": {"user:a@dhbw.de"}, "b@dhbw.de": {"user:b@dhbw.de"}, "m@dhbw.de": {"user:m@dhbw.de", "group:kurs-leitung"}}
	got, err := s.FileserverProjects(ctx, map[string][]string{"t-kurs": {"B@dhbw.de", "m@dhbw.de"}}, func(_ context.Context, email string) Home {
		dir, _, _ := strings.Cut(email, "@")
		return Home{Dir: dir, Tokens: tokens[email]}
	})
	if err != nil || len(got) != 1 || got[0].Slug != "t-kurs" || got[0].LimitGiB != 20 {
		t.Fatalf("projects %+v %v", got, err)
	}
	dirs := []string{}
	for _, d := range got[0].Dirs {
		dirs = append(dirs, fmt.Sprintf("%s=%d", d.Path, d.LimitGiB))
	}
	// Three homes in 20 GB: 2*20/3 = 13.3 -> 14 GB for the members, none for the manager.
	want := []string{"ws-t-kurs/groups/0000aaaa=3", "ws-t-kurs/groups/0000bbbb=0", "ws-t-kurs/homes/a=14", "ws-t-kurs/homes/b=14", "ws-t-kurs/homes/m=0", "ws-t-kurs/project-shared=8"}
	if !slices.Equal(dirs, want) {
		t.Fatalf("dirs %v, want %v", dirs, want)
	}
}
