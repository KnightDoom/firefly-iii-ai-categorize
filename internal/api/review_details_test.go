package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openaccountants/firefly-iii-ai-categorize/internal/config"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/firefly"
)

func TestReviewTransactionDetails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/transactions/11" {
			t.Errorf("unexpected Firefly request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"data":{"id":"11","attributes":{"group_title":"Market visit","transactions":[
			{"transaction_journal_id":"1","description":"Groceries","source_name":"Checking","destination_name":"Market","amount":"17.50","currency_code":"USD","budget_name":"Weekly","category_name":"Food","tags":["imported"],"notes":"Weekly shop"},
			{"transaction_journal_id":"2","description":"Supplies","source_name":"Checking","destination_name":"Market","amount":"3.005","currency_code":"KWD"}
		]}}}`)
	}))
	defer server.Close()

	h := &Handler{baseCfg: &config.Config{}, fc: firefly.New(server.URL, "test", "ai")}
	router := h.Router()
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/transactions/11", nil))
	var details struct {
		ID         string                    `json:"id"`
		GroupTitle string                    `json:"group_title"`
		Splits     []transactionSplitDetails `json:"splits"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &details); err != nil || response.Code != http.StatusOK ||
		details.ID != "11" || details.GroupTitle != "Market visit" || len(details.Splits) != 2 {
		t.Fatalf("transaction details: HTTP %d %s", response.Code, response.Body)
	}
	if s := details.Splits[0]; s.SourceName != "Checking" || s.BudgetName != "Weekly" || s.Notes != "Weekly shop" ||
		s.CurrencyCode != "USD" || len(s.Tags) != 1 || s.Tags[0] != "imported" {
		t.Fatalf("first split lost details: %+v", s)
	}
	if s := details.Splits[1]; s.Description != "Supplies" || s.Amount != "3.005" || s.CurrencyCode != "KWD" {
		t.Fatalf("second split lost details: %+v", s)
	}

	groups := buildReviewGroups("NEEDS_REVIEW", []firefly.Transaction{
		{ID: "11", Splits: []firefly.Split{{Description: "Market", SourceName: "Checking", CurrencyCode: "USD"}}},
		{ID: "12", Splits: []firefly.Split{{Description: "Market", SourceName: "Credit card", CurrencyCode: "CAD"}}},
	})
	if len(groups) != 1 || len(groups[0].Transactions) != 2 {
		t.Fatalf("unexpected review groups: %+v", groups)
	}
	first, second := groups[0].Transactions[0], groups[0].Transactions[1]
	if first.SourceName != "Checking" || second.SourceName != "Credit card" || second.CurrencyCode != "CAD" {
		t.Fatalf("transactions lost their source or currency: %+v, %+v", first, second)
	}
}

func TestEditLearnedCategory(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/categories" {
			t.Errorf("unexpected Firefly request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `{"data":[{"id":"1","attributes":{"name":"Food"}},{"id":"2","attributes":{"name":"Groceries"}}]}`)
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "config.json")
	store, err := config.NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	fc := firefly.New(server.URL, "test", "ai")
	for _, instance := range []string{fc.Instance(), "another instance"} {
		if err := store.SaveCategoryOverride(instance, "market visit", "1"); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SaveCategoryOverride("another instance", "private description", "1"); err != nil {
		t.Fatal(err)
	}
	router := (&Handler{baseCfg: &config.Config{}, fc: fc, store: store}).Router()
	list := httptest.NewRecorder()
	router.ServeHTTP(list, httptest.NewRequest(http.MethodGet, "/api/learned", nil))
	var learned map[string]string
	if err := json.Unmarshal(list.Body.Bytes(), &learned); err != nil || list.Code != http.StatusOK ||
		len(learned) != 1 || learned["market visit"] != "1" {
		t.Fatalf("learned categories: HTTP %d %s", list.Code, list.Body)
	}
	for _, tc := range []struct {
		payload string
		status  int
	}{
		{`{"description":" MARKET   VISIT ","category_id":"2"}`, http.StatusNoContent},
		{`{"description":"market visit","category_id":"999"}`, http.StatusBadRequest},
		{`{"description":"private description","category_id":"2"}`, http.StatusNotFound},
	} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodPut, "/api/learned", strings.NewReader(tc.payload)))
		if response.Code != tc.status {
			t.Fatalf("editing %s: got HTTP %d %s, want %d", tc.payload, response.Code, response.Body, tc.status)
		}
	}
	reloaded, err := config.NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.CategoryOverride(fc.Instance(), "market visit") != "2" ||
		reloaded.CategoryOverride("another instance", "market visit") != "1" {
		t.Fatalf("edit was not persisted for the current Firefly instance: %+v", reloaded.CategoryOverrides(fc.Instance()))
	}
}
