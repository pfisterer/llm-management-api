package agent

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/pfisterer/llm-management-api/internal/cluster/fileserver"
)

// Handler serves the agent's API to llm-management-api; every route but /healthz needs the bearer token.
//
//	PUT    /v1/state           fileserver.State → fileserver.StateReply
//	POST   /v1/sessions        fileserver.Session → 204
//	DELETE /v1/sessions/{user} → 204
//	POST   /v1/remove          fileserver.RemoveRequest → 204
func Handler(a *Agent, token string, log *zap.SugaredLogger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("PUT /v1/state", func(w http.ResponseWriter, r *http.Request) {
		var s fileserver.State
		if !decode(w, r, &s) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
		defer cancel()
		reply, err := a.ApplyState(ctx, s)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if len(reply.Errors) > 0 {
			log.Warnw("state applied with errors", "errors", reply.Errors)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(reply)
	})
	mux.HandleFunc("POST /v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		var se fileserver.Session
		if !decode(w, r, &se) {
			return
		}
		if err := a.AddSession(r.Context(), se); err != nil {
			log.Warnw("session not added", "user", se.User, "error", err)
			status := http.StatusInternalServerError
			if se.Validate() != nil {
				status = http.StatusBadRequest
			}
			http.Error(w, err.Error(), status)
			return
		}
		log.Infow("session added", "user", se.User, "areas", len(se.Areas))
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /v1/sessions/{user}", func(w http.ResponseWriter, r *http.Request) {
		user := r.PathValue("user")
		if err := a.DeleteSession(r.Context(), user); err != nil {
			status := http.StatusInternalServerError
			if !fileserver.ValidUser(user) {
				status = http.StatusBadRequest
			}
			http.Error(w, err.Error(), status)
			return
		}
		log.Infow("session deleted", "user", user)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /v1/remove", func(w http.ResponseWriter, r *http.Request) {
		var req fileserver.RemoveRequest
		if !decode(w, r, &req) {
			return
		}
		if err := a.Remove(r.Context(), req.Path); err != nil {
			status := http.StatusInternalServerError
			if !fileserver.ValidDir(req.Path) && !fileserver.ValidProject(req.Path) {
				status = http.StatusBadRequest
			}
			http.Error(w, err.Error(), status)
			return
		}
		log.Infow("removed", "path", req.Path)
		w.WriteHeader(http.StatusNoContent)
	})
	return authenticate(mux, token)
}

func authenticate(next http.Handler, token string) http.Handler {
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" && (token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<20)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
			return false
		}
		http.Error(w, "invalid JSON: "+strings.TrimSpace(err.Error()), http.StatusBadRequest)
		return false
	}
	return true
}
