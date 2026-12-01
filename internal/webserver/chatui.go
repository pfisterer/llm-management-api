package webserver

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/pfisterer/llm-management-api/internal/llm/modeldesc"
	"github.com/pfisterer/llm-management-api/internal/llm/served"
	"go.uber.org/zap"
)

// ChatUIOptions configures the chat UI's side channel.
type ChatUIOptions struct {
	Served served.Store
	// JWTSecret is LibreChat's JWT_SECRET: the bar sends LibreChat's own access token, which is checked with it (HS256). Empty = every request is refused.
	JWTSecret string
	// Descriptions, optional, adds the served model's summary, parameters, quantisation and licence (the model descriptions admins keep).
	Descriptions modeldesc.Store
	// Sources is the maintained table served model -> Hugging Face repository (CHAT_MODEL_SOURCES, from the inventory); a model without an entry gets no link, unless its description's source URL is a Hugging Face page.
	Sources map[string]string
	Log          *zap.SugaredLogger
	// now is for tests.
	now func() time.Time
}

// chatUIAnswers is how many answers of a conversation the bar gets at most (the newest).
const chatUIAnswers = 200

// ChatUIPrefix is where the side channel lives on the chat UI's host name (an ingress path of LibreChat's host to this listener).
const ChatUIPrefix = "/dhbw-chat/api/"

// ChatUIRouter is the chat UI's side channel: the DHBW bar injected into LibreChat asks here which model answered in the open conversation (recorded by the chat exchange, ChatOptions.Served). It runs in the browser on LibreChat's origin and sends LibreChat's access token (a JWT with LibreChat's user id, signed with JWT_SECRET); a person only ever gets their own conversations, because the records are looked up under the token's user id. The answer names alias, model group and served model, never a deployment's address.
func ChatUIRouter(o ChatUIOptions) http.Handler {
	if o.now == nil {
		o.now = time.Now
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	mux.HandleFunc("GET "+ChatUIPrefix+"served-models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if o.JWTSecret == "" || o.Served == nil {
			chatUIError(w, http.StatusServiceUnavailable, "not configured")
			return
		}
		user, err := libreChatUser(r.Header.Get("Authorization"), o.JWTSecret, o.now())
		if err != nil {
			chatUIError(w, http.StatusUnauthorized, "invalid token")
			return
		}
		conv := r.URL.Query().Get("conversation")
		if !served.ValidID(conv) {
			chatUIError(w, http.StatusBadRequest, "conversation missing or invalid")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		list, err := o.Served.List(ctx, user, conv, chatUIAnswers)
		if err != nil {
			o.Log.Warnw("chat ui: served models not read", "error", err)
			chatUIError(w, http.StatusServiceUnavailable, "not available")
			return
		}
		type answer struct {
			served.Record
			Summary      string `json:"summary,omitempty"`
			Parameters   string `json:"parameters,omitempty"`
			Quantisation string `json:"quantisation,omitempty"`
			License      string `json:"license,omitempty"`
			// HuggingFace is the model's page there, HuggingFaceRepo its name ("Qwen/Qwen3.6-35B-A3B").
			HuggingFace     string `json:"huggingface_url,omitempty"`
			HuggingFaceRepo string `json:"huggingface_repo,omitempty"`
		}
		out := struct {
			Conversation string   `json:"conversation_id"`
			Answers      []answer `json:"answers"`
		}{Conversation: conv, Answers: make([]answer, 0, len(list))}
		var descs map[string]modeldesc.Description
		if o.Descriptions != nil && len(list) > 0 {
			if all, err := o.Descriptions.List(ctx); err == nil {
				descs = modeldesc.ByModel(all)
			}
		}
		for _, rec := range list {
			d := descs[rec.Model]
			a := answer{Record: rec, Summary: d.Summary, Parameters: d.Parameters, Quantisation: d.Quantisation, License: d.License}
			if repo := o.Sources[rec.Model]; served.HuggingFaceURL(repo) != "" {
				a.HuggingFace, a.HuggingFaceRepo = served.HuggingFaceURL(repo), repo
			} else if repo, ok := strings.CutPrefix(d.SourceURL, "https://huggingface.co/"); ok && served.HuggingFaceURL(repo) != "" {
				a.HuggingFace, a.HuggingFaceRepo = served.HuggingFaceURL(repo), repo
			}
			out.Answers = append(out.Answers, a)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(out)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { chatUIError(w, http.StatusNotFound, "not found") })
	return mux
}

func chatUIError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

var errChatUIToken = errors.New("invalid token")

// libreChatUser checks LibreChat's access token (Authorization: Bearer <JWT>) and returns its user id. LibreChat signs it with HS256 and JWT_SECRET (generateToken: id, username, provider, email, exp). Only that algorithm is accepted, exp must be set and in the future, and a token with a scope (LibreChat's agent trigger tokens) is refused: those are not a person's session. Revocation is not seen here (logout keeps a token valid until exp, 15 minutes by default) — acceptable for what the side channel tells.
func libreChatUser(authz, secret string, now time.Time) (string, error) {
	tok, ok := strings.CutPrefix(strings.TrimSpace(authz), "Bearer ")
	if !ok {
		return "", errChatUIToken
	}
	parts := strings.Split(strings.TrimSpace(tok), ".")
	if len(parts) != 3 {
		return "", errChatUIToken
	}
	var hdr struct {
		Alg string `json:"alg"`
	}
	if raw, err := base64.RawURLEncoding.DecodeString(parts[0]); err != nil || json.Unmarshal(raw, &hdr) != nil || hdr.Alg != "HS256" {
		return "", errChatUIToken
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", errChatUIToken
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return "", errChatUIToken
	}
	var claims struct {
		ID    string   `json:"id"`
		Exp   *float64 `json:"exp"`
		Nbf   *float64 `json:"nbf"`
		Scope any      `json:"scope"`
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(raw, &claims) != nil {
		return "", errChatUIToken
	}
	t := float64(now.Unix())
	if claims.Exp == nil || *claims.Exp <= t || (claims.Nbf != nil && *claims.Nbf > t+60) || claims.Scope != nil || !served.ValidID(claims.ID) {
		return "", errChatUIToken
	}
	return claims.ID, nil
}
