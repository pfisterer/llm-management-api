package keys

import (
	"errors"
	"testing"
)

// An app's key for a person: owned by the person, in their default project's pool (the chat's) with its key budget, the same on every call; automatic in their key list (not counted, named after the app, the name reserved); moved with the default project, by SetDefaultProject and by the sync, never deleted by it.
func TestEnsureAppUserKey(t *testing.T) {
	ctx := t.Context()
	svc, f := setup(t)
	p := Person{Subject: "abc", Email: "a@dhbw.de"}
	want := AppUserKey("master", "overleaf", p.UserID())

	key, pool, err := svc.EnsureAppUserKey(ctx, "overleaf", p, grant(poolA, poolB), "master")
	if err != nil || key != want || pool.Slug != "t-a" {
		t.Fatalf("first: %q %v %v", key, pool.Slug, err)
	}
	k := f.keyBy(want)
	if k["team_id"] != "t-a" || k["user_id"] != "kc-abc" || k["key_alias"] != ownAlias("kc-abc", "app-overleaf") {
		t.Fatalf("key = %v", k)
	}
	n := len(f.keys)
	if again, _, err := svc.EnsureAppUserKey(ctx, "overleaf", p, grant(poolA, poolB), "master"); err != nil || again != want || len(f.keys) != n {
		t.Fatalf("second: %q %v keys=%d", again, err, len(f.keys))
	}

	u, err := svc.Usage(ctx, p, grant(poolA, poolB))
	if err != nil {
		t.Fatal(err)
	}
	if u.OwnKeys != 0 || len(u.Keys) != 1 || u.Keys[0].App != "overleaf" || u.Keys[0].Name != "Overleaf (automatisch)" || u.Keys[0].Workspace != "" || u.Keys[0].Chat {
		t.Fatalf("key list: own=%d %+v", u.OwnKeys, u.Keys)
	}
	if _, _, err := svc.Create(ctx, p, grant(poolA), "app-overleaf", ""); !errors.Is(err, ErrNameReserved) {
		t.Fatalf("reserved name accepted: %v", err)
	}

	// The default project changes: the key goes along, like the chat key.
	if _, err := svc.SetDefaultProject(ctx, p, grant(poolA, poolB), "t-b"); err != nil {
		t.Fatal(err)
	}
	if f.team(f.keyBy(want)["token"].(string)) != "t-b" {
		t.Fatalf("not moved with the default: %v", f.keyBy(want))
	}
	// Put back into t-a by hand (the LiteLLM UI): the sync moves it to the default again and keeps it.
	f.keyBy(want)["team_id"] = "t-a"
	info, _, _, _ := svc.lite.GetUser(ctx, "kc-abc")
	var tally KeyTally
	if writes, err := syncKeys(ctx, svc, info, grant(poolA, poolB), &tally); err != nil || writes == 0 {
		t.Fatalf("sync: %d writes, %v", writes, err)
	}
	if k := f.keyBy(want); k == nil || k["team_id"] != "t-b" {
		t.Fatalf("after the sync: %v", k)
	}
	if tally.Count("app", "pool") != 1 || tally.Count("own", "pool") != 0 {
		t.Fatalf("tally: %+v", tally)
	}

	if _, _, err := svc.EnsureAppUserKey(ctx, "overleaf", p, grant(), "master"); !errors.Is(err, ErrNotEligible) {
		t.Fatalf("without a pool: %v", err)
	}
}
