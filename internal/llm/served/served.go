// Package served remembers which model actually answered in the chat UI: per person, conversation and answer of LibreChat the alias that was asked for and the deployment LiteLLM chose (x-litellm-model-name), so the chat UI can show it next to the alias. Nothing of the content is kept, and the rows go after the retention (Purge).
package served

import (
	"context"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Record is one answer of the chat UI.
type Record struct {
	// User is LibreChat's id of the person (its MongoDB ObjectId, {{LIBRECHAT_USER_ID}}); the chat UI's access token carries the same id.
	User string `json:"-" gorm:"column:user_id;primaryKey;size:64"`
	// Conversation and Message are LibreChat's ids: Message is the answer's id (in the agents path {{LIBRECHAT_BODY_MESSAGEID}} is the response message), Parent the question it answers.
	Conversation string `json:"conversation_id" gorm:"column:conversation_id;primaryKey;size:64"`
	Message      string `json:"message_id" gorm:"column:message_id;primaryKey;size:64"`
	Parent       string `json:"parent_message_id" gorm:"column:parent_message_id;size:64"`
	// Alias is the model asked for (chat-default, code, …), Group the model group that answered: another one than Alias when the gateway fell back.
	Alias string `json:"alias" gorm:"size:200"`
	Group string `json:"group" gorm:"column:model_group;size:200"`
	// Model is the served model, in the form of the model descriptions (litellm_params.model without the provider prefix).
	Model string `json:"model" gorm:"size:200"`
	// Fallback: LiteLLM reported attempted fallbacks (x-litellm-attempted-fallbacks > 0) or answered from another group than asked.
	Fallback bool `json:"fallback"`
	// MaxInputTokens and MaxOutputTokens are the context of the deployment that answered (LiteLLM's model_info, set by the discovery job from the machine's or replica's context; a Mac often has less than the GPU backends), 0 = unknown.
	MaxInputTokens  int       `json:"max_input_tokens"`
	MaxOutputTokens int       `json:"max_output_tokens"`
	At              time.Time `json:"at" gorm:"index"`
}

func (Record) TableName() string { return "chat_served_models" }

// Store keeps the records.
type Store interface {
	// Put records an answer; a later request for the same answer (an agent's next step, a retry) replaces it.
	Put(ctx context.Context, r Record) error
	// List is the person's records of one conversation, oldest first, at most limit.
	List(ctx context.Context, user, conversation string, limit int) ([]Record, error)
	// Purge removes what is older than before.
	Purge(ctx context.Context, before time.Time) (int64, error)
}

var idPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ValidID tells whether s can be one of LibreChat's ids (UUIDs, ObjectIds): anything else, an unreplaced placeholder for one, is not recorded.
func ValidID(s string) bool { return idPattern.MatchString(s) }

// Only these characters reach the browser as a model name; an address or URL never does (DisplayModel).
var modelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@+/-]{0,199}$`)
var ipPattern = regexp.MustCompile(`(^|[^0-9])[0-9]{1,3}(\.[0-9]{1,3}){3}([^0-9]|$)`)

// providerPrefixes are LiteLLM's provider prefixes our deployments use; the served name follows them.
var providerPrefixes = []string{"openai/", "hosted_vllm/", "ollama_chat/", "ollama/"}

// DisplayModel turns LiteLLM's x-litellm-model-name (the deployment's litellm_params.model, e.g. openai/qwen3.6:35b-a3b) into the served model's name, or "" when it does not look like a model name: what reaches the browser must not name a host, a port or an address.
func DisplayModel(s string) string {
	s = strings.TrimSpace(s)
	for _, p := range providerPrefixes {
		if strings.HasPrefix(s, p) {
			s = strings.TrimPrefix(s, p)
			break
		}
	}
	if !modelPattern.MatchString(s) || strings.Contains(s, "//") || strings.Contains(s, "::") || ipPattern.MatchString(s) {
		return ""
	}
	return s
}

// MemoryStore is for development and tests.
type MemoryStore struct {
	mu   sync.Mutex
	rows map[[3]string]Record
}

func NewMemoryStore() *MemoryStore { return &MemoryStore{rows: map[[3]string]Record{}} }

func (s *MemoryStore) Put(_ context.Context, r Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows[[3]string{r.User, r.Conversation, r.Message}] = r
	return nil
}

func (s *MemoryStore) List(_ context.Context, user, conversation string, limit int) ([]Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Record{}
	for k, r := range s.rows {
		if k[0] == user && k[1] == conversation {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

func (s *MemoryStore) Purge(_ context.Context, before time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for k, r := range s.rows {
		if r.At.Before(before) {
			delete(s.rows, k)
			n++
		}
	}
	return n, nil
}

// GormStore keeps them in the table chat_served_models.
type GormStore struct{ db *gorm.DB }

// NewGormStore creates or migrates the table.
func NewGormStore(db *gorm.DB) (*GormStore, error) {
	if err := db.AutoMigrate(&Record{}); err != nil {
		return nil, err
	}
	return &GormStore{db: db}, nil
}

func (s *GormStore) Put(ctx context.Context, r Record) error {
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{UpdateAll: true}).Create(&r).Error
}

func (s *GormStore) List(ctx context.Context, user, conversation string, limit int) ([]Record, error) {
	out := []Record{}
	// The newest limit rows, then oldest first.
	if err := s.db.WithContext(ctx).Where("user_id = ? AND conversation_id = ?", user, conversation).Order("at DESC").Limit(limit).Find(&out).Error; err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out, nil
}

func (s *GormStore) Purge(ctx context.Context, before time.Time) (int64, error) {
	res := s.db.WithContext(ctx).Where("at < ?", before).Delete(&Record{})
	return res.RowsAffected, res.Error
}

var repoPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}/[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)

// HuggingFaceURL is the page of a Hugging Face repository ("Qwen/Qwen3.6-35B-A3B"), "" for anything that is not one.
func HuggingFaceURL(repo string) string {
	repo = strings.TrimSpace(repo)
	if !repoPattern.MatchString(repo) || strings.Contains(repo, "..") {
		return ""
	}
	return "https://huggingface.co/" + repo
}
