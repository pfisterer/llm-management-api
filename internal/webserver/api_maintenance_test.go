package webserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/pfisterer/cloud-self-service-golib/msg"
	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
)

// Only admins switch the maintenance; while it holds, jobs and starts are 503 maintenance with its reason, the hub's check refuses with the same, everybody can read it; switched off, jobs go again.
func TestMaintenanceSwitch(t *testing.T) {
	e := newJobEnv(t)
	e.gpu.SetMaintenanceStore(e.jobs)
	e.ws.SetMaintenance(func(ctx context.Context) msg.Text {
		if m := e.gpu.InMaintenance(ctx); m != nil {
			return m.Reason
		}
		return msg.Text{}
	})
	on := map[string]any{"minutes": 30, "message": "Update von JupyterHub."}

	for _, who := range []string{jzMember, jzManager, jzFleet} {
		if code, body := call(t, e.h, "PUT", "/v1/maintenance", "oidc:"+who, "", on); code != http.StatusForbidden {
			t.Errorf("PUT as %s: want 403, got %d %s", who, code, body)
		}
	}
	if code, body := call(t, e.h, "PUT", "/v1/maintenance", "oidc:"+jzAdmin, "", map[string]any{"minutes": 30, "until": "2030-01-01T00:00:00Z"}); code != http.StatusBadRequest {
		t.Errorf("until and minutes: want 400, got %d %s", code, body)
	}
	if code, body := call(t, e.h, "PUT", "/v1/maintenance", "oidc:"+jzAdmin, "", map[string]any{"until": "2020-01-01T00:00:00Z"}); code != http.StatusBadRequest {
		t.Errorf("until in the past: want 400, got %d %s", code, body)
	}
	code, body := call(t, e.h, "PUT", "/v1/maintenance", "oidc:"+jzAdmin, "", on)
	var r MaintenanceResponse
	if _ = json.Unmarshal(body, &r); code != http.StatusOK || !r.On || r.Until == nil || r.By != jzAdmin {
		t.Fatalf("PUT as admin: %d %s", code, body)
	}

	code, body = call(t, e.h, "GET", "/v1/maintenance", "oidc:"+jzMember, "", nil)
	if _ = json.Unmarshal(body, &r); code != http.StatusOK || !r.On || !strings.Contains(r.Reason, "Update von JupyterHub.") {
		t.Errorf("GET as member: %d %s", code, body)
	}

	code, body = call(t, e.h, "POST", "/v1/gpu/jobs", "oidc:"+jzMember, "", SubmitJobRequest{Project: "t-kurs", Command: "python a.py"})
	if code != http.StatusServiceUnavailable || !strings.Contains(string(body), `"maintenance"`) || !strings.Contains(string(body), "Wartung bis") {
		t.Errorf("job during maintenance: want 503 maintenance, got %d %s", code, body)
	}
	if code, body := call(t, e.h, "POST", "/v1/gpu/servers", "oidc:"+jzMember, "", map[string]any{"project": "t-kurs", "profile": "cpu"}); code != http.StatusServiceUnavailable {
		t.Errorf("start during maintenance: want 503, got %d %s", code, body)
	}
	err := e.ws.CheckStart(context.Background(), []string{"user:" + jzMember}, workspace.StartRequest{Person: jzMember, Project: "t-kurs", Profile: "cpu"})
	var refusal *workspace.Refusal
	if !errors.As(err, &refusal) || refusal.Kind != "maintenance" || !strings.Contains(refusal.Reason.String(), "Wartung bis") {
		t.Errorf("hub's check during maintenance: %v", err)
	}

	if code, body := call(t, e.h, "DELETE", "/v1/maintenance", "oidc:"+jzMember, "", nil); code != http.StatusForbidden {
		t.Errorf("DELETE as member: want 403, got %d %s", code, body)
	}
	if code, body := call(t, e.h, "DELETE", "/v1/maintenance", "oidc:"+jzAdmin, "", nil); code != http.StatusOK {
		t.Fatalf("DELETE as admin: %d %s", code, body)
	}
	if m := e.gpu.Maintenance(context.Background()); m.On(m.Since) || m.Active {
		t.Errorf("after DELETE: %+v", m)
	}
	e.submit(t, jzMember, SubmitJobRequest{Project: "t-kurs", Command: "python a.py"})
}
