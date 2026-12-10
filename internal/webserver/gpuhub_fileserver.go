package webserver

import (
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/pfisterer/llm-management-api/internal/cluster/gpu"
	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
)

// StorageSessionRequest is a server's start in a project on the fileserver: the person, the project and the name of the server's pod, which owns the session.
type StorageSessionRequest struct {
	User    string `json:"user" binding:"required"`
	Project string `json:"project" binding:"required"`
	Pod     string `json:"pod" binding:"required"`
}

// StorageSessionResponse are the claims the server's pod mounts: the home at the home (mount ""), the areas below it.
type StorageSessionResponse struct {
	Claims []gpu.FSClaim `json:"claims"`
}

// hubPodRE is a pod name as KubeSpawner makes them (jupyter-<user>[--<server>]).
var hubPodRE = regexp.MustCompile(`^jupyter-[a-z0-9]([a-z0-9-]{0,251}[a-z0-9])?$`)

// fileserverHubRoutes: JupyterHub asks for the session of a server before its start (pre_spawn_hook) and ends it after the stop (post_stop_hook); a session whose pod never came or is gone ends by itself (gpu SweepFSSessions).
func fileserverHubRoutes(r *gin.Engine, o GPUHubOptions) {
	r.POST("/gpu/hub/storage-session", func(c *gin.Context) {
		if !hubToken(c, o.Token) {
			return
		}
		var req StorageSessionRequest
		if err := c.ShouldBindJSON(&req); err != nil || !hubPodRE.MatchString(req.Pod) {
			abortMachine(c, http.StatusBadRequest, "invalid", "user, project und pod fehlen oder sind ungültig.")
			return
		}
		ctx := c.Request.Context()
		email := strings.ToLower(strings.TrimSpace(req.User))
		tokens := o.Access.Who(ctx, email).Tokens
		p, err := o.Workspaces.Get(ctx, req.Project)
		if errors.Is(err, workspace.ErrNotFound) {
			abortMachine(c, http.StatusNotFound, "not_found", "Projekt unbekannt.")
			return
		}
		if err != nil {
			o.Log.Errorw("storage session: project not read", "project", req.Project, "error", err)
			abortMachine(c, http.StatusInternalServerError, "internal", "Projekt nicht lesbar.")
			return
		}
		role := p.RoleOf(tokens)
		switch {
		case role == "":
			abortMachine(c, http.StatusForbidden, "forbidden", "Kein Mitglied des Projekts.")
			return
		case p.Backend() != workspace.BackendSMB || p.StorageGB <= 0:
			abortMachine(c, http.StatusConflict, "conflict", "Das Projekt hat keinen Speicher auf dem Fileserver.")
			return
		}
		areas := gpu.FSAreas(p.Slug, email, p.AreasFor(tokens, role), false)
		claims, err := o.Kernels.StartFSSession(ctx, gpu.FSServer, req.Pod, p.Slug, email, areas)
		if err != nil {
			o.Log.Errorw("storage session failed", "user", email, "project", p.Slug, "pod", req.Pod, "error", err)
			abortMachine(c, http.StatusBadGateway, "unavailable", "Der Speicher ist gerade nicht erreichbar.")
			return
		}
		c.JSON(http.StatusOK, StorageSessionResponse{Claims: claims})
	})
	r.POST("/gpu/hub/storage-session/end", func(c *gin.Context) {
		if !hubToken(c, o.Token) {
			return
		}
		var req struct {
			Pod string `json:"pod" binding:"required"`
		}
		if err := c.ShouldBindJSON(&req); err != nil || !hubPodRE.MatchString(req.Pod) {
			abortMachine(c, http.StatusBadRequest, "invalid", "pod fehlt oder ist ungültig.")
			return
		}
		if err := o.Kernels.EndFSSession(c.Request.Context(), gpu.FSServer, req.Pod); err != nil {
			o.Log.Errorw("storage session not ended", "pod", req.Pod, "error", err)
			abortMachine(c, http.StatusBadGateway, "unavailable", "Sitzung nicht beendet.")
			return
		}
		c.Status(http.StatusNoContent)
	})
}
