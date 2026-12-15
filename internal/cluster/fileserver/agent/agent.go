// Package agent keeps the fileserver VM in the state llm-management-api pushes: directories with XFS project quotas, one Samba share per directory in Samba's registry, two Unix groups per share (write, read), one Unix group per project whose XFS group quota bounds the whole project (every share of the project writes with it), and one Samba user per session. Every change goes through the system's own tools (xfs_quota, net conf, useradd, smbpasswd), run by a Runner, so the logic is testable without a VM.
package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pfisterer/llm-management-api/internal/cluster/fileserver"
)

// Runner runs a system command with optional stdin and returns its standard output.
type Runner interface {
	Run(ctx context.Context, stdin string, name string, args ...string) (string, error)
}

// Config of the agent.
type Config struct {
	Root        string        // data volume, /srv/data
	ForceUser   string        // owner of every file on the server (Samba force user/group), uid 1000 on the clients
	ProjIDFile  string        // XFS project id of every directory, on the volume so a takeover keeps it: <Root>/.aiaas/projid
	FirstProjID int           // ids from here up
	Grace       time.Duration // a session created or deleted this recently is left alone by a push (the push may be older than the call)
	MetricsFile string        // node-exporter textfile, empty = none
	Scan        ScanConfig    // nightly scan for directories with many files (scan.go)
}

// Agent applies states and sessions. All operations are serialised.
type Agent struct {
	cfg Config
	run Runner
	now func() time.Time

	mu      sync.Mutex
	projIDs map[string]int       // directory → XFS project id
	created map[string]time.Time // session user → when POSTed
	deleted map[string]time.Time // session user → when DELETEd
	last    lastPush

	scanning sync.Mutex // held while a scan runs
	scanMu   sync.Mutex // guards scan
	scan     *scanResult
}

type lastPush struct {
	at       time.Time
	ok       bool
	sessions int
	dirs     int
	usage    map[string]int64
	limits   map[string]int
	projects int
	over     int // projects at or above their limit
}

// New loads the project ids from the volume.
func New(cfg Config, run Runner) (*Agent, error) {
	a := &Agent{cfg: cfg, run: run, now: time.Now, projIDs: map[string]int{}, created: map[string]time.Time{}, deleted: map[string]time.Time{}}
	b, err := os.ReadFile(cfg.ProjIDFile)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		id, err := strconv.Atoi(f[0])
		if err != nil || !fileserver.ValidDir(f[1]) {
			continue
		}
		a.projIDs[f[1]] = id
	}
	a.loadScan()
	return a, nil
}

// ApplyState brings the server to s. It goes on after a failing step and reports every failure; what failed is tried again with the next push.
func (a *Agent) ApplyState(ctx context.Context, s fileserver.State) (fileserver.StateReply, error) {
	if err := s.Validate(); err != nil {
		return fileserver.StateReply{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var errs []string
	fail := func(err error) {
		if err != nil {
			errs = append(errs, err.Error())
		}
	}

	report, err := a.quotaReport(ctx)
	fail(err)

	// Directories, quotas, shares of the projects
	wanted := map[string]bool{}
	limits := map[string]int{}
	for _, p := range s.Projects {
		for _, d := range p.Dirs {
			wanted[d.Path] = true
			limits[d.Path] = dirLimit(d.LimitGiB, p.LimitGiB)
			fail(a.ensureDir(ctx, d.Path))
			fail(a.ensureLimit(ctx, d.Path, limits[d.Path], report))
		}
	}
	// Areas of sessions outside the projects' list (a project that just lost its storage) still get their share while the session lives, but no directory of their own
	for _, se := range s.Sessions {
		for _, ar := range se.Areas {
			wanted[ar.Dir] = true
		}
	}
	// One group per project: its group quota is the project's limit, every share of the project writes with it (below)
	pgroups, err := a.listProjectGroups(ctx)
	fail(err)
	greport, err := a.groupQuotaReport(ctx)
	fail(err)
	groupOf := map[string]string{} // directory → its project's group, once the group exists
	for _, p := range s.Projects {
		g := fileserver.ProjectGroupName(p.Slug)
		if pgroups == nil {
			continue
		}
		if !pgroups[g] {
			if _, err := a.run.Run(ctx, "", "groupadd", "-f", g); err != nil {
				fail(err)
				continue
			}
			pgroups[g] = true
		}
		if greport != nil {
			fail(a.ensureGroupLimit(ctx, g, p.LimitGiB, greport))
		}
		for _, d := range p.Dirs {
			groupOf[d.Path] = g
		}
	}

	shares, err := a.listShares(ctx)
	fail(err)
	forced, err := a.shareForceGroups(ctx)
	fail(err)
	groups, err := a.listGroups(ctx)
	fail(err)
	groupsListed := err == nil
	if groups == nil {
		groups = map[string]bool{}
	}
	for dir := range wanted {
		if !a.dirExists(dir) {
			continue
		}
		fail(a.ensureGroups(ctx, dir, groups))
		name := fileserver.ShareName(dir)
		if _, ok := shares[name]; !ok {
			if err := a.addShare(ctx, dir); err != nil {
				fail(err)
				continue
			}
		}
		if g, ok := groupOf[dir]; ok && forced != nil && forced[name] != g {
			fail(a.setShareGroup(ctx, dir, g))
		}
	}
	keepShare := map[string]bool{}
	for dir := range wanted {
		keepShare[fileserver.ShareName(dir)] = true
	}
	for name := range shares {
		if !keepShare[name] {
			fail(a.removeShare(ctx, name))
		}
	}

	// Sessions
	users, err := a.listUsers(ctx)
	fail(err)
	now := a.now()
	inState := map[string]bool{}
	for _, se := range s.Sessions {
		inState[se.User] = true
		if t, ok := a.deleted[se.User]; ok && now.Sub(t) < a.cfg.Grace {
			continue
		}
		if users[se.User] {
			fail(a.ensureMembership(ctx, se))
			continue
		}
		fail(a.addSession(ctx, se, groups))
	}
	for u := range users {
		if inState[u] {
			continue
		}
		if t, ok := a.created[u]; ok && now.Sub(t) < a.cfg.Grace {
			continue
		}
		fail(a.deleteSession(ctx, u))
	}
	for u, t := range a.created {
		if now.Sub(t) >= a.cfg.Grace {
			delete(a.created, u)
		}
	}
	for u, t := range a.deleted {
		if now.Sub(t) >= a.cfg.Grace {
			delete(a.deleted, u)
		}
	}

	// Groups of directories nobody wants any more
	if groupsListed {
		fail(a.removeStaleGroups(ctx, wanted, groups))
	}

	reply := fileserver.StateReply{Usage: map[string]int64{}, Errors: errs}
	if report, err = a.quotaReport(ctx); err == nil {
		for dir, id := range a.projIDs {
			if r, ok := report[id]; ok {
				reply.Usage[dir] = r.usedBytes
			}
		}
	} else {
		reply.Errors = append(reply.Errors, err.Error())
	}
	over := 0
	if greport, err = a.groupQuotaReport(ctx); err == nil {
		for _, p := range s.Projects {
			if r, ok := greport[fileserver.ProjectGroupName(p.Slug)]; ok && r.hardKiB > 0 && r.usedBytes >= r.hardKiB*1024 {
				over++
			}
		}
	} else {
		reply.Errors = append(reply.Errors, err.Error())
	}
	if sc := a.lastScan(); sc != nil {
		at := sc.At
		reply.ScannedAt, reply.Findings = &at, sc.Findings
	}
	a.last = lastPush{at: now, ok: len(reply.Errors) == 0, sessions: len(s.Sessions), dirs: len(limits), usage: reply.Usage, limits: limits, projects: len(s.Projects), over: over}
	a.writeMetrics()
	return reply, nil
}

// AddSession lets one session in at once (a start waits for it). Its areas' directories must exist: they come with the project's state, or are created here when the push has not arrived yet.
func (a *Agent) AddSession(ctx context.Context, se fileserver.Session) error {
	if err := se.Validate(); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	shares, err := a.listShares(ctx)
	if err != nil {
		return err
	}
	groups, err := a.listGroups(ctx)
	if err != nil {
		return err
	}
	for _, ar := range se.Areas {
		if err := a.ensureDir(ctx, ar.Dir); err != nil {
			return err
		}
		if err := a.ensureGroups(ctx, ar.Dir, groups); err != nil {
			return err
		}
		if _, ok := shares[fileserver.ShareName(ar.Dir)]; !ok {
			if err := a.addShare(ctx, ar.Dir); err != nil {
				return err
			}
		}
	}
	users, err := a.listUsers(ctx)
	if err != nil {
		return err
	}
	delete(a.deleted, se.User)
	a.created[se.User] = a.now()
	if users[se.User] {
		if err := a.ensureMembership(ctx, se); err != nil {
			return err
		}
		return a.setPassword(ctx, se)
	}
	return a.addSession(ctx, se, groups)
}

// DeleteSession removes the user and closes its connections at once. Unknown users are not an error.
func (a *Agent) DeleteSession(ctx context.Context, user string) error {
	if !fileserver.ValidUser(user) {
		return fmt.Errorf("invalid user %q", user)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.created, user)
	a.deleted[user] = a.now()
	return a.deleteSession(ctx, user)
}

// Remove deletes a project or one of its directories with everything in it, its shares and its quotas.
func (a *Agent) Remove(ctx context.Context, path string) error {
	if !fileserver.ValidDir(path) && !fileserver.ValidProject(path) {
		return fmt.Errorf("invalid path %q", path)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var dirs []string
	for d := range a.projIDs {
		if d == path || strings.HasPrefix(d, path+"/") {
			dirs = append(dirs, d)
		}
	}
	sort.Strings(dirs)
	for _, d := range dirs {
		if err := a.removeShare(ctx, fileserver.ShareName(d)); err != nil {
			return err
		}
		id := a.projIDs[d]
		if _, err := a.run.Run(ctx, "", "xfs_quota", "-x", "-c", fmt.Sprintf("limit -p bsoft=0 bhard=0 %d", id), a.cfg.Root); err != nil {
			return err
		}
	}
	abs := filepath.Join(a.cfg.Root, path)
	if !strings.HasPrefix(abs, a.cfg.Root+"/ws-") {
		return fmt.Errorf("refusing to remove %q", abs)
	}
	if err := os.RemoveAll(abs); err != nil {
		return err
	}
	for _, d := range dirs {
		delete(a.projIDs, d)
	}
	if err := a.saveProjIDs(); err != nil {
		return err
	}
	// A whole project: its group goes too, its limit first (a group created later may get the same gid and would inherit it)
	if slug, ok := strings.CutPrefix(path, "ws-"); ok && fileserver.ValidProject(path) {
		g := fileserver.ProjectGroupName(slug)
		pgroups, err := a.listProjectGroups(ctx)
		if err != nil {
			return err
		}
		if pgroups[g] {
			if _, err := a.run.Run(ctx, "", "xfs_quota", "-x", "-c", "limit -g bsoft=0 bhard=0 "+g, a.cfg.Root); err != nil {
				return err
			}
			if _, err := a.run.Run(ctx, "", "groupdel", g); err != nil {
				return err
			}
		}
	}
	return nil
}

// --- directories and quotas -------------------------------------------------------

func (a *Agent) dirExists(dir string) bool {
	st, err := os.Stat(filepath.Join(a.cfg.Root, dir))
	return err == nil && st.IsDir()
}

// ensureDir creates the directory, owned by the force user, and makes it an XFS project (inherited by everything created inside).
func (a *Agent) ensureDir(ctx context.Context, dir string) error {
	abs := filepath.Join(a.cfg.Root, dir)
	if !a.dirExists(dir) {
		if err := os.MkdirAll(abs, 0o750); err != nil {
			return err
		}
		// MkdirAll leaves the parents (ws-<slug>, homes, groups) to root; chown the new directory and its parents below the root
		for p := abs; p != a.cfg.Root && strings.HasPrefix(p, a.cfg.Root+"/"); p = filepath.Dir(p) {
			if _, err := a.run.Run(ctx, "", "chown", a.cfg.ForceUser+":"+a.cfg.ForceUser, p); err != nil {
				return err
			}
		}
	}
	if _, ok := a.projIDs[dir]; ok {
		return nil
	}
	id := a.cfg.FirstProjID
	for _, used := range a.projIDs {
		if used >= id {
			id = used + 1
		}
	}
	// -s also marks what is already inside (a directory filled by a move): slow on big trees, once per directory.
	if _, err := a.run.Run(ctx, "", "xfs_quota", "-x", "-c", fmt.Sprintf("project -s -p %s %d", abs, id), a.cfg.Root); err != nil {
		return err
	}
	a.projIDs[dir] = id
	return a.saveProjIDs()
}

func (a *Agent) saveProjIDs() error {
	var b strings.Builder
	dirs := make([]string, 0, len(a.projIDs))
	for d := range a.projIDs {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	b.WriteString("# XFS project ids of the fileserver agent. Do not edit.\n")
	for _, d := range dirs {
		fmt.Fprintf(&b, "%d %s\n", a.projIDs[d], d)
	}
	if err := os.MkdirAll(filepath.Dir(a.cfg.ProjIDFile), 0o700); err != nil {
		return err
	}
	tmp := a.cfg.ProjIDFile + ".tmp"
	if err := os.WriteFile(tmp, []byte(b.String()), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, a.cfg.ProjIDFile)
}

type quotaRow struct {
	usedBytes int64
	hardKiB   int64
}

// quotaReport reads used space and hard limit of every XFS project.
func (a *Agent) quotaReport(ctx context.Context) (map[int]quotaRow, error) {
	out, err := a.run.Run(ctx, "", "xfs_quota", "-x", "-c", "report -p -b -n -N", a.cfg.Root)
	if err != nil {
		return nil, err
	}
	return parseQuotaReport(out), nil
}

// parseQuotaReport reads `report -p -b -n -N`: "#<id> <used KiB> <soft KiB> <hard KiB> <warn> <grace>".
func parseQuotaReport(out string) map[int]quotaRow {
	rows := map[int]quotaRow{}
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || !strings.HasPrefix(f[0], "#") {
			continue
		}
		id, err1 := strconv.Atoi(f[0][1:])
		used, err2 := strconv.ParseInt(f[1], 10, 64)
		hard, err3 := strconv.ParseInt(f[3], 10, 64)
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		rows[id] = quotaRow{usedBytes: used * 1024, hardKiB: hard}
	}
	return rows
}

// groupQuotaReport reads used space and hard limit of every group by name: "<group> <used KiB> <soft KiB> <hard KiB> <warn> <grace>".
func (a *Agent) groupQuotaReport(ctx context.Context) (map[string]quotaRow, error) {
	out, err := a.run.Run(ctx, "", "xfs_quota", "-x", "-c", "report -g -b -N", a.cfg.Root)
	if err != nil {
		return nil, err
	}
	return parseGroupQuotaReport(out), nil
}

func parseGroupQuotaReport(out string) map[string]quotaRow {
	rows := map[string]quotaRow{}
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		used, err1 := strconv.ParseInt(f[1], 10, 64)
		hard, err2 := strconv.ParseInt(f[3], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		rows[f[0]] = quotaRow{usedBytes: used * 1024, hardKiB: hard}
	}
	return rows
}

// ensureGroupLimit sets the project group's hard limit (0 = none).
func (a *Agent) ensureGroupLimit(ctx context.Context, group string, gib int, report map[string]quotaRow) error {
	want := int64(gib) * 1024 * 1024
	r, has := report[group]
	if (has && r.hardKiB == want) || (!has && want == 0) {
		return nil
	}
	_, err := a.run.Run(ctx, "", "xfs_quota", "-x", "-c", fmt.Sprintf("limit -g bhard=%dg %s", gib, group), a.cfg.Root)
	return err
}

// dirLimit is a directory's XFS project limit: its own, at most the project's; a directory without its own gets the project's. Not for the sum (the project group's quota bounds that) but for df: with the POSIX extensions a client's statfs reaches XFS's statvfs of the share's directory, which reports the directory's project quota, so df in a workspace shows this.
func dirLimit(own, project int) int {
	if project > 0 && (own == 0 || own > project) {
		return project
	}
	return own
}

func (a *Agent) ensureLimit(ctx context.Context, dir string, gib int, report map[int]quotaRow) error {
	id, ok := a.projIDs[dir]
	if !ok {
		return nil
	}
	want := int64(gib) * 1024 * 1024
	r, has := report[id]
	if has && r.hardKiB == want {
		return nil
	}
	// A project without any row in the report has neither usage nor a limit yet: nothing to clear.
	if !has && want == 0 && report != nil {
		return nil
	}
	_, err := a.run.Run(ctx, "", "xfs_quota", "-x", "-c", fmt.Sprintf("limit -p bhard=%dg %d", gib, id), a.cfg.Root)
	return err
}

// --- shares and groups --------------------------------------------------------------

func (a *Agent) listShares(ctx context.Context) (map[string]bool, error) {
	out, err := a.run.Run(ctx, "", "net", "conf", "listshares")
	if err != nil {
		return nil, err
	}
	shares := map[string]bool{}
	for s := range strings.FieldsSeq(out) {
		if fileserver.ShareRe.MatchString(s) {
			shares[s] = true
		}
	}
	return shares, nil
}

func (a *Agent) addShare(ctx context.Context, dir string) error {
	name := fileserver.ShareName(dir)
	w, r := fileserver.GroupName(dir, false), fileserver.GroupName(dir, true)
	cmds := [][]string{
		{"net", "conf", "addshare", name, filepath.Join(a.cfg.Root, dir), "writeable=y", "guest_ok=n", dir},
		{"net", "conf", "setparm", name, "valid users", "@" + w + " @" + r},
		{"net", "conf", "setparm", name, "read list", "@" + r},
		{"net", "conf", "setparm", name, "force user", a.cfg.ForceUser},
		{"net", "conf", "setparm", name, "force group", a.cfg.ForceUser},
		{"net", "conf", "setparm", name, "browseable", "no"},
	}
	for _, c := range cmds {
		if _, err := a.run.Run(ctx, "", c[0], c[1:]...); err != nil {
			return err
		}
	}
	return nil
}

// shareForceGroups reads every managed share's force group from Samba's registry in one call.
func (a *Agent) shareForceGroups(ctx context.Context) (map[string]string, error) {
	out, err := a.run.Run(ctx, "", "net", "conf", "list")
	if err != nil {
		return nil, err
	}
	groups := map[string]string{}
	share := ""
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			share = strings.Trim(line, "[]")
			if !fileserver.ShareRe.MatchString(share) {
				share = ""
			}
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok && share != "" && strings.TrimSpace(k) == "force group" {
			groups[share] = strings.TrimSpace(v)
		}
	}
	return groups, nil
}

// setShareGroup makes the share write with the project's group and gives what is already in the directory to it (a new share, or data moved in): once per share. If the files cannot be handed over, the share goes back to the force user's group, so the next push tries again.
func (a *Agent) setShareGroup(ctx context.Context, dir, group string) error {
	name := fileserver.ShareName(dir)
	if _, err := a.run.Run(ctx, "", "net", "conf", "setparm", name, "force group", group); err != nil {
		return err
	}
	if _, err := a.run.Run(ctx, "", "chgrp", "-R", "-h", group, filepath.Join(a.cfg.Root, dir)); err != nil {
		_, _ = a.run.Run(ctx, "", "net", "conf", "setparm", name, "force group", a.cfg.ForceUser)
		return err
	}
	return nil
}

func (a *Agent) removeShare(ctx context.Context, name string) error {
	if !fileserver.ShareRe.MatchString(name) {
		return fmt.Errorf("not a managed share: %q", name)
	}
	_, err := a.run.Run(ctx, "", "net", "conf", "delshare", name)
	// A share already gone is no error: a push drops the shares of directories no longer in the state and keeps their data, which Remove deletes later. Samba 4.23 says SBC_ERR_NO_SUCH_SERVICE.
	if err != nil && (strings.Contains(err.Error(), "SBC_ERR_NO_SUCH_SERVICE") || strings.Contains(err.Error(), "does not exist")) {
		return nil
	}
	return err
}

// listProjectGroups lists the project groups (ProjectGroupRe) that exist.
func (a *Agent) listProjectGroups(ctx context.Context) (map[string]bool, error) {
	out, err := a.run.Run(ctx, "", "getent", "group")
	if err != nil {
		return nil, err
	}
	groups := map[string]bool{}
	for line := range strings.SplitSeq(out, "\n") {
		name, _, _ := strings.Cut(line, ":")
		if fileserver.ProjectGroupRe.MatchString(name) {
			groups[name] = true
		}
	}
	return groups, nil
}

func (a *Agent) listGroups(ctx context.Context) (map[string]bool, error) {
	out, err := a.run.Run(ctx, "", "getent", "group")
	if err != nil {
		return nil, err
	}
	groups := map[string]bool{}
	for line := range strings.SplitSeq(out, "\n") {
		name, _, _ := strings.Cut(line, ":")
		if fileserver.GroupRe.MatchString(name) {
			groups[name] = true
		}
	}
	return groups, nil
}

// ensureGroups adds the directory's two groups where missing; have is the groups as listed, updated here.
func (a *Agent) ensureGroups(ctx context.Context, dir string, have map[string]bool) error {
	for _, ro := range []bool{false, true} {
		g := fileserver.GroupName(dir, ro)
		if have[g] {
			continue
		}
		if _, err := a.run.Run(ctx, "", "groupadd", "-f", g); err != nil {
			return err
		}
		have[g] = true
	}
	return nil
}

func (a *Agent) removeStaleGroups(ctx context.Context, wanted, groups map[string]bool) error {
	keep := map[string]bool{}
	for dir := range wanted {
		keep[fileserver.GroupName(dir, false)] = true
		keep[fileserver.GroupName(dir, true)] = true
	}
	var errs []error
	for g := range groups {
		if !keep[g] {
			if _, err := a.run.Run(ctx, "", "groupdel", g); err != nil {
				errs = append(errs, err)
				continue
			}
			delete(groups, g)
		}
	}
	return errors.Join(errs...)
}

// --- sessions -------------------------------------------------------------------------

func (a *Agent) listUsers(ctx context.Context) (map[string]bool, error) {
	out, err := a.run.Run(ctx, "", "pdbedit", "-L")
	if err != nil {
		return nil, err
	}
	users := map[string]bool{}
	for line := range strings.SplitSeq(out, "\n") {
		name, _, _ := strings.Cut(line, ":")
		if fileserver.ValidUser(name) {
			users[name] = true
		}
	}
	// A Unix user left over without its Samba entry (a crash between the two steps) counts too, so it is completed or removed.
	if out, err := a.run.Run(ctx, "", "getent", "passwd"); err == nil {
		for line := range strings.SplitSeq(out, "\n") {
			name, _, _ := strings.Cut(line, ":")
			if fileserver.ValidUser(name) {
				users[name] = true
			}
		}
	}
	return users, nil
}

func sessionGroups(se fileserver.Session) []string {
	set := map[string]bool{}
	for _, ar := range se.Areas {
		set[fileserver.GroupName(ar.Dir, ar.ReadOnly)] = true
	}
	groups := make([]string, 0, len(set))
	for g := range set {
		groups = append(groups, g)
	}
	sort.Strings(groups)
	return groups
}

func (a *Agent) addSession(ctx context.Context, se fileserver.Session, groups map[string]bool) error {
	for _, ar := range se.Areas {
		if err := a.ensureGroups(ctx, ar.Dir, groups); err != nil {
			return err
		}
	}
	args := []string{"-M", "-N", "-d", "/nonexistent", "-s", "/usr/sbin/nologin"}
	if g := sessionGroups(se); len(g) > 0 {
		args = append(args, "-G", strings.Join(g, ","))
	}
	args = append(args, se.User)
	if _, err := a.run.Run(ctx, "", "useradd", args...); err != nil && !strings.Contains(err.Error(), "already exists") {
		return err
	}
	if err := a.ensureMembership(ctx, se); err != nil {
		return err
	}
	return a.setPassword(ctx, se)
}

func (a *Agent) setPassword(ctx context.Context, se fileserver.Session) error {
	_, err := a.run.Run(ctx, se.Password+"\n"+se.Password+"\n", "smbpasswd", "-s", "-a", se.User)
	return err
}

func (a *Agent) ensureMembership(ctx context.Context, se fileserver.Session) error {
	out, err := a.run.Run(ctx, "", "id", "-Gn", se.User)
	if err != nil {
		return err
	}
	var have []string
	for g := range strings.FieldsSeq(out) {
		if fileserver.GroupRe.MatchString(g) {
			have = append(have, g)
		}
	}
	sort.Strings(have)
	want := sessionGroups(se)
	if strings.Join(have, ",") == strings.Join(want, ",") {
		return nil
	}
	_, err = a.run.Run(ctx, "", "usermod", "-G", strings.Join(want, ","), se.User)
	return err
}

// deleteSession removes the Samba entry first (no new logins), closes the user's connections, then removes the Unix user.
func (a *Agent) deleteSession(ctx context.Context, user string) error {
	if _, err := a.run.Run(ctx, "", "pdbedit", "-x", user); err != nil && !strings.Contains(err.Error(), "not exist") && !strings.Contains(err.Error(), "Failed to find") {
		return err
	}
	if out, err := a.run.Run(ctx, "", "smbstatus", "-b"); err == nil {
		for _, pid := range sessionPIDs(out, user) {
			_, _ = a.run.Run(ctx, "", "kill", pid)
		}
	}
	if _, err := a.run.Run(ctx, "", "userdel", user); err != nil && !strings.Contains(err.Error(), "does not exist") {
		return err
	}
	return nil
}

// sessionPIDs reads the smbd processes of a user from `smbstatus -b` ("PID Username Group Machine Protocol ...").
func sessionPIDs(out, user string) []string {
	var pids []string
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && f[1] == user {
			if _, err := strconv.Atoi(f[0]); err == nil {
				pids = append(pids, f[0])
			}
		}
	}
	return pids
}

// --- metrics ----------------------------------------------------------------------------

func (a *Agent) writeMetrics() {
	if a.cfg.MetricsFile == "" {
		return
	}
	var b strings.Builder
	ok := 0
	if a.last.ok {
		ok = 1
	}
	fmt.Fprintf(&b, "# HELP fileserver_state_push_timestamp_seconds Last state push from llm-management-api.\n# TYPE fileserver_state_push_timestamp_seconds gauge\nfileserver_state_push_timestamp_seconds %d\n", a.last.at.Unix())
	fmt.Fprintf(&b, "# HELP fileserver_state_push_ok 1 if the last push applied without errors.\n# TYPE fileserver_state_push_ok gauge\nfileserver_state_push_ok %d\n", ok)
	fmt.Fprintf(&b, "# HELP fileserver_sessions Sessions in the last push.\n# TYPE fileserver_sessions gauge\nfileserver_sessions %d\n", a.last.sessions)
	fmt.Fprintf(&b, "# HELP fileserver_dirs Directories with a quota in the last push.\n# TYPE fileserver_dirs gauge\nfileserver_dirs %d\n", a.last.dirs)
	var used, limit int64
	for d, u := range a.last.usage {
		used += u
		limit += int64(a.last.limits[d]) << 30
	}
	fmt.Fprintf(&b, "# HELP fileserver_used_bytes Space used in all project directories.\n# TYPE fileserver_used_bytes gauge\nfileserver_used_bytes %d\n", used)
	fmt.Fprintf(&b, "# HELP fileserver_quota_bytes Sum of all directory limits (what the quotas promise).\n# TYPE fileserver_quota_bytes gauge\nfileserver_quota_bytes %d\n", limit)
	fmt.Fprintf(&b, "# HELP fileserver_projects Projects in the last push.\n# TYPE fileserver_projects gauge\nfileserver_projects %d\n", a.last.projects)
	fmt.Fprintf(&b, "# HELP fileserver_projects_full Projects whose files reach their limit (group quota): writes there fail.\n# TYPE fileserver_projects_full gauge\nfileserver_projects_full %d\n", a.last.over)
	if sc := a.lastScan(); sc != nil {
		fmt.Fprintf(&b, "# HELP fileserver_scan_timestamp_seconds End of the last scan for directories with many files.\n# TYPE fileserver_scan_timestamp_seconds gauge\nfileserver_scan_timestamp_seconds %d\n", sc.At.Unix())
		fmt.Fprintf(&b, "# HELP fileserver_scan_duration_seconds How long the last scan took.\n# TYPE fileserver_scan_duration_seconds gauge\nfileserver_scan_duration_seconds %.0f\n", sc.Duration.Seconds())
		type kv struct{ dirs, files, read int }
		byKind := map[string]*kv{}
		for _, f := range sc.Findings {
			k := byKind[f.Kind]
			if k == nil {
				k = &kv{}
				byKind[f.Kind] = k
			}
			k.dirs++
			k.files += f.Files
			k.read += f.Read
		}
		kinds := make([]string, 0, len(byKind))
		for k := range byKind {
			kinds = append(kinds, k)
		}
		sort.Strings(kinds)
		b.WriteString("# HELP fileserver_many_files_dirs Directories with many files found by the last scan, by kind.\n# TYPE fileserver_many_files_dirs gauge\n")
		for _, k := range kinds {
			fmt.Fprintf(&b, "fileserver_many_files_dirs{kind=%q} %d\n", k, byKind[k].dirs)
		}
		b.WriteString("# HELP fileserver_many_files_files Files in those directories, by kind.\n# TYPE fileserver_many_files_files gauge\n")
		for _, k := range kinds {
			fmt.Fprintf(&b, "fileserver_many_files_files{kind=%q} %d\n", k, byKind[k].files)
		}
		b.WriteString("# HELP fileserver_many_files_read Files of those directories read within the scan's read window, by kind.\n# TYPE fileserver_many_files_read gauge\n")
		for _, k := range kinds {
			fmt.Fprintf(&b, "fileserver_many_files_read{kind=%q} %d\n", k, byKind[k].read)
		}
	}
	tmp := a.cfg.MetricsFile + ".tmp"
	if os.WriteFile(tmp, []byte(b.String()), 0o644) == nil {
		_ = os.Rename(tmp, a.cfg.MetricsFile)
	}
}
