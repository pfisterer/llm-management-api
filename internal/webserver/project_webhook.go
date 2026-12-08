package webserver

import (
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pfisterer/cloud-self-service-golib/authn"
	"golang.org/x/time/rate"
)

// Kinds of the budget tree's "project changed" webhook (openstack-management-api, internal/webhook).
const (
	ProjectCreated = "created"
	ProjectChanged = "changed"
	ProjectDeleted = "deleted"
)

// ProjectChangedRequest is the budget tree's call: which project, and what happened to it. It only says that something changed; what the project is now is read where it always is (the projects the tree pushes through /v1/tree).
type ProjectChangedRequest struct {
	ProjectID string `json:"project_id" binding:"required" example:"p_7841d99e-68a2-47b7-88a5-1ab55180f4f5"`
	Kind      string `json:"kind" enums:"created,changed,deleted" example:"changed"`
	Source    string `json:"source,omitempty" example:"openstack-management-api"`
}

// newHookLimit bounds the webhook route: all calls together, also those with a wrong secret (against guessing). The tree folds what waits per project into one call, so even a large change stays far below it.
func newHookLimit() *rate.Limiter { return rate.NewLimiter(rate.Every(20*time.Millisecond), 200) }

// projectChanged godoc
//
//	@ID				projectChanged
//	@Summary		"Project changed" from the budget tree
//	@Description	For the budget tree (openstack-management-api) with its own secret (PROJECT_WEBHOOK_SECRET), not for people: a project with LLM resources was created, changed or deleted. Answers 202 at once; in the background the project's LiteLLM team is brought in step and the budget sync runs a pass (teams, quotas, keys), the same as after the tree pushed a project and as on every interval. Idempotent: any number of calls for the same project end in the same state. An unknown kind counts as changed.
//	@Tags			tree
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			request	body	ProjectChangedRequest	true	"the project"
//	@Success		202
//	@Failure		400	{object}	ErrorResponse
//	@Failure		401	{object}	ErrorResponse
//	@Failure		429	{object}	ErrorResponse
//	@Router			/v1/hooks/project-changed [post]
func (s *Server) projectChanged(c *gin.Context) {
	if !s.hookLim.Allow() {
		tooMany(c)
		return
	}
	if !authn.BearerIs(c.GetHeader("Authorization"), s.hookSecret) {
		abortMachine(c, http.StatusUnauthorized, "unauthenticated", "Token fehlt oder ist falsch.")
		return
	}
	var req ProjectChangedRequest
	if err := c.ShouldBindJSON(&req); err != nil || strings.TrimSpace(req.ProjectID) == "" {
		abortMachine(c, http.StatusBadRequest, "invalid", "project_id fehlt.")
		return
	}
	node := strings.TrimSpace(req.ProjectID)
	kind := strings.TrimSpace(req.Kind)
	if kind != ProjectCreated && kind != ProjectDeleted {
		kind = ProjectChanged
	}
	s.log.Infow("project changed (webhook)", "project", node, "kind", kind, "source", req.Source)
	s.onProject(node, kind)
	c.Status(http.StatusAccepted)
}
