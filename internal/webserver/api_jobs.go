package webserver

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/pfisterer/cloud-self-service-golib/msg"
	"github.com/pfisterer/cloud-self-service-golib/page"
	"github.com/pfisterer/llm-management-api/internal/access"
	"github.com/pfisterer/llm-management-api/internal/cluster/gpu"
	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
	"github.com/pfisterer/llm-management-api/internal/llm/keys"
)

// Batch jobs (docs/architektur.md "Batch-Jobs"): GPU jobs without a workspace, in the project's volume and environment. People see and cancel their own jobs, the project's managers and admins all of the project.

// SubmitJobRequest is a job to run: in a project (and GPU class, optional when it has one), a shell command or a notebook (papermill), relative to the home.
type SubmitJobRequest struct {
	Project string `json:"project" binding:"required" example:"t-7841d99e-68a2-47b7-88a5-1ab55180f4f5"`
	// Name names the job and its output folder ~/jobs/<name>; empty = its id.
	Name     string `json:"name" example:"training-1"`
	GPUClass string `json:"gpu_class" example:"general-large"`
	// Command runs in a shell (bash where the image has it) in WorkingDir; Notebook is a path in the home run with papermill, the executed copy lands next to it as <name>.<job name>.ipynb. Exactly one of them.
	Command    string `json:"command" example:"python train.py --epochs 10"`
	Notebook   string `json:"notebook" example:"projects/kurs/training.ipynb"`
	WorkingDir string `json:"working_dir" example:"projects/kurs"`
	// MaxHours is how long the job may run at the latest, which it reserves of the project's GPU hours; 0 = the project's maximum (job_max_hours).
	MaxHours float64 `json:"max_hours" example:"2"`
	// LLMProject is whose LLM tokens the job's key (OPENAI_API_KEY with OPENAI_BASE_URL) draws from, as at a workspace's start: one of the caller's projects with LLM tokens, "none" = without key, empty = as for the project's workspaces (its default_llm_project, else the project itself when it has LLM tokens, else the caller's first LLM project; none when that cannot be had).
	LLMProject string `json:"llm_project" example:"none"`
	// Preemptible lets a job yield its GPU to workspaces although the project's budget would run it guaranteed; it then counts like any preemptible job.
	Preemptible bool `json:"preemptible"`
}

// JobLogResponse is the end of a job's output: live from its pod, or what was kept when it ended.
type JobLogResponse struct {
	Log string `json:"log"`
}

// jobActor is who acts on jobs: the person (hub user name), their Keycloak sub when known (signed in as themself), their tokens for the project roles, and whether they are an admin of the service.
type jobActor struct {
	person string
	sub    string
	tokens []string
	admin  bool
}

// jobKeys makes a job's LLM key (the person's workspace key, keySource) and says where the LLM API is; nil = jobs without key.
type jobKeys struct {
	keySource
	baseURL string
	// gateway and limits: which models the key may use and their limits, for Claude Code's variables (agentEnv); empty gateway = none.
	gateway string
	limits  interface {
		Limits(ctx context.Context) (map[string]ModelLimit, error)
	}
}

// agentEnv are Claude Code's variables for a key, as the hub sets them in a workspace (dhbw_agent_env in the hub's values): the gateway's root as ANTHROPIC_BASE_URL, the agent model ("agent" where the key may use it, else "code", else the first) in every slot, chat-fast as the small one, and the model's limits; without the key itself (ANTHROPIC_AUTH_TOKEN, from the Secret). nil without models.
func agentEnv(baseURL string, models []string, limits map[string]ModelLimit) map[string]string {
	base := strings.TrimSuffix(strings.TrimRight(baseURL, "/"), "/v1")
	agent := ""
	switch {
	case slices.Contains(models, "agent"):
		agent = "agent"
	case slices.Contains(models, DefaultWorkspaceModel):
		agent = DefaultWorkspaceModel
	case len(models) > 0:
		agent = models[0]
	}
	if base == "" || agent == "" {
		return nil
	}
	small := agent
	if slices.Contains(models, "chat-fast") {
		small = "chat-fast"
	}
	maxIn, maxOut := 24576, 8192
	if l, ok := limits[agent]; ok {
		if l.MaxInputTokens > 0 {
			maxIn = l.MaxInputTokens
		}
		if l.MaxOutputTokens > 0 {
			maxOut = l.MaxOutputTokens
		}
	}
	return map[string]string{"ANTHROPIC_BASE_URL": base, "ANTHROPIC_MODEL": agent, "ANTHROPIC_DEFAULT_OPUS_MODEL": agent, "ANTHROPIC_DEFAULT_SONNET_MODEL": agent, "ANTHROPIC_DEFAULT_HAIKU_MODEL": small,
		"CLAUDE_CODE_SUBAGENT_MODEL": agent, "CLAUDE_CODE_MAX_CONTEXT_TOKENS": strconv.Itoa(maxIn + maxOut), "CLAUDE_CODE_MAX_OUTPUT_TOKENS": strconv.Itoa(maxOut), "CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS": "1"}
}

// keyReasons are the reasons of workspaceKey for no key, for people.
var keyReasons = map[string]msg.Text{
	"the chosen LLM project is none of the person's projects with LLM tokens": msg.T("Das gewählte LLM-Projekt ist keines der eigenen Projekte mit LLM-Tokens.", "The chosen LLM project is none of your projects with LLM tokens."),
	"person unknown to the LLM service":                                       msg.T("Für LLM-Schlüssel muss die Person den KI-Dienst einmal selbst genutzt haben (anmelden und die LLM-Seite öffnen).", "For LLM keys the person must have used the AI service themselves once (sign in and open the LLM page)."),
	"project has no LLM tokens":                                               msg.T("Das gewählte Projekt hat keine LLM-Tokens.", "The chosen project has no LLM tokens."),
}

// submitJob checks the job against the project (membership, batch jobs, class, limits, budget with reservations) and submits it with the project's environment as a start sees it. Check and submit hold the project's job lock: requests sent together cannot all pass the check before any of them is saved.
func submitJob(ctx context.Context, ws *workspace.Service, g *gpu.Service, k *jobKeys, a jobActor, req SubmitJobRequest) (gpu.Job, error) {
	// The maintenance first: it is the reason, not whatever the project's rules would say.
	if m := g.InMaintenance(ctx); m != nil {
		return gpu.Job{}, m
	}
	var job gpu.Job
	err := g.LockProjectJobs(ctx, req.Project, func(ctx context.Context) error {
		var err error
		job, err = checkAndSubmitJob(ctx, ws, g, k, a, req)
		return err
	})
	return job, err
}

func checkAndSubmitJob(ctx context.Context, ws *workspace.Service, g *gpu.Service, k *jobKeys, a jobActor, req SubmitJobRequest) (gpu.Job, error) {
	live, err := g.Jobs(ctx, gpu.JobFilter{Project: req.Project, Person: a.person, Live: true})
	if err != nil {
		return gpu.Job{}, err
	}
	grant, err := ws.CheckJob(ctx, a.tokens, workspace.JobRequest{Person: a.person, Project: req.Project, GPUClass: req.GPUClass, GPUs: 1, MaxHours: req.MaxHours, Jobs: len(live)})
	if err != nil {
		return gpu.Job{}, err
	}
	mine, err := ws.ForPerson(ctx, a.tokens, a.person, false)
	if err != nil {
		return gpu.Job{}, err
	}
	var hp *HubProject
	for _, p := range hubProjects(ctx, ws, mine) {
		if p.Slug == req.Project {
			hp = &p
		}
	}
	if hp == nil {
		return gpu.Job{}, &workspace.Refusal{Reason: noActiveProject(req.Project)}
	}
	spec := gpu.JobSpec{Name: req.Name, Person: a.person, Project: req.Project, Class: grant.GPUClass, GPUs: 1, MaxHours: grant.MaxHours, Guaranteed: grant.Guaranteed && !req.Preemptible,
		Image: hp.ProjectImage, Archs: hp.ImageArchs, PullSecret: hp.PullSecret, Areas: hp.Areas, ScratchGB: hp.ScratchGB, StorageGB: hp.StorageGB, Backend: hp.StorageBackend,
		Command: req.Command, Notebook: req.Notebook, WorkingDir: req.WorkingDir}
	if err := jobLLMKey(ctx, ws, k, a, req, &spec); err != nil {
		return gpu.Job{}, err
	}
	return g.SubmitJob(ctx, spec)
}

// jobLLMKey gives the job the person's LLM key by the rule of their workspaces in the project (keySource.workspaceKey, llmProjectFor). A chosen LLM project that yields no key refuses the job; left to the project, the job runs without key when there is none or it cannot be had right now (LiteLLM not reachable), as a workspace starts without.
func jobLLMKey(ctx context.Context, ws *workspace.Service, k *jobKeys, a jobActor, req SubmitJobRequest, spec *gpu.JobSpec) error {
	chosen := strings.TrimSpace(req.LLMProject)
	if chosen == gpu.NoLLM {
		return nil
	}
	if k == nil {
		if chosen != "" {
			return &workspace.Refusal{Reason: msg.T("LLM-Schlüssel für Jobs sind in diesem Dienst nicht eingerichtet.", "LLM keys for jobs are not set up in this service.")}
		}
		return nil
	}
	proj, err := ws.Get(ctx, req.Project)
	if err != nil {
		return err
	}
	got, fail := k.workspaceKey(ctx, a.person, a.sub, a.tokens, proj, chosen)
	switch {
	case fail != nil && chosen != "":
		// A key that could not be found out for a job whose LLM project was chosen: an error status with the key's text (classify).
		return fail
	case fail != nil:
		return nil
	case got.Key == "" && chosen != "":
		reason, ok := keyReasons[got.Reason]
		if !ok {
			reason = msg.F("Kein LLM-Schlüssel aus %s.", "No LLM key from %s.", chosen)
		}
		return &workspace.Refusal{Reason: reason}
	case got.Key == "":
		return nil
	}
	spec.LLMKey, spec.LLMProject, spec.LLMBaseURL = got.Key, got.LLMProject, k.baseURL
	// Claude Code's variables need the key's models; without them (gateway not reachable) the job keeps OPENAI_*.
	if k.gateway != "" {
		if models, err := keys.ModelsOf(ctx, k.gateway, got.Key); err == nil {
			var limits map[string]ModelLimit
			if k.limits != nil {
				limits, _ = k.limits.Limits(ctx)
			}
			spec.LLMAgentEnv = agentEnv(k.baseURL, models, limits)
		}
	}
	return nil
}

// mayManage says whether the actor may see and cancel all jobs of the project: an admin or one of its managers (workspace.Service.MayManage); an unknown project or one that is not theirs is no.
func mayManage(ctx context.Context, ws *workspace.Service, a jobActor, project string) bool {
	ok, _ := ws.MayManage(ctx, a.tokens, a.admin, project)
	return ok
}

// visibleJob is the job when the actor may see it: their own, or one of a project they manage.
func visibleJob(ctx context.Context, ws *workspace.Service, g *gpu.Service, a jobActor, id string) (gpu.Job, error) {
	j, err := g.GetJob(ctx, id)
	if err != nil {
		return gpu.Job{}, err
	}
	if !strings.EqualFold(j.Person, a.person) && !mayManage(ctx, ws, a, j.Project) {
		return gpu.Job{}, gpu.ErrNotFound
	}
	return j, nil
}

func (s *Server) jobActor(c *gin.Context) jobActor {
	return jobActorOf(caller(c))
}

// jobActorOf is the caller as the jobs see them, for the REST handlers and the MCP tools alike; the sub only when they act as themself.
func jobActorOf(cl Caller) jobActor {
	a := jobActor{person: cl.Email, tokens: cl.Tokens, admin: cl.Role.AtLeast(access.RoleAdmin)}
	if cl.Actor == "" {
		a.sub = cl.Subject
	}
	return a
}

// listJobsFor are the jobs the actor sees: without project their own, with project their own there, or all of the project when they manage it.
func listJobsFor(ctx context.Context, ws *workspace.Service, g *gpu.Service, a jobActor, project string) ([]gpu.Job, error) {
	f := gpu.JobFilter{Project: project, Person: a.person}
	if f.Project != "" && mayManage(ctx, ws, a, f.Project) {
		f.Person = ""
	}
	return g.Jobs(ctx, f)
}

// jobKeys is how the server makes jobs' LLM keys; nil without keys or master key.
func (s *Server) jobKeys() *jobKeys {
	if s.keys == nil || s.master == "" {
		return nil
	}
	k := &jobKeys{keySource: keySource{Keys: s.keys, Quota: s.quota, MasterKey: s.master}, baseURL: s.apiURL, gateway: s.gateway}
	if s.aliases != nil {
		k.limits = s.aliases
	}
	return k
}

// listJobs godoc
//
//	@ID				listGPUJobs
//	@Summary		My batch jobs, or a project's
//	@Description	Newest first, a waiting one with its place in its queue. Without project the caller's own jobs; with project the caller's jobs there, or all of the project for its managers and admins.
//	@Tags			gpu
//	@Produce		json
//	@Security		BearerAuth
//	@Param			project	query		string	false	"project slug"
//	@Param			limit	query		int		false	"page size; default 100, at most 500"
//	@Param			offset	query		int		false	"how many entries to skip"
//	@Success		200		{object}	Page{items=[]gpu.Job}
//	@Failure		400		{object}	ErrorResponse
//	@Failure		502		{object}	ErrorResponse
//	@Router			/v1/gpu/jobs [get]
func (s *Server) listJobs(c *gin.Context) {
	r, ok := pageRequest(c)
	if !ok {
		return
	}
	jobs, err := listJobsFor(c.Request.Context(), s.ws, s.gpu, s.jobActor(c), c.Query("project"))
	if err != nil {
		s.fail(c, jobErrors, "list", err)
		return
	}
	c.JSON(http.StatusOK, page.Of(jobs, r))
}

// submitJob godoc
//
//	@ID				submitGPUJob
//	@Summary		Submit a batch job
//	@Description	Checks the job against the project (membership, batch jobs and GPU class allowed, jobs per person, maximum run time, budget: used plus what running and waiting jobs reserve plus GPUs × max_hours of this one must fit), then queues it in the project's queue. During a maintenance (GET /v1/maintenance) 503 with code maintenance. A refusal is 409 with its reason; an unknown project and one the caller is no member of are refused alike. Callers without any project get 403. The job runs in the project's environment with the person's home and the shared folder; its output also goes to ~/jobs/<name>/output-<attempt>.log. A preemptible job (the project's batch_priority) is evicted for a workspace and starts again from the beginning; max_hours counts over all its attempts. Before an eviction, its deadline or a cancel the command gets TERM and DHBW_JOB_GRACE_SECONDS (default 120) to save a checkpoint into DHBW_JOB_DIR; DHBW_JOB_ATTEMPT counts its starts. The job gets the person's LLM key (OPENAI_API_KEY, OPENAI_BASE_URL, and Claude Code's ANTHROPIC_* as in a workspace) by the rule of their workspaces in the project, llm_project chooses another LLM project or none; a chosen one without key is refused with 409.
//	@Tags			gpu
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			job	body		SubmitJobRequest	true	"what to run"
//	@Success		201	{object}	gpu.Job
//	@Failure		400	{object}	ErrorResponse
//	@Failure		409	{object}	ErrorResponse
//	@Failure		503	{object}	ErrorResponse
//	@Router			/v1/gpu/jobs [post]
func (s *Server) submitJob(c *gin.Context) {
	var req SubmitJobRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		abort(c, http.StatusBadRequest, "invalid", msg.T("project fehlt.", "project is missing."))
		return
	}
	j, err := submitJob(c.Request.Context(), s.ws, s.gpu, s.jobKeys(), s.jobActor(c), req)
	if err != nil {
		s.fail(c, jobErrors, "submit", err)
		return
	}
	c.JSON(http.StatusCreated, j)
}

// getJob godoc
//
//	@ID				getGPUJob
//	@Summary		One batch job
//	@Description	A waiting or running job is read live from Kubernetes and Kueue (state, evictions, GPU hours, end), the list only once a minute.
//	@Tags			gpu
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id	path		string	true	"job id"
//	@Success		200	{object}	gpu.Job
//	@Failure		404	{object}	ErrorResponse
//	@Router			/v1/gpu/jobs/{id} [get]
func (s *Server) getJob(c *gin.Context) {
	j, err := visibleJob(c.Request.Context(), s.ws, s.gpu, s.jobActor(c), c.Param("id"))
	if err != nil {
		s.fail(c, jobErrors, "get", err)
		return
	}
	c.JSON(http.StatusOK, j)
}

// getJobLog godoc
//
//	@ID				getGPUJobLog
//	@Summary		The end of a batch job's output
//	@Description	Live from its pod while it runs and until Kubernetes deletes the finished job (a day), then the last 64 KB kept for 30 days. While a job waits (for a GPU, after an eviction, or for its next pod to start) the end of its last attempt and a line "== <time> wartet …" or "== <time> Versuch <n> wird gestartet". The whole output of every attempt stays in ~/jobs/<name>/.
//	@Tags			gpu
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id		path		string	true	"job id"
//	@Param			lines	query		int		false	"lines (live only), default 200, at most 5000"
//	@Success		200		{object}	JobLogResponse
//	@Failure		404		{object}	ErrorResponse
//	@Router			/v1/gpu/jobs/{id}/log [get]
func (s *Server) getJobLog(c *gin.Context) {
	ctx := c.Request.Context()
	j, err := visibleJob(ctx, s.ws, s.gpu, s.jobActor(c), c.Param("id"))
	if err != nil {
		s.fail(c, jobErrors, "log", err)
		return
	}
	lines, _ := strconv.Atoi(c.DefaultQuery("lines", "200"))
	log, err := s.gpu.JobLog(ctx, j.ID, min(max(lines, 1), 5000))
	if err != nil {
		s.fail(c, jobErrors, "log", err)
		return
	}
	c.JSON(http.StatusOK, JobLogResponse{Log: log})
}

// cancelJob godoc
//
//	@ID				cancelGPUJob
//	@Summary		Cancel or delete a batch job
//	@Description	A waiting or running job is cancelled: it ends, what it used stays booked, and the job is returned (200). An ended job (succeeded, failed, cancelled) is deleted from the list (204): its row and, while Kubernetes still keeps it, the finished Job with its pod. Deleting does not touch the accounting: the GPU, CPU and RAM hours are booked per day in the usage (GET /v1/workspaces/usage), and only live jobs reserve anything of a budget. Files the job wrote stay in the home (~/jobs/<name>/). The person's own jobs (also after they left the project), all of the project for its managers and admins.
//	@Tags			gpu
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id	path		string	true	"job id"
//	@Success		200	{object}	gpu.Job	"cancelled"
//	@Success		204	"deleted"
//	@Failure		404	{object}	ErrorResponse
//	@Router			/v1/gpu/jobs/{id} [delete]
func (s *Server) cancelJob(c *gin.Context) {
	ctx := c.Request.Context()
	a := s.jobActor(c)
	j, err := visibleJob(ctx, s.ws, s.gpu, a, c.Param("id"))
	if err != nil {
		s.fail(c, jobErrors, "cancel", err)
		return
	}
	if !jobLive(j) {
		if err := s.gpu.DeleteJob(ctx, j.ID, a.person); err != nil {
			s.fail(c, jobErrors, "delete", err)
			return
		}
		c.Status(http.StatusNoContent)
		return
	}
	j, err = s.gpu.CancelJob(ctx, j.ID, a.person)
	if err != nil {
		s.fail(c, jobErrors, "cancel", err)
		return
	}
	c.JSON(http.StatusOK, j)
}

// jobLive: the job still waits or runs (cancel), else it has ended (delete).
func jobLive(j gpu.Job) bool { return j.State == gpu.JobQueued || j.State == gpu.JobRunning }

// DeleteJobsResponse is how many ended jobs a bulk delete removed.
type DeleteJobsResponse struct {
	Deleted int `json:"deleted"`
}

// deleteEndedJobs godoc
//
//	@ID				deleteEndedGPUJobs
//	@Summary		Delete ended batch jobs
//	@Description	Deletes every ended job (succeeded, failed, cancelled) the caller sees in the list with the same filter (GET /v1/gpu/jobs): without project their own, with project their own there, or all of the project when they manage it. state=ended is required, so that a bare DELETE never removes anything. Live jobs are left alone. As for a single job, the accounting is not touched and files stay in the home.
//	@Tags			gpu
//	@Produce		json
//	@Security		BearerAuth
//	@Param			state	query		string	true	"must be ended"	Enums(ended)
//	@Param			project	query		string	false	"workspace project slug"
//	@Success		200		{object}	DeleteJobsResponse
//	@Failure		400		{object}	ErrorResponse
//	@Router			/v1/gpu/jobs [delete]
func (s *Server) deleteEndedJobs(c *gin.Context) {
	if c.Query("state") != "ended" {
		abort(c, http.StatusBadRequest, "invalid", msg.T("state=ended fehlt: gelöscht werden nur beendete Jobs.", "state=ended is missing: only ended jobs are deleted."))
		return
	}
	ctx := c.Request.Context()
	a := s.jobActor(c)
	jobs, err := listJobsFor(ctx, s.ws, s.gpu, a, c.Query("project"))
	if err != nil {
		s.fail(c, jobErrors, "list", err)
		return
	}
	n := 0
	for _, j := range jobs {
		if jobLive(j) {
			continue
		}
		switch err := s.gpu.DeleteJob(ctx, j.ID, a.person); {
		case err == nil:
			n++
		case errors.Is(err, gpu.ErrNotFound), errors.Is(err, gpu.ErrJobLive):
			// gone or started again meanwhile: nothing to delete
		default:
			s.fail(c, jobErrors, "delete", err)
			return
		}
	}
	c.JSON(http.StatusOK, DeleteJobsResponse{Deleted: n})
}

// jobFilesAccess is the part of the home of the job's person that the actor may read, relative to the home: the whole home for that person while a member of the job's project (their own files, as in a workspace), else only the job's folder jobs/<name> (its output and checkpoints) — for the project's managers and admins, and for the person after leaving the project.
// jobFilesAccess is also the areas below ~/dhbw the files pod mounts: the person's own (workspace.AreasFor) when they may read their whole home, else none (only the job's folder is readable anyway).
func jobFilesAccess(ctx context.Context, ws *workspace.Service, a jobActor, j gpu.Job) (string, []workspace.Area) {
	if strings.EqualFold(j.Person, a.person) {
		if p, err := ws.Get(ctx, j.Project); err == nil {
			if role := p.RoleOf(a.tokens); role != "" {
				return "", p.AreasFor(a.tokens, role)
			}
		}
	}
	return "jobs/" + j.Name, nil
}

// jobFile is the visible job, the checked path of a file request (in the readable part of the home, jobFilesAccess; the job's folder when path is empty) and the areas its files pod mounts.
func (s *Server) jobFile(c *gin.Context) (gpu.Job, string, []workspace.Area, bool) {
	ctx := c.Request.Context()
	a := s.jobActor(c)
	j, err := visibleJob(ctx, s.ws, s.gpu, a, c.Param("id"))
	if err != nil {
		s.fail(c, jobErrors, "files", err)
		return gpu.Job{}, "", nil, false
	}
	root, areas := jobFilesAccess(ctx, s.ws, a, j)
	p := c.Query("path")
	if p == "" {
		p = "jobs/" + j.Name
	}
	rel, ok := gpu.JobFilePath(p, root)
	if !ok {
		abort(c, http.StatusBadRequest, "invalid", onlyPathsIn(root))
		return gpu.Job{}, "", nil, false
	}
	return j, rel, areas, true
}

// listJobFiles godoc
//
//	@ID				listGPUJobFiles
//	@Summary		Files of a batch job
//	@Description	A folder of the home the job ran in (the person's home in the project's volume), read by a short-lived pod, also when the job has ended and without a workspace. path is relative to the home; without it the job's folder ~/jobs/<name> (output, checkpoints). The job's person reads their whole home, with their areas below dhbw/ (the project's shared folder at dhbw/project, their groups at dhbw/groups/<name>), while a member of the project; the project's managers and admins, and the person after leaving it, only the job's folder. Symbolic links are listed, not followed. The first request may take a few seconds.
//	@Tags			gpu
//	@Produce		json
//	@Security		BearerAuth
//	@Param			id		path		string	true	"job id"
//	@Param			path	query		string	false	"folder relative to the home, default jobs/<name>"
//	@Success		200		{object}	gpu.JobFiles
//	@Failure		400		{object}	ErrorResponse
//	@Failure		404		{object}	ErrorResponse
//	@Router			/v1/gpu/jobs/{id}/files [get]
func (s *Server) listJobFiles(c *gin.Context) {
	j, rel, areas, ok := s.jobFile(c)
	if !ok {
		return
	}
	list, err := s.gpu.ListJobFiles(c.Request.Context(), j, rel, areas)
	if errors.Is(err, gpu.ErrNotFound) {
		abort(c, http.StatusNotFound, "not_found", msg.T("Ordner nicht gefunden.", "Folder not found."))
		return
	}
	if err != nil {
		s.fail(c, jobErrors, "files", err)
		return
	}
	c.JSON(http.StatusOK, list)
}

// downloadJobFile godoc
//
//	@ID				downloadGPUJobFile
//	@Summary		Download a file of a batch job
//	@Description	A file of the home the job ran in, streamed; the same rights and paths as the listing (listGPUJobFiles). At most 5 GB and 30 minutes; a symbolic link must point into the readable part.
//	@Tags			gpu
//	@Produce		octet-stream
//	@Security		BearerAuth
//	@Param			id		path		string	true	"job id"
//	@Param			path	query		string	true	"file relative to the home"
//	@Success		200		{file}		file
//	@Failure		400		{object}	ErrorResponse
//	@Failure		404		{object}	ErrorResponse
//	@Router			/v1/gpu/jobs/{id}/files/download [get]
func (s *Server) downloadJobFile(c *gin.Context) {
	if c.Query("path") == "" {
		abort(c, http.StatusBadRequest, "invalid", msg.T("path fehlt.", "path is missing."))
		return
	}
	j, rel, areas, ok := s.jobFile(c)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), gpu.JobFileTimeout)
	defer cancel()
	body, size, err := s.gpu.OpenJobFile(ctx, j, rel, areas)
	if errors.Is(err, gpu.ErrNotFound) {
		abort(c, http.StatusNotFound, "not_found", msg.T("Datei nicht gefunden.", "File not found."))
		return
	}
	if err != nil {
		s.fail(c, jobErrors, "file", err)
		return
	}
	defer body.Close()
	name := path.Base(rel)
	c.Header("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(name))
	c.Header("X-Content-Type-Options", "nosniff")
	c.DataFromReader(http.StatusOK, size, "application/octet-stream", body, nil)
}

// uploadJobFile godoc
//
//	@ID				uploadGPUFile
//	@Summary		Upload a file into the own home of a project
//	@Description	For batch jobs without a workspace (dhbw-cloud job submit --files, dhbw-cloud job upload): the body is written as path into the caller's home in the project, where the caller's jobs run, or below dhbw/ into one of the caller's areas they may write: dhbw/project/ (the project's shared folder; not for the role reader, as in a workspace), dhbw/groups/<name>/ (the caller's groups; managers all of them). Missing folders are made, an existing file is replaced once the new one is complete. Only the caller's own home and areas, in an active project with workspace access; at most 5 GB and 30 minutes, Content-Length required. The first request may take a few seconds.
//	@Tags			gpu
//	@Accept			octet-stream
//	@Produce		json
//	@Security		BearerAuth
//	@Param			project	query		string	true	"project slug"
//	@Param			path	query		string	true	"file relative to the home, e.g. jobs/training-1/train.py"
//	@Param			body	body		string	true	"the file's content"	Format(binary)
//	@Success		201		{object}	gpu.JobFile
//	@Failure		400		{object}	ErrorResponse
//	@Failure		409		{object}	ErrorResponse
//	@Failure		411		{object}	ErrorResponse
//	@Failure		413		{object}	ErrorResponse
//	@Router			/v1/gpu/files [put]
func (s *Server) uploadJobFile(c *gin.Context) {
	rel, ok := gpu.JobFilePath(c.Query("path"), "")
	switch {
	case !ok || rel == "":
		abort(c, http.StatusBadRequest, "invalid", msg.T("Pfad einer Datei im Home angeben.", "Give the path of a file in the home."))
		return
	case c.Request.ContentLength < 0:
		abort(c, http.StatusLengthRequired, "length_required", msg.T("Content-Length fehlt.", "Content-Length is missing."))
		return
	case c.Request.ContentLength > gpu.JobFileMaxBytes:
		abort(c, http.StatusRequestEntityTooLarge, "too_large", msg.T("Höchstens 5 GB je Datei.", "At most 5 GB per file."))
		return
	}
	ctx := c.Request.Context()
	a := s.jobActor(c)
	project := c.Query("project")
	mine, err := s.ws.ForPerson(ctx, a.tokens, a.person, false)
	if err != nil {
		s.fail(c, jobErrors, "upload", err)
		return
	}
	hps := hubProjects(ctx, s.ws, mine)
	i := slices.IndexFunc(hps, func(p HubProject) bool { return p.Slug == project })
	if i < 0 {
		s.fail(c, jobErrors, "upload", &workspace.Refusal{Reason: noActiveProject(project)})
		return
	}
	ctx, cancel := context.WithTimeout(ctx, gpu.JobFileTimeout)
	defer cancel()
	f, err := s.gpu.PutJobFile(ctx, project, a.person, rel, hps[i].Areas, c.Request.Body, c.Request.ContentLength)
	if errors.Is(err, gpu.ErrNotFound) {
		// The files pod refuses a path that leaves the home through a symbolic link.
		abort(c, http.StatusBadRequest, "invalid", msg.T("Pfad einer Datei im Home angeben.", "Give the path of a file in the home."))
		return
	}
	if err != nil {
		s.fail(c, jobErrors, "upload", err)
		return
	}
	c.JSON(http.StatusCreated, f)
}

// onlyPathsIn refuses a path outside where a job's files are read: the job's folder root when there is one, else the home.
func onlyPathsIn(root string) msg.Text {
	if root != "" {
		return msg.F("Nur Pfade im Ordner des Jobs (~/%s).", "Only paths in the job's folder (~/%s).", root)
	}
	return msg.T("Nur Pfade im Home.", "Only paths in the home.")
}
