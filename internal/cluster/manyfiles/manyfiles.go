// Package manyfiles tells people about directories with many files on the workspaces' fileserver that are in use (docs/plan-fileserver-smb.md in aiaas-deployment, "Viele kleine Dateien"). Over SMB every file costs at least one round trip, so a Python environment or a dataset of many small files in a home makes imports, installs and training slow, above all on nodes far from the fileserver. The fileserver agent finds such directories every night (fileserver.Finding); this package decides who hears of which one and sends it to the notification service: the person whose home it is, and when it is still there after EscalateHours, the project's managers too; a directory in the shared folder or a group folder goes to the managers at once. Only a directory whose files were read lately counts (Finding.Read at least MinRead): files that only lie there cost nobody anything. The link is always the homepage, which explains what to do instead. When the directory is gone or no longer read, the event is resolved, so no reminder or escalation follows.
package manyfiles

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"sync"
	"time"

	"github.com/pfisterer/cloud-self-service-golib/notify"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/pfisterer/llm-management-api/internal/cluster/fileserver"
	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
)

// EventType is the notification service's type of these events; its texts are there.
const EventType = "workspace.many_files"

// Modes: off sends and logs nothing, log only logs what would be sent (to see how many there would be before anybody gets one), on sends.
const (
	ModeOff = "off"
	ModeLog = "log"
	ModeOn  = "on"
)

// Config of the rule.
type Config struct {
	Mode          string
	MinRead       int    // files read within the agent's read window from which a finding counts
	EscalateHours int    // after this long the project's managers hear of an open finding in a home too; 0 = never
	Homepage      string // the only link in the notification
}

// Notice is a finding somebody was told about and that is still open: kept so it can be resolved once the directory is gone, also after a restart.
type Notice struct {
	Key       string `gorm:"primaryKey"`
	Dir       string
	Path      string
	Kind      string
	CreatedAt time.Time
}

func (Notice) TableName() string { return "many_files_notices" }

// Store keeps the open notices.
type Store interface {
	Notices(ctx context.Context) ([]Notice, error)
	Put(ctx context.Context, n Notice) error
	Delete(ctx context.Context, key string) error
}

// Projects is what the rule needs of the workspace projects.
type Projects interface {
	Get(ctx context.Context, slug string) (workspace.Project, error)
}

// Service applies the rule to each new scan.
type Service struct {
	cfg      Config
	store    Store
	notifier notify.Notifier
	projects Projects
	log      *zap.SugaredLogger

	mu   sync.Mutex
	last time.Time // the scan handled last
}

func New(cfg Config, store Store, n notify.Notifier, projects Projects, log *zap.SugaredLogger) *Service {
	return &Service{cfg: cfg, store: store, notifier: n, projects: projects, log: log}
}

// Handle applies the rule to a scan once: every push carries the agent's last scan, so the same scan comes again and again until the next night. After a restart it is handled again, which the notification service answers as a duplicate. personOf names the person whose home a home directory (fileserver.HomeDir's last part) is.
func (s *Service) Handle(ctx context.Context, findings []fileserver.Finding, scannedAt time.Time, personOf func(home string) (string, bool)) {
	if s == nil || s.cfg.Mode == ModeOff {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if scannedAt.Equal(s.last) {
		return
	}
	send := s.cfg.Mode == ModeOn
	if send && !s.notifier.Enabled() {
		s.log.Warnw("many files: MANY_FILES_NOTIFY=on without a notification service, only logging")
		send = false
	}

	open := map[string]bool{}
	counted := 0
	for _, f := range findings {
		if f.Read < s.cfg.MinRead {
			continue
		}
		ev, ok := s.event(ctx, f, personOf)
		if !ok {
			continue
		}
		counted++
		if !send {
			s.log.Infow("many files: would notify", "dir", f.Dir, "path", f.Path, "kind", f.Kind, "files", f.Files, "read", f.Read, "recipients", len(ev.Recipients), "escalate", ev.Escalate != nil)
			continue
		}
		s.notifier.Notify(ev)
		open[ev.Key] = true
		if err := s.store.Put(ctx, Notice{Key: ev.Key, Dir: f.Dir, Path: f.Path, Kind: f.Kind, CreatedAt: scannedAt}); err != nil {
			s.log.Warnw("many files: notice not kept", "key", ev.Key, "error", err)
		}
	}
	s.log.Infow("many files: scan handled", "scanned_at", scannedAt, "findings", len(findings), "in_use", counted, "mode", s.cfg.Mode)
	if send {
		notices, err := s.store.Notices(ctx)
		if err != nil {
			// Without the list nothing can be resolved; try again with the next push.
			s.log.Warnw("many files: notices not readable, nothing resolved", "error", err)
			return
		}
		for _, n := range notices {
			if open[n.Key] {
				continue
			}
			s.notifier.Notify(notify.Event{Type: EventType, Key: n.Key, Resolve: true})
			if err := s.store.Delete(ctx, n.Key); err != nil {
				s.log.Warnw("many files: notice not removed", "key", n.Key, "error", err)
			}
			s.log.Infow("many files: resolved", "dir", n.Dir, "path", n.Path)
		}
	}
	s.last = scannedAt
}

// event is the notification of a finding, false when nobody can be told (unknown project or person, no managers for a shared folder).
func (s *Service) event(ctx context.Context, f fileserver.Finding, personOf func(string) (string, bool)) (notify.Event, bool) {
	slug, rest, ok := strings.Cut(strings.TrimPrefix(f.Dir, "ws-"), "/")
	if !ok || !strings.HasPrefix(f.Dir, "ws-") {
		return notify.Event{}, false
	}
	p, err := s.projects.Get(ctx, slug)
	if err != nil {
		return notify.Event{}, false
	}
	managers := Managers(p)
	sum := sha256.Sum256([]byte(f.Dir + "/" + f.Path))
	ev := notify.Event{
		Type:   EventType,
		Key:    "many-files:" + hex.EncodeToString(sum[:16]),
		Class:  notify.ClassAction,
		Object: notify.Object{Kind: "workspace-directory", ID: f.Dir + "/" + f.Path, Name: f.Path, URL: s.cfg.Homepage},
		Data:   map[string]any{"project": p.Name, "path": f.Path, "kind": f.Kind, "files": f.Files, "read": f.Read},
	}
	switch {
	case strings.HasPrefix(rest, "homes/"):
		person, ok := personOf(strings.TrimPrefix(rest, "homes/"))
		if !ok {
			return notify.Event{}, false
		}
		ev.Data["area"], ev.Data["person"] = "home", person
		ev.Recipients = []notify.Recipient{{User: person}}
		if s.cfg.EscalateHours > 0 && len(managers) > 0 {
			ev.Escalate = &notify.Escalation{AfterHours: s.cfg.EscalateHours, Recipients: managers}
		}
	case rest == workspace.ProjectAreaDir:
		ev.Data["area"] = "shared"
		ev.Recipients = managers
	default:
		ev.Data["area"] = "group"
		ev.Recipients = managers
	}
	return ev, len(ev.Recipients) > 0
}

// Managers are a project's managers as recipients: people (user:) and groups of the role provider (group:).
func Managers(p workspace.Project) []notify.Recipient {
	var out []notify.Recipient
	seen := map[string]bool{}
	for _, m := range p.Members {
		if m.Role != workspace.RoleManager || seen[m.Token] {
			continue
		}
		seen[m.Token] = true
		switch {
		case strings.HasPrefix(m.Token, "user:"):
			out = append(out, notify.Recipient{User: strings.TrimPrefix(m.Token, "user:")})
		case strings.HasPrefix(m.Token, "group:"):
			out = append(out, notify.Recipient{Group: m.Token})
		}
	}
	return out
}

// MemoryStore keeps the notices in memory (DB_TYPE=memory, tests).
type MemoryStore struct {
	mu   sync.Mutex
	rows map[string]Notice
}

func NewMemoryStore() *MemoryStore { return &MemoryStore{rows: map[string]Notice{}} }

func (m *MemoryStore) Notices(context.Context) ([]Notice, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Notice, 0, len(m.rows))
	for _, n := range m.rows {
		out = append(out, n)
	}
	return out, nil
}

func (m *MemoryStore) Put(_ context.Context, n Notice) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.rows[n.Key]; !ok {
		m.rows[n.Key] = n
	}
	return nil
}

func (m *MemoryStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.rows, key)
	return nil
}

// GormStore keeps the notices in the database.
type GormStore struct{ db *gorm.DB }

func NewGormStore(db *gorm.DB) (*GormStore, error) {
	if err := db.AutoMigrate(&Notice{}); err != nil {
		return nil, err
	}
	return &GormStore{db: db}, nil
}

func (g *GormStore) Notices(ctx context.Context) ([]Notice, error) {
	var out []Notice
	return out, g.db.WithContext(ctx).Find(&out).Error
}

func (g *GormStore) Put(ctx context.Context, n Notice) error {
	var existing int64
	if err := g.db.WithContext(ctx).Model(&Notice{}).Where("key = ?", n.Key).Count(&existing).Error; err != nil || existing > 0 {
		return err
	}
	return g.db.WithContext(ctx).Create(&n).Error
}

func (g *GormStore) Delete(ctx context.Context, key string) error {
	return g.db.WithContext(ctx).Delete(&Notice{}, "key = ?", key).Error
}
