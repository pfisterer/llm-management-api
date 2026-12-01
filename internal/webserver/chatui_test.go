package webserver

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pfisterer/llm-management-api/internal/cluster/workspace"
	"github.com/pfisterer/llm-management-api/internal/llm/keys"
	"github.com/pfisterer/llm-management-api/internal/llm/litellm"
	"github.com/pfisterer/llm-management-api/internal/llm/modeldesc"
	"github.com/pfisterer/llm-management-api/internal/llm/served"
	"github.com/pfisterer/llm-management-api/internal/roleprovider"
	"go.uber.org/zap"
)

// lcToken signs a token like LibreChat's generateToken (HS256 over header.payload).
func lcToken(t *testing.T, secret string, header, claims map[string]any) string {
	t.Helper()
	enc := func(v map[string]any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	head := enc(header) + "." + enc(claims)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(head))
	return head + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

const (
	lcUserA = "6ad2827db24541cf68f6e8dc"
	lcUserB = "6ad2827db24541cf68f6e8dd"
)

func TestLibreChatUser(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	hs := map[string]any{"alg": "HS256", "typ": "JWT"}
	valid := map[string]any{"id": lcUserA, "provider": "openid", "exp": now.Add(10 * time.Minute).Unix(), "iat": now.Unix()}
	if id, err := libreChatUser("Bearer "+lcToken(t, "s3cret", hs, valid), "s3cret", now); err != nil || id != lcUserA {
		t.Fatalf("valid token: %q %v", id, err)
	}
	with := func(k string, v any) map[string]any {
		c := map[string]any{}
		for kk, vv := range valid {
			c[kk] = vv
		}
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
		return c
	}
	good := lcToken(t, "s3cret", hs, valid)
	parts := strings.Split(good, ".")
	for name, authz := range map[string]string{
		"no bearer":           good,
		"empty":               "",
		"wrong secret":        "Bearer " + lcToken(t, "other", hs, valid),
		"alg none":            "Bearer " + lcToken(t, "s3cret", map[string]any{"alg": "none"}, valid),
		"alg HS512":           "Bearer " + lcToken(t, "s3cret", map[string]any{"alg": "HS512"}, valid),
		"unsigned":            "Bearer " + parts[0] + "." + parts[1] + ".",
		"payload swapped":     "Bearer " + parts[0] + "." + base64.RawURLEncoding.EncodeToString([]byte(`{"id":"`+lcUserB+`","exp":9999999999}`)) + "." + parts[2],
		"expired":             "Bearer " + lcToken(t, "s3cret", hs, with("exp", now.Add(-time.Second).Unix())),
		"no exp":              "Bearer " + lcToken(t, "s3cret", hs, with("exp", nil)),
		"not yet valid":       "Bearer " + lcToken(t, "s3cret", hs, with("nbf", now.Add(time.Hour).Unix())),
		"agent trigger scope": "Bearer " + lcToken(t, "s3cret", hs, with("scope", "agent_trigger")),
		"no id":               "Bearer " + lcToken(t, "s3cret", hs, with("id", nil)),
		"odd id":              "Bearer " + lcToken(t, "s3cret", hs, with("id", "../x")),
		"two parts":           "Bearer " + parts[0] + "." + parts[1],
	} {
		if id, err := libreChatUser(authz, "s3cret", now); err == nil {
			t.Errorf("%s: accepted as %q", name, id)
		}
	}
}

func TestChatUIServedModels(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	store := served.NewMemoryStore()
	ctx := context.Background()
	_ = store.Put(ctx, served.Record{User: lcUserA, Conversation: "conv-1", Message: "ans-1", Parent: "q-1", Alias: "chat-default", Group: "chat-default", Model: "gemma-4-31b", MaxInputTokens: 32768, MaxOutputTokens: 8192, At: now.Add(-time.Minute)})
	_ = store.Put(ctx, served.Record{User: lcUserB, Conversation: "conv-1", Message: "ans-9", Alias: "code", Group: "code", Model: "secret-of-b", At: now})
	descs := modeldesc.NewMemoryStore()
	_ = descs.Save(ctx, modeldesc.Description{Model: "gemma-4-31b", Summary: "Gemma 4 mit 31B Parametern.", Parameters: "31B", Quantisation: "W4A16", License: "Gemma", SourceURL: "https://example.org/not-hf"})
	_ = descs.Save(ctx, modeldesc.Description{Model: "qwen2.5:0.5b", SourceURL: "https://huggingface.co/Qwen/Qwen2.5-0.5B-Instruct"})
	_ = store.Put(ctx, served.Record{User: lcUserA, Conversation: "conv-2", Message: "ans-2", Model: "qwen2.5:0.5b", At: now})
	_ = store.Put(ctx, served.Record{User: lcUserA, Conversation: "conv-3", Message: "ans-3", Model: "unmapped:1b", At: now})
	h := ChatUIRouter(ChatUIOptions{Served: store, JWTSecret: "s3cret", Descriptions: descs, Sources: map[string]string{"gemma-4-31b": "google/gemma-4-31B-it", "unmapped:1b": "not a repo"}, Log: zap.NewNop().Sugar(), now: func() time.Time { return now }})
	tokenOf := func(user string) string {
		return lcToken(t, "s3cret", map[string]any{"alg": "HS256"}, map[string]any{"id": user, "exp": now.Add(time.Minute).Unix()})
	}
	get := func(path, token string) (int, string) {
		r := httptest.NewRequest("GET", path, nil)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if cc := rec.Header().Get("Cache-Control"); rec.Code != 200 && rec.Code != 404 && cc != "no-store" {
			t.Errorf("%s: Cache-Control %q", path, cc)
		}
		return rec.Code, rec.Body.String()
	}
	if code, _ := get("/dhbw-chat/api/served-models?conversation=conv-1", ""); code != 401 {
		t.Errorf("without token: %d", code)
	}
	if code, _ := get("/dhbw-chat/api/served-models", tokenOf(lcUserA)); code != 400 {
		t.Errorf("without conversation: %d", code)
	}
	code, body := get("/dhbw-chat/api/served-models?conversation=conv-1", tokenOf(lcUserA))
	if code != 200 {
		t.Fatalf("own conversation: %d %s", code, body)
	}
	var out struct {
		Answers []map[string]any `json:"answers"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil || len(out.Answers) != 1 {
		t.Fatalf("answers: %s", body)
	}
	a := out.Answers[0]
	if a["message_id"] != "ans-1" || a["parent_message_id"] != "q-1" || a["model"] != "gemma-4-31b" || a["alias"] != "chat-default" || a["summary"] != "Gemma 4 mit 31B Parametern." ||
		a["parameters"] != "31B" || a["quantisation"] != "W4A16" || a["license"] != "Gemma" || a["max_input_tokens"] != 32768.0 || a["max_output_tokens"] != 8192.0 {
		t.Errorf("answer: %v", a)
	}
	// The maintained table wins over the description's (non-HF) source.
	if a["huggingface_url"] != "https://huggingface.co/google/gemma-4-31B-it" || a["huggingface_repo"] != "google/gemma-4-31B-it" {
		t.Errorf("link from the table: %v", a)
	}
	// Without a table entry the description's Hugging Face page; an entry that is no repository, or none at all, gives no link.
	if _, body := get("/dhbw-chat/api/served-models?conversation=conv-2", tokenOf(lcUserA)); !strings.Contains(body, `"huggingface_url":"https://huggingface.co/Qwen/Qwen2.5-0.5B-Instruct"`) {
		t.Errorf("link from the description: %s", body)
	}
	if _, body := get("/dhbw-chat/api/served-models?conversation=conv-3", tokenOf(lcUserA)); strings.Contains(body, "huggingface") {
		t.Errorf("no link expected: %s", body)
	}
	// Only the token's own records: B's answer in a conversation with the same id never shows, and the user id is not in the answer.
	if strings.Contains(body, "secret-of-b") || strings.Contains(body, lcUserA) {
		t.Errorf("leak: %s", body)
	}
	if code, body := get("/dhbw-chat/api/served-models?conversation=conv-1", tokenOf(lcUserB)); code != 200 || strings.Contains(body, "gemma") || !strings.Contains(body, "secret-of-b") {
		t.Errorf("B: %d %s", code, body)
	}
	// Not configured: nothing passes.
	off := ChatUIRouter(ChatUIOptions{Served: store, Log: zap.NewNop().Sugar()})
	r := httptest.NewRequest("GET", "/dhbw-chat/api/served-models?conversation=conv-1", nil)
	r.Header.Set("Authorization", "Bearer "+tokenOf(lcUserA))
	rec := httptest.NewRecorder()
	off.ServeHTTP(rec, r)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("without secret: %d", rec.Code)
	}
}

// The chat exchange remembers which model answered: for streamed requests with LibreChat's ids, from LiteLLM's headers, never the deployment's address; titles (not streamed) and requests without ids are not recorded, and the ids do not travel on to the gateway.
func TestChatExchangeRecordsServedModel(t *testing.T) {
	var leaked []string
	// The gateway answers like LiteLLM: model "fallback-me" falls back to group chat-fast.
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, h := range []string{hdrLCUser, hdrLCConversation, hdrLCMessage, hdrLCParent} {
			if r.Header.Get(h) != "" {
				leaked = append(leaked, h)
			}
		}
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("X-Litellm-Model-Api-Base", "http://10.99.0.7:8000/v1")
		if strings.Contains(string(b), "fallback-me") {
			w.Header().Set("X-Litellm-Model-Name", "openai/qwen3.6:35b-a3b")
			w.Header().Set("X-Litellm-Model-Group", "chat-fast")
			w.Header().Set("X-Litellm-Attempted-Fallbacks", "1")
		} else {
			w.Header().Set("X-Litellm-Model-Id", "site-a::chat-default")
			w.Header().Set("X-Litellm-Model-Name", "openai/gemma-4-31b")
			w.Header().Set("X-Litellm-Model-Group", "chat-default")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {}\n\n")
	}))
	defer gateway.Close()

	svc := accessFor(t, &roleprovider.Mock{}, nil, nil)
	ws := workspace.NewService(workspace.NewMemoryStore(), workspace.Config{}, func(context.Context) ([]workspace.Running, error) { return nil, nil })
	if _, err := ws.UpsertFromTree(context.Background(), "p_1", workspace.TreeProject{Name: "A", Members: []workspace.Member{{Token: "user:person@example.org"}}, LLMMTokens: 40}); err != nil {
		t.Fatal(err)
	}
	_, srv := newFakeLite(t)
	store := served.NewMemoryStore()
	h := ChatRouter(ChatOptions{
		Access: svc, Keys: keys.NewService(litellm.New(srv.URL, "master", 5*time.Second), 5, keys.KeyBudget{Share: 0.05, Window: "4h"}),
		Quota: LLMQuota{BaseModels: []string{"chat-default"}, Projects: ws}, Gateway: gateway.URL, MasterKey: "master", Token: "chat-secret", Served: store, Log: zap.NewNop().Sugar(),
		Deployments: fakeDeployments{
			dep("site-a::chat-default", "chat-default", "openai/gemma-4-31b", 24576, 4096),
			dep("gpu-0::chat-default", "chat-default", "openai/gemma-4-31b", 131072, 16384),
			// No id from the gateway for the fallback: the smallest context of the group's deployments of that model.
			dep("mac-1::chat-fast", "chat-fast", "openai/qwen3.6:35b-a3b", 65536, 8192),
			dep("mac-2::chat-fast", "chat-fast", "openai/qwen3.6:35b-a3b", 32768, 0),
			dep("gpu-1::chat-fast", "chat-fast", "openai/other", 8192, 1024),
		},
	})
	post := func(ids map[string]string, body string) int {
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer chat-secret")
		r.Header.Set("X-Librechat-User-Openid", "sub-p")
		r.Header.Set("X-Librechat-User-Email", "person@example.org")
		for k, v := range ids {
			r.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	ids := func(conv, msg string) map[string]string {
		return map[string]string{hdrLCUser: lcUserA, hdrLCConversation: conv, hdrLCMessage: msg, hdrLCParent: "q-" + msg}
	}
	stream := func(model string) string {
		return `{"model":"` + model + `","stream":true,"messages":[{"role":"user","content":"hallo"}]}`
	}
	if code := post(ids("conv-1", "ans-1"), stream("chat-default")); code != 200 {
		t.Fatalf("answer: %d", code)
	}
	// The title: same ids, not streamed.
	if code := post(ids("conv-1", "ans-1"), `{"model":"chat-fast","messages":[{"role":"user","content":"Titel?"}]}`); code != 200 {
		t.Fatalf("title: %d", code)
	}
	// A fallback in the second answer.
	if code := post(ids("conv-1", "ans-2"), stream("fallback-me")); code != 200 {
		t.Fatalf("fallback: %d", code)
	}
	// Without ids or with unreplaced placeholders: nothing.
	_ = post(nil, stream("chat-default"))
	_ = post(map[string]string{hdrLCUser: lcUserA, hdrLCConversation: "{{LIBRECHAT_BODY_CONVERSATIONID}}", hdrLCMessage: "x"}, stream("chat-default"))

	var got []served.Record
	for range 100 { // stored in the background
		if got, _ = store.List(context.Background(), lcUserA, "conv-1", 10); len(got) == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(got) != 2 {
		t.Fatalf("records: %+v", got)
	}
	byMsg := map[string]served.Record{}
	for _, r := range got {
		byMsg[r.Message] = r
	}
	if a := byMsg["ans-1"]; a.Alias != "chat-default" || a.Group != "chat-default" || a.Model != "gemma-4-31b" || a.Fallback || a.Parent != "q-ans-1" || a.MaxInputTokens != 24576 || a.MaxOutputTokens != 4096 {
		t.Errorf("answer 1 (the title must not overwrite it): %+v", a)
	}
	if a := byMsg["ans-2"]; a.Alias != "fallback-me" || a.Group != "chat-fast" || a.Model != "qwen3.6:35b-a3b" || !a.Fallback || a.MaxInputTokens != 32768 || a.MaxOutputTokens != 8192 {
		t.Errorf("answer 2: %+v", a)
	}
	for _, r := range got {
		if strings.Contains(r.Model+r.Group, "10.99") || strings.Contains(r.Model+r.Group, "site-a") {
			t.Errorf("address or deployment id recorded: %+v", r)
		}
	}
	if len(leaked) > 0 {
		t.Errorf("LibreChat ids sent on to the gateway: %v", leaked)
	}
}

type fakeDeployments []litellm.Deployment

func (f fakeDeployments) ModelInfo(context.Context) ([]litellm.Deployment, error) { return f, nil }

func dep(id, group, model string, in, out float64) litellm.Deployment {
	var d litellm.Deployment
	d.ModelName, d.Params.Model, d.Info.ID, d.Info.MaxInputTokens, d.Info.MaxOutputTokens = group, model, id, in, out
	return d
}
