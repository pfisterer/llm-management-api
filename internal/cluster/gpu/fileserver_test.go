package gpu

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pfisterer/llm-management-api/internal/cluster/fileserver"
	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
)

// fakeFSKube keeps the objects by path, answers pod reads from pods and lists by prefix.
type fakeFSKube struct {
	mu      sync.Mutex
	objects map[string]map[string]any
	pods    map[string]string // name -> phase
	failOn  string            // a POST to a path containing this fails
}

func newFakeFSKube() *fakeFSKube {
	return &fakeFSKube{objects: map[string]map[string]any{}, pods: map[string]string{}}
}

func (f *fakeFSKube) do(_ context.Context, method, path string, body, out any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch method {
	case "POST":
		if f.failOn != "" && strings.Contains(path, f.failOn) {
			return errors.New("refused")
		}
		m := body.(map[string]any)
		md := m["metadata"].(map[string]any)
		md["creationTimestamp"] = time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
		f.objects[path+"/"+md["name"].(string)] = m
	case "DELETE":
		if _, ok := f.objects[path]; !ok {
			return ErrNotFound
		}
		delete(f.objects, path)
	case "GET":
		if i := strings.Index(path, "/pods/"); i >= 0 {
			phase, ok := f.pods[path[i+len("/pods/"):]]
			if !ok {
				return ErrNotFound
			}
			return json.Unmarshal([]byte(`{"status":{"phase":"`+phase+`"}}`), out)
		}
		base, _, _ := strings.Cut(path, "?")
		var items []any
		for p, o := range f.objects {
			if strings.HasPrefix(p, base+"/") && !strings.Contains(p[len(base)+1:], "/") {
				items = append(items, o)
			}
		}
		raw, _ := json.Marshal(map[string]any{"items": items})
		return json.Unmarshal(raw, out)
	}
	return nil
}

func (f *fakeFSKube) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.objects)
}

type fakeFSAgent struct {
	mu       sync.Mutex
	sessions map[string]fileserver.Session
	failAdd  bool
}

func (a *fakeFSAgent) ApplyState(context.Context, fileserver.State) (fileserver.StateReply, error) {
	return fileserver.StateReply{}, nil
}

func (a *fakeFSAgent) AddSession(_ context.Context, s fileserver.Session) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.failAdd {
		return errors.New("agent down")
	}
	a.sessions[s.User] = s
	return nil
}

func (a *fakeFSAgent) DeleteSession(_ context.Context, user string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.sessions, user)
	return nil
}

func (a *fakeFSAgent) Remove(context.Context, string) error { return nil }

func fsTestService(t *testing.T) (*Service, *fakeFSKube, *fakeFSAgent, *MemoryFSSessionStore) {
	t.Helper()
	s, _, _, _ := testService()
	k := newFakeFSKube()
	s.k8s = k
	a, st := withTestFileserver(t, s)
	return s, k, a, st
}

// withTestFileserver turns the sessions on with a fake agent, on the service's own Kubernetes client: every project's files are on the fileserver.
func withTestFileserver(t *testing.T, s *Service) (*fakeFSAgent, *MemoryFSSessionStore) {
	t.Helper()
	a := &fakeFSAgent{sessions: map[string]fileserver.Session{}}
	st := NewMemoryFSSessionStore()
	if err := s.SetFileserver(FileserverConfig{Address: "10.0.0.9", Key: make([]byte, 32)}, a, st); err != nil {
		t.Fatal(err)
	}
	return a, st
}

func TestFSSessionLifecycle(t *testing.T) {
	s, k, a, st := fsTestService(t)
	ctx := context.Background()
	areas := FSAreas("ml", "a@dhbw.de", []workspace.Area{{Dir: "project-shared", Mount: "project-shared", ReadOnly: true}}, false)
	claims, err := s.StartFSSession(ctx, FSServer, "jupyter-a", "ml", "a@dhbw.de", areas)
	if err != nil {
		t.Fatal(err)
	}
	if len(claims) != 2 || claims[0].Mount != "" || claims[1].Mount != "project-shared" || !claims[1].ReadOnly {
		t.Fatalf("claims = %+v", claims)
	}
	if len(a.sessions) != 1 || k.count() != 5 { // secret, 2 PVs, 2 PVCs
		t.Fatalf("agent %d sessions, %d objects", len(a.sessions), k.count())
	}
	pv := k.objects["/api/v1/persistentvolumes/"+claims[1].Claim]
	src := pv["spec"].(map[string]any)["csi"].(map[string]any)["volumeAttributes"].(map[string]any)["source"]
	if src != "//10.0.0.9/"+fileserver.ShareName("ws-ml/project-shared") {
		t.Errorf("source = %v", src)
	}
	// The push carries the session with its password.
	state, err := s.FSSessionsState(ctx)
	if err != nil || len(state) != 1 {
		t.Fatalf("state = %+v, %v", state, err)
	}
	for u, se := range a.sessions {
		if state[0].User != u || state[0].Password != se.Password {
			t.Errorf("state %+v, agent %+v", state[0], se)
		}
	}
	// Starting again replaces the session.
	again, err := s.StartFSSession(ctx, FSServer, "jupyter-a", "ml", "a@dhbw.de", areas[:1])
	if err != nil || len(again) != 1 || again[0].Claim == claims[0].Claim {
		t.Fatalf("again = %+v, %v", again, err)
	}
	if len(a.sessions) != 1 || k.count() != 3 {
		t.Fatalf("after restart: agent %d sessions, %d objects", len(a.sessions), k.count())
	}
	if err := s.EndFSSession(ctx, FSServer, "jupyter-a"); err != nil {
		t.Fatal(err)
	}
	rows, _ := st.FSSessions(ctx)
	if len(a.sessions) != 0 || k.count() != 0 || len(rows) != 0 {
		t.Fatalf("after end: agent %d, objects %d, rows %d", len(a.sessions), k.count(), len(rows))
	}
	if err := s.EndFSSession(ctx, FSServer, "jupyter-a"); err != nil {
		t.Errorf("ending twice: %v", err)
	}
}

func TestFSSessionFailedStartCleansUp(t *testing.T) {
	s, k, a, st := fsTestService(t)
	ctx := context.Background()
	k.failOn = "persistentvolumeclaims"
	if _, err := s.StartFSSession(ctx, FSFiles, "files-a", "ml", "a@dhbw.de", FSAreas("ml", "a@dhbw.de", nil, false)); err == nil {
		t.Fatal("start did not fail")
	}
	rows, _ := st.FSSessions(ctx)
	if len(a.sessions) != 0 || k.count() != 0 || len(rows) != 0 {
		t.Fatalf("left: agent %d, objects %d, rows %d", len(a.sessions), k.count(), len(rows))
	}
	k.failOn = ""
	a.failAdd = true
	if _, err := s.StartFSSession(ctx, FSFiles, "files-a", "ml", "a@dhbw.de", FSAreas("ml", "a@dhbw.de", nil, false)); err == nil {
		t.Fatal("start did not fail")
	}
	if rows, _ := st.FSSessions(ctx); len(rows) != 0 || k.count() != 0 {
		t.Fatalf("left: objects %d, rows %d", k.count(), len(rows))
	}
}

func TestFSSessionSweep(t *testing.T) {
	s, k, a, st := fsTestService(t)
	ctx := context.Background()
	home := FSAreas("ml", "a@dhbw.de", nil, false)
	for _, owner := range []string{"running", "done", "missing-new", "missing-old"} {
		if _, err := s.StartFSSession(ctx, FSServer, owner, "ml", "a@dhbw.de", home); err != nil {
			t.Fatal(err)
		}
	}
	k.pods["running"] = "Running"
	k.pods["done"] = "Succeeded"
	r, _ := st.FSSession(ctx, FSServer, "missing-old")
	r.CreatedAt = time.Now().Add(-time.Hour)
	_ = st.SaveFSSession(ctx, r)
	// A left-over object of a session that is gone.
	_ = k.do(ctx, "POST", "/api/v1/persistentvolumes", map[string]any{"metadata": map[string]any{"name": "fs-sess-00000000000000ff-0", "labels": map[string]any{fsLabel: "00000000000000ff"}}}, nil)

	s.SweepFSSessions(ctx)
	rows, _ := st.FSSessions(ctx)
	owners := map[string]bool{}
	for _, r := range rows {
		owners[r.Owner] = true
	}
	if len(rows) != 2 || !owners["running"] || !owners["missing-new"] {
		t.Fatalf("left %v", owners)
	}
	if len(a.sessions) != 2 || k.count() != 6 { // secret, PV, PVC each; the left-over PV is gone
		t.Fatalf("agent %d sessions, %d objects", len(a.sessions), k.count())
	}
}

func TestFSSessionSealing(t *testing.T) {
	s, _, _, st := fsTestService(t)
	ctx := context.Background()
	if _, err := s.StartFSSession(ctx, FSJob, "j1", "ml", "a@dhbw.de", FSAreas("ml", "a@dhbw.de", nil, true)); err != nil {
		t.Fatal(err)
	}
	r, _ := st.FSSession(ctx, FSJob, "j1")
	r.ID = "ffffffffffffffff" // sealed under another id: not readable, left out of the push
	_ = st.DeleteFSSession(ctx, r.ID)
	st.rows = map[string]FSSession{r.ID: r}
	state, err := s.FSSessionsState(ctx)
	if err != nil || len(state) != 0 {
		t.Fatalf("state = %+v, %v", state, err)
	}
}

func TestFSJobAndKernelVolumes(t *testing.T) {
	s, _, _, _ := fsTestService(t)
	claims := []FSClaim{{Claim: "fs-sess-a-0"}, {Claim: "fs-sess-a-1", Mount: "dhbw/project", ReadOnly: true}}
	r := JobRecord{ID: "j-1", Name: "j-1", Person: "a@dhbw.de", Project: "ml", GPUClass: "c", GPUs: 1, Image: "img", Command: "true"}
	job := s.jobObject(r, JobSpec{claims: claims, requests: map[string]any{}, limits: map[string]any{"memory": "1Gi"}})
	pod := obj(obj(obj(job, "spec"), "template"), "spec")
	raw, _ := json.Marshal(pod)
	if strings.Contains(string(raw), "ws-ml") || !strings.Contains(string(raw), `"claimName":"fs-sess-a-1"`) {
		t.Fatalf("job pod: %s", raw)
	}
	c := list(pod, "containers")[0].(map[string]any)
	ms, _ := json.Marshal(c["volumeMounts"])
	if !strings.Contains(string(ms), `{"mountPath":"/home/jovyan","name":"fs-0"}`) || !strings.Contains(string(ms), `{"mountPath":"/home/jovyan/dhbw/project","name":"fs-1","readOnly":true}`) {
		t.Errorf("mounts: %s", ms)
	}
	init := list(pod, "initContainers")[0].(map[string]any)
	if cmd, _ := json.Marshal(init["command"]); !strings.HasSuffix(string(cmd), `"dhbw-dirs","h","dhbw/project","h"]`) {
		t.Errorf("init: %s", cmd)
	}
	// A GPU kernel takes the server's session volumes.
	vols, mounts := fsPodVolumes(claims, HomeDir, false)
	o := &KernelOwner{Pod: "jupyter-a", Image: "img", container: map[string]any{"volumeMounts": append(mounts, map[string]any{"name": "kube-api", "mountPath": "/x"})}, volumes: vols}
	kp := s.kernelPod(o, KernelRequest{KernelID: testKernelID}, 0, 0)
	kraw, _ := json.Marshal(obj(kp, "spec"))
	if !strings.Contains(string(kraw), `"claimName":"fs-sess-a-0"`) || !strings.Contains(string(kraw), `"claimName":"fs-sess-a-1"`) || strings.Contains(string(kraw), "kube-api") || strings.Contains(string(kraw), "emptyDir\":{}},{\"name\":\"home") {
		t.Errorf("kernel: %s", kraw)
	}
}

// A change of the key: the sessions' passwords sealed with the previous key are sealed again with the new one, so the push keeps carrying them.
func TestResealFSSessions(t *testing.T) {
	s, _, a, st := fsTestService(t)
	ctx := context.Background()
	if _, err := s.StartFSSession(ctx, FSServer, "jupyter-a", "ml", "a@dhbw.de", FSAreas("ml", "a@dhbw.de", nil, false)); err != nil {
		t.Fatal(err)
	}
	before, _ := s.FSSessionsState(ctx)
	if len(before) != 1 {
		t.Fatalf("state before = %+v", before)
	}
	newKey := make([]byte, 32)
	newKey[0] = 1
	if err := s.SetFileserver(FileserverConfig{Address: "10.0.0.9", Key: newKey}, a, st); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.FSSessionsState(ctx); len(got) != 0 {
		t.Fatalf("new key opens the old password: %+v", got)
	}
	n, bad, err := s.ResealFSSessions(ctx, make([]byte, 32))
	if err != nil || n != 1 || bad != 0 {
		t.Fatalf("reseal = %d, %d, %v", n, bad, err)
	}
	after, _ := s.FSSessionsState(ctx)
	if len(after) != 1 || after[0].User != before[0].User || after[0].Password != before[0].Password {
		t.Fatalf("state after = %+v, before %+v", after, before)
	}
	if n, bad, err := s.ResealFSSessions(ctx, make([]byte, 32)); err != nil || n != 0 || bad != 0 {
		t.Fatalf("second reseal = %d, %d, %v", n, bad, err)
	}
}
