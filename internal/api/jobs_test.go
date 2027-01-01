package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openaccountants/firefly-iii-ai-categorize/internal/config"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/job"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/worker"
)

func TestRetrySettingsAndCancelAllJobs(t *testing.T) {
	models := make(chan string, 3)
	stopped := make(chan struct{}, 3)
	release := make(chan struct{})
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/chat/completions":
			var request struct{ Model string }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				http.Error(w, "invalid model request", http.StatusBadRequest)
				return
			}
			models <- request.Model
			select {
			case <-r.Context().Done():
				stopped <- struct{}{}
			case <-release:
				http.Error(w, "test ended", http.StatusServiceUnavailable)
			}
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/transactions/"):
			id := strings.TrimPrefix(r.URL.Path, "/api/v1/transactions/")
			fmt.Fprintf(w, `{"data":{"id":%q,"attributes":{"transactions":[{"type":"withdrawal","description":"Expense","amount":"10"}]}}}`, id)
		case r.URL.Path == "/api/v1/categories":
			fmt.Fprint(w, `{"data":[{"id":"1","attributes":{"name":"Groceries"}}]}`)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer service.Close()
	store, err := config.NewStore(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Save(config.StoredConfig{OpenAIBaseURL: service.URL + "/v1"}); err != nil {
		t.Fatal(err)
	}
	reg := job.NewRegistry()
	pool := worker.NewPool(1, 4)
	pool.Start()
	defer func() {
		close(release)
		pool.Shutdown()
	}()
	h, err := New(&config.Config{
		FireflyURL: service.URL, FireflyToken: "test", AIProvider: "openai",
		OpenAIKey: "test", OpenAIModel: "old-model",
		BatchConcurrency: 1,
	}, store, reg, nil, pool)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"1", "2", "3"} {
		j, _ := reg.Enqueue(job.Request{Instance: h.getFC().Instance(), TransactionID: id})
		reg.SetFailed(j.ID, "original failure")
	}
	router := h.Router()
	request := func(method, path, body string, status int) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		if rec.Code != status {
			t.Fatalf("%s %s: HTTP %d %s", method, path, rec.Code, rec.Body)
		}
		return rec
	}
	request(http.MethodPut, "/api/config", `{"openai_model":"new-model","batch_concurrency":2}`, http.StatusOK)
	request(http.MethodPost, "/batch/run", `{"filter":{"transaction_ids":["1"]},"force":true}`, http.StatusAccepted)
	request(http.MethodPost, "/jobs/retry-failed", "", http.StatusAccepted)
	for range 2 {
		select {
		case model := <-models:
			if model != "new-model" {
				t.Errorf("retry used model %q, want new-model", model)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("expected two concurrent retry requests after saving Settings")
		}
	}

	events := reg.Subscribe()
	defer reg.Unsubscribe(events)
	result := request(http.MethodPost, "/jobs/cancel-all", "", http.StatusOK)
	var canceled struct{ Jobs []job.Job }
	if err := json.Unmarshal(result.Body.Bytes(), &canceled); err != nil || len(canceled.Jobs) != 3 {
		t.Fatalf("expected three canceled retries, got %s", result.Body)
	}
	select {
	case event := <-events:
		if event.Type != "canceled" || len(event.Jobs) != 3 {
			t.Fatalf("unexpected cancel event: %+v", event)
		}
	default:
		t.Fatal("missing cancel event")
	}
	for range 2 {
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("cancel did not stop an in-flight model request")
		}
	}
	pool.Shutdown()
	if len(models) != 0 {
		t.Fatal("a canceled queued job called the model")
	}
	for _, j := range reg.List() {
		want := job.StatusFailed
		if j.BatchID != "" {
			want = job.StatusCanceled
		}
		if j.Status != want {
			t.Errorf("job %s status = %s, want %s", j.ID, j.Status, want)
		}
	}
}

func TestClearJobs(t *testing.T) {
	reg := job.NewRegistry()
	failed, _ := reg.Enqueue(job.Request{Instance: "firefly", TransactionID: "1", Webhook: true})
	finished, _ := reg.Enqueue(job.Request{Instance: "firefly", TransactionID: "2", BatchID: "batch"})
	queued, _ := reg.Enqueue(job.Request{Instance: "firefly", TransactionID: "3"})
	running, _ := reg.Enqueue(job.Request{Instance: "firefly", TransactionID: "4"})
	reg.SetFailed(failed.ID, "failed")
	reg.SetFinished(finished.ID, "CLASSIFIED", "Groceries", "", "", "", "", "", "")
	_, cancel, started := reg.Start(context.Background(), running.ID)
	if !started {
		t.Fatal("could not start job")
	}
	defer cancel()

	events := reg.Subscribe()
	defer reg.Unsubscribe(events)
	router := (&Handler{baseCfg: &config.Config{}, registry: reg}).Router()
	clear := func() []string {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/jobs/clear", nil))
		var result struct {
			JobIDs []string `json:"job_ids"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || rec.Code != http.StatusOK || result.JobIDs == nil {
			t.Fatalf("clear jobs: HTTP %d %s", rec.Code, rec.Body)
		}
		return result.JobIDs
	}

	want := []string{failed.ID, finished.ID}
	slices.Sort(want)
	ids := clear()
	slices.Sort(ids)
	if !slices.Equal(ids, want) {
		t.Fatalf("cleared %v, want %v", ids, want)
	}
	select {
	case event := <-events:
		slices.Sort(event.JobIDs)
		if event.Type != "cleared" || !slices.Equal(event.JobIDs, want) {
			t.Fatalf("unexpected event: %+v", event)
		}
	default:
		t.Fatal("no clear event")
	}
	if ids := clear(); len(ids) != 0 {
		t.Fatalf("second clear removed %v", ids)
	}

	reg.SetFinished(running.ID, "CLASSIFIED", "Groceries", "", "", "", "", "", "")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/jobs", nil))
	visible := map[string]job.Status{}
	var jobs []job.Job
	if err := json.Unmarshal(rec.Body.Bytes(), &jobs); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("list jobs: HTTP %d %s", rec.Code, rec.Body)
	}
	for _, j := range jobs {
		visible[j.ID] = j.Status
	}
	if len(visible) != 2 || visible[queued.ID] != job.StatusQueued || visible[running.ID] != job.StatusFinished {
		t.Fatalf("unexpected jobs after clearing: %v", visible)
	}
	if id := reg.WebhookJobID("firefly", "1"); id != failed.ID {
		t.Fatalf("duplicate webhook resolved to %q, want %q", id, failed.ID)
	}
	if failures := reg.FailedForRetry("firefly"); len(failures) != 1 || failures[0].ID != failed.ID {
		t.Fatalf("unexpected retry candidates: %v", failures)
	}
	if batch := reg.ListByBatch("batch"); len(batch) != 1 || batch[0].ID != finished.ID {
		t.Fatalf("unexpected batch results: %v", batch)
	}
}
