package webserver

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/pfisterer/cloud-self-service-golib/httpx"
	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
	"github.com/pfisterer/llm-management-api/internal/llm/keys"
	"github.com/pfisterer/llm-management-api/internal/platform/ttlcache"
	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"
)

// Answers of the budget tree's POST /v1/areas/llm/auto-project (openstack-management-api, tree.LLMProjectAnswer).
const (
	autoProjectCreated  = "created"
	autoProjectExists   = "exists"
	autoProjectDeclined = "declined"
	autoProjectNoOffer  = "no_offer"
)

// autoProjectPath is the budget tree's route that creates the caller's personal LLM project.
const autoProjectPath = "/v1/areas/llm/auto-project"

// LLMAutoProjectOptions configures LLMAutoProject.
type LLMAutoProjectOptions struct {
	// URL is the budget tree's API (openstack-management-api), e.g. https://api.cloud.example; empty = off.
	URL string
	// Wait is how long a request waits for a project the tree created or reported to arrive here (the tree pushes it through PUT /v1/tree/projects/{node} right after); 0 = 20 s.
	Wait time.Duration
	// Poll is how often it looks while waiting; 0 = 500 ms.
	Poll time.Duration
	// Quiet is how long a person is not asked about again after an answer that gave nothing here (declined, no_offer, an error, a project that did not arrive in time); 0 = 2 minutes. Only the automatic project waits that long: a project that arrives meanwhile counts at once, since the person's grant is read before this is asked.
	Quiet time.Duration
	Quota LLMQuota
	Keys  *keys.Service
	// HTTP is the client for the tree; nil = one with a 15 s timeout.
	HTTP *http.Client
	Log  *zap.SugaredLogger
}

// LLMAutoProject gets a person without any LLM pool their personal LLM project ("LLM persönlich", step 4 of the concept of 08.12.2026): it calls the budget tree's POST /v1/areas/llm/auto-project with the person's own sign-in — the tree checks the token, creates the project only for whom it names and only from what auto-approve gives them anyway; no service token, nobody can create a project for somebody else here —, waits until the project arrived here, brings its team in step at once and makes it the person's default LLM project unless they have one. Used where a person gets an LLM key: the chat key, an app's key of a person (Overleaf) and an own API key; not for workspaces and batch jobs. Whatever goes wrong only means the request goes on as before (no pool, the old answer): this never fails a request of its own.
type LLMAutoProject struct {
	o     LLMAutoProjectOptions
	quiet *ttlcache.Map[string, string]
	group singleflight.Group
}

// NewLLMAutoProject is nil (off) without a URL, a key service or projects.
func NewLLMAutoProject(o LLMAutoProjectOptions) *LLMAutoProject {
	o.URL = strings.TrimRight(strings.TrimSpace(o.URL), "/")
	if o.URL == "" || o.Keys == nil || o.Quota.Projects == nil {
		return nil
	}
	if o.Wait <= 0 {
		o.Wait = 20 * time.Second
	}
	if o.Poll <= 0 {
		o.Poll = 500 * time.Millisecond
	}
	if o.Quiet <= 0 {
		o.Quiet = 2 * time.Minute
	}
	if o.HTTP == nil {
		o.HTTP = httpx.NewClient(15 * time.Second)
	}
	if o.Log == nil {
		o.Log = zap.NewNop().Sugar()
	}
	return &LLMAutoProject{o: o, quiet: ttlcache.NewMap[string, string](ttlcache.Options{TTL: o.Quiet})}
}

// autoProjectAnswer is what is read of the tree's answer: the status and the project's node.
type autoProjectAnswer struct {
	Status  string `json:"status"`
	Project *struct {
		ID string `json:"id"`
	} `json:"project"`
}

// Grant is called when the person has no LLM pool (GrantFor answered 403): with bearer, the person's own credential for the tree (an ID token; empty = nothing to ask with), it asks the tree for their personal LLM project and returns their grant once the project arrived here, with its team in step and, unless they have one, as their default project. false = nothing changed, go on as before. Calls for the same person at the same time are one.
func (a *LLMAutoProject) Grant(ctx context.Context, bearer string, p keys.Person, tokens []string) (keys.Grant, bool) {
	bearer = strings.TrimSpace(bearer)
	if a == nil || bearer == "" || p.Email == "" || p.Subject == "" {
		return keys.Grant{}, false
	}
	if _, quiet := a.quiet.Get(p.Email); quiet {
		return keys.Grant{}, false
	}
	type result struct {
		g  keys.Grant
		ok bool
	}
	v, _, _ := a.group.Do(p.Email, func() (any, error) {
		// Detached from the request, bounded: the shared call must not die with whichever request started it.
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.o.Wait+30*time.Second)
		defer cancel()
		g, ok, why := a.grant(cctx, bearer, p, tokens)
		if !ok {
			a.quiet.Set(p.Email, why)
		}
		return result{g, ok}, nil
	})
	r := v.(result)
	return r.g, r.ok
}

// Reason is the tree's last answer for the person while they are not asked again (declined or no_offer); "" when there is none (never asked, an error, a project that did not arrive, or the quiet time is over).
func (a *LLMAutoProject) Reason(email string) string {
	if a == nil {
		return ""
	}
	why, _ := a.quiet.Get(email)
	return why
}

// grant asks the tree; why is its answer when it gave nothing (declined, no_offer), "" otherwise.
func (a *LLMAutoProject) grant(ctx context.Context, bearer string, p keys.Person, tokens []string) (keys.Grant, bool, string) {
	var ans autoProjectAnswer
	status, err := httpx.Do(ctx, a.o.HTTP, httpx.Request{
		Method: http.MethodPost,
		URL:    a.o.URL + autoProjectPath,
		Header: http.Header{"Authorization": {"Bearer " + bearer}, "Accept": {"application/json"}},
	}, &ans)
	if err != nil {
		// The status and the tree's error text, never the token.
		var se *httpx.StatusError
		if errors.As(err, &se) {
			a.o.Log.Warnw("llm auto project: the budget tree refused", "email", p.Email, "status", status, "answer", se.Body)
		} else {
			a.o.Log.Warnw("llm auto project: the budget tree not reachable", "email", p.Email, "error", err)
		}
		return keys.Grant{}, false, ""
	}
	switch ans.Status {
	case autoProjectCreated, autoProjectExists:
	case autoProjectDeclined, autoProjectNoOffer:
		a.o.Log.Infow("llm auto project: none", "email", p.Email, "status", ans.Status)
		return keys.Grant{}, false, ans.Status
	default:
		a.o.Log.Warnw("llm auto project: unknown answer of the budget tree", "email", p.Email, "status", ans.Status)
		return keys.Grant{}, false, ""
	}
	node := ""
	if ans.Project != nil {
		node = ans.Project.ID
	}
	a.o.Log.Infow("llm auto project: the budget tree answered", "email", p.Email, "status", ans.Status, "project", node)
	g, ok := a.await(ctx, tokens)
	if !ok {
		a.o.Log.Warnw("llm auto project: the project did not arrive here in time", "email", p.Email, "project", node, "waited", a.o.Wait.String())
		return keys.Grant{}, false, ""
	}
	pool, found := a.poolOf(ctx, node, g)
	if !found {
		// Some pool of theirs arrived, not (yet) the tree's project: the person may draw from it, the default stays as the key service picks it.
		return g, true, ""
	}
	if err := a.o.Keys.SyncTeam(ctx, pool); err != nil {
		a.o.Log.Warnw("llm auto project: team not brought in step now (the budget sync will)", "email", p.Email, "llm_project", pool.Slug, "error", err)
	}
	if set, err := a.o.Keys.EnsureDefaultProject(ctx, p, g, pool.Slug); err != nil {
		a.o.Log.Warnw("llm auto project: default project not set", "email", p.Email, "llm_project", pool.Slug, "error", err)
	} else if set {
		a.o.Log.Infow("llm auto project: default project set", "email", p.Email, "llm_project", pool.Slug)
	}
	return g, true, ""
}

// await reads the person's grant until it has a pool, at most Wait.
func (a *LLMAutoProject) await(ctx context.Context, tokens []string) (keys.Grant, bool) {
	deadline := time.Now().Add(a.o.Wait)
	for {
		g, status, _ := a.o.Quota.GrantFor(ctx, tokens)
		if status == 0 && len(g.Pools) > 0 {
			return g, true
		}
		if time.Now().Add(a.o.Poll).After(deadline) {
			return keys.Grant{}, false
		}
		select {
		case <-ctx.Done():
			return keys.Grant{}, false
		case <-time.After(a.o.Poll):
		}
	}
}

// poolOf is the pool of the tree's node among the person's grant.
func (a *LLMAutoProject) poolOf(ctx context.Context, node string, g keys.Grant) (keys.Pool, bool) {
	if node == "" {
		return keys.Pool{}, false
	}
	lp, found, err := a.o.Quota.Projects.LLMPoolOfNode(ctx, node)
	if err != nil || !found {
		return keys.Pool{}, false
	}
	pool := a.o.Quota.toPools([]workspace.LLMPool{lp})[0]
	for _, have := range g.Pools {
		if have.Slug == pool.Slug {
			return have, true
		}
	}
	return keys.Pool{}, false
}
