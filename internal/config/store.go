package config

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"sync"
)

const StoreFile = "config.json"

// StoredConfig holds fields that can be changed at runtime via the UI
// and persisted to disk. Each non-empty field overrides the corresponding
// env var. Empty string means "use the env var / default".
type StoredConfig struct {
	FireflyURL            string   `json:"firefly_url,omitempty"`
	FireflyToken          string   `json:"firefly_token,omitempty"`
	AIProvider            string   `json:"ai_provider,omitempty"`
	OpenAIKey             string   `json:"openai_api_key,omitempty"`
	OpenAIModel           string   `json:"openai_model,omitempty"`
	OpenAIBaseURL         string   `json:"openai_base_url,omitempty"`
	OpenAITemperature     *float32 `json:"openai_temperature,omitempty"`
	OpenAIReasoningEffort string   `json:"openai_reasoning_effort,omitempty"`
	GeminiKey             string   `json:"gemini_api_key,omitempty"`
	GeminiModel           string   `json:"gemini_model,omitempty"`
	DeepseekKey           string   `json:"deepseek_api_key,omitempty"`
	DeepseekModel         string   `json:"deepseek_model,omitempty"`
	TagPrefix             string   `json:"tag_prefix,omitempty"`
	CustomSystemContext   string   `json:"custom_system_context,omitempty"`

	HistoryContextLimit     int                          `json:"history_context_limit,omitempty"`
	HistoryLookbackDays     int                          `json:"history_lookback_days,omitempty"`
	DestinationMatchEnabled *bool                        `json:"destination_match_enabled,omitempty"`
	SearchEngine            string                       `json:"search_engine,omitempty"` // "google", "duckduckgo", or "" (disabled)
	WorkerConcurrency       int                          `json:"worker_concurrency,omitempty"`
	BatchConcurrency        int                          `json:"batch_concurrency,omitempty"`
	CategoryOverrides       map[string]map[string]string `json:"category_overrides,omitempty"`
}

// Store manages a JSON config file that overlays environment variables.
type Store struct {
	mu   sync.RWMutex
	path string
	data StoredConfig
}

func NewStore(path string) (*Store, error) {
	s := &Store{path: path}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) Get() StoredConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.data
}

func (s *Store) Save(sc StoredConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	sc.CategoryOverrides = s.data.CategoryOverrides
	return s.write(sc)
}

func (s *Store) CategoryOverride(instance, description string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.data.CategoryOverrides[instance][description]
}

func (s *Store) CategoryOverrides(instance string) map[string]string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return maps.Clone(s.data.CategoryOverrides[instance])
}

func (s *Store) SaveCategoryOverride(instance, description, categoryID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data.CategoryOverrides[instance][description] == categoryID {
		return nil
	}
	sc := s.data
	sc.CategoryOverrides = maps.Clone(sc.CategoryOverrides)
	if sc.CategoryOverrides == nil {
		sc.CategoryOverrides = make(map[string]map[string]string)
	}
	rules := maps.Clone(sc.CategoryOverrides[instance])
	if rules == nil {
		rules = make(map[string]string)
	}
	rules[description] = categoryID
	sc.CategoryOverrides[instance] = rules
	return s.write(sc)
}

func (s *Store) load() error {
	data, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(data, &s.data)
}

func (s *Store) write(sc StoredConfig) error {
	data, err := json.MarshalIndent(sc, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(s.path), ".config-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(f.Name(), s.path); err != nil {
		return err
	}
	s.data = sc
	return nil
}
