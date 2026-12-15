package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pfisterer/llm-management-api/internal/cluster/fileserver"
)

// touch creates n files in dir (relative to root) and returns their paths.
func touch(t *testing.T, root, dir string, n int, names ...string) []string {
	t.Helper()
	abs := filepath.Join(root, dir)
	if err := os.MkdirAll(abs, 0o755); err != nil {
		t.Fatal(err)
	}
	var out []string
	for i := range n {
		name := "f" + string(rune('a'+i%26)) + strings.Repeat("x", i/26)
		if i < len(names) {
			name = names[i]
		}
		p := filepath.Join(abs, name)
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

// read marks files as read at "at" (atime after their birth).
func read(t *testing.T, at time.Time, files ...string) {
	t.Helper()
	for _, f := range files {
		fi, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(f, at, fi.ModTime()); err != nil {
			t.Fatal(err)
		}
	}
}

// scanAgent is an agent over a real directory tree with one home, scanning from 5 files, read window 7 days, its clock an hour ahead so files touched now were created before it.
func scanAgent(t *testing.T) (*Agent, *fakeSystem, string, string) {
	t.Helper()
	root := t.TempDir()
	f := newFake()
	a, err := New(Config{Root: root, ForceUser: "ubuntu", ProjIDFile: filepath.Join(root, ".aiaas", "projid"), FirstProjID: 1000, Grace: 2 * time.Minute, Scan: ScanConfig{MinFiles: 5, ReadWindow: 7 * 24 * time.Hour, File: filepath.Join(root, "state", "scan.json")}}, f)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(time.Hour)
	a.now = func() time.Time { return now }
	home := fileserver.HomeDir("demo", "anna")
	a.projIDs[home] = 1000
	return a, f, root, home
}

func byPath(fs []fileserver.Finding) map[string]fileserver.Finding {
	m := map[string]fileserver.Finding{}
	for _, f := range fs {
		m[f.Path] = f
	}
	return m
}

// The scan reports an environment as one finding with everything below it, a dataset where its files gather, and nothing for small directories, the home itself or what stays below the threshold; read are only files read after their creation.
func TestScanFindings(t *testing.T) {
	a, _, root, home := scanAgent(t)
	h := filepath.Join(root, home)
	touch(t, h, "venv", 1, "pyvenv.cfg")
	pkg := touch(t, h, "venv/lib/python3.12/site-packages/pkg", 10)
	touch(t, h, "data/imgs", 6)
	touch(t, h, "data", 1)
	touch(t, h, "small", 2)
	touch(t, h, "proj/node_modules", 3)
	touch(t, h, ".", 6)
	touch(t, h, ".cache/pip", 5)
	touch(t, h, "crate", 1, "Cargo.toml")
	touch(t, h, "crate/target", 5)
	read(t, time.Now().Add(10*time.Minute), pkg[:3]...)

	r, err := a.Scan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := byPath(r.Findings)
	want := map[string]struct {
		kind        string
		files, read int
	}{
		"venv":         {fileserver.KindPython, 11, 3},
		"data/imgs":    {fileserver.KindFiles, 6, 0},
		".cache":       {fileserver.KindCache, 5, 0},
		"crate/target": {fileserver.KindRust, 5, 0},
	}
	if len(got) != len(want) {
		t.Fatalf("findings %+v", r.Findings)
	}
	for p, w := range want {
		f, ok := got[p]
		if !ok || f.Kind != w.kind || f.Files != w.files || f.Read != w.read || f.Dir != home {
			t.Errorf("%s: got %+v, want %+v", p, f, w)
		}
	}
	if got["venv"].LastRead == nil || got["data/imgs"].LastRead != nil {
		t.Errorf("last read: %+v / %+v", got["venv"], got["data/imgs"])
	}

	// Read long ago is not read: with a window of 30 minutes the reads ten minutes after now are 50 minutes before the clock.
	a.cfg.Scan.ReadWindow = 30 * time.Minute
	r, _ = a.Scan(context.Background())
	if f := byPath(r.Findings)["venv"]; f.Read != 0 {
		t.Errorf("read outside the window: %+v", f)
	}
}

// A directory with fewer used inodes than the threshold in the quota report is not walked; without the report every directory is.
func TestScanSkipsSmallDirectories(t *testing.T) {
	a, f, root, home := scanAgent(t)
	touch(t, filepath.Join(root, home), "data", 6)
	f.inodes = map[int]int64{1000: 3}
	if r, _ := a.Scan(context.Background()); len(r.Findings) != 0 {
		t.Errorf("walked a small directory: %+v", r.Findings)
	}
	f.inodes = map[int]int64{1000: 8}
	if r, _ := a.Scan(context.Background()); len(r.Findings) != 1 {
		t.Errorf("findings %+v", r.Findings)
	}
}

// The result goes with every push and survives a restart.
func TestScanResultInReplyAndAfterRestart(t *testing.T) {
	a, f, root, home := scanAgent(t)
	touch(t, filepath.Join(root, home), "data", 6)
	reply, err := a.ApplyState(context.Background(), fileserver.State{})
	if err != nil || reply.ScannedAt != nil || reply.Findings != nil {
		t.Fatalf("before a scan: %+v %v", reply, err)
	}
	if _, err := a.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	reply, _ = a.ApplyState(context.Background(), fileserver.State{})
	if reply.ScannedAt == nil || len(reply.Findings) != 1 || reply.Findings[0].Path != "data" {
		t.Fatalf("after a scan: %+v", reply)
	}
	b, err := New(a.cfg, f)
	if err != nil {
		t.Fatal(err)
	}
	if sc := b.lastScan(); sc == nil || len(sc.Findings) != 1 || !sc.At.Equal(*reply.ScannedAt) {
		t.Errorf("after a restart: %+v", sc)
	}
}

func TestMarkerKind(t *testing.T) {
	cases := []struct{ name, parent, rel, want string }{
		{"node_modules", "app", "app/node_modules", fileserver.KindNode},
		{".m2", "anna", ".m2", fileserver.KindJava},
		{".gradle", "anna", ".gradle", fileserver.KindJava},
		{"lib", ".local", ".local/lib", fileserver.KindPython},
		{"site-packages", "python3.12", "x/site-packages", fileserver.KindPython},
		{".julia", "anna", ".julia", fileserver.KindJulia},
		{"R", "anna", "R", fileserver.KindR},
		{"R", "x", "x/R", ""},
		{".git", "repo", "repo/.git", fileserver.KindGit},
		{"target", "x", "x/target", ""},
		{"data", "anna", "data", ""},
	}
	for _, c := range cases {
		if got := markerKind(c.name, c.parent, c.rel, false, nil); got != c.want {
			t.Errorf("%s: %q, want %q", c.rel, got, c.want)
		}
	}
}
