// Package webserver exposes the HTTP API.
package webserver

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pfisterer/cloud-self-service-golib/authn"
	"github.com/pfisterer/cloud-self-service-golib/ginweb"
	"github.com/pfisterer/llm-management-api/internal/access"
	"github.com/pfisterer/llm-management-api/internal/cluster/gpu"
	"github.com/pfisterer/llm-management-api/internal/cluster/usage"
	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
	"github.com/pfisterer/llm-management-api/internal/llm/fleet"
	"github.com/pfisterer/llm-management-api/internal/llm/keys"
	"go.uber.org/zap"
	"golang.org/x/time/rate"
)

// TokenVerifier is the part of oidcauth.Verifier the middleware needs.
type TokenVerifier interface {
	Verify(ctx context.Context, raw string) (*authn.Claims, error)
}

// Options wires the server's dependencies.
type Options struct {
	DevMode bool
	// DevAuthUser is who a request without a bearer is in development mode.
	DevAuthUser string
	Version     string
	SwaggerJSON string
	ChatURL     string
	APIURL      string
	AdminUIURL  string
	Verifier    TokenVerifier // nil only in development mode
	// Probes serve /healthz and /readyz; nil = both without checks.
	Probes *ginweb.Health
	Access *access.Service
	Keys   *keys.Service
	// Quota decides a person's LLM pools and their limits, from the tree's projects and the configured defaults.
	Quota LLMQuota
	// MasterKey derives the workspace keys a batch job gets (keys.WorkspaceKey); empty = jobs without LLM key.
	MasterKey string
	// Gateway is LiteLLM's inference gateway inside the cluster, asked which models a job's key may use (for Claude Code's ANTHROPIC_* variables); empty = no such variables.
	Gateway string
	// TreeToken lets the budget tree (resource-management-api) manage its projects under /v1/tree; empty = off.
	TreeToken string
	// Profiles are the usage profiles of the LLM gateway (GET /v1/usage-profiles, with the tree's token); nil = off.
	Profiles ProfileReport
	// OnTreeChange runs after the tree created, changed or removed a project (the budget sync's nudge); nil = nothing.
	OnTreeChange func()
	Fleet        *fleet.Service
	Health       fleet.HealthSource
	Material     fleet.Material
	// Aliases shows the models behind the aliases (/v1/models/aliases); nil = no such route.
	Aliases *ModelAliases
	// GPU part; nil when disabled (no /v1/gpu routes).
	GPU *gpu.Service
	// Workspace usage (docs/bauplan.md, Stufe 4); nil without the GPU part.
	Usage usage.Store
	// Workspace projects; nil without the GPU part.
	Workspaces *workspace.Service
	// Tokens are the personal API tokens (aiaas_…) for scripts, CI and notebooks; a nil Service = none.
	Tokens TokenOptions
	// Apps are the server-side applications that fetch their LLM key with their own token (POST /v1/apps/{app}/key, APP_KEYS), or a person's key (POST /v1/apps/{app}/user-key, apps with user_keys, needs Access and Quota.Projects too); none = routes off. Needs Keys, MasterKey and Workspaces as well.
	Apps map[string]AppConfig
	// AppVerifiers check the ID tokens of the apps with oidc_client_id, one per app, each with the app's client as audience; an app with oidc_client_id and no verifier gets no person's key (503).
	AppVerifiers map[string]TokenVerifier
	// AutoProject gets a person without any LLM pool their personal LLM project when they create an API key or an app fetches their key (LLMAutoProject); nil = off.
	AutoProject *LLMAutoProject
	// ProjectWebhookSecret is the bearer token of the budget tree's "project changed" webhook (POST /v1/hooks/project-changed); empty, or OnProjectChanged nil, = route off.
	ProjectWebhookSecret string
	// OnProjectChanged runs in the background for every call of the webhook: the budget sync of the project's team and a pass (BudgetSync.ProjectChanged).
	OnProjectChanged func(node, kind string)
	Log              *zap.SugaredLogger
}

type Server struct {
	devMode  bool
	devUser  string
	version  string
	swagger  string
	chatURL  string
	apiURL   string
	adminUI  string
	verifier TokenVerifier
	access   *access.Service
	keys     *keys.Service
	quota    LLMQuota
	master   string
	gateway  string
	treeTok  string
	profiles ProfileReport
	onTree   func()
	fleet    *fleet.Service
	health   fleet.HealthSource
	material fleet.Material
	aliases  *ModelAliases
	gpu      *gpu.Service
	usage    usage.Store
	ws       *workspace.Service
	probes   *ginweb.Health
	// tokens is nil without an API token service.
	tokens       *apiTokens
	apps         map[string]AppConfig
	appVerifiers map[string]TokenVerifier
	appLim       *appLimits
	userKeyLim   *appLimits
	auto         *LLMAutoProject
	hookSecret   string
	onProject    func(node, kind string)
	hookLim      *rate.Limiter
	log          *zap.SugaredLogger
}

func New(o Options) *Server {
	var tokens *apiTokens
	if o.Tokens.Service != nil {
		tokens = &apiTokens{TokenOptions: o.Tokens}
	}
	probes := o.Probes
	if probes == nil {
		probes = &ginweb.Health{}
	}
	return &Server{probes: probes, tokens: tokens, devMode: o.DevMode, devUser: strings.ToLower(strings.TrimSpace(o.DevAuthUser)), version: o.Version, swagger: o.SwaggerJSON, chatURL: o.ChatURL, apiURL: o.APIURL, adminUI: o.AdminUIURL,
		verifier: o.Verifier, access: o.Access, keys: o.Keys, quota: o.Quota, master: o.MasterKey, gateway: o.Gateway, treeTok: o.TreeToken, profiles: o.Profiles, onTree: o.OnTreeChange,
		fleet: o.Fleet, health: o.Health, material: o.Material, aliases: o.Aliases, gpu: o.GPU, usage: o.Usage, ws: o.Workspaces, apps: o.Apps, appVerifiers: o.AppVerifiers, appLim: newAppLimits(), userKeyLim: newUserKeyLimits(),
		auto: o.AutoProject, hookSecret: o.ProjectWebhookSecret, onProject: o.OnProjectChanged, hookLim: newHookLimit(), log: o.Log}
}

// MaxRequestBodyBytes bounds a request body on the API's listener (ginweb.LimitRequestBody: 413 where the request announces more, a failed read where it does not). The largest JSON body, a project with its settings or a batch job, is a few kilobytes.
const MaxRequestBodyBytes = 1 << 20

// largeBodyRoutes may send more than MaxRequestBodyBytes and bound their bodies themselves: an upload into the home for a batch job (uploadJobFile, up to gpu.JobFileMaxBytes, Content-Length required).
var largeBodyRoutes = map[string]bool{
	http.MethodPut + " /v1/gpu/files": true,
}

// limitBody is ginweb.LimitRequestBody for every route but largeBodyRoutes.
func limitBody() gin.HandlerFunc {
	limit := ginweb.LimitRequestBody(MaxRequestBodyBytes)
	return func(c *gin.Context) {
		if largeBodyRoutes[c.Request.Method+" "+c.FullPath()] {
			c.Next()
			return
		}
		limit(c)
	}
}

// Router builds the gin engine with all routes.
func (s *Server) Router() *gin.Engine {
	if !s.devMode {
		gin.SetMode(gin.ReleaseMode)
	}
	r := gin.New()
	// Texts for people in the caller's language (Accept-Language: German by default, English on request) for every route, the refusals of the middleware below and the MCP tools included.
	// Writes from another origin are refused for every route (the self-service UI reaches this API through its BFF, same origin for the browser). The UI's origin is trusted for browsers that send no Sec-Fetch-Site, since the BFF rewrites Host on the way here.
	r.Use(ginweb.Language(), gin.Recovery(), s.requestLog(), ginweb.RejectCrossOriginWrites(ginweb.CrossOriginOptions{TrustedOrigins: originOf(s.adminUI), DevMode: s.devMode, Log: s.log}), limitBody())

	// /health stays for what still asks it (older probes, the ingress); the probes use /healthz (alive) and /readyz (ready: the checks of Probes).
	r.GET("/health", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"status": "ok"}) })
	s.probes.Mount(r)
	r.GET("/config.json", s.getConfig)
	r.GET("/swagger.json", func(c *gin.Context) { c.Data(http.StatusOK, "application/json", []byte(s.swagger)) })

	// A read-only API token may only read: every write under /v1 is refused for it, whatever the route (the credential kind is recorded by authenticate).
	v1 := r.Group("/v1", ginweb.DisableCaching(), s.withCaller, ginweb.RejectWritesForReadOnlyTokens(s.log))
	v1.GET("/me", s.getMe)

	// MCP (mcp.go): the same authentication as /v1 and the same services behind the tools; not RejectWritesForReadOnlyTokens, since every MCP call is a POST and the tool says whether it writes (mcpserve.AddTool).
	s.registerMCP(r.Group("/mcp", ginweb.DisableCaching(), s.withCaller))

	// Personal API tokens for this management API — not the LLM keys below, which are for the OpenAI-compatible API.
	if s.tokens != nil {
		v1.GET("/tokens", s.listAPITokens)
		v1.POST("/tokens", s.createAPIToken)
		v1.DELETE("/tokens/:id", s.deleteAPIToken)
	}

	// No role needed: the caller's projects with LLM tokens decide (personAndGrant).
	v1.GET("/usage", s.getUsage)
	v1.GET("/keys", s.listKeys)
	v1.POST("/keys", s.createKey)
	v1.PUT("/keys/default-project", s.setDefaultProject)
	v1.DELETE("/keys/:id", s.deleteKey)
	if s.aliases != nil {
		v1.GET("/models/aliases", s.getModelAliases)
		// The names the caller can use, with the models, their descriptions and their configuration per device class.
		v1.GET("/models/usable", s.getUsableModels)
		if s.aliases.descs != nil {
			d := v1.Group("/models/descriptions", require(access.RoleAdmin))
			d.GET("", s.getModelDescriptions)
			d.PUT("", s.putModelDescription)
			d.DELETE("", s.deleteModelDescription)
		}
	}

	if s.fleet != nil {
		fa := v1.Group("/fleet", require(access.RoleFleetAdmin))
		fa.GET("", s.getFleet)
		fa.GET("/inventory.csv", s.getFleetCSV)
		fa.GET("/inference", s.getFleetInference)
		fa.GET("/profile", s.getFleetProfile)
		fa.GET("/package", s.getFleetPackage)
		fa.DELETE("/package", require(access.RoleAdmin), s.deleteFleetPackage)
		fa.GET("/readme", s.getFleetReadme)
		fa.PUT("/model", s.setFleetModel)
		fa.POST("/:serial/block", s.blockMachine)
		fa.POST("/:serial/unblock", s.unblockMachine)
		fa.DELETE("/:serial", s.forgetMachine)
	}

	if s.ws != nil && s.treeTok != "" {
		// The budget tree manages its projects with a token of its own, not as a person.
		t := r.Group("/v1/tree", ginweb.DisableCaching(), s.requireTreeToken)
		t.GET("/projects", s.listTreeProjects)
		t.PUT("/projects/:node", s.putTreeProject)
		t.DELETE("/projects/:node", s.deleteTreeProject)
		t.GET("/catalog", s.getTreeCatalog)
	}

	if len(s.apps) > 0 && s.keys != nil && s.master != "" && s.ws != nil {
		// Server-side applications (e.g. the Overleaf pilot) fetch their LLM key with a token of their own, not as a person (app_keys.go).
		r.POST("/v1/apps/:app/key", ginweb.DisableCaching(), s.createAppKey)
		// A person's key for an app with user_keys (app_keys.go): their own LLM tokens and limits apply.
		if s.access != nil && s.quota.Projects != nil {
			r.POST("/v1/apps/:app/user-key", ginweb.DisableCaching(), s.createAppUserKey)
		}
	}

	if s.hookSecret != "" && s.onProject != nil {
		// "Project changed" from the budget tree (project_webhook.go), with a secret of its own.
		r.POST("/v1/hooks/project-changed", ginweb.DisableCaching(), s.projectChanged)
	}

	if s.treeTok != "" {
		// Aggregates only, for the resource estimator of the budget tree, by the tree's token. Switched off (USAGE_PROFILES_ENABLED false) it answers 503, like before the first computation.
		r.GET("/v1/usage-profiles", ginweb.DisableCaching(), s.requireTreeToken, s.getUsageProfiles)
	}

	if s.gpu != nil && s.usage != nil && s.ws != nil {
		w := v1.Group("/workspaces")
		w.GET("/usage/me", s.requireWorkspace, s.getMyWorkspaceUsage)
		// Admins: everything; project managers: their project (?project=).
		w.GET("/usage", s.getWorkspaceUsage)
		// Readable for everybody signed in: the budget dialog shows its defaults also to managers of a budget without a project of their own.
		w.GET("/catalog", s.getWorkspaceCatalog)
		w.GET("/projects", s.listWorkspaceProjects)
		w.PUT("/projects/:slug", s.updateWorkspaceProject)
		// A member's own, binding choice of a group (while joining is open in the project), not a manager's act: the service checks membership and the rules. No leaving: a change is the managers'.
		w.POST("/projects/:slug/groups/:group/membership", s.joinWorkspaceGroup)
		w.POST("/projects/:slug/image/rebuild", s.rebuildProjectImage)
		w.POST("/projects/:slug/image/update", s.updateProjectImage)
		w.GET("/projects/:slug/credentials", s.listProjectCredentials)
		w.PUT("/projects/:slug/credentials", s.setProjectCredential)
		w.DELETE("/projects/:slug/credentials/:host", s.deleteProjectCredential)
		w.GET("/projects/:slug/image/log", s.getProjectImageLog)
		w.DELETE("/projects/:slug", require(access.RoleAdmin), s.deleteWorkspaceProject)
		w.PUT("/projects/:slug/storage-backend", require(access.RoleAdmin), s.setProjectStorageBackend)
		w.GET("/storage", require(access.RoleAdmin), s.getWorkspaceStorage)
		w.GET("/gpu-hours", s.getGPUHours)
	}

	if s.gpu != nil {
		// The global maintenance switch (api_maintenance.go): readable for everybody signed in, switched by admins.
		v1.GET("/maintenance", s.getMaintenance)
		v1.PUT("/maintenance", require(access.RoleAdmin), s.putMaintenance)
		v1.DELETE("/maintenance", require(access.RoleAdmin), s.deleteMaintenance)
		g := v1.Group("/gpu", s.requireWorkspace)
		g.GET("/servers", s.listServers)
		g.DELETE("/servers/:name", s.stopServer)
		g.GET("/servers/:name/progress", s.getServerProgress)
		if s.ws != nil {
			g.GET("/start-options", s.getStartOptions)
			g.POST("/servers", s.startServer)
		}
		if s.ws != nil && s.gpu.JobsEnabled() {
			s.jobRoutes(v1)
		}
	}
	if s.gpu != nil && s.gpu.FleetEnabled() {
		f := v1.Group("/gpu/fleet", require(access.RoleAdmin))
		f.GET("", s.getGPUFleet)
		f.PUT("/nodes/:name", s.putGPUNode)
		f.PUT("/pools/:id", s.putGPUPool)
		f.DELETE("/pools/:id", s.deleteGPUPool)
		// The platform's own models (docs/bauplan.md 10.16).
		m := v1.Group("/inference", require(access.RoleAdmin))
		m.GET("/models", s.getModelCatalog)
		m.PUT("/models/:key", s.putCatalogModel)
		m.DELETE("/models/:key", s.deleteCatalogModel)
		m.PUT("/tiers/:tier", s.putTierModel)
	}
	return r
}

// jobRoutes are the batch-job routes under /v1, here and on the hub listener for workspaces (workspaceRoutes).
func (s *Server) jobRoutes(v1 *gin.RouterGroup) {
	v1.POST("/gpu/jobs", s.requireWorkspace, s.submitJob)
	v1.PUT("/gpu/files", s.requireWorkspace, s.uploadJobFile)
	// Without requireWorkspace: a person removed from their only project still sees and cancels their own jobs, which run on; visibleJob and listJobs show only their own and those of projects they manage.
	j := v1.Group("/gpu/jobs")
	j.GET("", s.listJobs)
	j.DELETE("", s.deleteEndedJobs)
	j.GET("/:id", s.getJob)
	j.GET("/:id/log", s.getJobLog)
	j.GET("/:id/files", s.listJobFiles)
	j.GET("/:id/files/download", s.downloadJobFile)
	j.DELETE("/:id", s.cancelJob)
}

// workspaceRoutes are what a workspace reaches on the hub listener with its own hub token instead of a personal API token (workspaceCaller): the batch jobs and the start options (the CLI's projects), as the person and never more.
func (s *Server) workspaceRoutes(v1 *gin.RouterGroup) {
	if s.gpu == nil || s.ws == nil {
		return
	}
	v1.GET("/gpu/start-options", s.requireWorkspace, s.getStartOptions)
	if s.gpu.JobsEnabled() {
		s.jobRoutes(v1)
	}
}

// requestLog writes one line per request — without query strings, which may
// carry search terms, and never with headers or bodies.
func (s *Server) requestLog() gin.HandlerFunc {
	return func(c *gin.Context) {
		start := time.Now()
		c.Next()
		if p := c.Request.URL.Path; p == "/health" || p == "/healthz" || p == "/readyz" {
			return
		}
		fields := []any{"method", c.Request.Method, "path", c.FullPath(), "status", c.Writer.Status(), "ms", time.Since(start).Milliseconds()}
		// Which API token made the request, so a misbehaving script can be traced to its token (and revoked) — the id, never the secret.
		if cl := caller(c); cl.ViaAPIToken {
			fields = append(fields, "api_token", cl.TokenID, "user", cl.Email)
		}
		s.log.Infow("request", fields...)
	}
}

// ConfigResponse is served at /config.json (version for the UI footer).
type ConfigResponse struct {
	Name    string `json:"name" example:"llm-management-api"`
	Version string `json:"version" example:"0.1.0"`
}

func (s *Server) getConfig(c *gin.Context) {
	c.JSON(http.StatusOK, ConfigResponse{Name: "llm-management-api", Version: s.version})
}

// originOf is the scheme and host of a URL, as a one-element list; none when the URL is empty or not absolute.
func originOf(raw string) []string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil
	}
	return []string{u.Scheme + "://" + u.Host}
}
