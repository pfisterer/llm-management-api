package webserver

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pfisterer/cloud-self-service-golib/authn"
	"github.com/pfisterer/cloud-self-service-golib/ginweb"
	"github.com/pfisterer/cloud-self-service-golib/msg"
	"github.com/pfisterer/llm-management-api/internal/access"
	"github.com/pfisterer/llm-management-api/internal/cluster/gpu"
	"github.com/pfisterer/llm-management-api/internal/cluster/usage"
	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
	"github.com/pfisterer/llm-management-api/internal/llm/keys"
	"go.uber.org/zap"
)

// GPUHubOptions wires the listener JupyterHub asks for a person's GPU access.
type GPUHubOptions struct {
	Access *access.Service
	Token  string
	// Workspace usage: the daily home sizes arrive here (POST /workspaces/homes). nil = route off.
	Usage   usage.Store
	Project usage.ProjectOf
	// Projects: what the hub offers at start (access answer) and checks before a start (spawn-check). nil = projects off.
	Workspaces *workspace.Service
	// SelfServiceURL is where people get a project; passed on to the hub for those without one.
	SelfServiceURL string
	// Workspace keys (POST /gpu/hub/workspace-key): the LLM key a server gets for its project. Keys nil = route off.
	Keys      *keys.Service
	Quota     LLMQuota
	MasterKey string
	Gateway   string // LiteLLM inference gateway inside the cluster, asked for the key's models
	APIURL    string // the LLM API as people reach it, e.g. https://api.llm.services.dhbw.cloud/v1
	// Limits gives the longest prompt and answer per model name (ModelAliases.Limits), for VS Code's maxInputTokens and the agents' configuration in the workspace. nil or unreadable = the answer carries none and the hub uses its defaults.
	Limits interface {
		Limits(ctx context.Context) (map[string]ModelLimit, error)
	}
	// GPU kernels (/gpu/kernels): the notebook servers of "CPU + GPU-Kernel" ask here for their kernel pods, with their own hub token instead of the shared one. nil = routes off.
	Kernels *gpu.Service
	// GroupDirsRemove lets the plan of the group folders (POST /workspaces/group-dirs) answer "remove" for the folders of removed groups; off, it answers "would-remove" and the job only logs them (WORKSPACE_GROUP_DIRS_REMOVE, default off, so the first rollout shows what would go, folders of groups removed before included).
	GroupDirsRemove bool
	// API is the main API, whose batch-job routes (and start options) a workspace reaches here under /v1 with its own hub token instead of a personal API token (workspaceCaller); nil or without Kernels = off.
	API *Server
	Log *zap.SugaredLogger
}

// HubProject is a project as the hub needs it for its profile list.
type HubProject struct {
	Slug     string   `json:"slug"`
	Name     string   `json:"name"`
	Profiles []string `json:"profiles"`
	// ProjectImage is what the project's servers run in every profile (its environment); ImageDerived = built on a base (JupyterLab, VS Code, GPU kernel), else it runs as it is, without "CPU + GPU-Kernel"; ImageLabel names it in the start form.
	ProjectImage string `json:"project_image,omitempty"`
	ImageDerived bool   `json:"image_derived"`
	ImageLabel   string `json:"image_label,omitempty"`
	// SplitNeedsBase: the project allows "CPU + GPU-Kernel", but its environment is not built on one of our bases, so the start does not offer it and says how to get it.
	SplitNeedsBase bool `json:"split_needs_base,omitempty"`
	// DefaultLLMProject is the project's setting for its workspaces' LLM (default_llm_project: empty = automatic, "none", or a slug). LLMDefault is what a start of the caller without a choice gets: a slug or "none"; LLMDefaultSource why (preset, project, fallback, none), LLMDefaultUnavailable: the set LLM project is none of the caller's, so the start has no LLM. Only in the start options.
	DefaultLLMProject     string `json:"default_llm_project,omitempty"`
	LLMDefault            string `json:"llm_default,omitempty" example:"none"`
	LLMDefaultSource      string `json:"llm_default_source,omitempty" enums:"preset,project,fallback,none"`
	LLMDefaultUnavailable bool   `json:"llm_default_unavailable,omitempty"`
	// StorageGB is the size of the project's volume (PVC ws-<slug>) the hub creates and grows; 0 = no volume.
	StorageGB int `json:"storage_gb"`
	// StorageBackend is where the project's files are: juicefs (the volume ws-<slug>, the hub mounts its folders) or smb (the fileserver: the hub asks for a session before the start, POST /gpu/hub/storage-session, and mounts its claims).
	StorageBackend string `json:"storage_backend" enums:"juicefs,smb"`
	// GPUClasses the project may use, for the choice at the start (only offered with more than one).
	GPUClasses []HubGPUClass `json:"gpu_classes"`
	// Areas are the folders of the project's volume the person's pods mount below ~/dhbw (workspace.AreasFor): the shared folder and the person's groups; empty without storage. The hub mounts them, the GPU kernel pods take the server's mounts, jobs and files pods get the same.
	Areas []workspace.Area `json:"areas"`
	// EndsAt and DeleteAt: the project's last day and the day its files are deleted, for the warning in the start form; nil = none.
	EndsAt   *time.Time `json:"ends_at,omitempty"`
	DeleteAt *time.Time `json:"delete_at,omitempty"`
	// ImagePending: the environment is built from Git and has no finished image yet; starts are refused until it has. ImageBuild is the build's state (building, failed with its message), when there is one.
	ImagePending bool                  `json:"image_pending,omitempty"`
	ImageBuild   *workspace.ImageBuild `json:"image_build,omitempty"`
	// MaterialGitURL and MaterialGitRef are the project's course material, which the hub checks out into ~/projects/<repo> (empty ref = default branch); empty = none.
	MaterialGitURL string `json:"material_git_url,omitempty"`
	MaterialGitRef string `json:"material_git_ref,omitempty"`
	// ImageArchs are the architectures the environment runs on (amd64, arm64): the hub keeps servers on nodes of these.
	ImageArchs []string `json:"image_archs"`
	// PullSecret and GitSecret are the project's secrets for private images and repositories (credentials); empty = none.
	PullSecret string `json:"pull_secret,omitempty"`
	GitSecret  string `json:"git_secret,omitempty"`
	// Release is what the project's servers (per profile) and GPU kernels enforce, in seconds: the hub sets the servers' idle times and upper bound, the bases' extension dhbw_gpu culls by them.
	Release workspace.EffectiveRelease `json:"release"`
	// ScratchGB is the local storage in GB the project's servers and GPU kernels may write outside the home (workspace.ScratchGB: the budget's or the default): the hub sets it as the notebook container's ephemeral-storage limit, the start page shows it.
	ScratchGB int `json:"scratch_gb" example:"1"`
}

// HubLLMProject is a project with LLM tokens, as the start form offers it.
type HubLLMProject struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// llmProjects are the pools of the person's grant that have tokens, in the grant's order; none when the grant cannot be read.
func llmProjects(ctx context.Context, q LLMQuota, tokens []string) []HubLLMProject {
	out := []HubLLMProject{}
	g, status, _ := q.GrantFor(ctx, tokens)
	if status != 0 {
		return out
	}
	for _, p := range g.Pools {
		if p.MTokens > 0 {
			out = append(out, HubLLMProject{Slug: p.Slug, Name: p.Name})
		}
	}
	return out
}

// LLM sources: why a workspace key draws from where it does.
const (
	LLMChosen   = "chosen"   // chosen at the start
	LLMPreset   = "preset"   // the project's setting default_llm_project
	LLMOwn      = "project"  // the project's own LLM tokens
	LLMFallback = "fallback" // nothing set, the project has no tokens: the person's first LLM project
	LLMNone     = "none"     // the person has no LLM project at all
)

// LLMPick is whose tokens a workspace key draws from: Project "" = no key; Source says why (LLMChosen …); Unavailable: the project's setting names an LLM project the person may not draw from, so there is no key (never another project instead).
type LLMPick struct {
	Project     string
	Source      string
	Unavailable bool
}

// llmProjectFor is the project whose tokens a workspace key draws from, in this order: the choice at the start (a slug, or gpu.NoLLM), the project's setting (preset: a slug, or workspace.NoLLM), the workspace project itself when it has LLM tokens, the person's first LLM project. A chosen project that is no LLM project of theirs gives false.
func llmProjectFor(llm []HubLLMProject, chosen, project, preset string) (LLMPick, bool) {
	has := func(slug string) bool {
		return slices.ContainsFunc(llm, func(p HubLLMProject) bool { return p.Slug == slug })
	}
	switch {
	case chosen == gpu.NoLLM:
		return LLMPick{Source: LLMChosen}, true
	case chosen != "":
		return LLMPick{Project: chosen, Source: LLMChosen}, has(chosen)
	case preset == workspace.NoLLM:
		return LLMPick{Source: LLMPreset}, true
	case preset != "":
		if has(preset) {
			return LLMPick{Project: preset, Source: LLMPreset}, true
		}
		return LLMPick{Source: LLMPreset, Unavailable: true}, true
	case has(project):
		return LLMPick{Project: project, Source: LLMOwn}, true
	case len(llm) > 0:
		return LLMPick{Project: llm[0].Slug, Source: LLMFallback}, true
	}
	return LLMPick{Source: LLMNone}, true
}

// HubGPUClass is a GPU class in the start form: its name, and whether it has GPUs right now.
type HubGPUClass struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Available bool   `json:"available"`
	// Hardware says what a GPU of the class is (e.g. "L4-3Q · 3 GB"), shown dimmed next to the name.
	Hardware string `json:"hardware,omitempty"`
}

// GPUHubAccessResponse is the access decision for one person, for JupyterHub: whether they may log in (a project, or admin), and how many GPUs they may use at the same time (the most any of their projects allows per person).
type GPUHubAccessResponse struct {
	Allowed  bool         `json:"allowed"`
	MaxGPUs  int          `json:"max_gpus"`
	Admin    bool         `json:"admin"`
	Projects []HubProject `json:"projects"`
	// LLMProjects are the person's projects with LLM tokens: the choice at the start of whose tokens the server's key draws from (VS Code's chat, the agents, OPENAI_API_KEY), next to gpu.NoLLM; empty = no LLM in the workspaces, the choice is not offered.
	LLMProjects []HubLLMProject `json:"llm_projects"`
	// GetProjectURL is where somebody without a project gets one (self-service start page); set when not allowed.
	GetProjectURL string `json:"get_project_url,omitempty"`
}

// hubProjects is how a start sees the person's projects: what the hub offers and the self-service UI's start page (GET /v1/gpu/start-options).
func hubProjects(ctx context.Context, ws *workspace.Service, mine []workspace.Mine) []HubProject {
	classes := ws.GPUClasses(ctx)
	out := []HubProject{}
	for _, m := range mine {
		hubClasses := []HubGPUClass{}
		archs := ws.EffectiveArchs(m.Project)
		for _, id := range m.GPUClasses {
			hc := HubGPUClass{ID: id, Name: id, Available: classes == nil}
			fits := true
			for _, cl := range classes {
				if cl.ID == id {
					hc.Name, hc.Available, hc.Hardware = cl.Name, cl.GPUs > 0, cl.Hardware
					// A class whose nodes the environment has no image for (an amd64 image, GB10 nodes) is not offered.
					fits = len(cl.Archs) == 0 || slices.ContainsFunc(cl.Archs, func(a string) bool { return slices.Contains(archs, a) })
				}
			}
			if fits {
				hubClasses = append(hubClasses, hc)
			}
		}
		pull, git := "", ""
		if ws.HasCredentials(ctx, m.Slug) {
			git = workspace.GitSecretName(m.Slug)
		}
		// Also without credentials for a build from a private repository: the secret then carries the private project's pull robot.
		if ws.NeedsPullSecret(ctx, m.Project) {
			pull = workspace.PullSecretName(m.Slug)
		}
		out = append(out, HubProject{PullSecret: pull, GitSecret: git, GPUClasses: hubClasses, Slug: m.Slug, Name: m.Name, Profiles: offeredProfiles(m), ProjectImage: ws.EffectiveImage(m.Project), ImageDerived: m.Derived(), SplitNeedsBase: splitNeedsBase(m), ImageLabel: ws.ImageLabel(m.Project), StorageGB: m.StorageGB, StorageBackend: m.Backend(), Areas: m.Areas, EndsAt: m.EndsAt, DeleteAt: m.DeleteAt, ImagePending: m.ImagePending(), ImageBuild: m.ImageBuild, MaterialGitURL: m.MaterialGitURL, MaterialGitRef: m.MaterialGitRef, ImageArchs: archs, Release: m.ReleaseEffective, ScratchGB: m.ScratchEffectiveGB})
	}
	return out
}

// splitNeedsBase: the project would offer "CPU + GPU kernel", were its environment built on one of our bases.
func splitNeedsBase(m workspace.Mine) bool {
	return !m.Derived() && slices.Contains(m.Profiles, workspace.SplitProfile)
}

// offeredProfiles are the profiles a project's start offers: "CPU + GPU kernel" needs an environment built on one of our bases (Derived), as the start checks, so a project with a free image is not offered it.
func offeredProfiles(m workspace.Mine) []string {
	if m.Derived() {
		return m.Profiles
	}
	return slices.DeleteFunc(slices.Clone(m.Profiles), func(p string) bool { return p == workspace.SplitProfile })
}

// GPUHubRouter serves GET /gpu/hub/access?user=<email> for JupyterHub in the
// GPU cluster. Its own listener, reached only through the WireGuard link (a
// Service with the link address as external IP), and a shared bearer token.
func GPUHubRouter(o GPUHubOptions, devMode bool) *gin.Engine {
	if !devMode {
		gin.SetMode(gin.ReleaseMode)
	}
	r := gin.New()
	// The workspace routes and the GPU kernels answer people (the command dhbw-cloud and JupyterLab in a workspace) in their language; JupyterHub's own endpoints answer in German (abortMachine), as JupyterHub sends no Accept-Language.
	r.Use(gin.Recovery(), ginweb.Language())
	r.GET("/health", func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"status": "ok"}) })
	r.GET("/gpu/hub/access", func(c *gin.Context) {
		if !hubToken(c, o.Token) {
			return
		}
		email := strings.ToLower(strings.TrimSpace(c.Query("user")))
		if email == "" {
			abortMachine(c, http.StatusBadRequest, "invalid", "user fehlt.")
			return
		}
		who := o.Access.Who(c.Request.Context(), email)
		resp := GPUHubAccessResponse{Admin: who.Role.AtLeast(access.RoleAdmin), Projects: []HubProject{}}
		if o.Workspaces != nil {
			mine, err := o.Workspaces.ForPerson(c.Request.Context(), who.Tokens, "", false)
			if err != nil {
				o.Log.Errorw("gpu hub projects failed", "email", email, "error", err)
				abortMachine(c, http.StatusInternalServerError, "internal", "Projekte konnten nicht gelesen werden.")
				return
			}
			resp.Projects = hubProjects(c.Request.Context(), o.Workspaces, mine)
			for _, m := range mine {
				resp.MaxGPUs = max(resp.MaxGPUs, m.Limits.GPUsPerPerson)
			}
		}
		resp.LLMProjects = []HubLLMProject{}
		if o.Quota.Projects != nil {
			resp.LLMProjects = llmProjects(c.Request.Context(), o.Quota, who.Tokens)
		}
		resp.Allowed = len(resp.Projects) > 0 || resp.Admin
		if !resp.Allowed {
			resp.GetProjectURL = o.SelfServiceURL
		}
		c.JSON(http.StatusOK, resp)
	})
	if o.Workspaces != nil {
		// Before every start: may the person start this profile in this project now? A refusal is 200 with allowed=false and the reason JupyterHub shows.
		r.POST("/gpu/hub/spawn-check", func(c *gin.Context) {
			if !hubToken(c, o.Token) {
				return
			}
			var req workspace.StartRequest
			if err := c.ShouldBindJSON(&req); err != nil || req.Person == "" {
				abortMachine(c, http.StatusBadRequest, "invalid", "user, project und profile fehlen.")
				return
			}
			req.Person = strings.ToLower(strings.TrimSpace(req.Person))
			err := o.Workspaces.CheckStart(c.Request.Context(), o.Access.Who(c.Request.Context(), req.Person).Tokens, req)
			var refusal *workspace.Refusal
			switch {
			case err == nil:
				c.JSON(http.StatusOK, gin.H{"allowed": true})
			case errors.As(err, &refusal):
				// JupyterHub shows the reason at the start, in German as before.
				c.JSON(http.StatusOK, gin.H{"allowed": false, "reason": refusal.Reason.String()})
			default:
				o.Log.Errorw("spawn check failed", "user", req.Person, "error", err)
				abortMachine(c, http.StatusInternalServerError, "internal", "Start konnte nicht geprüft werden.")
			}
		})
	}
	if o.Kernels != nil {
		kernelRoutes(r, o)
		if o.API != nil {
			o.API.workspaceRoutes(r.Group("/v1", ginweb.DisableCaching(), workspaceCaller(o)))
		}
	}
	if o.Usage != nil && o.Project != nil {
		// The output of `juicefs quota list` from the hourly CronJob workspace-storage-usage (tasks/juicefs.yaml), as text: parsing stays here, the job stays a one-liner. Booked as the day's home sizes (the largest of the day counts) and kept for the admins' storage view.
		r.POST("/workspaces/homes", func(c *gin.Context) {
			if !hubToken(c, o.Token) {
				return
			}
			raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 4<<20))
			if err != nil {
				abortMachine(c, http.StatusBadRequest, "invalid", "Body nicht lesbar.")
				return
			}
			used, err := usage.ParseQuotaList(string(raw))
			if err != nil {
				abortMachine(c, http.StatusBadRequest, "invalid", err.Error())
				return
			}
			if o.Workspaces != nil {
				if dirs, ok := workspace.ParseQuotaTable(string(raw)); ok {
					if err := o.Workspaces.SetStorageDirs(c.Request.Context(), dirs); err != nil {
						o.Log.Warnw("storage report not saved", "error", err)
					}
				}
			}
			rows, err := usage.HomeRows(c.Request.Context(), o.Usage, used, o.Project, time.Now())
			if err == nil {
				err = o.Usage.Add(c.Request.Context(), rows)
			}
			if err != nil {
				o.Log.Errorw("home usage failed", "error", err)
				abortMachine(c, http.StatusInternalServerError, "internal", "Speichern fehlgeschlagen.")
				return
			}
			c.JSON(http.StatusOK, gin.H{"homes": len(rows)})
		})
		// The storage limits inside the projects' volumes (workspace quotas.go): the CronJob workspace-storage-quotas (tasks/juicefs.yaml) sends `juicefs quota list` and gets the steps back, one per line ("set <path> <GiB>", "delete <path>"), which it checks against the managed paths and carries out. The homes are the projects' members and the people who used them in the last year.
		if o.Workspaces != nil {
			r.POST("/workspaces/quota-plan", func(c *gin.Context) {
				if !hubToken(c, o.Token) {
					return
				}
				raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 4<<20))
				if err != nil {
					abortMachine(c, http.StatusBadRequest, "invalid", "Body nicht lesbar.")
					return
				}
				current, ok := workspace.ParseQuotaTable(string(raw))
				if !ok {
					abortMachine(c, http.StatusBadRequest, "invalid", "Keine Tabelle von juicefs quota list.")
					return
				}
				ctx := c.Request.Context()
				now := time.Now()
				rows, err := o.Usage.Range(ctx, now.AddDate(-1, 0, 0), now)
				if err != nil {
					abortMachine(c, http.StatusInternalServerError, "internal", "Nutzung nicht lesbar.")
					return
				}
				used := map[string][]string{}
				for _, r := range rows {
					if strings.Contains(r.Person, "@") {
						used[r.Project] = append(used[r.Project], r.Person)
					}
				}
				plan, err := o.Workspaces.QuotaPlanFor(ctx, current, used, func(ctx context.Context, email string) workspace.Home {
					tokens := []string{"user:" + email}
					if o.Access != nil {
						tokens = o.Access.Who(ctx, email).Tokens
					}
					return workspace.Home{Dir: gpu.HubUserSlug(email), Tokens: tokens}
				})
				if err != nil {
					o.Log.Errorw("quota plan failed", "error", err)
					abortMachine(c, http.StatusInternalServerError, "internal", "Plan nicht berechenbar.")
					return
				}
				c.String(http.StatusOK, strings.Join(plan, "\n")+"\n")
			})
			// The group folders of the projects' volumes (workspace group_dirs.go): the hourly CronJob workspace-group-dirs (tasks/juicefs.yaml) sends what it found below ws-*/groups/ with sizes (`du -sk`), and gets back the folders of groups their project no longer has ("remove <path>", or "would-remove <path>" while GroupDirsRemove is off). An empty answer when nothing is to go; a 500 when the projects cannot be read, on which the job removes nothing.
			r.POST("/workspaces/group-dirs", func(c *gin.Context) {
				if !hubToken(c, o.Token) {
					return
				}
				raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 4<<20))
				if err != nil {
					abortMachine(c, http.StatusBadRequest, "invalid", "Body nicht lesbar.")
					return
				}
				plan, err := o.Workspaces.GroupDirPlanFor(c.Request.Context(), workspace.ParseGroupDirs(string(raw)), o.GroupDirsRemove)
				if err != nil {
					o.Log.Errorw("group folder plan failed", "error", err)
					abortMachine(c, http.StatusInternalServerError, "internal", "Plan nicht berechenbar.")
					return
				}
				for _, step := range plan {
					o.Log.Infow("group folder", "step", step)
				}
				if len(plan) == 0 {
					c.String(http.StatusOK, "")
					return
				}
				c.String(http.StatusOK, strings.Join(plan, "\n")+"\n")
			})
		}
	}
	if o.Workspaces != nil && o.Kernels != nil && o.Kernels.Fileserver() {
		fileserverHubRoutes(r, o)
	}
	if o.Keys != nil {
		// Before a start: the LLM key of the person's workspaces in the project (keys.WorkspaceKey), with the API address and the models it may use, for VS Code's chat and OPENAI_API_KEY. The key draws from the LLM project chosen at the start, else from the project's setting default_llm_project, else from the workspace project's own LLM tokens, else from the person's first LLM project (llmProjectFor), and only for members. A person who is no member gets 403; a start without LLM (chosen or set for the project), a set LLM project the person may not draw from (or a person the LLM does not know yet) gets 200 with an empty key and the reason: the server starts without, and the hub removes a provider "DHBW" left in VS Code's settings. Only that answer means "definitely no key": anything that could not be found out (LiteLLM, projects not readable) is an error status, on which the hub keeps the settings as they are.
		r.POST("/gpu/hub/workspace-key", func(c *gin.Context) {
			if !hubToken(c, o.Token) {
				return
			}
			var req WorkspaceKeyRequest
			if err := c.ShouldBindJSON(&req); err != nil || req.User == "" || req.Project == "" {
				abortMachine(c, http.StatusBadRequest, "invalid", "user und project fehlen.")
				return
			}
			ctx := c.Request.Context()
			email := strings.ToLower(strings.TrimSpace(req.User))
			tokens := o.Access.Who(ctx, email).Tokens
			if o.Workspaces == nil {
				abortMachine(c, http.StatusForbidden, "forbidden", "Projekte sind nicht eingerichtet.")
				return
			}
			proj, err := o.Workspaces.Get(ctx, req.Project)
			if err != nil && !errors.Is(err, workspace.ErrNotFound) {
				o.Log.Errorw("workspace key: project not read", "project", req.Project, "error", err)
				abortMachine(c, http.StatusInternalServerError, "internal", "Projekt nicht lesbar.")
				return
			}
			if err != nil || proj.RoleOf(tokens) == "" {
				abortMachine(c, http.StatusForbidden, "forbidden", "Kein Mitglied des Projekts.")
				return
			}
			got, fail := keySource{Keys: o.Keys, Quota: o.Quota, MasterKey: o.MasterKey}.workspaceKey(ctx, email, req.Subject, tokens, proj, req.LLMProject)
			if fail != nil {
				o.Log.Errorw("workspace key failed", "user", email, "project", req.Project, "error", fail.err)
				abortMachine(c, fail.status, fail.code, fail.text.String())
				return
			}
			if got.Key == "" {
				c.JSON(http.StatusOK, got)
				return
			}
			key, target := got.Key, got.LLMProject
			models, err := keys.ModelsOf(ctx, o.Gateway, key)
			if err != nil {
				o.Log.Warnw("workspace key: models not listed", "project", req.Project, "error", err)
			}
			resp := WorkspaceKeyResponse{Key: key, BaseURL: o.APIURL, Models: models, LLMProject: target}
			if o.Limits != nil {
				if all, err := o.Limits.Limits(ctx); err != nil {
					o.Log.Warnw("workspace key: model limits not readable", "error", err)
				} else {
					for _, m := range models {
						if l, ok := all[m]; ok {
							if resp.Limits == nil {
								resp.Limits = map[string]ModelLimit{}
							}
							resp.Limits[m] = l
						}
					}
				}
			}
			if slices.Contains(models, DefaultWorkspaceModel) {
				resp.DefaultModel = DefaultWorkspaceModel
			}
			c.JSON(http.StatusOK, resp)
		})
	}
	if o.Workspaces != nil {
		// INFO memory of the Valkey with the JuiceFS metadata, from the same CronJob: for the admins' storage view.
		r.POST("/workspaces/valkey", func(c *gin.Context) {
			if !hubToken(c, o.Token) {
				return
			}
			raw, err := io.ReadAll(io.LimitReader(c.Request.Body, 1<<20))
			if err != nil {
				abortMachine(c, http.StatusBadRequest, "invalid", "Body nicht lesbar.")
				return
			}
			m, ok := workspace.ParseValkeyInfo(string(raw))
			if !ok {
				abortMachine(c, http.StatusBadRequest, "invalid", "Keine Ausgabe von INFO memory.")
				return
			}
			if err := o.Workspaces.SetValkeyMemory(c.Request.Context(), m); err != nil {
				o.Log.Warnw("valkey report not saved", "error", err)
			}
			c.JSON(http.StatusOK, gin.H{"used_bytes": m.UsedBytes})
		})
	}
	return r
}

// DefaultWorkspaceModel is the model VS Code's chat starts with, when the key may use it.
const DefaultWorkspaceModel = "code"

// WorkspaceKeyRequest asks for the workspace key of a person in a project. Subject is the Keycloak sub from the hub's login (auth state); without it the person is looked up by e-mail.
type WorkspaceKeyRequest struct {
	User    string `json:"user"`
	Subject string `json:"sub"`
	Project string `json:"project"`
	// LLMProject is the project whose LLM tokens the key draws from, as chosen at the start: a slug, "none" (gpu.NoLLM: no key), or empty = as the project sets it (default_llm_project), else the project itself when it has LLM tokens, else the person's first LLM project.
	LLMProject string `json:"llm_project"`
}

// WorkspaceKeyResponse is the key with where and what it may ask; Key empty with a Reason when there is none.
type WorkspaceKeyResponse struct {
	Key     string `json:"key,omitempty"`
	BaseURL string `json:"base_url,omitempty"`
	// LLMProject is the project the key draws from.
	LLMProject   string   `json:"llm_project,omitempty"`
	Models       []string `json:"models,omitempty"`
	DefaultModel string   `json:"default_model,omitempty"`
	// Limits per model of Models, where its deployments declare them; a model without one is missing.
	Limits map[string]ModelLimit `json:"limits,omitempty"`
	Reason string                `json:"reason,omitempty"`
}

// workspaceCaller authenticates a workspace for the main API's routes on this listener (the command dhbw-cloud in a server, without a personal token): the server pod at the request's source address with its own hub token (JUPYTERHUB_API_TOKEN, header "Authorization: token …"), as for GPU kernels but of any profile (gpu.ServerCaller). The caller is the server's person with their role-provider tokens, so a project's rights are theirs; the platform roles are not: never admin or fleet admin, no acting on behalf, whatever the person is otherwise. Only what workspaceRoutes registers is reachable this way.
func workspaceCaller(o GPUHubOptions) gin.HandlerFunc {
	return func(c *gin.Context) {
		ip, _, err := net.SplitHostPort(c.Request.RemoteAddr)
		token, ok := strings.CutPrefix(c.GetHeader("Authorization"), "token ")
		if err != nil || !ok || strings.TrimSpace(token) == "" {
			abort(c, http.StatusUnauthorized, "unauthenticated", msg.T("Nur aus dem eigenen Workspace mit seinem Hub-Token (JUPYTERHUB_API_TOKEN).", "Only from your own workspace with its hub token (JUPYTERHUB_API_TOKEN)."))
			return
		}
		owner, err := o.Kernels.ServerCaller(c.Request.Context(), ip, strings.TrimSpace(token))
		switch {
		case errors.Is(err, gpu.ErrNoKernelOwner):
			abort(c, http.StatusUnauthorized, "unauthenticated", msg.T("Nur aus dem eigenen laufenden Workspace mit seinem Hub-Token; außerhalb ein API-Token (aiaas_…) nutzen.", "Only from your own running workspace with its hub token; outside of it use an API token (aiaas_…)."))
			return
		case err != nil:
			o.Log.Errorw("workspace caller", "ip", ip, "error", err)
			abort(c, http.StatusBadGateway, "unavailable", msg.T("Der Workspace konnte nicht geprüft werden.", "The workspace could not be checked."))
			return
		}
		email := strings.ToLower(strings.TrimSpace(owner.Person))
		who := o.Access.Who(c.Request.Context(), email)
		who.Role = access.RoleUser
		if authn.IsWrite(c.Request.Method) {
			o.Log.Infow("workspace request", "user", email, "pod", owner.Pod, "method", c.Request.Method, "path", c.Request.URL.Path)
		}
		c.Set(callerKey, Caller{Identity: Identity{Email: email, ViaWorkspace: true}, Person: who})
		c.Next()
	}
}

func hubToken(c *gin.Context, token string) bool {
	if !authn.BearerIs(c.GetHeader("Authorization"), token) {
		abortMachine(c, http.StatusUnauthorized, "unauthenticated", "Token fehlt oder ist falsch.")
		return false
	}
	return true
}
