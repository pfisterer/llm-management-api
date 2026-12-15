package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pfisterer/llm-management-api/internal/cluster/fileserver"
)

// The nightly scan for directories with many files (docs/plan-fileserver-smb.md, "Viele kleine Dateien"). Over SMB every file costs at least one round trip, so a venv or a dataset of many small files in a home is slow, above all on nodes far from the fileserver. The scan finds such directories and how much of them was read lately; llm-management-api decides whom to tell. It only reads metadata (stat does not touch atime), runs at the lowest CPU and I/O priority and never holds the agent's lock, so pushes go on while it runs.

// ScanConfig is the scan's part of Config.
type ScanConfig struct {
	MinFiles   int           // a directory is a finding from this many files in its subtree (not counting deeper findings); 0 = no scan
	ReadWindow time.Duration // a file counts as read when its atime is after its birth and within this window
	File       string        // where the last result is kept, so a restart has it; empty = memory only
	Hour       int           // local hour of the nightly run
}

type scanResult struct {
	At       time.Time            `json:"at"`
	Duration time.Duration        `json:"duration"`
	Findings []fileserver.Finding `json:"findings"`
}

// loadScan reads the last result from ScanConfig.File; a missing or broken file is no result.
func (a *Agent) loadScan() {
	if a.cfg.Scan.File == "" {
		return
	}
	b, err := os.ReadFile(a.cfg.Scan.File)
	if err != nil {
		return
	}
	var r scanResult
	if json.Unmarshal(b, &r) == nil && !r.At.IsZero() {
		a.scanMu.Lock()
		a.scan = &r
		a.scanMu.Unlock()
	}
}

// lastScan is the last result, nil before the first scan.
func (a *Agent) lastScan() *scanResult {
	a.scanMu.Lock()
	defer a.scanMu.Unlock()
	return a.scan
}

// RunScanner scans once now when the last result is older than a day (or there is none), then every night at ScanConfig.Hour, until ctx ends.
func (a *Agent) RunScanner(ctx context.Context, log func(msg string, kv ...any)) {
	if a.cfg.Scan.MinFiles <= 0 {
		return
	}
	run := func() {
		r, err := a.Scan(ctx)
		if err != nil {
			log("scan failed", "error", err)
			return
		}
		read := 0
		for _, f := range r.Findings {
			if f.Read > 0 {
				read++
			}
		}
		log("scan done", "findings", len(r.Findings), "read", read, "duration", r.Duration.Round(time.Second).String())
	}
	if last := a.lastScan(); last == nil || a.now().Sub(last.At) > 23*time.Hour {
		run()
	}
	for {
		now := a.now()
		next := time.Date(now.Year(), now.Month(), now.Day(), a.cfg.Scan.Hour, 0, 0, 0, now.Location())
		if !next.After(now) {
			next = next.AddDate(0, 0, 1)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(next.Sub(now)):
			run()
		}
	}
}

// Scan walks every project directory that may hold a finding and keeps the result. Only one scan runs at a time.
func (a *Agent) Scan(ctx context.Context) (*scanResult, error) {
	if !a.scanning.TryLock() {
		return nil, errors.New("a scan is already running")
	}
	defer a.scanning.Unlock()
	lowerPriority()
	start := a.now()

	a.mu.Lock()
	ids := make(map[string]int, len(a.projIDs))
	for d, id := range a.projIDs {
		ids[d] = id
	}
	a.mu.Unlock()

	// The XFS project quota counts each directory's files already: a directory with fewer files than MinFiles cannot hold a finding and is not walked. Without the report every directory is walked.
	inodes, err := a.inodeReport(ctx)
	dirs := make([]string, 0, len(ids))
	for d, id := range ids {
		if err == nil {
			if n, ok := inodes[id]; ok && n < int64(a.cfg.Scan.MinFiles) {
				continue
			}
		}
		dirs = append(dirs, d)
	}
	slices.Sort(dirs)

	w := walker{min: a.cfg.Scan.MinFiles, now: start, window: a.cfg.Scan.ReadWindow, ctx: ctx}
	for _, d := range dirs {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		w.dir = d
		w.walk(filepath.Join(a.cfg.Root, d), "", "", false)
	}
	r := &scanResult{At: a.now(), Findings: w.found}
	r.Duration = r.At.Sub(start)
	if r.Findings == nil {
		r.Findings = []fileserver.Finding{}
	}
	a.scanMu.Lock()
	a.scan = r
	a.scanMu.Unlock()
	if a.cfg.Scan.File != "" {
		if b, err := json.Marshal(r); err == nil {
			_ = os.MkdirAll(filepath.Dir(a.cfg.Scan.File), 0o700)
			tmp := a.cfg.Scan.File + ".tmp"
			if os.WriteFile(tmp, b, 0o600) == nil {
				_ = os.Rename(tmp, a.cfg.Scan.File)
			}
		}
	}
	return r, nil
}

// inodeReport reads the used inodes of every XFS project: `report -p -i -n -N`, "#<id> <used> <soft> <hard> <warn> <grace>".
func (a *Agent) inodeReport(ctx context.Context) (map[int]int64, error) {
	out, err := a.run.Run(ctx, "", "xfs_quota", "-x", "-c", "report -p -i -n -N", a.cfg.Root)
	if err != nil {
		return nil, err
	}
	rows := map[int]int64{}
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || !strings.HasPrefix(f[0], "#") {
			continue
		}
		id, err1 := strconv.Atoi(f[0][1:])
		used, err2 := strconv.ParseInt(f[1], 10, 64)
		if err1 == nil && err2 == nil {
			rows[id] = used
		}
	}
	return rows, nil
}

type walker struct {
	ctx    context.Context
	min    int
	now    time.Time
	window time.Duration
	dir    string // the project directory being walked
	found  []fileserver.Finding
}

// tally is what a subtree holds outside of the findings below it.
type tally struct {
	files, read int
	last        time.Time
}

func (t *tally) add(o tally) {
	t.files += o.files
	t.read += o.read
	if o.last.After(t.last) {
		t.last = o.last
	}
}

// walk counts the subtree at abs (rel to the project directory, "" for the directory itself) and records its findings: a directory whose marker files say what it is becomes one finding with everything below it once it has min files; any other directory becomes one when the files below it that no deeper finding holds reach min. The project directory itself is never a finding. Symbolic links are not followed.
func (w *walker) walk(abs, rel, parent string, parentHasCargo bool) tally {
	var t tally
	if w.ctx.Err() != nil {
		return t
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return t // gone or unreadable meanwhile
	}
	name := filepath.Base(abs)
	kind := ""
	if rel != "" {
		kind = markerKind(name, parent, rel, parentHasCargo, entries)
	}
	hasCargo := slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == "Cargo.toml" && e.Type().IsRegular() })
	mark := len(w.found)
	for _, e := range entries {
		p := filepath.Join(abs, e.Name())
		switch {
		case e.IsDir():
			t.add(w.walk(p, filepath.Join(rel, e.Name()), name, hasCargo))
		case e.Type().IsRegular():
			t.files++
			if at, born, ok := fileTimes(p); ok && at.After(born.Add(time.Minute)) && at.After(w.now.Add(-w.window)) {
				t.read++
				if at.After(t.last) {
					t.last = at
				}
			}
		}
	}
	if rel == "" {
		return t
	}
	if kind != "" {
		// An environment is one thing: everything below it, deeper findings included, is this finding.
		inner := w.found[mark:]
		total := t
		for _, f := range inner {
			o := tally{files: f.Files, read: f.Read}
			if f.LastRead != nil {
				o.last = *f.LastRead
			}
			total.add(o)
		}
		if total.files >= w.min {
			w.found = append(w.found[:mark], w.finding(rel, kind, total))
			return tally{}
		}
		return t
	}
	if t.files >= w.min {
		w.found = append(w.found, w.finding(rel, fileserver.KindFiles, t))
		return tally{}
	}
	return t
}

func (w *walker) finding(rel, kind string, t tally) fileserver.Finding {
	f := fileserver.Finding{Dir: w.dir, Path: rel, Kind: kind, Files: t.files, Read: t.read}
	if !t.last.IsZero() {
		last := t.last.UTC()
		f.LastRead = &last
	}
	return f
}

// markerKind says what a directory is by its name and the files in it, "" when nothing matches.
func markerKind(name, parent, rel string, parentHasCargo bool, entries []os.DirEntry) string {
	has := func(n string, dir bool) bool {
		return slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == n && e.IsDir() == dir })
	}
	switch {
	case has("pyvenv.cfg", false), name == "site-packages", name == "dist-packages", name == "lib" && parent == ".local":
		return fileserver.KindPython
	case has("conda-meta", true):
		return fileserver.KindConda
	case name == "node_modules":
		return fileserver.KindNode
	case name == ".m2", name == ".gradle":
		return fileserver.KindJava
	case name == ".cargo", name == "target" && parentHasCargo:
		return fileserver.KindRust
	case name == ".julia":
		return fileserver.KindJulia
	case name == "R" && rel == "R":
		return fileserver.KindR
	case name == ".cache":
		return fileserver.KindCache
	case name == ".git":
		return fileserver.KindGit
	}
	return ""
}
