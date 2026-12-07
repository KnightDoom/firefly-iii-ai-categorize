package firefly

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
)

func TestUpdateTransactionUsesLiveSplits(t *testing.T) {
	for _, tc := range []struct {
		outcome, tag, expectedCategory string
	}{
		{"CLASSIFIED", "ai:classified", "42"},
		{"ASSUMED", "ai:assumed", "42"},
		{"NEEDS_REVIEW", "ai:needs-review", ""},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			type splitUpdate struct {
				ID       string   `json:"transaction_journal_id"`
				Category string   `json:"category_id"`
				Tags     []string `json:"tags"`
				Notes    string   `json:"notes"`
			}
			var update struct {
				Rules    bool          `json:"apply_rules"`
				Webhooks *bool         `json:"fire_webhooks"`
				Title    string        `json:"group_title"`
				Splits   []splitUpdate `json:"transactions"`
			}
			var mu sync.Mutex
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				requests = append(requests, r.Method+" "+r.URL.Path)
				switch r.Method {
				case http.MethodGet:
					fmt.Fprint(w, `{"data":{"id":"group","attributes":{"group_title":"Live title","transactions":[
						{"transaction_journal_id":"1","category_id":"0","tags":["live","ai:failed"],"notes":"Keep this"},
						{"transaction_journal_id":"2","category_id":"17","tags":["edited"]},
						{"transaction_journal_id":"3","tags":["new split"]}
					]}}}`)
				case http.MethodPut:
					if err := json.NewDecoder(r.Body).Decode(&update); err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					w.WriteHeader(http.StatusNoContent)
				}
			}))
			defer server.Close()

			client := New(server.URL, "test-token", "ai")
			snapshot := Transaction{ID: "group", GroupTitle: "Old title", Splits: []Split{
				{JournalID: "1", Tags: []string{"stale"}}, {JournalID: "2"}, {JournalID: "deleted"},
			}}
			outcome := UpdateOutcome{Outcome: tc.outcome, CategoryID: "42", Reason: "Test reason"}
			if err := client.UpdateTransaction(context.Background(), snapshot, outcome); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if want := []string{"GET /api/v1/transactions/group", "PUT /api/v1/transactions/group"}; !reflect.DeepEqual(requests, want) {
				t.Fatalf("requests = %v, want %v", requests, want)
			}
			if update.Title != "Live title" || !update.Rules || update.Webhooks == nil || *update.Webhooks {
				t.Fatalf("unexpected update flags or title: %+v", update)
			}
			want := []splitUpdate{
				{ID: "1", Category: tc.expectedCategory, Tags: []string{"live", tc.tag}, Notes: "Keep this\n\nAI: Test reason"},
				{ID: "2", Tags: []string{"edited"}},
				{ID: "3", Tags: []string{"new split"}},
			}
			if !reflect.DeepEqual(update.Splits, want) {
				t.Fatalf("splits = %+v, want %+v", update.Splits, want)
			}
		})
	}
}

func TestUpdateTransactionStopsWhenRefreshFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected request after failed refresh: %s", r.Method)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	client := New(server.URL, "test-token", "ai")
	if err := client.UpdateTransaction(context.Background(), Transaction{ID: "group"}, UpdateOutcome{}); err == nil {
		t.Fatal("expected a refresh error")
	}
}

func TestUpdateTransactionSkipsEditedDescription(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected write after description edit: %s", r.Method)
		}
		fmt.Fprint(w, `{"data":{"id":"15972","attributes":{"transactions":[{"transaction_journal_id":"42","description":"Corrected description"}]}}}`)
	}))
	defer server.Close()

	client := New(server.URL, "test-token", "ai")
	txn := Transaction{ID: "15972", Splits: []Split{{JournalID: "42", Description: "Touchstone Climbing"}}}
	err := client.UpdateTransaction(context.Background(), txn, UpdateOutcome{Outcome: "CLASSIFIED", CategoryID: "7"})
	if !errors.Is(err, ErrTransactionChanged) {
		t.Fatalf("expected stale classification, got %v", err)
	}
}

func TestReviewFetchesOnlyTaggedAndTransferCategoryTransactions(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/tags/ai:needs-review/transactions", "/api/v1/tags/ai:assumed/transactions":
			fmt.Fprint(w, `{"data":[{"id":"flagged","attributes":{"transactions":[{"type":"withdrawal","tags":["ai:needs-review","ai:assumed"]}]}}]}`)
		case "/api/v1/tags/ai:dest-assumed/transactions":
			w.WriteHeader(http.StatusNotFound)
		case "/api/v1/categories":
			fmt.Fprint(w, `{"data":[{"id":"42","attributes":{"name":"Transfers"}}]}`)
		case "/api/v1/categories/42/transactions":
			fmt.Fprint(w, `{"data":[{"id":"transfer","attributes":{"transactions":[{"type":"withdrawal","category_id":"42"}]}}]}`)
		default:
			t.Errorf("unexpected review request: %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := New(server.URL, "test-token", "ai")
	groups, err := client.GetReviewGroups(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(groups.NeedsReview) != 1 || len(groups.TransferCategory) != 1 || len(groups.Assumed) != 0 || len(groups.DestAssumed) != 0 {
		t.Fatalf("unexpected review groups: %+v", groups)
	}
}
