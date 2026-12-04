package keys

import (
	"context"
	"regexp"
	"strings"

	"github.com/pfisterer/llm-management-api/internal/llm/litellm"
)

// AppKey is the LiteLLM key a server-side application (e.g. the Overleaf pilot) uses for one project: derived like the workspace keys (HMAC under the master key) from the app's name and the project, so the app gets the same key on every rollout and nothing is stored; a key deleted in LiteLLM comes back on the app's next request.
func AppKey(masterKey, app, project string) string {
	return derivedKey(masterKey, "sk-app-", "app:"+app+":"+project)
}

// appNamePattern is what an app's name may be: it becomes part of the LiteLLM user id and the key's alias.
var appNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)

// ValidAppName tells whether name may name an app (lower-case letters, digits and dashes, starting with a letter, at most 31 characters).
func ValidAppName(name string) bool { return appNamePattern.MatchString(name) }

// AppUserID is the LiteLLM user an app's keys belong to: a service user without e-mail, which the budget sync leaves alone (it belongs to no person). Its own budget is 0 like a person's, so the key spends only its project's team budget.
func AppUserID(app string) string { return "app-" + app }

// appAlias is the name of an app's key for a project in LiteLLM (with the owner tag, see ownAlias).
func appAlias(app, project string) string { return "app-" + app + "-" + project }

// EnsureAppKey makes sure the app's service user exists and has the app's key in the project's pool, with the pool's key budget, and returns it. A pool without tokens (the project ended or has none) gives ErrNotEligible; a key left from before then stays where it is, its team's budget of 0 stops it.
func (s *Service) EnsureAppKey(ctx context.Context, app string, pool Pool, masterKey string) (string, error) {
	if pool.MTokens <= 0 {
		return "", ErrNotEligible
	}
	uid := AppUserID(app)
	_, _, found, err := s.lite.GetUser(ctx, uid)
	if err != nil {
		return "", err
	}
	if !found {
		// No e-mail: a service user, never one of the people the budget sync goes through; no rate limits of its own (userQuota), the team's apply.
		if err := s.lite.NewUser(ctx, uid, "", Grant{Pools: []Pool{pool}}.userQuota(nil), map[string]any{"source": "llm-management-api", "purpose": "app", "app": app}); err != nil {
			return "", err
		}
	}
	key := AppKey(masterKey, app, pool.Slug)
	if found, err := s.keepDerivedKey(ctx, uid, key, pool, "app"); err != nil {
		return "", err
	} else if found {
		return key, nil
	}
	meta := map[string]any{"created_by": "llm-management-api", "purpose": "app", "app": app, "project": pool.Slug}
	if err := s.createDerivedKey(ctx, uid, key, pool, appAlias(app, pool.Slug), meta); err != nil {
		return "", err
	}
	return key, nil
}

// AppUserKey is the LiteLLM key an app (configured with user_keys, e.g. the Overleaf pilot) uses on behalf of one person: derived like the app's project keys, with the person's LiteLLM user id in the context, so the app gets the same key on every request and nothing is stored. It is the person's key: owned by their LiteLLM user and drawing from their default project's pool, like the chat key, so their own LLM tokens and limits apply.
func AppUserKey(masterKey, app, userID string) string {
	return derivedKey(masterKey, "sk-app-", "app:"+app+":user:"+userID)
}

// appUserPrefix starts the name of an app's key in a person's key list (app-<app>); reserved, a person cannot name a key of their own so.
const appUserPrefix = "app-"

// appUserAlias is the name of the app's key in the person's key list (with the owner tag, see ownAlias).
func appUserAlias(app string) string { return appUserPrefix + app }

// appOfAlias is the app of an alias (shown name) app-<app>; false for every other name.
func appOfAlias(alias string) (string, bool) {
	app, ok := strings.CutPrefix(shownName(alias), appUserPrefix)
	return app, ok && ValidAppName(app)
}

// appOf is the app of a person's app key; false for every other key.
func appOf(k litellm.Key) (string, bool) {
	if k.Alias == nil || isChatAlias(*k.Alias) {
		return "", false
	}
	return appOfAlias(*k.Alias)
}

// EnsureAppUserKey makes sure the person exists in LiteLLM with their quota and has the app's key in the pool of their default project (the chat key's), with that pool's key budget, and returns it with the pool. A key in another pool (the default changed) is moved. Without any pool: ErrNotEligible.
func (s *Service) EnsureAppUserKey(ctx context.Context, app string, p Person, g Grant, masterKey string) (string, Pool, error) {
	uid := p.UserID()
	info, _, err := s.reconcile(ctx, p, g)
	if err != nil {
		return "", Pool{}, err
	}
	pool, ok := g.defaultPool(info)
	if !ok {
		return "", Pool{}, ErrNotEligible
	}
	key := AppUserKey(masterKey, app, uid)
	if found, err := s.keepDerivedKey(ctx, uid, key, pool, "app"); err != nil {
		return "", Pool{}, err
	} else if found {
		return key, pool, nil
	}
	meta := map[string]any{"created_by": "llm-management-api", "purpose": "app", "app": app}
	if err := s.createDerivedKey(ctx, uid, key, pool, appUserAlias(app), meta); err != nil {
		return "", Pool{}, err
	}
	return key, pool, nil
}
