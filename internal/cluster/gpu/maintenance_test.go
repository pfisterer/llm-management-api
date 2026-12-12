package gpu

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// The maintenance refuses new jobs with its reason and holds the job queues (Kueue stopPolicy Hold) at once and in every reconcile; switched off, or past its end, the queues admit again.
func TestMaintenance(t *testing.T) {
	ctx := context.Background()
	s, k := jobTestService(t)
	s.SetMaintenanceStore(s.jobs.(MaintenanceStore))
	s.SetJobQueues(func(context.Context) ([]JobQueue, error) {
		return []JobQueue{{Project: "t-a", Class: "general-small", GPUs: 1}}, nil
	})
	cq := "/apis/kueue.x-k8s.io/v1beta2/clusterqueues/" + JobQueueName("t-a", "general-small")
	policy := func() string { return str(obj(k.objects[cq], "spec"), "stopPolicy") }
	spec := JobSpec{Person: "alice", Project: "t-a", Class: "general-small", GPUs: 1, MaxHours: 2, Image: "img", Command: "python train.py", StorageGB: 5}

	if _, err := s.SubmitJob(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if policy() != "None" {
		t.Fatalf("before: stopPolicy %q", policy())
	}

	until := time.Now().Add(time.Hour)
	if _, err := s.SetMaintenance(ctx, Maintenance{Active: true, Until: &until, Message: "Update von JupyterHub.", By: "admin@dhbw.de"}); err != nil {
		t.Fatal(err)
	}
	if policy() != "Hold" {
		t.Fatalf("on: stopPolicy %q", policy())
	}
	_, err := s.SubmitJob(ctx, spec)
	var mr *MaintenanceRefused
	if !errors.As(err, &mr) || !strings.Contains(mr.Reason.String(), "Wartung bis") || !strings.Contains(mr.Reason.String(), "Update von JupyterHub.") {
		t.Fatalf("submit during maintenance: %v", err)
	}
	if err := s.ReconcileFleet(ctx); err != nil {
		t.Fatal(err)
	}
	if policy() != "Hold" {
		t.Fatalf("reconcile during maintenance: stopPolicy %q", policy())
	}

	// Past its end it no longer holds: the next reconcile releases the queues.
	past := time.Now().Add(-time.Minute)
	if err := s.maintenance.SetMaintenance(ctx, Maintenance{ID: 1, Active: true, Until: &past}); err != nil {
		t.Fatal(err)
	}
	if s.InMaintenance(ctx) != nil {
		t.Fatal("maintenance past its end still holds")
	}
	if err := s.ReconcileFleet(ctx); err != nil {
		t.Fatal(err)
	}
	if policy() != "None" {
		t.Fatalf("after the end: stopPolicy %q", policy())
	}

	// On without end, then off.
	if _, err := s.SetMaintenance(ctx, Maintenance{Active: true}); err != nil {
		t.Fatal(err)
	}
	if m := s.InMaintenance(ctx); m == nil || !strings.HasPrefix(m.Reason.String(), "Wartung: ") {
		t.Fatalf("on without end: %v", m)
	}
	if _, err := s.SetMaintenance(ctx, Maintenance{}); err != nil {
		t.Fatal(err)
	}
	if policy() != "None" || s.InMaintenance(ctx) != nil {
		t.Fatalf("off: stopPolicy %q, %v", policy(), s.InMaintenance(ctx))
	}
	if _, err := s.SubmitJob(ctx, spec); err != nil {
		t.Fatalf("submit after maintenance: %v", err)
	}
}
