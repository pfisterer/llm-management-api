package webserver

import (
	"context"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/pfisterer/cloud-self-service-golib/authn"
	"github.com/pfisterer/cloud-self-service-golib/msg"
	"github.com/pfisterer/cloud-self-service-golib/page"
	"github.com/pfisterer/llm-management-api/internal/llm/keys"
)

// CreateKeyRequest names the new key and the project whose LLM tokens it spends.
type CreateKeyRequest struct {
	Name string `json:"name" binding:"required" example:"vscode"`
	// Project is the slug of one of the caller's projects with LLM tokens; empty = the caller's default project.
	Project string `json:"project" example:"t-7841d99e-68a2-47b7-88a5-1ab55180f4f5"`
}

// CreateKeyResponse carries the secret — the only time it is ever shown.
type CreateKeyResponse struct {
	Key         string `json:"key" example:"sk-…"`
	Name        string `json:"name" example:"vscode"`
	Project     string `json:"project" example:"t-7841d99e-68a2-47b7-88a5-1ab55180f4f5"`
	ProjectName string `json:"project_name" example:"Machine Learning WWI23SEB"`
}

// DefaultProjectRequest names the caller's default project.
type DefaultProjectRequest struct {
	Project string `json:"project" binding:"required" example:"t-7841d99e-68a2-47b7-88a5-1ab55180f4f5"`
}

// DefaultProjectResponse is the caller's default project after the change.
type DefaultProjectResponse struct {
	Project     string `json:"project" example:"t-7841d99e-68a2-47b7-88a5-1ab55180f4f5"`
	ProjectName string `json:"project_name" example:"Machine Learning WWI23SEB"`
}

// person and grant (pools) of the caller; false (and an answer) when they may not use the LLM.
func (s *Server) personAndGrant(c *gin.Context) (keys.Person, keys.Grant, bool) {
	return s.personAndGrantWith(c, false)
}

// personAndGrantWith is personAndGrant; with auto, a caller without any pool who signed in themself gets their personal LLM project first (LLMAutoProject), with the sign-in of this request.
func (s *Server) personAndGrantWith(c *gin.Context, auto bool) (keys.Person, keys.Grant, bool) {
	cl := caller(c)
	g, status, why := s.quota.GrantFor(c.Request.Context(), cl.Tokens)
	if status == http.StatusForbidden && auto {
		if bearer, ok := ownSignIn(c, cl); ok {
			if got, ok := s.auto.Grant(c.Request.Context(), bearer, keys.Person{Subject: cl.Subject, Email: cl.Email}, cl.Tokens); ok {
				g, status = got, 0
			}
		}
	}
	if status != 0 {
		code := map[int]string{http.StatusForbidden: "no_quota", http.StatusServiceUnavailable: "unavailable"}[status]
		abort(c, status, code, why)
		return keys.Person{}, keys.Grant{}, false
	}
	p, ok := s.keyPerson(c)
	return p, g, ok
}

// ownSignIn is the bearer of a caller who signed in themself (the ID token the self-service BFF forwards): not an API token (aiaas_…, which the budget tree does not take), not a workspace, not an admin acting on somebody's behalf (whose token would name the admin), and with a sub.
func ownSignIn(c *gin.Context, cl Caller) (string, bool) {
	if cl.Actor != "" || cl.ViaAPIToken || cl.ViaWorkspace || cl.Subject == "" {
		return "", false
	}
	bearer, ok := authn.CutBearerPrefix(c.GetHeader("Authorization"))
	return bearer, ok && bearer != ""
}

// notEligible answers a project the caller may not draw LLM tokens from.
func notEligible(c *gin.Context) {
	abort(c, http.StatusForbidden, "project_not_allowed", msg.T("Für dieses Projekt stehen keine LLM-Tokens zur Verfügung: Es gehört nicht zu den eigenen Projekten, ist abgelaufen oder hat keine LLM-Tokens.", "No LLM tokens are available for this project: it is none of your projects, has ended or has no LLM tokens."))
}

// getUsage godoc
//
//	@ID			getUsage
//	@Summary		Quota, limits and keys of the caller
//	@Description	The projects whose LLM tokens the caller may use — each one pool shared by all its members, with its spend, budget and window from LiteLLM, which one is the caller's default, its requests and tokens per minute and models for all its members together, and the short-term budget of each key in it —, and the caller's keys.
//	@Tags			keys
//	@Produce		json
//	@Security		BearerAuth
//	@Success		200	{object}	keys.Usage
//	@Failure		403	{object}	ErrorResponse
//	@Router			/v1/usage [get]
func (s *Server) getUsage(c *gin.Context) {
	p, g, ok := s.personAndGrant(c)
	if !ok {
		return
	}
	u, err := s.keys.Usage(c.Request.Context(), p, g)
	if err != nil {
		s.fail(c, gatewayErrors, "usage", err)
		return
	}
	s.nameWorkspaceKeys(c.Request.Context(), u.Keys)
	c.JSON(http.StatusOK, u)
}

// nameWorkspaceKeys gives the workspace keys the name of their workspace project.
func (s *Server) nameWorkspaceKeys(ctx context.Context, views []keys.KeyView) {
	if s.ws == nil {
		return
	}
	for i := range views {
		if views[i].Workspace == "" {
			continue
		}
		if p, err := s.ws.Get(ctx, views[i].Workspace); err == nil {
			views[i].WorkspaceName = p.Name
		}
	}
}

// listKeys godoc
//
//	@ID			listKeys
//	@Summary	The caller's API keys
//	@Tags		keys
//	@Produce	json
//	@Security	BearerAuth
//	@Param			limit	query		int		false	"page size; default 100, at most 500"
//	@Param			offset	query		int		false	"how many entries to skip"
//	@Success	200	{object}	Page{items=[]keys.KeyView}
//	@Failure	400	{object}	ErrorResponse
//	@Failure	403	{object}	ErrorResponse
//	@Router		/v1/keys [get]
func (s *Server) listKeys(c *gin.Context) {
	r, ok := pageRequest(c)
	if !ok {
		return
	}
	p, g, ok := s.personAndGrant(c)
	if !ok {
		return
	}
	u, err := s.keys.Usage(c.Request.Context(), p, g)
	if err != nil {
		s.fail(c, gatewayErrors, "list keys", err)
		return
	}
	s.nameWorkspaceKeys(c.Request.Context(), u.Keys)
	c.JSON(http.StatusOK, page.Of(u.Keys, r))
}

// createKey godoc
//
//	@ID			createKey
//	@Summary		Create an API key
//	@Description	The name is required and unique per person. The key spends the LLM tokens of the given project (one of the caller's, see getUsage), of the caller's default project when none is given. The secret is returned exactly once.
//	@Tags			keys
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			key	body		CreateKeyRequest	true	"Key"
//	@Success		201	{object}	CreateKeyResponse
//	@Failure		400	{object}	ErrorResponse
//	@Failure		403	{object}	ErrorResponse
//	@Failure		409	{object}	ErrorResponse
//	@Router			/v1/keys [post]
func (s *Server) createKey(c *gin.Context) {
	p, g, ok := s.personAndGrantWith(c, true)
	if !ok {
		return
	}
	var req CreateKeyRequest
	_ = c.ShouldBindJSON(&req)
	secret, v, err := s.keys.Create(c.Request.Context(), p, g, req.Name, req.Project)
	switch {
	case errors.Is(err, keys.ErrNameRequired):
		abort(c, http.StatusBadRequest, "name_required", msg.T("Bitte einen Namen für den API Key angeben, z. B. „laptop“ oder „vscode“.", "Please give a name for the API key, e.g. “laptop” or “vscode”."))
	case errors.Is(err, keys.ErrNotEligible):
		notEligible(c)
	case errors.Is(err, keys.ErrTooManyKeys):
		abort(c, http.StatusConflict, "too_many_keys", msg.T("Höchstzahl an API Keys erreicht. Bitte zuerst einen alten löschen.", "Maximum number of API keys reached. Please delete an old one first."))
	case errors.Is(err, keys.ErrNameReserved):
		abort(c, http.StatusBadRequest, "name_reserved", msg.T("Diese Bezeichnung ist für automatische Keys reserviert (DHBW-Chat, Workspaces).", "This name is reserved for automatic keys (DHBW chat, workspaces)."))
	case errors.Is(err, keys.ErrDuplicate):
		abort(c, http.StatusConflict, "duplicate", msg.T("Diese Bezeichnung ist schon für einen anderen eigenen Key vergeben.", "This name is already used for another key of yours."))
	case err != nil:
		s.fail(c, gatewayErrors, "create key", err)
	default:
		c.JSON(http.StatusCreated, CreateKeyResponse{Key: secret, Name: v.Name, Project: v.Project, ProjectName: v.ProjectName})
	}
}

// setDefaultProject godoc
//
//	@ID			setDefaultProject
//	@Summary		Set the caller's default project
//	@Description	The project whose LLM tokens the chat and new API keys use when no project is named; one of the caller's projects with LLM tokens. The chat moves to it right away.
//	@Tags			keys
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			project	body		DefaultProjectRequest	true	"Project"
//	@Success		200		{object}	DefaultProjectResponse
//	@Failure		400		{object}	ErrorResponse
//	@Failure		403		{object}	ErrorResponse
//	@Router			/v1/keys/default-project [put]
func (s *Server) setDefaultProject(c *gin.Context) {
	p, g, ok := s.personAndGrant(c)
	if !ok {
		return
	}
	var req DefaultProjectRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		abort(c, http.StatusBadRequest, "project_required", msg.T("Bitte ein Projekt angeben.", "Please give a project."))
		return
	}
	pool, err := s.keys.SetDefaultProject(c.Request.Context(), p, g, req.Project)
	switch {
	case errors.Is(err, keys.ErrNotEligible):
		notEligible(c)
	case err != nil:
		s.fail(c, gatewayErrors, "set default project", err)
	default:
		c.JSON(http.StatusOK, DefaultProjectResponse{Project: pool.Slug, ProjectName: pool.Name})
	}
}

// deleteKey godoc
//
//	@ID			deleteKey
//	@Summary	Delete one of the caller's API keys
//	@Tags		keys
//	@Security	BearerAuth
//	@Param		id	path	string	true	"Key id (from the key list, not the secret)"
//	@Success	204
//	@Failure	404	{object}	ErrorResponse
//	@Router		/v1/keys/{id} [delete]
func (s *Server) deleteKey(c *gin.Context) {
	p, ok := s.keyPerson(c)
	if !ok {
		return
	}
	err := s.keys.Delete(c.Request.Context(), p, c.Param("id"))
	switch {
	case errors.Is(err, keys.ErrNotFound):
		abort(c, http.StatusNotFound, "not_found", msg.T("API Key nicht gefunden.", "API key not found."))
	case err != nil:
		s.fail(c, gatewayErrors, "delete key", err)
	default:
		c.Status(http.StatusNoContent)
	}
}
