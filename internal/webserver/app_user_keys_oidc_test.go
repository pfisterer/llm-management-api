package webserver

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pfisterer/cloud-self-service-golib/oidcauth"
	"go.uber.org/zap"

	"github.com/pfisterer/llm-management-api/internal/llm/keys"
)

const (
	oidcTestIssuer = "https://sso.example/realms/test"
	oidcTestClient = "overleaf-client"
)

// realm is a test Keycloak: its key set over HTTP and ID tokens signed with its key.
type realm struct {
	jwks string
	key  *rsa.PrivateKey
}

func newRealm(t *testing.T) *realm {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kty": "RSA", "kid": "k1", "alg": "RS256", "use": "sig", "n": b64(key.N.Bytes()), "e": b64(big.NewInt(int64(key.E)).Bytes())}}})
	}))
	t.Cleanup(srv.Close)
	return &realm{jwks: srv.URL, key: key}
}

// idToken signs an ID token of member@dhbw.de (sub s-1) for the Overleaf client with key, the claims changed by over (nil value = claim removed).
func (r *realm) idToken(t *testing.T, key *rsa.PrivateKey, over map[string]any) string {
	t.Helper()
	c := map[string]any{"iss": oidcTestIssuer, "aud": oidcTestClient, "azp": oidcTestClient, "exp": time.Now().Add(5 * time.Minute).Unix(), "iat": time.Now().Unix(), "sub": "s-1", "email": "member@dhbw.de", "email_verified": true}
	for k, v := range over {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	part := func(v any) string {
		raw, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	signing := part(map[string]string{"alg": "RS256", "kid": "k1", "typ": "JWT"}) + "." + part(c)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}

// oidcUserKeyServer is userKeyServer with overleaf bound to its client: a person's key only against their ID token.
func oidcUserKeyServer(t *testing.T, r *realm, mods ...func(*Options)) (http.Handler, *fakeLite) {
	t.Helper()
	v, err := oidcauth.New(oidcauth.Config{IssuerURL: oidcTestIssuer, ClientID: oidcTestClient, JWKSURL: r.jwks, ExpiryLeeway: 30 * time.Second}, zap.NewNop().Sugar())
	if err != nil {
		t.Fatal(err)
	}
	return userKeyServer(t, append([]func(*Options){func(o *Options) {
		o.Apps["overleaf"] = AppConfig{Token: appTok, UserKeys: true, OIDCClientID: oidcTestClient}
		o.AppVerifiers = map[string]TokenVerifier{"overleaf": v}
	}}, mods...)...)
}

func userKeyBody(user, sub, idToken string) string {
	b, _ := json.Marshal(map[string]string{"user": user, "subject": sub, "id_token": idToken})
	return string(b)
}

// With oidc_client_id the app token alone gets no key: only a valid, unexpired ID token of exactly that person, signed by the realm and issued to the app's client.
func TestAppUserKeyIDToken(t *testing.T) {
	r := newRealm(t)
	h, f := oidcUserKeyServer(t, r)
	stranger, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	valid := r.idToken(t, r.key, nil)
	forged := r.idToken(t, stranger, nil)
	tampered := func() string {
		p := strings.Split(valid, ".")
		other := strings.Split(r.idToken(t, r.key, map[string]any{"email": "kurs@dhbw.de", "sub": "s-2"}), ".")
		return p[0] + "." + other[1] + "." + p[2]
	}()
	for _, tc := range []struct {
		name, body string
	}{
		{"app token only", `{"user":"member@dhbw.de","subject":"s-1"}`},
		{"empty id_token", userKeyBody("member@dhbw.de", "s-1", " ")},
		{"no JWT", userKeyBody("member@dhbw.de", "s-1", "not-a-token")},
		{"bad signature (unpublished key)", userKeyBody("member@dhbw.de", "s-1", forged)},
		{"bad signature (claims swapped)", userKeyBody("kurs@dhbw.de", "s-2", tampered)},
		{"expired", userKeyBody("member@dhbw.de", "s-1", r.idToken(t, r.key, map[string]any{"exp": time.Now().Add(-2 * time.Minute).Unix()}))},
		{"no exp", userKeyBody("member@dhbw.de", "s-1", r.idToken(t, r.key, map[string]any{"exp": nil}))},
		{"wrong audience", userKeyBody("member@dhbw.de", "s-1", r.idToken(t, r.key, map[string]any{"aud": "librechat"}))},
		{"audience of several clients, azp another", userKeyBody("member@dhbw.de", "s-1", r.idToken(t, r.key, map[string]any{"aud": []string{"librechat", oidcTestClient}, "azp": "librechat"}))},
		{"wrong issuer", userKeyBody("member@dhbw.de", "s-1", r.idToken(t, r.key, map[string]any{"iss": "https://sso.example/realms/other"}))},
		{"wrong person (e-mail)", userKeyBody("kurs@dhbw.de", "", valid)},
		{"wrong person (sub)", userKeyBody("member@dhbw.de", "s-2", valid)},
		{"e-mail not verified", userKeyBody("member@dhbw.de", "s-1", r.idToken(t, r.key, map[string]any{"email_verified": false}))},
	} {
		if code, out := treeDo(h, "POST", "/v1/apps/overleaf/user-key", appTok, tc.body); code != http.StatusUnauthorized {
			t.Errorf("%s: %d %s, want 401", tc.name, code, out)
		}
	}
	if len(f.keys) != 0 || len(f.users) != 0 {
		t.Fatalf("refused requests made something: %v %v", f.users, f.keys)
	}
	// The ID token does not replace the app token.
	if code, _ := treeDo(h, "POST", "/v1/apps/overleaf/user-key", "", userKeyBody("member@dhbw.de", "s-1", valid)); code != http.StatusUnauthorized {
		t.Fatalf("ID token without the app token: %d", code)
	}

	want := keys.AppUserKey("master-key", "overleaf", "kc-s-1")
	for name, body := range map[string]string{
		"valid with sub":            userKeyBody(" Member@DHBW.de ", "s-1", valid),
		"valid, sub from the token": userKeyBody("member@dhbw.de", "", valid),
		"expired within the leeway": userKeyBody("member@dhbw.de", "s-1", r.idToken(t, r.key, map[string]any{"exp": time.Now().Add(-10 * time.Second).Unix()})),
		"audience list with azp":    userKeyBody("member@dhbw.de", "s-1", r.idToken(t, r.key, map[string]any{"aud": []string{oidcTestClient, "account"}})),
	} {
		if r := userKey(t, h, body); r.Key != want || r.Reason != "" {
			t.Errorf("%s: %+v", name, r)
		}
	}
	if u := f.users["kc-s-1"]; u == nil || u["user_email"] != "member@dhbw.de" {
		t.Fatalf("user = %v", u)
	}
}

// An app bound to a client whose verifier is missing hands out nothing (503), never a key on the app token alone.
func TestAppUserKeyIDTokenNoVerifier(t *testing.T) {
	r := newRealm(t)
	h, f := userKeyServer(t, func(o *Options) {
		o.Apps["overleaf"] = AppConfig{Token: appTok, UserKeys: true, OIDCClientID: oidcTestClient}
	})
	if code, out := treeDo(h, "POST", "/v1/apps/overleaf/user-key", appTok, userKeyBody("member@dhbw.de", "s-1", r.idToken(t, r.key, nil))); code != http.StatusServiceUnavailable {
		t.Fatalf("%d %s, want 503", code, out)
	}
	if len(f.keys) != 0 {
		t.Fatalf("keys = %v", f.keys)
	}
}

func TestParseAppsOIDCClientID(t *testing.T) {
	apps, err := ParseApps(`{"overleaf": {"token": "` + appTok + `", "user_keys": true, "oidc_client_id": " dhbw-sharelatex "}}`)
	if err != nil || apps["overleaf"].OIDCClientID != "dhbw-sharelatex" {
		t.Fatalf("%v %v", apps, err)
	}
	if _, err := ParseApps(`{"overleaf": {"token": "` + appTok + `", "projects": ["p_1"], "oidc_client_id": "dhbw-sharelatex"}}`); err == nil {
		t.Fatal("oidc_client_id without user_keys accepted")
	}
}
