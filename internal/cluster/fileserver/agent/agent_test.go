package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/pfisterer/llm-management-api/internal/cluster/fileserver"
)

// fakeSystem plays the VM: Samba registry, Unix groups and users, Samba users, XFS projects.
type fakeSystem struct {
	shares    map[string]map[string]string // name → parameters
	groups    map[string]bool
	users     map[string][]string // Unix user → groups
	smbUsers  map[string]string   // Samba user → password
	projOf    map[string]int      // abs path → project id
	hardGiB   map[int]int
	usedKiB   map[int]int64
	conns     map[string]string // pid → user
	killed    []string
	mutations []string
}

func newFake() *fakeSystem {
	return &fakeSystem{shares: map[string]map[string]string{}, groups: map[string]bool{}, users: map[string][]string{}, smbUsers: map[string]string{}, projOf: map[string]int{}, hardGiB: map[int]int{}, usedKiB: map[int]int64{}, conns: map[string]string{}}
}

func (f *fakeSystem) Run(_ context.Context, stdin string, name string, args ...string) (string, error) {
	cmd := name + " " + strings.Join(args, " ")
	readOnly := cmd == "net conf listshares" || cmd == "getent group" || cmd == "getent passwd" || cmd == "pdbedit -L" || cmd == "smbstatus -b" || strings.HasPrefix(cmd, "id -Gn") || strings.Contains(cmd, "report -p")
	if !readOnly {
		f.mutations = append(f.mutations, cmd)
	}
	switch {
	case cmd == "net conf listshares":
		var b strings.Builder
		for s := range f.shares {
			b.WriteString(s + "\n")
		}
		return b.String(), nil
	case name == "net" && args[1] == "addshare":
		f.shares[args[2]] = map[string]string{"path": args[3]}
	case name == "net" && args[1] == "setparm":
		f.shares[args[2]][args[3]] = args[4]
	case name == "net" && args[1] == "delshare":
		if _, ok := f.shares[args[2]]; !ok {
			// What Samba 4.23 answers (exit status 255), seen on the staging fileserver.
			return "", fmt.Errorf("exit status 255: Error deleting share %s: SBC_ERR_NO_SUCH_SERVICE", args[2])
		}
		delete(f.shares, args[2])
	case cmd == "getent group":
		var b strings.Builder
		b.WriteString("root:x:0:\nusers:x:100:\n")
		for g := range f.groups {
			b.WriteString(g + ":x:2000:\n")
		}
		return b.String(), nil
	case cmd == "getent passwd":
		var b strings.Builder
		b.WriteString("root:x:0:0::/root:/bin/bash\n")
		for u := range f.users {
			b.WriteString(u + ":x:3000:100::/nonexistent:/usr/sbin/nologin\n")
		}
		return b.String(), nil
	case name == "groupadd":
		f.groups[args[1]] = true
	case name == "groupdel":
		delete(f.groups, args[0])
	case name == "useradd":
		u := args[len(args)-1]
		if _, ok := f.users[u]; ok {
			return "", fmt.Errorf("useradd: user '%s' already exists", u)
		}
		var gs []string
		for i, a := range args {
			if a == "-G" {
				gs = strings.Split(args[i+1], ",")
			}
		}
		for _, g := range gs {
			if !f.groups[g] {
				return "", fmt.Errorf("useradd: group '%s' does not exist", g)
			}
		}
		f.users[u] = gs
	case name == "usermod":
		f.users[args[2]] = strings.Split(args[1], ",")
	case name == "userdel":
		if _, ok := f.users[args[0]]; !ok {
			return "", fmt.Errorf("userdel: user '%s' does not exist", args[0])
		}
		delete(f.users, args[0])
	case name == "id":
		gs, ok := f.users[args[1]]
		if !ok {
			return "", fmt.Errorf("id: no such user")
		}
		return "users " + strings.Join(gs, " ") + "\n", nil
	case name == "smbpasswd":
		pw, _, _ := strings.Cut(stdin, "\n")
		f.smbUsers[args[2]] = pw
	case cmd == "pdbedit -L":
		var b strings.Builder
		for u := range f.smbUsers {
			b.WriteString(u + ":3000:\n")
		}
		return b.String(), nil
	case name == "pdbedit" && args[0] == "-x":
		if _, ok := f.smbUsers[args[1]]; !ok {
			return "", fmt.Errorf("Failed to find entry for user %s", args[1])
		}
		delete(f.smbUsers, args[1])
	case cmd == "smbstatus -b":
		var b strings.Builder
		b.WriteString("Samba version 4.23.6\nPID     Username     Group        Machine                                   Protocol Version  Encryption           Signing\n----\n")
		for pid, u := range f.conns {
			b.WriteString(pid + "    " + u + "    users    10.200.2.34 (ipv4:10.200.2.34:51234)    SMB3_11    -    AES-128-GMAC\n")
		}
		return b.String(), nil
	case name == "kill":
		f.killed = append(f.killed, args[0])
		delete(f.conns, args[0])
	case name == "chown":
	case name == "xfs_quota":
		c := args[2]
		switch {
		case strings.HasPrefix(c, "project -s -p "):
			var p string
			var id int
			fmt.Sscanf(strings.TrimPrefix(c, "project -s -p "), "%s %d", &p, &id)
			f.projOf[p] = id
		case strings.HasPrefix(c, "limit -p bhard="):
			var g, id int
			fmt.Sscanf(strings.TrimPrefix(c, "limit -p bhard="), "%dg %d", &g, &id)
			f.hardGiB[id] = g
		case strings.HasPrefix(c, "limit -p bsoft=0 bhard=0 "):
			var id int
			fmt.Sscanf(strings.TrimPrefix(c, "limit -p bsoft=0 bhard=0 "), "%d", &id)
			delete(f.hardGiB, id)
		case c == "report -p -b -n -N":
			var b strings.Builder
			b.WriteString("#0  0  0  0  00 [--------]\n")
			for _, id := range f.projOf {
				fmt.Fprintf(&b, "#%d  %d  0  %d  00 [--------]\n", id, f.usedKiB[id], int64(f.hardGiB[id])*1024*1024)
			}
			return b.String(), nil
		}
	default:
		return "", fmt.Errorf("unexpected command %q", cmd)
	}
	return "", nil
}

func newTestAgent(t *testing.T) (*Agent, *fakeSystem, *time.Time) {
	t.Helper()
	root := t.TempDir()
	f := newFake()
	a, err := New(Config{Root: root, ForceUser: "ubuntu", ProjIDFile: filepath.Join(root, ".aiaas", "projid"), FirstProjID: 1000, Grace: 2 * time.Minute}, f)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	a.now = func() time.Time { return now }
	return a, f, &now
}

const pw = "0123456789abcdef0123456789abcdef"

func demoState() fileserver.State {
	home := fileserver.HomeDir("demo", "anna")
	return fileserver.State{
		Projects: []fileserver.Project{{Slug: "demo", Dirs: []fileserver.Dir{
			{Path: home, LimitGiB: 5},
			{Path: fileserver.SharedDir("demo"), LimitGiB: 10},
			{Path: fileserver.GroupDir("demo", "0a1b2c3d"), LimitGiB: 0},
		}}},
		Sessions: []fileserver.Session{{User: "s-00000000000000aa", Password: pw, Areas: []fileserver.Area{
			{Dir: home},
			{Dir: fileserver.SharedDir("demo"), ReadOnly: true},
		}}},
	}
}

func TestApplyStateCreatesEverythingOnceThenNothing(t *testing.T) {
	a, f, _ := newTestAgent(t)
	ctx := context.Background()
	s := demoState()
	reply, err := a.ApplyState(ctx, s)
	if err != nil || len(reply.Errors) > 0 {
		t.Fatalf("apply: %v %v", err, reply.Errors)
	}
	for _, d := range s.Projects[0].Dirs {
		if st, err := os.Stat(filepath.Join(a.cfg.Root, d.Path)); err != nil || !st.IsDir() {
			t.Errorf("directory %s missing", d.Path)
		}
		sh, ok := f.shares[fileserver.ShareName(d.Path)]
		if !ok {
			t.Errorf("share of %s missing", d.Path)
			continue
		}
		if sh["read list"] != "@"+fileserver.GroupName(d.Path, true) || sh["force user"] != "ubuntu" {
			t.Errorf("share of %s: %v", d.Path, sh)
		}
		if _, ok := reply.Usage[d.Path]; !ok {
			t.Errorf("usage of %s missing", d.Path)
		}
	}
	if f.hardGiB[a.projIDs[fileserver.HomeDir("demo", "anna")]] != 5 || f.hardGiB[a.projIDs[fileserver.SharedDir("demo")]] != 10 {
		t.Errorf("limits: %v ids %v", f.hardGiB, a.projIDs)
	}
	if f.smbUsers["s-00000000000000aa"] != pw {
		t.Error("session user missing in Samba")
	}
	got := append([]string(nil), f.users["s-00000000000000aa"]...)
	sort.Strings(got)
	want := []string{fileserver.GroupName(fileserver.HomeDir("demo", "anna"), false), fileserver.GroupName(fileserver.SharedDir("demo"), true)}
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("groups %v, want %v", got, want)
	}

	f.mutations = nil
	if reply, err := a.ApplyState(ctx, s); err != nil || len(reply.Errors) > 0 {
		t.Fatalf("second apply: %v %v", err, reply.Errors)
	}
	if len(f.mutations) > 0 {
		t.Errorf("second push changed something: %v", f.mutations)
	}

	// Project ids survive a restart of the agent (file on the volume)
	b, err := New(a.cfg, f)
	if err != nil || len(b.projIDs) != 3 || b.projIDs[fileserver.SharedDir("demo")] != a.projIDs[fileserver.SharedDir("demo")] {
		t.Errorf("project ids after restart: %v %v", b.projIDs, err)
	}
}

func TestPushLeavesFreshSessionsAndTombstonesAlone(t *testing.T) {
	a, f, now := newTestAgent(t)
	ctx := context.Background()
	s := demoState()
	if _, err := a.ApplyState(ctx, s); err != nil {
		t.Fatal(err)
	}
	fresh := fileserver.Session{User: "s-00000000000000bb", Password: pw, Areas: []fileserver.Area{{Dir: fileserver.SharedDir("demo")}}}
	if err := a.AddSession(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	// A push built before the POST does not know the new session: it stays during the grace time
	if _, err := a.ApplyState(ctx, s); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.smbUsers[fresh.User]; !ok {
		t.Fatal("fresh session removed by an older push")
	}
	*now = now.Add(3 * time.Minute)
	if _, err := a.ApplyState(ctx, s); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.smbUsers[fresh.User]; ok {
		t.Fatal("session not in the state survived after the grace time")
	}

	// A push built before a DELETE still lists the session: it is not brought back
	f.conns["4711"] = "s-00000000000000aa"
	if err := a.DeleteSession(ctx, "s-00000000000000aa"); err != nil {
		t.Fatal(err)
	}
	if len(f.killed) != 1 || f.killed[0] != "4711" {
		t.Errorf("connections not closed: %v", f.killed)
	}
	if _, err := a.ApplyState(ctx, s); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.smbUsers["s-00000000000000aa"]; ok {
		t.Fatal("deleted session brought back by an older push")
	}
	*now = now.Add(3 * time.Minute)
	if _, err := a.ApplyState(ctx, s); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.smbUsers["s-00000000000000aa"]; !ok {
		t.Fatal("session in the state not restored after the grace time")
	}
}

func TestSharesAndGroupsOfDroppedDirsGoDataStays(t *testing.T) {
	a, f, now := newTestAgent(t)
	ctx := context.Background()
	s := demoState()
	if _, err := a.ApplyState(ctx, s); err != nil {
		t.Fatal(err)
	}
	group := fileserver.GroupDir("demo", "0a1b2c3d")
	s.Projects[0].Dirs = s.Projects[0].Dirs[:2]
	*now = now.Add(time.Minute)
	if _, err := a.ApplyState(ctx, s); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.shares[fileserver.ShareName(group)]; ok {
		t.Error("share of a dropped directory kept")
	}
	if f.groups[fileserver.GroupName(group, false)] {
		t.Error("group of a dropped directory kept")
	}
	if _, err := os.Stat(filepath.Join(a.cfg.Root, group)); err != nil {
		t.Error("a push removed data")
	}

	if err := a.Remove(ctx, group); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(a.cfg.Root, group)); !os.IsNotExist(err) {
		t.Error("removed directory still there")
	}
	if _, ok := a.projIDs[group]; ok {
		t.Error("project id of a removed directory kept")
	}
	if err := a.Remove(ctx, "ws-demo/../etc"); err == nil {
		t.Error("path outside the projects accepted")
	}
}

func TestValidate(t *testing.T) {
	bad := []fileserver.State{
		{Projects: []fileserver.Project{{Slug: "Demo"}}},
		{Projects: []fileserver.Project{{Slug: "demo", Dirs: []fileserver.Dir{{Path: "ws-other/project-shared"}}}}},
		{Projects: []fileserver.Project{{Slug: "demo", Dirs: []fileserver.Dir{{Path: "ws-demo/homes/../x"}}}}},
		{Sessions: []fileserver.Session{{User: "root", Password: pw}}},
		{Sessions: []fileserver.Session{{User: "s-00000000000000aa", Password: "short"}}},
		{Sessions: []fileserver.Session{{User: "s-00000000000000aa", Password: pw + " x"}}},
		{Sessions: []fileserver.Session{{User: "s-00000000000000aa", Password: pw, Areas: []fileserver.Area{{Dir: "/etc"}}}}},
	}
	for i, s := range bad {
		if s.Validate() == nil {
			t.Errorf("state %d accepted", i)
		}
	}
	if err := demoState().Validate(); err != nil {
		t.Errorf("demo state: %v", err)
	}
}

func TestParsers(t *testing.T) {
	rows := parseQuotaReport("#0  0 0 0 00 [--------]\n#1001  2048  0  5242880  00 [--------]\nnoise\n")
	if rows[1001].usedBytes != 2048*1024 || rows[1001].hardKiB != 5242880 {
		t.Errorf("quota report: %v", rows)
	}
	out := "PID     Username     Group\n----\n1234    s-00000000000000aa   users   10.200.2.34\n99 other users x\n"
	if p := sessionPIDs(out, "s-00000000000000aa"); len(p) != 1 || p[0] != "1234" {
		t.Errorf("pids: %v", p)
	}
	if n := fileserver.ShareName("ws-demo/project-shared"); !fileserver.ShareRe.MatchString(n) || len(fileserver.GroupName("ws-demo/project-shared", true)) > 32 {
		t.Errorf("share name %q", n)
	}
}
