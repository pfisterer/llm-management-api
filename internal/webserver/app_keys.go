package webserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/pfisterer/cloud-self-service-golib/authn"
	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
	"github.com/pfisterer/llm-management-api/internal/llm/keys"
	"golang.org/x/time/rate"
)

// AppConfig is a server-side application that fetches its LLM key here (POST /v1/apps/{app}/key), e.g. the Overleaf pilot: its own token and the projects of the budget tree (nodes, p_…) whose pools it may draw from. Not a person: the key belongs to the app's service user (keys.AppUserID) and spends the project's LLM tokens.
type AppConfig struct {
	Token    string   `json:"token"`
	Projects []string `json:"projects"`
}

// appTokenMinLen is the shortest app token accepted: the route is on the public API host, the token is its only protection.
const appTokenMinLen = 32

// ParseApps reads APP_KEYS: a JSON object of app name to AppConfig, e.g. {"overleaf": {"token": "…", "projects": ["p_…"]}}; empty = no apps. Every app needs a valid name (keys.ValidAppName), a token of at least 32 characters used by no other app, and at least one project.
func ParseApps(raw string) (map[string]AppConfig, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var apps map[string]AppConfig
	if err := json.Unmarshal([]byte(raw), &apps); err != nil {
		return nil, errors.New("APP_KEYS is no JSON object of app name to {token, projects}")
	}
	tokens := map[string]bool{}
	for name, a := range apps {
		if !keys.ValidAppName(name) {
			return nil, fmt.Errorf("APP_KEYS: %q is no valid app name (a-z, 0-9, -)", name)
		}
		a.Token = strings.TrimSpace(a.Token)
		if len(a.Token) < appTokenMinLen {
			return nil, fmt.Errorf("APP_KEYS: the token of %s is shorter than %d characters", name, appTokenMinLen)
		}
		if tokens[a.Token] {
			return nil, fmt.Errorf("APP_KEYS: the token of %s is another app's as well", name)
		}
		tokens[a.Token] = true
		var projects []string
		for _, p := range a.Projects {
			if p = strings.TrimSpace(p); p != "" {
				projects = append(projects, p)
			}
		}
		if len(projects) == 0 {
			return nil, fmt.Errorf("APP_KEYS: %s has no projects", name)
		}
		a.Projects = projects
		apps[name] = a
	}
	return apps, nil
}

// appLimits bounds the app route: all requests together (also those with a wrong token or an unknown app, against guessing) and, once authenticated, each app on its own. An app asks once per rollout; these leave plenty of room for that and none for a flood.
type appLimits struct {
	all  *rate.Limiter
	mu   sync.Mutex
	apps map[string]*rate.Limiter
}

func newAppLimits() *appLimits {
	return &appLimits{all: rate.NewLimiter(rate.Every(time.Second), 20), apps: map[string]*rate.Limiter{}}
}

func (l *appLimits) app(name string) *rate.Limiter {
	l.mu.Lock()
	defer l.mu.Unlock()
	lim, ok := l.apps[name]
	if !ok {
		lim = rate.NewLimiter(rate.Every(6*time.Second), 10)
		l.apps[name] = lim
	}
	return lim
}

func tooMany(c *gin.Context) {
	c.Header("Retry-After", strconv.Itoa(10))
	abortMachine(c, http.StatusTooManyRequests, "rate_limited", "Zu viele Anfragen, bitte später erneut.")
}

// AppKeyRequest names the project whose LLM tokens the key draws from: its node in the budget tree (the ID of the self-service project, p_…).
type AppKeyRequest struct {
	Project string `json:"project" binding:"required" example:"p_7841d99e-68a2-47b7-88a5-1ab55180f4f5"`
}

// AppKeyResponse is the app's key for the project; it spends the project's LLM tokens within the project's limits.
type AppKeyResponse struct {
	Key        string `json:"key" example:"sk-app-…"`
	Project    string `json:"project" example:"p_7841d99e-68a2-47b7-88a5-1ab55180f4f5"`
	LLMProject string `json:"llm_project" example:"t-7841d99e-68a2-47b7-88a5-1ab55180f4f5"`
	BaseURL    string `json:"base_url,omitempty" example:"https://api.llm.services.dhbw.cloud/v1"`
}

// createAppKey godoc
//
//	@ID				createAppKey
//	@Summary		LLM key of a server-side application
//	@Description	For a configured application (APP_KEYS, e.g. overleaf) with its own token, not for people: the key of the app for one of its projects, derived from the master key (the same on every call) and made in the project's pool if need be, so it spends the project's LLM tokens within the project's limits. Only projects configured for the app; a project without LLM tokens gets 409. Rate-limited.
//	@Tags			apps
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			app		path		string			true	"the app's name"
//	@Param			request	body		AppKeyRequest	true	"the project"
//	@Success		200		{object}	AppKeyResponse
//	@Failure		400		{object}	ErrorResponse
//	@Failure		401		{object}	ErrorResponse
//	@Failure		403		{object}	ErrorResponse
//	@Failure		404		{object}	ErrorResponse
//	@Failure		409		{object}	ErrorResponse
//	@Failure		429		{object}	ErrorResponse
//	@Failure		502		{object}	ErrorResponse
//	@Router			/v1/apps/{app}/key [post]
func (s *Server) createAppKey(c *gin.Context) {
	if !s.appLim.all.Allow() {
		tooMany(c)
		return
	}
	name := c.Param("app")
	app, ok := s.apps[name]
	// An unknown app and a wrong token answer alike, so the names of the apps are not told.
	if !ok || !authn.BearerIs(c.GetHeader("Authorization"), app.Token) {
		abortMachine(c, http.StatusUnauthorized, "unauthenticated", "Token fehlt oder ist falsch.")
		return
	}
	if !s.appLim.app(name).Allow() {
		tooMany(c)
		return
	}
	var req AppKeyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		abortMachine(c, http.StatusBadRequest, "invalid", "project fehlt.")
		return
	}
	node := strings.TrimSpace(req.Project)
	if !slices.Contains(app.Projects, node) {
		s.log.Warnw("app key: project not configured for the app", "app", name, "project", node)
		abortMachine(c, http.StatusForbidden, "forbidden", "Dieses Projekt ist für die Anwendung nicht freigegeben.")
		return
	}
	ctx := c.Request.Context()
	pool, found, err := s.ws.LLMPoolOfNode(ctx, node)
	if err != nil {
		s.log.Errorw("app key: projects not readable", "app", name, "project", node, "error", err)
		abortMachine(c, http.StatusServiceUnavailable, "unavailable", "Projekte konnten gerade nicht gelesen werden.")
		return
	}
	if !found {
		abortMachine(c, http.StatusNotFound, "not_found", "Das Projekt ist im KI-Dienst nicht bekannt.")
		return
	}
	// The project's effective limits and models, as for its members' keys (LLMQuota.toPools).
	key, err := s.keys.EnsureAppKey(ctx, name, s.quota.toPools([]workspace.LLMPool{pool})[0], s.master)
	if errors.Is(err, keys.ErrNotEligible) {
		abortMachine(c, http.StatusConflict, "no_llm", "Das Projekt hat keine LLM-Tokens (Kontingent im Self-Service-Portal buchen).")
		return
	}
	if err != nil {
		s.log.Errorw("app key: not made", "app", name, "project", node, "error", err)
		abortMachine(c, http.StatusBadGateway, "upstream", "Key konnte nicht angelegt werden.")
		return
	}
	s.log.Infow("app key handed out", "app", name, "project", node, "llm_project", pool.Slug)
	c.JSON(http.StatusOK, AppKeyResponse{Key: key, Project: node, LLMProject: pool.Slug, BaseURL: s.apiURL})
}
