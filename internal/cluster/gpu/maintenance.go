package gpu

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // Europe/Berlin for the end of a maintenance in the refusals, also in an image without zoneinfo

	"github.com/pfisterer/cloud-self-service-golib/msg"
	"gorm.io/gorm/clause"
)

// Maintenance is the service's one, global maintenance switch: while it is on, no new workspace starts (nor a GPU kernel), no new batch job is accepted, and the job queues hold what waits in them (Kueue stopPolicy Hold); what runs keeps running. It ends when it is switched off or at Until.
type Maintenance struct {
	// ID is always 1: there is one row.
	ID     uint       `json:"-" gorm:"primaryKey"`
	Active bool       `json:"active"`
	Until  *time.Time `json:"until,omitempty"`
	// Message is the admins' note for people, shown with every refusal (e.g. what is being updated); empty = none.
	Message string    `json:"message,omitempty"`
	Since   time.Time `json:"since,omitempty"`
	By      string    `json:"by,omitempty"`
}

func (Maintenance) TableName() string { return "maintenance" }

// On is whether the maintenance holds at now: switched on and its end not reached.
func (m Maintenance) On(now time.Time) bool {
	return m.Active && (m.Until == nil || now.Before(*m.Until))
}

// MaintenanceStore keeps the switch (GormJobStore, MemoryJobStore).
type MaintenanceStore interface {
	Maintenance(ctx context.Context) (Maintenance, error)
	SetMaintenance(ctx context.Context, m Maintenance) error
}

// MaintenanceRefused is a start or a job refused for the maintenance: 503 with the reason.
type MaintenanceRefused struct{ Reason msg.Text }

func (e *MaintenanceRefused) Error() string { return e.Reason.String() }

var berlin = func() *time.Location {
	if l, err := time.LoadLocation("Europe/Berlin"); err == nil {
		return l
	}
	return time.UTC
}()

// Reason is what a refused person reads: that it is a maintenance, until when if known, and the admins' note.
func (m Maintenance) Reason() msg.Text {
	r := msg.T("Wartung: Neue Workspaces und Jobs starten gerade nicht, laufende laufen weiter.", "Maintenance: new workspaces and jobs do not start right now, running ones keep running.")
	if m.Until != nil {
		t := m.Until.In(berlin)
		r = msg.F("Wartung bis %s Uhr: Neue Workspaces und Jobs starten bis dahin nicht, laufende laufen weiter.", "Maintenance until %s (Europe/Berlin): new workspaces and jobs do not start until then, running ones keep running.", msg.T(t.Format("02.01.2006 15:04"), t.Format("2006-01-02 15:04")))
	}
	if note := strings.TrimSpace(m.Message); note != "" {
		r = msg.F("%s %s", "%s %s", r, msg.Raw(note))
	}
	return r
}

// SetMaintenanceStore turns the switch on (without one there is no maintenance).
func (s *Service) SetMaintenanceStore(st MaintenanceStore) { s.maintenance = st }

// Maintenance is the switch as it is now; off when there is no store or it cannot be read (a broken database must not stop the cluster on its own, the rest fails anyway).
func (s *Service) Maintenance(ctx context.Context) Maintenance {
	if s.maintenance == nil {
		return Maintenance{}
	}
	m, err := s.maintenance.Maintenance(ctx)
	if err != nil {
		if s.log != nil {
			s.log.Warnw("maintenance switch not readable, taken as off", "error", err)
		}
		return Maintenance{}
	}
	return m
}

// InMaintenance is the refusal while the maintenance holds, nil otherwise.
func (s *Service) InMaintenance(ctx context.Context) *MaintenanceRefused {
	if m := s.Maintenance(ctx); m.On(time.Now()) {
		return &MaintenanceRefused{Reason: m.Reason()}
	}
	return nil
}

// SetMaintenance switches the maintenance on (until = nil: until it is switched off) or off, and sets the job queues' stopPolicy at once; the fleet's reconcile keeps it (and lifts it after until).
func (s *Service) SetMaintenance(ctx context.Context, m Maintenance) (Maintenance, error) {
	if s.maintenance == nil {
		return Maintenance{}, errors.New("no maintenance store")
	}
	m.ID = 1
	if m.Active {
		m.Since = time.Now().UTC()
	} else {
		m = Maintenance{ID: 1}
	}
	if err := s.maintenance.SetMaintenance(ctx, m); err != nil {
		return Maintenance{}, err
	}
	return m, s.holdJobQueues(ctx, m.On(time.Now()))
}

// stopPolicy is the job queues' stopPolicy: Hold while the maintenance holds (Kueue admits nothing more, admitted workloads keep running), None otherwise.
func stopPolicy(held bool) string {
	if held {
		return "Hold"
	}
	return "None"
}

// holdJobQueues sets the stopPolicy of every job queue there is now.
func (s *Service) holdJobQueues(ctx context.Context, held bool) error {
	if s.k8s == nil || s.cfg.Kernels.NoGPU {
		return nil
	}
	var cqs struct {
		Items []map[string]any `json:"items"`
	}
	if err := s.k8s.do(ctx, http.MethodGet, "/apis/kueue.x-k8s.io/v1beta2/clusterqueues?labelSelector="+url.QueryEscape("dhbw.cloud/queue-kind=job"), nil, &cqs); err != nil {
		return err
	}
	var errs []error
	for _, cq := range cqs.Items {
		spec := obj(cq, "spec")
		if str(spec, "stopPolicy") == stopPolicy(held) || (!held && str(spec, "stopPolicy") == "") {
			continue
		}
		spec["stopPolicy"] = stopPolicy(held)
		cq["spec"] = spec
		if err := s.k8s.do(ctx, http.MethodPut, "/apis/kueue.x-k8s.io/v1beta2/clusterqueues/"+url.PathEscape(str(obj(cq, "metadata"), "name")), cq, nil); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// memoryMaintenance is the switch of a MemoryJobStore.
type memoryMaintenance struct {
	mu sync.Mutex
	m  Maintenance
}

func (m *MemoryJobStore) Maintenance(_ context.Context) (Maintenance, error) {
	m.maint.mu.Lock()
	defer m.maint.mu.Unlock()
	return m.maint.m, nil
}

func (m *MemoryJobStore) SetMaintenance(_ context.Context, x Maintenance) error {
	m.maint.mu.Lock()
	defer m.maint.mu.Unlock()
	m.maint.m = x
	return nil
}

func (g *GormJobStore) Maintenance(ctx context.Context) (Maintenance, error) {
	// Find, not First: no row (never switched) is the normal case, and First would log it as "record not found" at every read.
	var rows []Maintenance
	if err := g.db.WithContext(ctx).Where("id = 1").Limit(1).Find(&rows).Error; err != nil || len(rows) == 0 {
		return Maintenance{}, err
	}
	return rows[0], nil
}

func (g *GormJobStore) SetMaintenance(ctx context.Context, m Maintenance) error {
	m.ID = 1
	return g.db.WithContext(ctx).Clauses(clause.OnConflict{UpdateAll: true}).Create(&m).Error
}
