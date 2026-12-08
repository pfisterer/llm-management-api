package webserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/pfisterer/cloud-self-service-golib/authn"
	"github.com/pfisterer/llm-management-api/internal/access"
	"github.com/pfisterer/llm-management-api/internal/llm/keys"
	"github.com/pfisterer/llm-management-api/internal/llm/litellm"
	"github.com/pfisterer/llm-management-api/internal/llm/served"
	"github.com/pfisterer/llm-management-api/internal/platform/ttlcache"
	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"
)

// ChatOptions configures the chat exchange.
type ChatOptions struct {
	Access *access.Service
	Keys   *keys.Service
	// Quota decides the pools (from the projects).
	Quota     LLMQuota
	Gateway   string // LiteLLM inference gateway, e.g. http://litellm-gateway:4000
	MasterKey string // derives the chat keys (see keys.ChatKey)
	// Token is the shared secret LibreChat sends as its API key (Authorization: Bearer <token>, from its Secret); empty = every request is refused.
	Token string
	// Served remembers which model answered (x-litellm-model-name) per person, conversation and answer, for the chat UI's bar (ChatUIRouter); nil = nothing is remembered.
	Served served.Store
	// Deployments, optional, gives the answering deployment's context (model_info.max_input_tokens/max_output_tokens, found by x-litellm-model-id) to the record.
	Deployments DeploymentSource
	// AutoProject gets a person without any LLM pool their personal LLM project (LLMAutoProject), with the person's ID token LibreChat sends in X-LibreChat-User-Id-Token (librechat.yaml: {{LIBRECHAT_OPENID_ID_TOKEN}}, which LibreChat fills only with OPENID_REUSE_TOKENS); nil, or no such header, = as before.
	AutoProject *LLMAutoProject
	Log         *zap.SugaredLogger
}

// chatKeyTTL is how long a person's access and key count as checked. Every expiry asks the projects again — not only when the key is created, or whoever left their project would keep chatting as long as the key exists.
const chatKeyTTL = 10 * time.Minute

// Up to 64 MiB: a document travels base64-encoded, a third larger than the file.
const chatBodyLimit = 64 << 20

// ChatRouter serves inference for the chat UI (LibreChat) under the LiteLLM key
// of the signed-in person. LibreChat calls LiteLLM server-side, so it can only
// use a personal key if something on this path swaps it in: LibreChat sends the
// identity as headers ({{LIBRECHAT_USER_OPENIDID}} = Keycloak sub,
// {{LIBRECHAT_USER_EMAIL}}), and this exchange answers with the person's key.
// The project's limits therefore apply exactly as for the person's own API keys in it, and spend lands in the project's pool.
//
// Trust in those headers rests on two things: the shared token LibreChat sends as its API key (Token, compared in constant time), and the NetworkPolicy, by which only the LibreChat pod reaches this listener (a listener of its own for that). The token keeps out what else runs in that pod on behalf of people, e.g. HTTP calls of agents. On top, sub and e-mail must belong together (keys.CheckIdentity).
func ChatRouter(o ChatOptions) http.Handler {
	target, err := url.Parse(strings.TrimRight(o.Gateway, "/"))
	if err != nil || target.Host == "" {
		panic("chat exchange: invalid gateway URL " + o.Gateway)
	}
	ex := &chatExchange{o: o, ok: ttlcache.NewMap[string, string](ttlcache.Options{TTL: chatKeyTTL}),
		deps: ttlcache.NewMap[string, []litellm.Deployment](ttlcache.Options{TTL: chatDeploymentsTTL})}
	ex.proxy = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			r.Out.Host = target.Host
		},
		// Pass server-sent events through as they come: a buffered stream would
		// be minutes of nothing for the person waiting.
		FlushInterval: -1,
		ModifyResponse: func(resp *http.Response) error {
			// Key deleted in LiteLLM meanwhile? Check again next time instead of
			// answering 401 until the cache runs out.
			if resp.StatusCode == http.StatusUnauthorized {
				if uid, _ := resp.Request.Context().Value(chatUIDKey{}).(string); uid != "" {
					ex.forget(uid)
				}
			}
			if resp.StatusCode == http.StatusOK {
				if a, _ := resp.Request.Context().Value(chatAnswerKey{}).(*served.Record); a != nil {
					ex.record(*a, resp.Header)
				}
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return // the browser went away; nothing to answer
			}
			o.Log.Errorw("chat: gateway unreachable", "error", err)
			chatError(w, http.StatusBadGateway, "Gateway nicht erreichbar")
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	mux.HandleFunc("/v1/", ex.serve)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { chatError(w, http.StatusNotFound, "not found") })
	return mux
}

type chatUIDKey struct{}

// chatAnswerKey carries the answer to remember (a *served.Record without the model yet) from serve to ModifyResponse.
type chatAnswerKey struct{}

// LibreChat's ids of the person, the conversation and the answer, as the endpoint DHBW sends them (librechat.yaml: {{LIBRECHAT_USER_ID}}, {{LIBRECHAT_BODY_CONVERSATIONID}}, {{LIBRECHAT_BODY_MESSAGEID}}, {{LIBRECHAT_BODY_PARENTMESSAGEID}}). In the agents path the message id is the answer's (responseMessageId), the parent id the question's.
const (
	hdrLCUser         = "X-Librechat-User-Id"
	hdrLCConversation = "X-Librechat-Conversation-Id"
	hdrLCMessage      = "X-Librechat-Message-Id"
	hdrLCParent       = "X-Librechat-Parent-Message-Id"
	// hdrLCIDToken is the person's Keycloak ID token from LibreChat's sign-in ({{LIBRECHAT_OPENID_ID_TOKEN}}), only for asking the budget tree for their personal LLM project (ChatOptions.AutoProject); never passed on to LiteLLM.
	hdrLCIDToken = "X-Librechat-User-Id-Token"
)

type chatExchange struct {
	o     ChatOptions
	proxy *httputil.ReverseProxy
	// ok is per user id the e-mail that came with the sub when access and key were checked (for chatKeyTTL): another e-mail is checked anew.
	ok *ttlcache.Map[string, string]
	// Two requests of one person at once: only one creates the key, or the
	// second fails on the key the first has just taken.
	group singleflight.Group
	// deps caches LiteLLM's deployment list (one entry) for the context of the answering deployment.
	deps *ttlcache.Map[string, []litellm.Deployment]
}

// DeploymentSource is LiteLLM's /model/info (litellm.Client.ModelInfo).
type DeploymentSource interface {
	ModelInfo(ctx context.Context) ([]litellm.Deployment, error)
}

// chatDeploymentsTTL: the discovery job changes deployments every few minutes at most.
const chatDeploymentsTTL = 2 * time.Minute

// contextOf is the context of the deployment that answered: by its id (x-litellm-model-id = model_info.id); without the id, or when it is gone, the smallest context of the deployments in the group with the same served model. 0, 0 = unknown.
func (ex *chatExchange) contextOf(ctx context.Context, id, group, model string) (int, int) {
	if ex.o.Deployments == nil {
		return 0, 0
	}
	deps, ok := ex.deps.Get("all")
	if !ok {
		v, err, _ := ex.group.Do("\x00deployments", func() (any, error) { return ex.o.Deployments.ModelInfo(ctx) })
		if err != nil {
			ex.o.Log.Warnw("chat: deployments not read", "error", err)
			return 0, 0
		}
		deps = v.([]litellm.Deployment)
		ex.deps.Set("all", deps)
	}
	in, out := 0, 0
	for _, d := range deps {
		if id != "" && d.Info.ID == id {
			return int(d.Info.MaxInputTokens), int(d.Info.MaxOutputTokens)
		}
	}
	for _, d := range deps {
		if d.ModelName != group || served.DisplayModel(d.Params.Model) != model || model == "" {
			continue
		}
		if i := int(d.Info.MaxInputTokens); i > 0 && (in == 0 || i < in) {
			in = i
		}
		if o := int(d.Info.MaxOutputTokens); o > 0 && (out == 0 || o < out) {
			out = o
		}
	}
	return in, out
}

func (ex *chatExchange) forget(uid string) {
	ex.ok.Delete(uid)
}

func (ex *chatExchange) serve(w http.ResponseWriter, r *http.Request) {
	if !authn.BearerIs(r.Header.Get("Authorization"), ex.o.Token) {
		chatError(w, http.StatusUnauthorized, "Token fehlt oder ist falsch.")
		return
	}
	sub := strings.TrimSpace(r.Header.Get("X-Librechat-User-Openid"))
	email := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Librechat-User-Email")))
	// An unreplaced placeholder means LibreChat did not know the person (or its
	// configuration is wrong). Never let that pass as an identity.
	if sub == "" || strings.Contains(sub, "{{") || strings.Contains(email, "{{") {
		chatError(w, http.StatusUnauthorized, "keine Identität von LibreChat erhalten")
		return
	}
	if email == "" {
		chatError(w, http.StatusUnauthorized, "keine E-Mail-Adresse von LibreChat erhalten")
		return
	}

	// chatBody is the body of a chat completion (nil for other requests), for the answer to remember.
	var chatBody []byte
	if r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions" {
		raw, err := io.ReadAll(io.LimitReader(r.Body, chatBodyLimit+1))
		if err != nil || len(raw) > chatBodyLimit {
			chatError(w, http.StatusRequestEntityTooLarge, "Die Anfrage ist zu groß.")
			return
		}
		body, rejected := checkAttachments(raw)
		if rejected != "" {
			chatError(w, http.StatusBadRequest, "„"+rejected+"“ wurde direkt an das Modell geschickt — das können die "+
				"Modelle hier nicht lesen. Bitte die Datei über die Büroklammer mit „Hochladen als Text“ "+
				"oder „Hochladen für Dateisuche“ anhängen.")
			return
		}
		chatBody = body
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		r.Header.Set("Content-Length", strconv.Itoa(len(body)))
		r.Header.Del("Transfer-Encoding")
	}

	p := keys.Person{Subject: sub, Email: email}
	idToken := strings.TrimSpace(r.Header.Get(hdrLCIDToken))
	if strings.Contains(idToken, "{{") {
		idToken = "" // not filled in by LibreChat
	}
	key, status, msg, noLLM := ex.key(r.Context(), p, idToken)
	if key == "" {
		if noLLM && chatBody != nil {
			// LibreChat shows an error only as a box with the bare text, the link not clickable; an answer of the assistant is rendered as Markdown, with the link, and stays in the conversation.
			writeChatNotice(w, chatBody, noLLMNotice(ex.o.Quota.SelfServiceURL, ex.o.AutoProject.Reason(p.Email)))
			return
		}
		chatError(w, status, msg)
		return
	}
	answer := ex.answerOf(r, chatBody)
	for _, h := range []string{"Authorization", "X-Librechat-User-Openid", "X-Librechat-User-Email", hdrLCIDToken, hdrLCUser, hdrLCConversation, hdrLCMessage, hdrLCParent} {
		r.Header.Del(h)
	}
	r.Header.Set("Authorization", "Bearer "+key)
	ctx := context.WithValue(r.Context(), chatUIDKey{}, p.UserID())
	if answer != nil {
		ctx = context.WithValue(ctx, chatAnswerKey{}, answer)
	}
	ex.proxy.ServeHTTP(w, r.WithContext(ctx))
}

// answerOf is the answer to remember for a chat completion, or nil. Only streamed requests count: LibreChat streams the answers (and the steps of an agent before them, all under the answer's message id, so the last one wins), while titles and activity labels go without streaming (omitTitleOptions drops stream). Without the ids (an older librechat.yaml, a placeholder LibreChat could not fill) nothing is remembered.
func (ex *chatExchange) answerOf(r *http.Request, body []byte) *served.Record {
	if ex.o.Served == nil || body == nil {
		return nil
	}
	var req struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if json.Unmarshal(body, &req) != nil {
		return nil
	}
	a := &served.Record{
		User:         strings.TrimSpace(r.Header.Get(hdrLCUser)),
		Conversation: strings.TrimSpace(r.Header.Get(hdrLCConversation)),
		Message:      strings.TrimSpace(r.Header.Get(hdrLCMessage)),
		Parent:       strings.TrimSpace(r.Header.Get(hdrLCParent)),
		Alias:        req.Model,
	}
	ids := served.ValidID(a.User) && served.ValidID(a.Conversation) && served.ValidID(a.Message)
	if !req.Stream || !ids {
		// Without ids: for checking on a new LibreChat or configuration which of them arrive (no ids or contents in the log).
		ex.o.Log.Infow("chat: request not recorded", "alias", req.Model, "stream", req.Stream, "user_id", served.ValidID(a.User),
			"conversation_id", served.ValidID(a.Conversation), "message_id", served.ValidID(a.Message), "parent_message_id", served.ValidID(a.Parent))
		return nil
	}
	if !served.ValidID(a.Parent) {
		a.Parent = ""
	}
	return a
}

// record stores which model answered, from LiteLLM's headers: x-litellm-model-name is the deployment (litellm_params.model), x-litellm-model-group the group that answered — another one than asked for after a fallback, which x-litellm-attempted-fallbacks also tells. Stored in the background: the stream must not wait for the database.
func (ex *chatExchange) record(a served.Record, h http.Header) {
	a.Model = served.DisplayModel(h.Get("X-Litellm-Model-Name"))
	a.Group = strings.TrimSpace(h.Get("X-Litellm-Model-Group"))
	if a.Group == "" {
		a.Group = a.Alias
	}
	n, _ := strconv.Atoi(h.Get("X-Litellm-Attempted-Fallbacks"))
	a.Fallback = n > 0 || a.Group != a.Alias
	a.At = time.Now().UTC()
	id := strings.TrimSpace(h.Get("X-Litellm-Model-Id"))
	ex.o.Log.Infow("chat: answer recorded", "alias", a.Alias, "group", a.Group, "model", a.Model, "fallback", a.Fallback)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		a.MaxInputTokens, a.MaxOutputTokens = ex.contextOf(ctx, id, a.Group, a.Model)
		if err := ex.o.Served.Put(ctx, a); err != nil {
			ex.o.Log.Warnw("chat: answer not recorded", "error", err)
		}
	}()
}

// key returns the person's chat key, or a status and message for the chat; noLLM = refused only because the person has no LLM pool. idToken, when LibreChat sends one, is the person's own sign-in, with which a person without any LLM pool gets their personal LLM project (ChatOptions.AutoProject).
func (ex *chatExchange) key(ctx context.Context, p keys.Person, idToken string) (string, int, string, bool) {
	uid := p.UserID()
	if email, ok := ex.ok.Get(uid); ok && email == p.Email {
		return keys.ChatKey(ex.o.MasterKey, uid), 0, "", false
	}

	type answer struct {
		key, msg string
		status   int
		noLLM    bool
	}
	// Detached from the request: the shared call must not die with whichever
	// request happened to start it.
	v, _, _ := ex.group.Do(uid+"\n"+p.Email, func() (any, error) {
		// 30 s for the keys, plus the wait for a personal LLM project to arrive (LLMAutoProject).
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 90*time.Second)
		defer cancel()
		// Sub and e-mail come as claims from LibreChat; they must be one person's, or one could spend another's pool under their own e-mail's projects, or the other way round.
		if err := ex.o.Keys.CheckIdentity(cctx, p); errors.Is(err, keys.ErrIdentityMismatch) {
			ex.o.Log.Warnw("chat: sub and e-mail do not belong together", "user", uid, "email", p.Email)
			return answer{status: http.StatusForbidden, msg: "Konto und E-Mail-Adresse passen nicht zusammen."}, nil
		} else if err != nil {
			ex.o.Log.Errorw("chat: identity not checked", "user", uid, "error", err)
			return answer{status: http.StatusBadGateway, msg: "LiteLLM nicht erreichbar"}, nil
		}
		tokens := ex.o.Access.Who(cctx, p.Email).Tokens
		g, status, why := ex.o.Quota.GrantFor(cctx, tokens)
		if status == http.StatusForbidden {
			if auto, ok := ex.o.AutoProject.Grant(cctx, idToken, p, tokens); ok {
				g, status = auto, 0
			}
		}
		if status != 0 {
			// LibreChat shows it as it is: German, like the chat's other answers.
			return answer{status: status, msg: why.String(), noLLM: status == http.StatusForbidden}, nil
		}
		key, err := ex.o.Keys.EnsureChatKey(cctx, p, g, ex.o.MasterKey)
		if err != nil {
			ex.o.Log.Errorw("chat: key not available", "user", uid, "error", err)
			return answer{status: http.StatusBadGateway, msg: "Key konnte nicht angelegt werden"}, nil
		}
		ex.ok.Set(uid, p.Email)
		return answer{key: key}, nil
	})
	a := v.(answer)
	return a.key, a.status, a.msg, a.noLLM
}

// chatError answers in OpenAI's error format — that is how LibreChat shows the
// text in the conversation.
func chatError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": message, "type": "invalid_request_error", "code": status},
	})
}

var docParts = map[string]bool{"file": true, "input_file": true, "document": true}

// checkAttachments looks for documents attached as a whole ("upload to
// provider"). LibreChat always offers that path for custom endpoints and sends
// the file as a content part of type "file". OpenAI and Anthropic understand
// it, Ollama's OpenAI API does not and answers a meaningless "invalid message
// format" (06.10.2026). It cannot be switched off in LibreChat v0.8.7, so it is
// caught here.
//
// Only the NEWEST user message is rejected (rejected = file name). LibreChat
// resends the whole history with every answer, so rejecting any earlier one
// would block the conversation for good; earlier attachments are replaced by a
// note instead, and the body comes back rewritten.
func checkAttachments(raw []byte) (body []byte, rejected string) {
	var req map[string]any
	if json.Unmarshal(raw, &req) != nil {
		return raw, ""
	}
	messages, _ := req["messages"].([]any)
	lastUser := -1
	for i, m := range messages {
		if mm, ok := m.(map[string]any); ok && mm["role"] == "user" {
			lastUser = i
		}
	}
	changed := false
	for i, m := range messages {
		mm, ok := m.(map[string]any)
		if !ok {
			continue
		}
		parts, ok := mm["content"].([]any)
		if !ok {
			continue
		}
		for j, part := range parts {
			pm, ok := part.(map[string]any)
			if !ok || !docParts[str(pm["type"])] {
				continue
			}
			if i == lastUser {
				return raw, docName(pm)
			}
			parts[j] = map[string]any{"type": "text", "text": "[Anhang „" + docName(pm) + "“ wurde nicht an das Modell übergeben.]"}
			changed = true
		}
	}
	if !changed {
		return raw, ""
	}
	out, err := json.Marshal(req)
	if err != nil {
		return raw, ""
	}
	return out, ""
}

func docName(part map[string]any) string {
	if f, ok := part["file"].(map[string]any); ok {
		if n := str(f["filename"]); n != "" {
			return n
		}
	}
	if n := str(part["filename"]); n != "" {
		return n
	}
	return "Datei"
}

func str(v any) string { s, _ := v.(string); return s }
