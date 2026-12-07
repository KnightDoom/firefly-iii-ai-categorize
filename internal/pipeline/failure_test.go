package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/openaccountants/firefly-iii-ai-categorize/internal/cache"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/classifier"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/firefly"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/job"
)

type classifierFunc func(context.Context, classifier.Request) (classifier.Result, error)

func (f classifierFunc) Classify(ctx context.Context, req classifier.Request) (classifier.Result, error) {
	return f(ctx, req)
}

func TestFailedClassificationTagIsReplacedOnSuccess(t *testing.T) {
	var mu sync.Mutex
	tags := []string{"personal"}
	writes := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.URL.Path == "/api/v1/categories":
			fmt.Fprint(w, `{"data":[{"id":"7","attributes":{"name":"Coffee"}}]}`)
		case r.URL.Path == "/api/v1/transactions/42" && r.Method == http.MethodGet:
			tagJSON, _ := json.Marshal(tags)
			fmt.Fprintf(w, `{"data":{"id":"42","attributes":{"transactions":[{"transaction_journal_id":"31","type":"withdrawal","description":"Cafe","amount":"12","tags":%s}]}}}`, tagJSON)
		case r.URL.Path == "/api/v1/transactions/42" && r.Method == http.MethodPut:
			var update struct {
				ApplyRules   bool `json:"apply_rules"`
				FireWebhooks bool `json:"fire_webhooks"`
				Splits       []struct {
					Tags       []string `json:"tags"`
					CategoryID string   `json:"category_id"`
				} `json:"transactions"`
			}
			if err := json.NewDecoder(r.Body).Decode(&update); err != nil || len(update.Splits) != 1 {
				t.Errorf("invalid update: %+v (%v)", update, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			writes++
			split := update.Splits[0]
			if writes == 1 && (update.ApplyRules || update.FireWebhooks || split.CategoryID != "") {
				t.Errorf("failure tag write changed classification or enabled rules/webhooks: %+v", update)
			}
			if writes == 2 && split.CategoryID != "7" {
				t.Errorf("successful retry did not set the category: %+v", update)
			}
			tags = split.Tags
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	ctx := context.Background()
	fc := firefly.New(server.URL, "test", "ai")
	reg := job.NewRegistry()
	classifyErr := errors.New("classifier unavailable")
	attempts := 0
	cl := classifierFunc(func(context.Context, classifier.Request) (classifier.Result, error) {
		attempts++
		if attempts <= 2 {
			return classifier.Result{}, classifyErr
		}
		return classifier.Result{Outcome: classifier.Classified, Category: "Coffee"}, nil
	})
	pipe := New(fc, cl, cache.New(fc, time.Minute, 0), reg, 0, false, nil)
	run := func(wantStatus job.Status, wantError error, wantTag string, wantWrites int) {
		t.Helper()
		txn, err := fc.GetTransaction(ctx, "42")
		if err != nil {
			t.Fatal(err)
		}
		j, queued := reg.Enqueue(job.Request{Instance: fc.Instance(), TransactionID: txn.ID})
		if !queued {
			t.Fatal("job was not queued")
		}
		err = pipe.RunWithOptions(ctx, &j, txn, RunOptions{ClassifyCategory: true, IgnoreCategoryHistory: true})
		result, _ := reg.Get(j.ID)
		if !errors.Is(err, wantError) || result.Status != wantStatus {
			t.Fatalf("job status = %s, error = %v", result.Status, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if !slices.Equal(tags, []string{"personal", wantTag}) || writes != wantWrites {
			t.Fatalf("tags = %v after %d writes, want [personal %s] after %d writes", tags, writes, wantTag, wantWrites)
		}
	}
	run(job.StatusFailed, classifyErr, "ai:failed", 1)
	run(job.StatusFailed, classifyErr, "ai:failed", 1)
	run(job.StatusFinished, nil, "ai:classified", 2)
}
