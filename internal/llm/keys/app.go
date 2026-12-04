package keys

import (
	"context"
	"regexp"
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
