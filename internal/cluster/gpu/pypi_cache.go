package gpu

import (
	"context"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"
)

// The PyPI cache of the sessions (aiaas-deployment, tasks/pypi-cache.yaml, proxpi): batch jobs and the builds of project images get its address as pip's and uv's index only while it answers /health, because uv does not fall back to PyPI on a connection error and pip only after seconds per package. The check runs in the background every 30 s, so submitting a job never waits for it. GPU kernels take the variables from their server (kernels.go), which the hub set by the same rule at the server's start.

// pypiCacheVars are the variables the hub and this service set for the cache.
var pypiCacheVars = []string{"PIP_INDEX_URL", "PIP_TRUSTED_HOST", "UV_DEFAULT_INDEX"}

type pypiCache struct {
	index, host, health string
	healthy             atomic.Bool
}

// SetPyPICache turns the cache on for batch jobs: base is its address without a path (http://pypi-cache.pypi-cache.svc.cluster.local); empty = off. The health check runs until ctx ends.
func (s *Service) SetPyPICache(ctx context.Context, base string) {
	u, err := url.Parse(base)
	if base == "" || err != nil || u.Host == "" {
		return
	}
	c := &pypiCache{index: base + "/index/", host: u.Hostname(), health: base + "/health"}
	s.pypi.Store(c)
	client := &http.Client{Timeout: time.Second}
	check := func() {
		ok := false
		if resp, err := client.Get(c.health); err == nil {
			ok = resp.StatusCode == http.StatusOK
			_ = resp.Body.Close()
		}
		if c.healthy.Swap(ok) != ok && s.log != nil {
			s.log.Infow("pypi cache", "healthy", ok)
		}
	}
	go func() {
		check()
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				check()
			}
		}
	}()
}

// pypiEnv are the variables of the cache while it is healthy, nil otherwise.
func (s *Service) pypiEnv() []any {
	c := s.pypi.Load()
	if c == nil || !c.healthy.Load() {
		return nil
	}
	return []any{envVar("PIP_INDEX_URL", c.index), envVar("PIP_TRUSTED_HOST", c.host), envVar("UV_DEFAULT_INDEX", c.index)}
}

// withBuildPyPICache gives the build container of a project image's build job the cache's variables (env from pypiEnv, nil = cache off or not healthy at the build's start, then the build goes to PyPI as before). projectImageScript mounts them into the environment of the Dockerfile's installing RUN steps as BuildKit secrets, which the image does not keep, not even in its history; a cache that fails during the build fails it, as a session's pip would.
func withBuildPyPICache(job map[string]any, env []any) {
	if env == nil {
		return
	}
	c := job["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	c["env"] = append(c["env"].([]any), env...)
}
