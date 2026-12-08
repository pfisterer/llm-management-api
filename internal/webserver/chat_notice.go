package webserver

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// autoProjectParam opens the self-service portal's dialog that creates the personal LLM project (or shows why there is none).
const autoProjectParam = "llm-auto-project"

// noLLMNotice is what the chat tells a person without any LLM pool, German like the chat's other texts. reason is the budget tree's last answer (LLMAutoProject.Reason): declined and no_offer are told apart when known; the chat usually has no token of the person to ask with, then the link with the parameter lets the portal show the right case. base is SELF_SERVICE_URL; empty = the text without a link.
func noLLMNotice(base, reason string) string {
	const missing = "Für den Chat fehlt noch ein LLM-Projekt."
	base = strings.TrimSpace(base)
	if base == "" {
		switch reason {
		case autoProjectDeclined:
			return missing + " Das automatische LLM-Projekt wurde abgelehnt; im Self-Service-Portal lässt es sich unter „Sprachmodelle“ mit „wieder automatisch anlegen“ erneut einrichten."
		case autoProjectNoOffer:
			return missing + " Ohne Antrag gibt es dafür keine LLM-Tokens; ein Projekt mit LLM-Tokens lässt sich im Self-Service-Portal beantragen."
		}
		return missing + " Es lässt sich im Self-Service-Portal anlegen."
	}
	switch reason {
	case autoProjectDeclined:
		return missing + " Das automatische LLM-Projekt wurde abgelehnt; im Portal lässt es sich unter „Sprachmodelle“ mit „wieder automatisch anlegen“ erneut einrichten: " + portalLink(base, true)
	case autoProjectNoOffer:
		return missing + " Ohne Antrag gibt es dafür keine LLM-Tokens; ein Projekt mit LLM-Tokens lässt sich im Portal beantragen: " + portalLink(base, false)
	}
	return missing + " Hier mit einem Klick anlegen: " + portalLink(base, true)
}

// portalLink is the portal's address, with autoProject its dialog for the personal LLM project (?llm-auto-project=1, other query parameters kept).
func portalLink(base string, autoProject bool) string {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return base
	}
	if !autoProject {
		return u.String()
	}
	if u.Path == "" {
		u.Path = "/"
	}
	q := u.Query()
	q.Set(autoProjectParam, "1")
	u.RawQuery = q.Encode()
	return u.String()
}

// writeChatNotice answers a chat completion with text as the assistant's answer, in OpenAI's format: with "stream": true as server-sent events (one chunk with the whole text and finish_reason, a usage chunk of zeros when stream_options.include_usage asks for one, then [DONE]), otherwise as a chat.completion. Neither the model nor LiteLLM is called, nothing is booked, nothing is recorded for the bar.
func writeChatNotice(w http.ResponseWriter, body []byte, text string) {
	var req struct {
		Model         string `json:"model"`
		Stream        bool   `json:"stream"`
		StreamOptions struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	_ = json.Unmarshal(body, &req)
	id := "chatcmpl-notice-" + randomHex(12)
	created := time.Now().Unix()
	usage := map[string]int{"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0}
	if !req.Stream {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": id, "object": "chat.completion", "created": created, "model": req.Model,
			"choices": []any{map[string]any{"index": 0, "message": map[string]any{"role": "assistant", "content": text}, "finish_reason": "stop"}},
			"usage":   usage,
		})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	event := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = io.WriteString(w, "data: "+string(b)+"\n\n")
	}
	event(map[string]any{
		"id": id, "object": "chat.completion.chunk", "created": created, "model": req.Model,
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": text}, "finish_reason": "stop"}},
	})
	if req.StreamOptions.IncludeUsage {
		event(map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": req.Model, "choices": []any{}, "usage": usage})
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
