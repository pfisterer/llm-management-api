package gpu

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A batch job gets the cache as its index while /health answers, and nothing of it otherwise.
func TestJobPyPICache(t *testing.T) {
	var up atomic.Bool
	up.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" && up.Load() {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	s, _, _, _ := fsTestService(t)
	r := JobRecord{ID: "j-1", Name: "j-1", Person: "a@dhbw.de", Project: "ml", GPUClass: "c", GPUs: 1, Image: "img", Command: "true"}
	env := func() string {
		job := s.jobObject(r, JobSpec{requests: map[string]any{}, limits: map[string]any{"memory": "1Gi"}})
		b, _ := json.Marshal(list(obj(obj(obj(job, "spec"), "template"), "spec"), "containers")[0].(map[string]any)["env"])
		return string(b)
	}
	if strings.Contains(env(), "PIP_INDEX_URL") {
		t.Fatal("cache without SetPyPICache")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.SetPyPICache(ctx, srv.URL)
	waitFor(t, func() bool { return s.pypiEnv() != nil })
	host := strings.TrimPrefix(srv.URL, "http://")
	host = host[:strings.LastIndex(host, ":")]
	for _, want := range []string{`{"name":"PIP_INDEX_URL","value":"` + srv.URL + `/index/"}`, `{"name":"UV_DEFAULT_INDEX","value":"` + srv.URL + `/index/"}`, `{"name":"PIP_TRUSTED_HOST","value":"` + host + `"}`} {
		if !strings.Contains(env(), want) {
			t.Errorf("job env lacks %s: %s", want, env())
		}
	}
	up.Store(false)
	s.pypi.Load().healthy.Store(false) // what the next check finds; the test does not wait 30 s for it
	if strings.Contains(env(), "PIP_INDEX_URL") {
		t.Errorf("cache while unhealthy: %s", env())
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for range 100 {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not reached")
}

// A build job gets the cache's variables in its build container only when there are some.
func TestBuildJobPyPICache(t *testing.T) {
	envOf := func(job map[string]any) string {
		b, _ := json.Marshal(list(obj(obj(obj(job, "spec"), "template"), "spec"), "containers")[0].(map[string]any)["env"])
		return string(b)
	}
	job := buildJob(Config{}, "b", "builder", Environment{}, "ml", "amd64", "reg/envs/ml:1", "", false)
	withBuildPyPICache(job, nil)
	if strings.Contains(envOf(job), "PIP_INDEX_URL") {
		t.Fatalf("cache without variables: %s", envOf(job))
	}
	withBuildPyPICache(job, []any{envVar("PIP_INDEX_URL", "http://c/index/")})
	if !strings.Contains(envOf(job), `{"name":"PIP_INDEX_URL","value":"http://c/index/"}`) || !strings.Contains(envOf(job), "GIT_URL") {
		t.Errorf("build env %s", envOf(job))
	}
}
