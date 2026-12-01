package served

import (
	"context"
	"os"
	"testing"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestDisplayModel(t *testing.T) {
	for in, want := range map[string]string{
		"openai/qwen3.6:35b-a3b-coding-nvfp4": "qwen3.6:35b-a3b-coding-nvfp4",
		"openai/Qwen/Qwen3.6-35B-A3B-FP8":     "Qwen/Qwen3.6-35B-A3B-FP8",
		"hosted_vllm/gpt-oss-120b":            "gpt-oss-120b",
		"gemma-4-31b":                         "gemma-4-31b",
		" openai/gemma-4-31b ":                "gemma-4-31b",
		"":                                    "",
		// Nothing that names a host, an address, a URL or a deployment id reaches the browser.
		"openai/http://10.0.0.5:8000/v1": "",
		"http://mac-1.example.org:8000":  "",
		"10.20.30.40":                    "",
		"openai/model@192.168.1.2":       "",
		"site-a::chat-default":           "",
		"model with spaces":              "",
		"<script>":                       "",
	} {
		if got := DisplayModel(in); got != want {
			t.Errorf("DisplayModel(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValidID(t *testing.T) {
	for _, ok := range []string{"6ad2827db24541cf68f6e8dc", "0b6c1f1e-3a8e-4c1e-9d7e-2f0d5b0e8c11", "new_convo"} {
		if !ValidID(ok) {
			t.Errorf("%q should be valid", ok)
		}
	}
	for _, bad := range []string{"", "{{LIBRECHAT_BODY_CONVERSATIONID}}", "a b", "../x", string(make([]byte, 65))} {
		if ValidID(bad) {
			t.Errorf("%q should be invalid", bad)
		}
	}
}

func TestMemoryStore(t *testing.T) { storeContract(t, NewMemoryStore()) }

// The same against a Postgres (TEST_POSTGRES_DSN), skipped without one.
func TestGormStore(t *testing.T) {
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set")
	}
	db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatal(err)
	}
	db.Exec("DROP TABLE IF EXISTS chat_served_models")
	s, err := NewGormStore(db)
	if err != nil {
		t.Fatal(err)
	}
	storeContract(t, s)
}

func storeContract(t *testing.T, s Store) {
	t.Helper()
	ctx := context.Background()
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	put := func(user, conv, msg, model string, at time.Time) {
		if err := s.Put(ctx, Record{User: user, Conversation: conv, Message: msg, Alias: "chat-default", Group: "chat-default", Model: model, At: at}); err != nil {
			t.Fatal(err)
		}
	}
	put("u1", "c1", "m2", "b", t0.Add(time.Minute))
	put("u1", "c1", "m1", "a", t0)
	// A later step of the same answer replaces it.
	put("u1", "c1", "m2", "c", t0.Add(2*time.Minute))
	put("u2", "c1", "m9", "x", t0)
	put("u1", "c2", "m3", "y", t0)

	got, _ := s.List(ctx, "u1", "c1", 10)
	if len(got) != 2 || got[0].Message != "m1" || got[1].Model != "c" || got[1].Group != "chat-default" || !got[1].At.Equal(t0.Add(2*time.Minute)) {
		t.Fatalf("list: %+v", got)
	}
	if got, _ := s.List(ctx, "u1", "c1", 1); len(got) != 1 || got[0].Message != "m2" {
		t.Errorf("limit keeps the newest: %+v", got)
	}
	if got, _ := s.List(ctx, "u2", "c2", 10); len(got) != 0 {
		t.Errorf("another person's conversation: %+v", got)
	}
	if n, _ := s.Purge(ctx, t0.Add(30*time.Second)); n != 3 {
		t.Errorf("purged %d, want 3", n)
	}
	if got, _ := s.List(ctx, "u1", "c1", 10); len(got) != 1 || got[0].Message != "m2" {
		t.Errorf("after purge: %+v", got)
	}
}

func TestHuggingFaceURL(t *testing.T) {
	for in, want := range map[string]string{
		"Qwen/Qwen3.6-35B-A3B":          "https://huggingface.co/Qwen/Qwen3.6-35B-A3B",
		" google/gemma-4-31B-it ":       "https://huggingface.co/google/gemma-4-31B-it",
		"Qwen":                          "",
		"Qwen/../etc":                   "",
		"https://huggingface.co/Qwen/x": "",
		"Qwen/x/y":                      "",
		"Qwen/x?y=1":                    "",
		"10.0.0.1:8000/v1":              "",
		"<script>/x":                    "",
	} {
		if got := HuggingFaceURL(in); got != want {
			t.Errorf("HuggingFaceURL(%q) = %q, want %q", in, got, want)
		}
	}
}
