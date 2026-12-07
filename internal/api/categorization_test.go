package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openaccountants/firefly-iii-ai-categorize/internal/config"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/firefly"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/job"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/pipeline"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/worker"
)

func TestRetryFailedJobs(t *testing.T) {
	reg := job.NewRegistry()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/transactions/")
		switch id {
		case "10", "11":
			fmt.Fprintf(w, `{"data":{"id":%q,"attributes":{"transactions":[{"type":"withdrawal","description":"Expense","amount":"10"}]}}}`, id)
		case "12":
			http.NotFound(w, r)
		default:
			t.Errorf("looked up ineligible transaction %s", id)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	fc := firefly.New(server.URL, "test", "ai")
	h := &Handler{
		baseCfg:   &config.Config{},
		registry:  reg,
		fc:        fc,
		pipe:      pipeline.New(fc, nil, nil, reg, 0, false, nil),
		batchPool: worker.NewPool(1, 4), // Keep retries queued so their states can be inspected.
	}
	defer h.batchPool.Shutdown()
	recordFailure := func(instance, id string) {
		t.Helper()
		j, queued := reg.Enqueue(job.Request{Instance: instance, TransactionID: id})
		if !queued {
			t.Fatalf("could not seed failed transaction %s", id)
		}
		reg.SetFailed(j.ID, "classification failed")
	}
	for _, id := range []string{"10", "11", "12", "13", "14"} {
		recordFailure(fc.Instance(), id)
	}
	recordFailure(fc.Instance(), "13")                                     // A manual retry also failed.
	reg.Enqueue(job.Request{Instance: fc.Instance(), TransactionID: "14"}) // A retry is already queued.
	recordFailure("other Firefly instance", "15")

	router := h.Router()
	retry := func(wantQueued, wantUnavailable int) {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/jobs/retry-failed", nil))
		var result struct {
			Enqueued    int `json:"enqueued"`
			Unavailable int `json:"unavailable"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || rec.Code != http.StatusAccepted ||
			result.Enqueued != wantQueued || result.Unavailable != wantUnavailable {
			t.Fatalf("retry submission: HTTP %d %s", rec.Code, rec.Body)
		}
	}
	retry(2, 1)
	for _, j := range reg.List() {
		if j.BatchID != "" {
			reg.SetFailed(j.ID, "retry failed")
		}
	}
	retry(0, 1) // The unavailable transaction remains eligible, while both queued retries are excluded.
}

func TestCategoryCorrectionAndResubmission(t *testing.T) {
	type update struct {
		ApplyRules bool `json:"apply_rules"`
		Splits     []struct {
			CategoryID string `json:"category_id"`
		} `json:"transactions"`
	}
	updates := make(chan update, 3)
	prompts := make(chan string, 3)
	allowStarbucks := make(chan struct{})
	var savedStarbucks atomic.Bool
	transaction := func(id, description, category string, tags ...string) string {
		name := ""
		if category == "1" {
			name = "Rideshare"
		} else if category == "2" {
			name = "Coffee"
		}
		tagJSON, _ := json.Marshal(tags)
		return fmt.Sprintf(`{"id":%q,"attributes":{"transactions":[{"transaction_journal_id":%q,"type":"withdrawal","description":%q,"destination_name":"Shared cash payee","amount":"15.25","category_id":%q,"category_name":%q,"tags":%s}]}}`, id, id, description, category, name, tagJSON)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut:
			var result update
			if err := json.NewDecoder(r.Body).Decode(&result); err != nil {
				t.Error(err)
			}
			if r.URL.Path == "/api/v1/transactions/20" && len(result.Splits) == 1 && result.Splits[0].CategoryID == "2" {
				savedStarbucks.Store(true)
			}
			updates <- result
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/api/v1/categories":
			fmt.Fprint(w, `{"data":[{"id":"1","attributes":{"name":"Rideshare"}},{"id":"2","attributes":{"name":"Coffee"}}]}`)
		case r.URL.Path == "/api/v1/transactions":
			history := []string{
				transaction("10", "Uber", "1"), transaction("11", "Lyft", "1"),
				transaction("12", "Local cafe", "1"), transaction("13", "Local cafe", "1"),
				transaction("24", "Starbucks Coffee", "1", "ai:assumed"),
			}
			if savedStarbucks.Load() {
				history = append(history, transaction("20", "Starbucks Coffee", "2", "ai:classified"))
			}
			fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(history, ","))
		case r.URL.Path == "/api/v1/transactions/20":
			fmt.Fprintf(w, `{"data":%s}`, transaction("20", "Starbucks Coffee", ""))
		case r.URL.Path == "/api/v1/transactions/21":
			fmt.Fprintf(w, `{"data":%s}`, transaction("21", "  STARBUCKS   Coffee ", ""))
		case r.URL.Path == "/api/v1/transactions/22":
			fmt.Fprintf(w, `{"data":%s}`, transaction("22", "Local cafe", "1"))
		case r.URL.Path == "/v1/chat/completions":
			var req struct {
				Messages []struct{ Content string }
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) < 2 {
				t.Errorf("unexpected AI request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			prompts <- req.Messages[1].Content
			if strings.Contains(req.Messages[1].Content, "Starbucks Coffee") {
				<-allowStarbucks
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"content":"{\"outcome\":\"CLASSIFIED\",\"category\":\"Coffee\",\"reason\":\"Coffee shop\"}"}}]}`)
		default:
			t.Errorf("unexpected Firefly request: %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	cfg := &config.Config{FireflyURL: server.URL, FireflyToken: "test", AIProvider: "openai", OpenAIKey: "test",
		TagPrefix: "ai", HistoryContextLimit: 5, HistoryCacheTTL: time.Minute}
	path := filepath.Join(t.TempDir(), "config.json")
	store, err := config.NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(config.StoredConfig{OpenAIBaseURL: server.URL + "/v1"}); err != nil {
		t.Fatal(err)
	}
	reg := job.NewRegistry()
	load := func() *Handler {
		t.Helper()
		store, err := config.NewStore(path)
		if err != nil {
			t.Fatal(err)
		}
		h, err := New(cfg, store, reg, nil, nil)
		if err != nil || h.getPipe() == nil {
			t.Fatalf("initialize handler: %v", err)
		}
		return h
	}
	run := func(h *Handler, id string, forced bool) *job.Job {
		t.Helper()
		txn, err := h.getFC().GetTransaction(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		j, queued := reg.Enqueue(job.Request{Instance: h.getFC().Instance(), TransactionID: id, Description: txn.Splits[0].Description})
		if !queued {
			t.Fatalf("job for transaction %s was coalesced", id)
		}
		if err := h.getPipe().RunWithOptions(context.Background(), &j, txn, pipeline.RunOptions{ClassifyCategory: true, IgnoreCategoryHistory: forced}); err != nil {
			t.Fatal(err)
		}
		finished, _ := reg.Get(j.ID)
		return finished
	}
	assertUpdate := func(applyRules bool) {
		t.Helper()
		select {
		case result := <-updates:
			if result.ApplyRules != applyRules || len(result.Splits) != 1 || result.Splits[0].CategoryID != "2" {
				t.Fatalf("unexpected Firefly update: %+v", result)
			}
		default:
			t.Fatal("expected a Firefly category update")
		}
	}
	h := load()
	h.webhookPool = worker.NewPool(1, 1)
	h.webhookPool.Start()
	h.batchPool = worker.NewPool(1, 1)
	h.batchPool.Start()
	starbucksReleased := false
	defer func() {
		if !starbucksReleased {
			close(allowStarbucks)
			h.webhookPool.Shutdown()
			h.batchPool.Shutdown()
		}
	}()
	router := h.Router()
	webhookID := func() string {
		t.Helper()
		webhook := httptest.NewRecorder()
		router.ServeHTTP(webhook, httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(
			`{"trigger":"STORE_TRANSACTION","response":"TRANSACTIONS","content":{"id":20,"transactions":[{"type":"withdrawal","description":"Starbucks Coffee","category_id":0}]}}`)))
		var body struct {
			JobID string `json:"job_id"`
		}
		if err := json.Unmarshal(webhook.Body.Bytes(), &body); err != nil || webhook.Code != http.StatusAccepted || body.JobID == "" {
			t.Fatalf("webhook submission: HTTP %d %s", webhook.Code, webhook.Body)
		}
		return body.JobID
	}
	firstID := webhookID()
	select {
	case prompt := <-prompts:
		if !strings.Contains(prompt, "Starbucks Coffee") || strings.Contains(prompt, "Shared cash payee") ||
			strings.Contains(prompt, "15.25") || strings.Contains(prompt, "Uber") || strings.Contains(prompt, "Lyft") {
			t.Fatalf("unexpected category prompt: %s", prompt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a description-based AI request")
	}
	for range 2 {
		if duplicateID := webhookID(); duplicateID != firstID {
			t.Fatalf("duplicate webhook queued %s, want existing job %s", duplicateID, firstID)
		}
	}
	batch := httptest.NewRecorder()
	router.ServeHTTP(batch, httptest.NewRequest(http.MethodPost, "/batch/run", strings.NewReader(
		`{"filter":{"transaction_ids":["20","20"]},"force":true,"mode":"classify"}`)))
	var batchResult struct {
		Enqueued      int `json:"enqueued"`
		AlreadyQueued int `json:"already_queued"`
	}
	if err := json.Unmarshal(batch.Body.Bytes(), &batchResult); err != nil || batch.Code != http.StatusAccepted ||
		batchResult.Enqueued != 0 || batchResult.AlreadyQueued != 1 {
		t.Fatalf("overlapping batch submission: HTTP %d %s", batch.Code, batch.Body)
	}
	close(allowStarbucks)
	h.webhookPool.Shutdown()
	h.batchPool.Shutdown()
	starbucksReleased = true
	assertUpdate(true)
	if replayID := webhookID(); replayID != firstID {
		t.Fatalf("late webhook replay returned %s, want %s", replayID, firstID)
	}
	if jobs := reg.List(); len(jobs) != 1 || jobs[0].Status != job.StatusFinished || len(updates) != 0 || len(prompts) != 0 {
		t.Fatalf("expected one finished job, got %v with %d extra writes and %d extra prompts", jobs, len(updates), len(prompts))
	}

	// A new explicit attempt still runs after the original webhook has finished.
	h.batchPool = worker.NewPool(1, 1)
	h.batchPool.Start()
	batch = httptest.NewRecorder()
	router.ServeHTTP(batch, httptest.NewRequest(http.MethodPost, "/batch/run", strings.NewReader(
		`{"filter":{"transaction_ids":["20","20"]},"force":true,"mode":"classify"}`)))
	h.batchPool.Shutdown()
	if err := json.Unmarshal(batch.Body.Bytes(), &batchResult); err != nil || batch.Code != http.StatusAccepted ||
		batchResult.Enqueued != 1 || batchResult.AlreadyQueued != 0 {
		t.Fatalf("explicit retry submission: HTTP %d %s", batch.Code, batch.Body)
	}
	assertUpdate(true)
	if len(prompts) != 1 {
		t.Fatalf("expected one retry prompt, got %d", len(prompts))
	}
	<-prompts
	for _, app := range []*Handler{h, load()} {
		matched := run(app, "21", false)
		assertUpdate(true)
		if matched.Category != "Coffee" || matched.RawPrompt != "" || len(prompts) != 0 ||
			!strings.Contains(matched.Reason, "a previous transaction with the same description") {
			t.Fatalf("expected a match from one confident Starbucks transaction, got %+v", matched)
		}
	}
	run(h, "22", true)
	assertUpdate(true)
	select {
	case prompt := <-prompts:
		if strings.Contains(prompt, "Past classifications") {
			t.Fatalf("forced classification used ordinary history: %s", prompt)
		}
	default:
		t.Fatal("expected a fresh AI request")
	}

	rec := httptest.NewRecorder()
	h.Router().ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/api/transactions/20/categorize",
		strings.NewReader(`{"category_id":"2","remember_category":true}`)))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("manual category update: HTTP %d %s", rec.Code, rec.Body)
	}
	assertUpdate(false)
	run(load(), "21", true)
	assertUpdate(false)
	if len(prompts) != 0 {
		t.Fatal("a remembered category should skip the AI even on resubmission")
	}
}
