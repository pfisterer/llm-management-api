package manyfiles

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/pfisterer/cloud-self-service-golib/notify"
	"go.uber.org/zap"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/pfisterer/llm-management-api/internal/cluster/fileserver"
	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
)

type fakeNotifier struct {
	enabled bool
	events  []notify.Event
}

func (f *fakeNotifier) Enabled() bool          { return f.enabled }
func (f *fakeNotifier) Notify(ev notify.Event) { f.events = append(f.events, ev) }

type fakeProjects map[string]workspace.Project

func (f fakeProjects) Get(_ context.Context, slug string) (workspace.Project, error) {
	p, ok := f[slug]
	if !ok {
		return p, errors.New("not found")
	}
	return p, nil
}

var projects = fakeProjects{
	"kurs": {Slug: "kurs", Name: "Kurs ML", Members: []workspace.Member{
		{Token: "user:lehrende@example.edu", Role: workspace.RoleManager},
		{Token: "group:kurs-team#mitglieder", Role: workspace.RoleManager},
		{Token: "group:wwi23", Role: workspace.RoleMember},
	}},
	"ohne": {Slug: "ohne", Name: "Ohne Verwaltung", Members: []workspace.Member{{Token: "user:x@example.edu", Role: workspace.RoleMember}}},
}

func homes(home string) (string, bool) {
	if home == "anna" {
		return "anna@example.edu", true
	}
	return "", false
}

func newService(mode string) (*Service, *fakeNotifier, *MemoryStore) {
	n := &fakeNotifier{enabled: true}
	st := NewMemoryStore()
	return New(Config{Mode: mode, MinRead: 100, EscalateHours: 336, Homepage: "https://dhbw.cloud"}, st, n, projects, zap.NewNop().Sugar()), n, st
}

var t0 = time.Date(2026, 12, 20, 2, 30, 0, 0, time.UTC)

func venv(read int) fileserver.Finding {
	return fileserver.Finding{Dir: fileserver.HomeDir("kurs", "anna"), Path: "venv", Kind: fileserver.KindPython, Files: 60000, Read: read}
}

// A home's finding in use goes to its person with the managers as escalation after 14 days and the homepage as the only link; one only lying there, of an unknown person or project, goes nowhere; the shared folder goes to the managers directly.
func TestEvents(t *testing.T) {
	s, n, _ := newService(ModeOn)
	shared := fileserver.Finding{Dir: fileserver.SharedDir("kurs"), Path: "daten/bilder", Kind: fileserver.KindFiles, Files: 9000, Read: 5000}
	s.Handle(context.Background(), []fileserver.Finding{
		venv(4000),
		{Dir: fileserver.HomeDir("kurs", "anna"), Path: "alt", Kind: fileserver.KindNode, Files: 9000, Read: 99},
		{Dir: fileserver.HomeDir("kurs", "fremd"), Path: "venv", Kind: fileserver.KindPython, Files: 9000, Read: 900},
		{Dir: fileserver.HomeDir("weg", "anna"), Path: "venv", Kind: fileserver.KindPython, Files: 9000, Read: 900},
		{Dir: fileserver.SharedDir("ohne"), Path: "x", Kind: fileserver.KindFiles, Files: 9000, Read: 900},
		shared,
	}, t0, homes)
	if len(n.events) != 2 {
		t.Fatalf("events %+v", n.events)
	}
	home, sh := n.events[0], n.events[1]
	if home.Type != EventType || home.Class != notify.ClassAction || len(home.Recipients) != 1 || home.Recipients[0].User != "anna@example.edu" || home.Object.URL != "https://dhbw.cloud" || home.Data["kind"] != "python" || home.Data["area"] != "home" || home.Data["project"] != "Kurs ML" {
		t.Errorf("home event %+v", home)
	}
	if home.Escalate == nil || home.Escalate.AfterHours != 336 || len(home.Escalate.Recipients) != 2 || home.Escalate.Recipients[0].User != "lehrende@example.edu" || home.Escalate.Recipients[1].Group != "group:kurs-team#mitglieder" {
		t.Errorf("escalation %+v", home.Escalate)
	}
	if sh.Data["area"] != "shared" || len(sh.Recipients) != 2 || sh.Escalate != nil {
		t.Errorf("shared event %+v", sh)
	}
	if len(home.Key) > 300 || home.Key == sh.Key {
		t.Errorf("keys %q %q", home.Key, sh.Key)
	}
}

// The same scan is handled once; the next one sends again (the service answers a duplicate), and once the directory is gone or no longer read the event is resolved once, also by a new service with the same store (a restart).
func TestResolve(t *testing.T) {
	s, n, st := newService(ModeOn)
	ctx := context.Background()
	s.Handle(ctx, []fileserver.Finding{venv(4000)}, t0, homes)
	s.Handle(ctx, []fileserver.Finding{venv(4000)}, t0, homes)
	if len(n.events) != 1 {
		t.Fatalf("same scan twice: %d events", len(n.events))
	}
	key := n.events[0].Key
	s.Handle(ctx, []fileserver.Finding{venv(4000)}, t0.Add(24*time.Hour), homes)
	if len(n.events) != 2 || n.events[1].Resolve {
		t.Fatalf("next scan: %+v", n.events)
	}

	restarted := New(s.cfg, st, n, projects, zap.NewNop().Sugar())
	restarted.Handle(ctx, []fileserver.Finding{venv(10)}, t0.Add(48*time.Hour), homes)
	last := n.events[len(n.events)-1]
	if !last.Resolve || last.Key != key {
		t.Fatalf("not resolved: %+v", last)
	}
	count := len(n.events)
	restarted.Handle(ctx, nil, t0.Add(72*time.Hour), homes)
	if len(n.events) != count {
		t.Errorf("resolved twice: %+v", n.events)
	}
	if ns, _ := st.Notices(ctx); len(ns) != 0 {
		t.Errorf("notices left %+v", ns)
	}
}

// log only logs, off does nothing, and on without a notification service only logs.
func TestModes(t *testing.T) {
	for _, mode := range []string{ModeLog, ModeOff} {
		s, n, st := newService(mode)
		s.Handle(context.Background(), []fileserver.Finding{venv(4000)}, t0, homes)
		if ns, _ := st.Notices(context.Background()); len(n.events) != 0 || len(ns) != 0 {
			t.Errorf("%s: sent %+v", mode, n.events)
		}
	}
	s, n, _ := newService(ModeOn)
	n.enabled = false
	s.Handle(context.Background(), []fileserver.Finding{venv(4000)}, t0, homes)
	if len(n.events) != 0 {
		t.Errorf("sent without a service: %+v", n.events)
	}
}

// A project without managers: the person is told, without an escalation.
func TestNoManagers(t *testing.T) {
	s, n, _ := newService(ModeOn)
	s.Handle(context.Background(), []fileserver.Finding{{Dir: fileserver.HomeDir("ohne", "anna"), Path: "venv", Kind: fileserver.KindPython, Files: 9000, Read: 900}}, t0, homes)
	if len(n.events) != 1 || n.events[0].Escalate != nil {
		t.Errorf("events %+v", n.events)
	}
}

// The notices survive in Postgres: Put keeps the first, Delete removes. Needs a Postgres (TEST_POSTGRES_DSN), skipped without one.
func TestGormStore(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	db.Exec("DROP TABLE IF EXISTS many_files_notices")
	st, err := NewGormStore(db)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := st.Put(ctx, Notice{Key: "k1", Dir: "ws-a/homes/b", Path: "venv", Kind: "python", CreatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	if err := st.Put(ctx, Notice{Key: "k1", Dir: "ws-a/homes/b", Path: "venv", Kind: "python", CreatedAt: t0.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	ns, err := st.Notices(ctx)
	if err != nil || len(ns) != 1 || !ns[0].CreatedAt.Equal(t0) {
		t.Fatalf("notices %+v %v", ns, err)
	}
	if err := st.Delete(ctx, "k1"); err != nil {
		t.Fatal(err)
	}
	if ns, _ := st.Notices(ctx); len(ns) != 0 {
		t.Errorf("left %+v", ns)
	}
}
