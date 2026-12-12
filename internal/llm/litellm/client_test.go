package litellm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// ListKeys reads every page with full records (size 100, LiteLLM's maximum), keeps a key that moved between pages once, and keeps keys of no user with an empty UserID.
func TestListKeys(t *testing.T) {
	pages := map[string][]map[string]any{
		"1": {{"token": "a", "user_id": "kc-1", "team_id": "t-1"}, {"token": "b", "user_id": "kc-2"}},
		"2": {{"token": "b", "user_id": "kc-2"}, {"token": "c", "user_id": nil}},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/key/list" || q.Get("return_full_object") != "true" || q.Get("size") != "100" || r.Header.Get("Authorization") != "Bearer master" {
			http.Error(w, fmt.Sprintf("unexpected %s", r.URL), http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": pages[q.Get("page")], "total_pages": 2})
	}))
	defer srv.Close()
	keys, err := New(srv.URL, "master", 5*time.Second).ListKeys(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(keys) != 3 || keys[0].Token != "a" || keys[0].UserID != "kc-1" || keys[0].Team() != "t-1" || keys[1].Token != "b" || keys[2].Token != "c" || keys[2].UserID != "" {
		t.Fatalf("keys = %+v", keys)
	}
}
