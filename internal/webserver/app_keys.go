package webserver

import (
	"encoding/base64"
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
	"github.com/pfisterer/cloud-self-service-golib/oidcauth"
	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
	"github.com/pfisterer/llm-management-api/internal/llm/keys"
	"golang.org/x/time/rate"
)

// AppConfig is a server-side application that fetches its LLM keys here, e.g. the Overleaf pilot, with its own token. Projects are the projects of the budget tree (nodes, p_…) whose pools it may draw from with a key of its own (POST /v1/apps/{app}/key; the key belongs to the app's service user keys.AppUserID and spends the project's LLM tokens). UserKeys lets it fetch a person's key instead (POST /v1/apps/{app}/user-key; the key belongs to the person and spends their LLM tokens, see keys.EnsureAppUserKey). OIDCClientID, when set, is the app's client in the realm: a person's key is then handed out only against an ID token of exactly that person issued to this client (id_token), so the app token alone gets no key and a leaked app token is no key to everybody's LLM tokens.
type AppConfig struct {
	Token        string   `json:"token"`
	Projects     []string `json:"projects"`
	UserKeys     bool     `json:"user_keys"`
	OIDCClientID string   `json:"oidc_client_id,omitempty"`
}

// appTokenMinLen is the shortest app token accepted: the route is on the public API host, the token is its only protection.
const appTokenMinLen = 32

// ParseApps reads APP_KEYS: a JSON object of app name to AppConfig, e.g. {"overleaf": {"token": "…", "user_keys": true, "oidc_client_id": "dhbw-sharelatex"}} or {"overleaf": {"token": "…", "projects": ["p_…"]}}; empty = no apps. Every app needs a valid name (keys.ValidAppName), a token of at least 32 characters used by no other app, and at least one project or user_keys.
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
		if len(projects) == 0 && !a.UserKeys {
			return nil, fmt.Errorf("APP_KEYS: %s has neither projects nor user_keys", name)
		}
		a.Projects = projects
		a.OIDCClientID = strings.TrimSpace(a.OIDCClientID)
		if a.OIDCClientID != "" && !a.UserKeys {
			return nil, fmt.Errorf("APP_KEYS: %s has oidc_client_id without user_keys (it only applies to a person's key)", name)
		}
		apps[name] = a
	}
	return apps, nil
}

// appLimits bounds an app route: all requests together (also those with a wrong token or an unknown app, against guessing) and, once authenticated, each app on its own. An app asks for its own key once per rollout; newAppLimits leaves plenty of room for that and none for a flood.

type appLimits struct {
	all      *rate.Limiter
	mu       sync.Mutex
	apps     map[string]*rate.Limiter
	appEvery time.Duration
	appBurst int
}

func newAppLimits() *appLimits {
	return &appLimits{all: rate.NewLimiter(rate.Every(time.Second), 20), apps: map[string]*rate.Limiter{}, appEvery: 6 * time.Second, appBurst: 10}
}

// newUserKeyLimits bounds the user-key route: an app asks for each of its users, at most every few minutes per person (it caches the key), so it gets more room than for its own keys, still far from a flood.
func newUserKeyLimits() *appLimits {
	return &appLimits{all: rate.NewLimiter(rate.Every(50*time.Millisecond), 100), apps: map[string]*rate.Limiter{}, appEvery: 100 * time.Millisecond, appBurst: 60}
}

func (l *appLimits) app(name string) *rate.Limiter {
	l.mu.Lock()
	defer l.mu.Unlock()
	lim, ok := l.apps[name]
	if !ok {
		lim = rate.NewLimiter(rate.Every(l.appEvery), l.appBurst)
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

// AppUserKeyRequest names the person whose key the app wants: their e-mail and, when the app knows it (e.g. from its OIDC login), their Keycloak sub; without it the person is looked up by e-mail and must have used the LLM before. IDToken is the person's fresh Keycloak ID token from the app's login, required for an app with oidc_client_id: it must be issued to that client and name this e-mail (and sub).
type AppUserKeyRequest struct {
	User    string `json:"user" binding:"required" example:"max.mustermann@dhbw.de"`
	Subject string `json:"subject,omitempty" example:"0b6e4a1c-2f3d-4e5f-8a9b-0c1d2e3f4a5b"`
	IDToken string `json:"id_token,omitempty" example:"eyJhbGciOiJSUzI1NiIs…"`
}

// AppUserKeyResponse is the person's key for the app, drawing from the LLM project of theirs that the chat uses (their default); an empty Key with a Reason means definitely no key (no LLM tokens, unknown to the LLM service).
type AppUserKeyResponse struct {
	Key        string `json:"key" example:"sk-app-…"`
	LLMProject string `json:"llm_project,omitempty" example:"t-7841d99e-68a2-47b7-88a5-1ab55180f4f5"`
	BaseURL    string `json:"base_url,omitempty" example:"https://api.llm.services.dhbw.cloud/v1"`
	Reason     string `json:"reason,omitempty" example:"Kein Projekt mit LLM-Tokens."`
}

// createAppUserKey godoc
//
//	@ID				createAppUserKey
//	@Summary		LLM key of a person for a server-side application
//	@Description	For a configured application with user_keys (APP_KEYS, e.g. overleaf) with its own token, not for people: the person's key for the app, derived from the master key (the same on every call), owned by the person and made in the pool of their default LLM project (the chat's) if need be, so it spends their own LLM tokens within their limits. A person without LLM tokens, unknown to the LLM service, or whose sub and e-mail do not belong together gets 200 with an empty key and the reason; error statuses only when it could not be found out. An app with oidc_client_id must send the person's ID token (id_token): signed by the realm, issued to that client (aud, azp), not expired and naming this e-mail and sub, else 401 (503 while the realm's keys cannot be fetched). Rate-limited.
//	@Tags			apps
//	@Accept			json
//	@Produce		json
//	@Security		BearerAuth
//	@Param			app		path		string				true	"the app's name"
//	@Param			request	body		AppUserKeyRequest	true	"the person"
//	@Success		200		{object}	AppUserKeyResponse
//	@Failure		400		{object}	ErrorResponse
//	@Failure		401		{object}	ErrorResponse
//	@Failure		403		{object}	ErrorResponse
//	@Failure		429		{object}	ErrorResponse
//	@Failure		502		{object}	ErrorResponse
//	@Failure		503		{object}	ErrorResponse
//	@Router			/v1/apps/{app}/user-key [post]
func (s *Server) createAppUserKey(c *gin.Context) {
	if !s.userKeyLim.all.Allow() {
		tooMany(c)
		return
	}
	name := c.Param("app")
	app, ok := s.apps[name]
	if !ok || !authn.BearerIs(c.GetHeader("Authorization"), app.Token) {
		abortMachine(c, http.StatusUnauthorized, "unauthenticated", "Token fehlt oder ist falsch.")
		return
	}
	if !app.UserKeys {
		abortMachine(c, http.StatusForbidden, "forbidden", "Die Anwendung darf keine Keys für Personen holen.")
		return
	}
	if !s.userKeyLim.app(name).Allow() {
		tooMany(c)
		return
	}
	var req AppUserKeyRequest
	email := ""
	if err := c.ShouldBindJSON(&req); err == nil {
		email = strings.ToLower(strings.TrimSpace(req.User))
	}
	if email == "" || !strings.Contains(email, "@") {
		abortMachine(c, http.StatusBadRequest, "invalid", "user fehlt.")
		return
	}
	ctx := c.Request.Context()
	sub := strings.TrimSpace(req.Subject)
	if app.OIDCClientID != "" {
		tokenSub, ok := s.checkAppIDToken(c, name, app, req.IDToken, email, sub)
		if !ok {
			return
		}
		sub = tokenSub
	}
	given := sub != ""
	if !given {
		found, known, err := s.keys.SubjectOf(ctx, email)
		if err != nil {
			s.log.Errorw("app user key: LiteLLM not reachable", "app", name, "error", err)
			abortMachine(c, http.StatusBadGateway, "upstream", "LiteLLM nicht erreichbar.")
			return
		}
		if !known {
			c.JSON(http.StatusOK, AppUserKeyResponse{Reason: "person unknown to the LLM service"})
			return
		}
		sub = found
	}
	p := keys.Person{Subject: sub, Email: email}
	// A sub handed over with the e-mail must belong to it, else the key would go to another person's LiteLLM user (or make a second one with this e-mail).
	if given {
		err := s.keys.CheckIdentity(ctx, p)
		if errors.Is(err, keys.ErrIdentityMismatch) {
			s.log.Warnw("app user key: sub and e-mail do not belong together", "app", name)
			c.JSON(http.StatusOK, AppUserKeyResponse{Reason: "sub and e-mail do not belong together"})
			return
		}
		if err != nil {
			s.log.Errorw("app user key: identity not checked", "app", name, "error", err)
			abortMachine(c, http.StatusBadGateway, "upstream", "LiteLLM nicht erreichbar.")
			return
		}
	}
	tokens := s.access.Who(ctx, email).Tokens
	g, status, why := s.quota.GrantFor(ctx, tokens)
	// No pool yet: with the person's ID token of the app's client (checked above), the budget tree may create their personal LLM project (LLMAutoProject); the app token alone never asks for one.
	if status == http.StatusForbidden && app.OIDCClientID != "" {
		if auto, ok := s.auto.Grant(ctx, req.IDToken, p, tokens); ok {
			g, status = auto, 0
		}
	}
	if status >= 500 {
		s.log.Errorw("app user key: projects not readable", "app", name, "reason", why.String())
		abortMachine(c, http.StatusServiceUnavailable, "unavailable", why.String())
		return
	}
	if status != 0 {
		c.JSON(http.StatusOK, AppUserKeyResponse{Reason: why.String()})
		return
	}
	key, pool, err := s.keys.EnsureAppUserKey(ctx, name, p, g, s.master)
	if errors.Is(err, keys.ErrNotEligible) {
		c.JSON(http.StatusOK, AppUserKeyResponse{Reason: "no project with LLM tokens"})
		return
	}
	if err != nil {
		s.log.Errorw("app user key: not made", "app", name, "error", err)
		abortMachine(c, http.StatusBadGateway, "upstream", "Key konnte nicht angelegt werden.")
		return
	}
	s.log.Debugw("app user key handed out", "app", name, "llm_project", pool.Slug)
	c.JSON(http.StatusOK, AppUserKeyResponse{Key: key, LLMProject: pool.Slug, BaseURL: s.apiURL})
}

// checkAppIDToken checks the ID token an app with oidc_client_id hands on with a person's key request: signed by the realm, issued to the app's client (aud by the verifier, azp here), not expired (with the verifier's small leeway), with a verified e-mail equal to email and, when the app sent one, a sub equal to sub. It returns the token's sub; otherwise it has answered (401, or 503 while the realm's keys cannot be fetched) and returns false. Neither the token nor its claims are logged.
func (s *Server) checkAppIDToken(c *gin.Context, name string, app AppConfig, raw, email, sub string) (string, bool) {
	v := s.appVerifiers[name]
	if v == nil {
		s.log.Errorw("app user key: no ID token verifier for the app", "app", name)
		abortMachine(c, http.StatusServiceUnavailable, "unavailable", "Anmeldungen können gerade nicht geprüft werden.")
		return "", false
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		abortMachine(c, http.StatusUnauthorized, "unauthenticated", "id_token der Person fehlt.")
		return "", false
	}
	claims, err := v.Verify(c.Request.Context(), raw)
	if errors.Is(err, oidcauth.ErrKeysUnavailable) {
		s.log.Warnw("app user key: realm keys unavailable", "app", name, "error", err)
		abortMachine(c, http.StatusServiceUnavailable, "unavailable", "Anmeldungen können gerade nicht geprüft werden.")
		return "", false
	}
	if err != nil {
		s.log.Warnw("app user key: ID token refused", "app", name, "error", err)
		abortMachine(c, http.StatusUnauthorized, "unauthenticated", "id_token ist ungültig oder abgelaufen.")
		return "", false
	}
	if azp := tokenAZP(raw); azp != "" && azp != app.OIDCClientID {
		s.log.Warnw("app user key: ID token issued to another client (azp)", "app", name)
		abortMachine(c, http.StatusUnauthorized, "unauthenticated", "id_token ist nicht für diese Anwendung ausgestellt.")
		return "", false
	}
	if claims.Identity() != email || claims.Subject == "" || (sub != "" && claims.Subject != sub) {
		s.log.Warnw("app user key: ID token names another person", "app", name)
		abortMachine(c, http.StatusUnauthorized, "unauthenticated", "id_token gehört zu einer anderen Person.")
		return "", false
	}
	return claims.Subject, true
}

// tokenAZP reads the azp claim of a JWT whose signature has been verified already; empty when it has none or cannot be read.
func tokenAZP(raw string) string {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return ""
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var c struct {
		AZP string `json:"azp"`
	}
	if json.Unmarshal(payload, &c) != nil {
		return ""
	}
	return c.AZP
}
