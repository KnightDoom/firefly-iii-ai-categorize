package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openaccountants/firefly-iii-ai-categorize/internal/classifier"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/config"
)

func TestOpenAISettingsOnCompletionRequests(t *testing.T) {
	requests := make(chan map[string]json.RawMessage, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]json.RawMessage
		if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&body) != nil {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		requests <- body
		fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"account\":\"Savings\"}"}}]}`)
	}))
	defer server.Close()

	path := filepath.Join(t.TempDir(), "config.json")
	store, err := config.NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(config.StoredConfig{OpenAIBaseURL: server.URL + "/v1"}); err != nil {
		t.Fatal(err)
	}
	h := &Handler{
		baseCfg: &config.Config{
			AIProvider: "openai", OpenAIModel: "gpt-6-luna",
			FireflyURL: server.URL, FireflyToken: "test",
		},
		store: store,
	}
	if err := h.reloadClients(); err != nil {
		t.Fatal(err)
	}
	router := h.Router()

	for _, tc := range []struct {
		name, update, temperature, effort string
		status                            int
	}{
		{name: "old config uses model defaults"},
		{"explicit zero and low", `{"openai_temperature":0,"openai_reasoning_effort":"low"}`, "0", "low", 200},
		{"unrelated update preserves settings", `{"tag_prefix":"ai"}`, "0", "low", 200},
		{"custom temperature and no reasoning", `{"openai_temperature":0.1,"openai_reasoning_effort":"none"}`, "0.1", "none", 200},
		{"reject out-of-range temperature", `{"openai_temperature":2.1}`, "0.1", "none", 400},
		{"reject non-numeric temperature", `{"openai_temperature":"cold"}`, "0.1", "none", 400},
		{"reject unsupported effort setting", `{"openai_reasoning_effort":"invalid"}`, "0.1", "none", 400},
		{"clear both", `{"openai_temperature":null,"openai_reasoning_effort":""}`, "", "", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.update != "" {
				response := httptest.NewRecorder()
				router.ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/api/config", strings.NewReader(tc.update)))
				if response.Code != tc.status {
					t.Fatalf("PUT /api/config = %d, want %d: %s", response.Code, tc.status, response.Body)
				}
			}

			saved, err := config.NewStore(path)
			if err != nil {
				t.Fatal(err)
			}
			data := saved.Get()
			temperature, err := json.Marshal(data.OpenAITemperature)
			if err != nil {
				t.Fatal(err)
			}
			wantSavedTemperature := tc.temperature
			if wantSavedTemperature == "" {
				wantSavedTemperature = "null"
			}
			if string(temperature) != wantSavedTemperature || data.OpenAIReasoningEffort != tc.effort {
				t.Fatalf("saved temperature=%s, reasoning effort=%q", temperature, data.OpenAIReasoningEffort)
			}

			_, err = h.getPipe().SuggestTransfer(context.Background(), "Move money", []classifier.AccountCandidate{{Name: "Savings"}})
			if err != nil {
				t.Fatal(err)
			}
			body := <-requests
			if got := string(body["temperature"]); got != tc.temperature {
				t.Errorf("request temperature = %q, want %q", got, tc.temperature)
			}
			wantEffort := ""
			if tc.effort != "" {
				wantEffort = fmt.Sprintf("%q", tc.effort)
			}
			if got := string(body["reasoning_effort"]); got != wantEffort {
				t.Errorf("request reasoning_effort = %q, want %q", got, wantEffort)
			}
		})
	}
}
