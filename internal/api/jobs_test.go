package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/openaccountants/firefly-iii-ai-categorize/internal/config"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/job"
)

func TestClearJobs(t *testing.T) {
	reg := job.NewRegistry()
	failed, _ := reg.Enqueue(job.Request{Instance: "firefly", TransactionID: "1", Webhook: true})
	finished, _ := reg.Enqueue(job.Request{Instance: "firefly", TransactionID: "2", BatchID: "batch"})
	queued, _ := reg.Enqueue(job.Request{Instance: "firefly", TransactionID: "3"})
	running, _ := reg.Enqueue(job.Request{Instance: "firefly", TransactionID: "4"})
	reg.SetFailed(failed.ID, "failed")
	reg.SetFinished(finished.ID, "CLASSIFIED", "Groceries", "", "", "", "", "", "")
	reg.SetInProgress(running.ID)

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
