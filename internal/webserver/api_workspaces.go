package webserver

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pfisterer/cloud-self-service-golib/calendar"
	"github.com/pfisterer/cloud-self-service-golib/ginweb"
	"github.com/pfisterer/cloud-self-service-golib/msg"
	"github.com/pfisterer/cloud-self-service-golib/page"
	"github.com/pfisterer/llm-management-api/internal/access"
	"github.com/pfisterer/llm-management-api/internal/cluster/gpu"
	"github.com/pfisterer/llm-management-api/internal/cluster/usage"
	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
)

// usagePeriod reads from and to (YYYY-MM-DD, both included) by usage.Reports (golib calendar, the same rule as openstack-management-api's reports): by default the last 30 finished days in Europe/Berlin, unlike a limit's 30d, which counts today; only to = the 30 days ending there; at most usage.MaxReportDays. A period the rule refuses is answered with 400.
func usagePeriod(c *gin.Context) (calendar.Period, bool) {
	return ginweb.Period(c, usage.Reports, time.Now())
}

// getWorkspaceUsage godoc
//
//	@ID				getWorkspaceUsage
//	@Summary		Usage of all workspaces
//	@Description	What workspaces (Jupyter servers, GPU kernels) reserved per project, person, profile and GPU class: vCPU-h, RAM-GB-h, GPU-h, home GB-days, plus the measured use. Default period: the last 30 finished days. Admins see everything or one project; a project's managers see their project.
//	@Tags			workspaces
//	@Produce		json
//	@Security		BearerAuth
//	@Param			from	query		string	false	"first day (YYYY-MM-DD)"
//	@Param			to		query		string	false	"last day (YYYY-MM-DD), included"
//	@Param			project	query		string	false	"only this project (required for managers)"
//	@Success		200		{object}	usage.Report
//	@Failure		400		{object}	ErrorResponse
//	@Failure		403		{object}	ErrorResponse
//	@Router			/v1/workspaces/usage [get]
func (s *Server) getWorkspaceUsage(c *gin.Context) {
	cl := caller(c)
	project := c.Query("project")
	if cl.Role.AtLeast(access.RoleAdmin) {
		if project == "" {
			s.workspaceUsage(c, nil)
			return
		}
	} else if s.fail(c, projectErrors, "workspace project", s.manager(c.Request.Context(), caller(c), project)) {
		return
	}
	s.workspaceUsage(c, func(r usage.Row) bool { return r.Project == project })
}

// getMyWorkspaceUsage godoc
//
//	@ID				getMyWorkspaceUsage
//	@Summary		Own workspace usage
//	@Description	The caller's own rows of the workspace usage, in every project. Default period: the last 30 finished days.
//	@Tags			workspaces
//	@Produce		json
//	@Security		BearerAuth
//	@Param			from	query		string	false	"first day (YYYY-MM-DD)"
//	@Param			to		query		string	false	"last day (YYYY-MM-DD), included"
//	@Success		200		{object}	usage.Report
//	@Failure		400		{object}	ErrorResponse
//	@Router			/v1/workspaces/usage/me [get]
func (s *Server) getMyWorkspaceUsage(c *gin.Context) {
	me := strings.ToLower(caller(c).Identity.Email)
	s.workspaceUsage(c, func(r usage.Row) bool { return strings.EqualFold(r.Person, me) })
}

func (s *Server) workspaceUsage(c *gin.Context, keep usage.Filter) {
	p, ok := usagePeriod(c)
	if !ok {
		return
	}
	rep, err := usage.BuildReport(c.Request.Context(), s.usage, p.From.AsUTC(), p.To.AsUTC(), keep)
	if err != nil {
		s.fail(c, internalErrors, "workspace usage", err)
		return
	}
	c.JSON(http.StatusOK, rep)
}

// myProjects are the active projects of the caller (cached in the request).
func (s *Server) myProjects(c *gin.Context) []workspace.Mine {
	if v, ok := c.Get("workspace-projects"); ok {
		return v.([]workspace.Mine)
	}
	mine := s.projectsOf(c.Request.Context(), caller(c))
	c.Set("workspace-projects", mine)
	return mine
}

// projectsOf is myProjects without gin, for the REST handlers and the MCP tools alike: the caller's active projects, none when they cannot be read (logged).
func (s *Server) projectsOf(ctx context.Context, cl Caller) []workspace.Mine {
	if s.ws == nil {
		return nil
	}
	mine, err := s.ws.ForPerson(ctx, cl.Tokens, cl.Email, false)
	if err != nil {
		s.log.Warnw("workspace projects", "error", err)
		return nil
	}
	return mine
}

// getWorkspaceCatalog godoc
//
//	@ID				getWorkspaceCatalog
//	@Summary		Profiles and GPU classes
//	@Description	What a project can allow: the JupyterHub profiles (with the GPU class they use), the GPU classes, the bases, and the defaults of local storage and release times. For everybody signed in; without access to workspaces (no project, not an admin) without what the bases say about the projects on them (projects, last_end).
//	@Tags			workspaces
//	@Produce		json
//	@Security		BearerAuth
//	@Success		200	{object}	workspace.Config
//	@Failure		403	{object}	ErrorResponse
//	@Router			/v1/workspaces/catalog [get]
func (s *Server) getWorkspaceCatalog(c *gin.Context) {
	cat := s.ws.Catalog(c.Request.Context())
	if !caller(c).Role.AtLeast(access.RoleAdmin) && len(s.myProjects(c)) == 0 {
		cat = cat.Public()
	}
	c.JSON(http.StatusOK, cat)
}

// listWorkspaceProjects godoc
//
//	@ID				listWorkspaceProjects
//	@Summary		Workspace projects
//	@Description	The caller's active projects with their role. Admins with all=true: every project, also ended ones.
//	@Tags			workspaces
//	@Produce		json
//	@Security		BearerAuth
//	@Param			all	query		bool	false	"every project (admins)"
//	@Param			limit	query		int		false	"page size; default 100, at most 500"
//	@Param			offset	query		int		false	"how many entries to skip"
//	@Success		200	{object}	Page{items=[]workspace.Mine}
//	@Failure		400	{object}	ErrorResponse
//	@Router			/v1/workspaces/projects [get]
func (s *Server) listWorkspaceProjects(c *gin.Context) {
	r, ok := pageRequest(c)
	if !ok {
		return
	}
	cl := caller(c)
	if c.Query("all") == "true" && cl.Role.AtLeast(access.RoleAdmin) {
		list, err := s.ws.ForPerson(c.Request.Context(), cl.Tokens, cl.Email, true)
		if err != nil {
			s.fail(c, internalErrors, "workspace projects", err)
			return
		}
		c.JSON(http.StatusOK, page.Of(list, r))
		return
	}
	c.JSON(http.StatusOK, page.Of(s.myProjects(c), r))
}

// updateWorkspaceProject godoc
//
//	@ID				updateWorkspaceProject
//	@Summary		Change a workspace project
//	@Description	Admins change everything; the project's managers only the description, the members, the groups with their group choice (group_choice, group_max_members), who writes the shared folder and the storage limits, the project image (project_image, or image_git_url and image_git_ref to build it from Git), the material, the project's release times (release, within release_max: the budget's, which admins set while the budget tree sends none) and the LLM project of its workspaces (default_llm_project: empty = automatic, "none", or a project with LLM tokens; 400 otherwise). A group takes persons (user:<e-mail>); a group token it did not have before is refused (400). updated_at is the version the client loaded: when the project changed since (another manager, somebody choosing a group, the budget tree, a finished build), 409 with code "conflict" and nothing is saved; reload and apply the change again. Without updated_at nothing is checked.
//	@Tags			workspaces
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			slug	path		string				true	"short name"
//	@Param			project	body		workspace.Project	true	"the project"
//	@Success		200		{object}	workspace.Project
//	@Failure		400		{object}	ErrorResponse
//	@Failure		403		{object}	ErrorResponse
//	@Failure		404		{object}	ErrorResponse
//	@Failure		409		{object}	ErrorResponse
//	@Router			/v1/workspaces/projects/{slug} [put]
func (s *Server) updateWorkspaceProject(c *gin.Context) {
	cl := caller(c)
	var p workspace.Project
	if err := c.ShouldBindJSON(&p); err != nil {
		abort(c, http.StatusBadRequest, "invalid", msg.T("Ungültiger Inhalt.", "Invalid content."))
		return
	}
	p.Slug = c.Param("slug")
	admin := cl.Role.AtLeast(access.RoleAdmin)
	if s.fail(c, projectErrors, "workspace project", s.manager(c.Request.Context(), cl, p.Slug)) {
		return
	}
	out, err := s.ws.Update(c.Request.Context(), p, cl.Email, admin)
	if s.fail(c, projectErrors, "workspace project", err) {
		return
	}
	c.JSON(http.StatusOK, out)
}

// GroupChoiceResponse is the project's groups as the caller sees them after joining one (workspace.GroupSeat): how full each is, which is theirs, and the members of their own only.
type GroupChoiceResponse struct {
	GroupSeats []workspace.GroupSeat `json:"group_seats"`
}

// joinWorkspaceGroup godoc
//
//	@ID				joinWorkspaceGroup
//	@Summary		Join a group of a workspace project
//	@Description	While joining is open in the project (group_choice), a member or reader who is in no group of the project yet joins one on their own: only their own user token is added, only into a group that is not archived and has a free place (group_max_members, 0 = no limit). Binding: there is no leaving or switching by oneself; the project's managers change an assignment in its settings. Joining one's own group again changes nothing. Managers assign the groups in the settings instead (409). 404 for a project the caller has no part in.
//	@Tags			workspaces
//	@Produce		json
//	@Security		BearerAuth
//	@Param			slug	path		string	true	"short name"
//	@Param			group	path		string	true	"the group's id"
//	@Success		200		{object}	GroupChoiceResponse
//	@Failure		404		{object}	ErrorResponse
//	@Failure		409		{object}	ErrorResponse
//	@Router			/v1/workspaces/projects/{slug}/groups/{group}/membership [post]
func (s *Server) joinWorkspaceGroup(c *gin.Context) {
	cl := caller(c)
	seats, err := s.ws.JoinGroup(c.Request.Context(), cl.Tokens, cl.Email, c.Param("slug"), c.Param("group"))
	if s.fail(c, projectErrors, "workspace group", err) {
		return
	}
	c.JSON(http.StatusOK, GroupChoiceResponse{GroupSeats: seats})
}

// manager lets admins and the project's managers through, the one place for this rule (decided 10.11.2026), for REST and MCP alike: no project given is 400; a project that does not exist, or in which the caller has no part, is 404, so nobody learns which projects exist; a member who may not manage it gets 403. The answer is an apiError, an error of the projects classified as projectErrors.
func (s *Server) manager(ctx context.Context, cl Caller, slug string) error {
	if cl.Role.AtLeast(access.RoleAdmin) {
		return nil
	}
	if slug == "" {
		return &apiError{Status: http.StatusBadRequest, Code: "invalid", Msg: msg.T("Projekt fehlt.", "The project is missing.")}
	}
	ok, err := s.ws.MayManage(ctx, cl.Tokens, false, slug)
	if err != nil {
		return s.classify(projectErrors, "workspace project", err)
	}
	if !ok {
		return &apiError{Status: http.StatusForbidden, Code: "forbidden", Msg: msg.T("Nur für Admins und die Verwaltung des Projekts.", "Only for admins and the project's managers.")}
	}
	return nil
}

// rebuildProjectImage godoc
//
//	@ID				rebuildProjectImage
//	@Summary		Build a project image from Git again
//	@Description	Resolves the project's ref again (a branch's newest commit) and builds it on notebook-base; a failed commit is built anew. The project keeps its image until the build is ready.
//	@Tags			workspaces
//	@Produce		json
//	@Security		BearerAuth
//	@Param			slug	path		string	true	"short name"
//	@Success		200		{object}	workspace.ImageBuild
//	@Failure		400		{object}	ErrorResponse
//	@Failure		403		{object}	ErrorResponse
//	@Router			/v1/workspaces/projects/{slug}/image/rebuild [post]
func (s *Server) rebuildProjectImage(c *gin.Context) {
	slug := c.Param("slug")
	if s.fail(c, projectErrors, "workspace project", s.manager(c.Request.Context(), caller(c), slug)) {
		return
	}
	b, err := s.ws.RebuildProjectImage(c.Request.Context(), slug)
	if s.fail(c, projectErrors, "workspace project", err) {
		return
	}
	c.JSON(http.StatusOK, b)
}

// updateProjectImage godoc
//
//	@ID				updateProjectImage
//	@Summary		Take the newer version of a project's finished image
//	@Description	A finished image runs at the digest its tag had when it was entered; when the tag points at another image now (image_update), this takes it, its label checked again.
//	@Tags			workspaces
//	@Produce		json
//	@Security		BearerAuth
//	@Param			slug	path		string	true	"short name"
//	@Success		200		{object}	workspace.Project
//	@Failure		400		{object}	ErrorResponse
//	@Failure		403		{object}	ErrorResponse
//	@Router			/v1/workspaces/projects/{slug}/image/update [post]
func (s *Server) updateProjectImage(c *gin.Context) {
	slug := c.Param("slug")
	if s.fail(c, projectErrors, "workspace project", s.manager(c.Request.Context(), caller(c), slug)) {
		return
	}
	p, err := s.ws.UpdateProjectImage(c.Request.Context(), slug, caller(c).Email)
	if s.fail(c, projectErrors, "workspace project", err) {
		return
	}
	c.JSON(http.StatusOK, p)
}

// CredentialRequest is a project's access to a host: user name and token (stored encrypted, never handed out again).
type CredentialRequest struct {
	Host     string `json:"host" binding:"required" example:"gitlab.dhbw.de"`
	Username string `json:"username" binding:"required" example:"gitlab+deploy-token-12"`
	Token    string `json:"token" binding:"required"`
}

// listProjectCredentials godoc
//
//	@ID				listProjectCredentials
//	@Summary		A project's access to private repositories and registries
//	@Description	Per host the user name, who set it and when; never the token.
//	@Tags			workspaces
//	@Produce		json
//	@Security		BearerAuth
//	@Param			slug	path		string	true	"short name"
//	@Param			limit	query		int		false	"page size; default 100, at most 500"
//	@Param			offset	query		int		false	"how many entries to skip"
//	@Success		200		{object}	Page{items=[]workspace.CredentialInfo}
//	@Failure		400		{object}	ErrorResponse
//	@Failure		403		{object}	ErrorResponse
//	@Router			/v1/workspaces/projects/{slug}/credentials [get]
func (s *Server) listProjectCredentials(c *gin.Context) {
	r, ok := pageRequest(c)
	if !ok {
		return
	}
	slug := c.Param("slug")
	if s.fail(c, projectErrors, "workspace project", s.manager(c.Request.Context(), caller(c), slug)) {
		return
	}
	list, err := s.ws.Credentials(c.Request.Context(), slug)
	if s.fail(c, projectErrors, "workspace project", err) {
		return
	}
	c.JSON(http.StatusOK, page.Of(list, r))
}

// setProjectCredential godoc
//
//	@ID				setProjectCredential
//	@Summary		Set a project's access to a host
//	@Description	User name and token for a private Git repository or registry on this host (GitHub: classic token with repo and read:packages; GitLab: deploy token with read_repository and read_registry; Forgejo: token with read:repository and read:package). Replaces the host's previous access. The project's servers get it as pull secret and for the material's checkout. Answers with the first page of the project's accesses, as GET answers it.
//	@Tags			workspaces
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			slug	path		string				true	"short name"
//	@Param			body	body		CredentialRequest	true	"access"
//	@Success		200		{object}	Page{items=[]workspace.CredentialInfo}
//	@Failure		400		{object}	ErrorResponse
//	@Failure		403		{object}	ErrorResponse
//	@Router			/v1/workspaces/projects/{slug}/credentials [put]
func (s *Server) setProjectCredential(c *gin.Context) {
	slug := c.Param("slug")
	if s.fail(c, projectErrors, "workspace project", s.manager(c.Request.Context(), caller(c), slug)) {
		return
	}
	var req CredentialRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		abort(c, http.StatusBadRequest, "", msg.T("Host, Benutzername und Token angeben.", "Give host, user name and token."))
		return
	}
	if s.fail(c, projectErrors, "workspace project", s.ws.SetCredential(c.Request.Context(), slug, req.Host, req.Username, req.Token, caller(c).Email)) {
		return
	}
	list, err := s.ws.Credentials(c.Request.Context(), slug)
	if s.fail(c, projectErrors, "workspace project", err) {
		return
	}
	c.JSON(http.StatusOK, page.Of(list, page.Request{}))
}

// deleteProjectCredential godoc
//
//	@ID				deleteProjectCredential
//	@Summary		Remove a project's access to a host
//	@Tags			workspaces
//	@Security		BearerAuth
//	@Param			slug	path	string	true	"short name"
//	@Param			host	path	string	true	"host"
//	@Success		204
//	@Failure		403	{object}	ErrorResponse
//	@Failure		404	{object}	ErrorResponse
//	@Router			/v1/workspaces/projects/{slug}/credentials/{host} [delete]
func (s *Server) deleteProjectCredential(c *gin.Context) {
	slug := c.Param("slug")
	if s.fail(c, projectErrors, "workspace project", s.manager(c.Request.Context(), caller(c), slug)) {
		return
	}
	if s.fail(c, projectErrors, "workspace project", s.ws.DeleteCredential(c.Request.Context(), slug, c.Param("host"))) {
		return
	}
	c.Status(http.StatusNoContent)
}

// getProjectImageLog godoc
//
//	@ID				getProjectImageLog
//	@Summary		Build log of a project image from Git
//	@Tags			workspaces
//	@Produce		json
//	@Security		BearerAuth
//	@Param			slug	path		string	true	"short name"
//	@Success		200		{object}	BuildLogResponse
//	@Failure		403		{object}	ErrorResponse
//	@Failure		404		{object}	ErrorResponse
//	@Router			/v1/workspaces/projects/{slug}/image/log [get]
func (s *Server) getProjectImageLog(c *gin.Context) {
	slug := c.Param("slug")
	if s.fail(c, projectErrors, "workspace project", s.manager(c.Request.Context(), caller(c), slug)) {
		return
	}
	bl, err := s.ws.ProjectImageLog(c.Request.Context(), slug)
	if errors.Is(err, gpu.ErrNotFound) {
		err = workspace.ErrNotFound
	}
	if s.fail(c, projectErrors, "workspace project", err) {
		return
	}
	c.JSON(http.StatusOK, bl)
}

// deleteWorkspaceProject godoc
//
//	@ID				deleteWorkspaceProject
//	@Summary		Delete a workspace project
//	@Description	Usage stays booked to the project. Within ten minutes its servers are ended and its workspace storage (the members' homes in the project and the shared folder) is deleted.
//	@Tags			workspaces
//	@Security		BearerAuth
//	@Param			slug	path	string	true	"short name"
//	@Success		204
//	@Failure		403	{object}	ErrorResponse
//	@Failure		404	{object}	ErrorResponse
//	@Router			/v1/workspaces/projects/{slug} [delete]
func (s *Server) deleteWorkspaceProject(c *gin.Context) {
	if s.fail(c, projectErrors, "workspace project", s.ws.Delete(c.Request.Context(), c.Param("slug"))) {
		return
	}
	c.Status(http.StatusNoContent)
}

// getWorkspaceStorage godoc
//
//	@ID				getWorkspaceStorage
//	@Summary		Workspace storage
//	@Description	For admins: how full the workspace storage is. The projects' directories on the fileserver with their used space and limit, largest first (a directory ws-<slug> names its project), as last booked from the fileserver's report (every 15 minutes); dirs_at missing before the first.
//	@Tags			workspaces
//	@Produce		json
//	@Security		BearerAuth
//	@Success		200	{object}	workspace.StorageReport
//	@Failure		403	{object}	ErrorResponse
//	@Router			/v1/workspaces/storage [get]
func (s *Server) getWorkspaceStorage(c *gin.Context) {
	r, err := s.ws.StorageReport(c.Request.Context())
	if err != nil {
		s.log.Errorw("storage report failed", "error", err)
		abort(c, http.StatusInternalServerError, "internal", msg.T("Speicher konnte nicht gelesen werden.", "The storage could not be read."))
		return
	}
	c.JSON(http.StatusOK, r)
}

// getGPUHours godoc
//
//	@ID				getGPUHours
//	@Summary		GPU use per hour
//	@Description	How full the GPUs were in each hour (UTC hours; the period's days are days in Europe/Berlin), sampled every minute: per GPU class the capacity, what workspaces and the inference pool held and how many pods waited (admins only), and per person, project and profile the GPU-hours held and the hours waited. Default period: the last 7 days including today; at most 365 days back (older hours are deleted). Admins see everything or one project; a project's managers see their project's people only.
//	@Tags			workspaces
//	@Produce		json
//	@Security		BearerAuth
//	@Param			from	query		string	false	"first day (YYYY-MM-DD)"
//	@Param			to		query		string	false	"last day (YYYY-MM-DD), included"
//	@Param			project	query		string	false	"only this project (required for managers)"
//	@Success		200		{object}	usage.GPUReport
//	@Failure		400		{object}	ErrorResponse
//	@Failure		403		{object}	ErrorResponse
//	@Router			/v1/workspaces/gpu-hours [get]
func (s *Server) getGPUHours(c *gin.Context) {
	gs, ok := s.usage.(usage.GPUStore)
	if !ok {
		abort(c, http.StatusServiceUnavailable, "unavailable", msg.T("Keine Stundenwerte hier.", "No hour values here."))
		return
	}
	cl := caller(c)
	project := c.Query("project")
	admin := cl.Role.AtLeast(access.RoleAdmin)
	if s.fail(c, projectErrors, "workspace project", s.manager(c.Request.Context(), cl, project)) {
		return
	}
	p, ok := ginweb.Period(c, usage.GPUHourReports, time.Now())
	if !ok {
		return
	}
	var keep func(usage.GPUHourPerson) bool
	if project != "" {
		keep = func(p usage.GPUHourPerson) bool { return p.Project == project }
	}
	r, err := usage.BuildGPUReport(c.Request.Context(), gs, p.Start(), p.End(), keep, admin && project == "")
	if err != nil {
		s.log.Errorw("gpu hours failed", "error", err)
		abort(c, http.StatusInternalServerError, "internal", msg.T("Stundenwerte konnten nicht gelesen werden.", "The hour values could not be read."))
		return
	}
	c.JSON(http.StatusOK, r)
}

// StorageBackendRequest names where a project's files are: only smb (the fileserver) since the JuiceFS volumes are gone.
type StorageBackendRequest struct {
	Backend string `json:"backend" binding:"required" enums:"smb"`
}

// setProjectStorageBackend godoc
//
//	@ID				setProjectStorageBackend
//	@Summary		Set a project's storage switch
//	@Description	For admins: where the project's servers, jobs and file transfers find its files. Only smb (the fileserver) is accepted: every project is there since the JuiceFS volumes were removed (16.12.2026); anything else is refused with 400. Kept so existing callers do not break.
//	@Tags			workspaces
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			slug	path		string					true	"short name"
//	@Param			body	body		StorageBackendRequest	true	"backend"
//	@Success		200		{object}	workspace.Project
//	@Failure		400		{object}	ErrorResponse
//	@Failure		403		{object}	ErrorResponse
//	@Failure		404		{object}	ErrorResponse
//	@Router			/v1/workspaces/projects/{slug}/storage-backend [put]
func (s *Server) setProjectStorageBackend(c *gin.Context) {
	var req StorageBackendRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		abort(c, http.StatusBadRequest, "invalid", msg.T("backend fehlt.", "backend missing."))
		return
	}
	p, err := s.ws.SetStorageBackend(c.Request.Context(), c.Param("slug"), req.Backend, caller(c).Email)
	if s.fail(c, projectErrors, "workspace project", err) {
		return
	}
	c.JSON(http.StatusOK, p)
}
