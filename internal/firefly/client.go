package firefly

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

type Client struct {
	baseURL          string
	token            string
	tagPrefix        string
	httpClient       *http.Client
	transactionLocks [64]sync.Mutex
}

func New(baseURL, token, tagPrefix string) *Client {
	return &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		token:      token,
		tagPrefix:  tagPrefix,
		httpClient: &http.Client{Timeout: 30 * time.Second},
	}
}

// Instance identifies the Firefly server for persisted category choices.
func (c *Client) Instance() string { return c.baseURL }

// NeedsInitialClassification checks for an uncategorized withdrawal that has
// not already been processed, including one that was flagged for review.
func (c *Client) NeedsInitialClassification(s Split) bool {
	if s.Type != "withdrawal" || hasCategory(s.CategoryID) {
		return false
	}
	for _, suffix := range []string{":classified", ":assumed", ":needs-review", ":reviewed"} {
		if contains(s.Tags, c.tagPrefix+suffix) {
			return false
		}
	}
	return true
}

// CategoryNeedsReview reports whether Firefly has flagged the category as uncertain.
func (c *Client) CategoryNeedsReview(s Split) bool {
	return contains(s.Tags, c.tagPrefix+":assumed") || contains(s.Tags, c.tagPrefix+":needs-review")
}

func (c *Client) lockTransaction(id string) func() {
	var hash uint32
	for i := range id {
		hash = hash*31 + uint32(id[i])
	}
	lock := &c.transactionLocks[hash%uint32(len(c.transactionLocks))]
	lock.Lock()
	return lock.Unlock
}

// GetPreference fetches a single user preference value by name.
// Returns the raw JSON value (bool, string, number) and nil on success.
func (c *Client) GetPreference(ctx context.Context, name string) (interface{}, error) {
	u := fmt.Sprintf("%s/api/v1/preferences/%s", c.baseURL, name)
	var resp preferenceResponse
	if err := c.get(ctx, u, &resp); err != nil {
		return nil, err
	}
	return resp.Data.Attributes.Data, nil
}

// GetExpenseAccounts fetches all expense accounts, paginating through all pages.
// Used for destination account matching when DESTINATION_MATCH_ENABLED is true.
func (c *Client) GetExpenseAccounts(ctx context.Context) ([]Account, error) {
	var accounts []Account
	for page := 1; ; page++ {
		u := fmt.Sprintf("%s/api/v1/accounts?type=expense&page=%d", c.baseURL, page)
		var resp accountsResponse
		if err := c.get(ctx, u, &resp); err != nil {
			return nil, fmt.Errorf("get expense accounts page %d: %w", page, err)
		}
		for _, item := range resp.Data {
			accounts = append(accounts, Account{
				ID:   item.ID,
				Name: item.Attributes.Name,
			})
		}
		if page >= resp.Meta.Pagination.TotalPages {
			break
		}
	}
	return accounts, nil
}

// GetAssetAccounts fetches all asset accounts, paginating through all pages.
func (c *Client) GetAssetAccounts(ctx context.Context) ([]Account, error) {
	var accounts []Account
	for page := 1; ; page++ {
		u := fmt.Sprintf("%s/api/v1/accounts?type=asset&page=%d", c.baseURL, page)
		var resp accountsResponse
		if err := c.get(ctx, u, &resp); err != nil {
			return nil, fmt.Errorf("get asset accounts page %d: %w", page, err)
		}
		for _, item := range resp.Data {
			accounts = append(accounts, Account{
				ID:   item.ID,
				Name: item.Attributes.Name,
			})
		}
		if page >= resp.Meta.Pagination.TotalPages {
			break
		}
	}
	return accounts, nil
}

// DeleteTransaction deletes a transaction by ID.
func (c *Client) DeleteTransaction(ctx context.Context, id string) error {
	u := fmt.Sprintf("%s/api/v1/transactions/%s", c.baseURL, id)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(b))
	}
	return nil
}

// CreateTransferParams holds the fields needed to create a transfer transaction.
type CreateTransferParams struct {
	Date          string
	Amount        string
	Description   string
	SourceID      string
	DestinationID string
	Notes         string
	Tags          []string
}

// CreateTransfer creates a transfer transaction between two asset accounts.
func (c *Client) CreateTransfer(ctx context.Context, p CreateTransferParams) (Transaction, error) {
	type transferSplit struct {
		Type          string   `json:"type"`
		Date          string   `json:"date"`
		Amount        string   `json:"amount"`
		Description   string   `json:"description"`
		SourceID      string   `json:"source_id"`
		DestinationID string   `json:"destination_id"`
		Notes         string   `json:"notes,omitempty"`
		Tags          []string `json:"tags,omitempty"`
	}
	type transferBody struct {
		ApplyRules   bool            `json:"apply_rules"`
		FireWebhooks bool            `json:"fire_webhooks"`
		Transactions []transferSplit `json:"transactions"`
	}

	body := transferBody{
		ApplyRules:   true,
		FireWebhooks: false,
		Transactions: []transferSplit{{
			Type:          "transfer",
			Date:          p.Date,
			Amount:        p.Amount,
			Description:   p.Description,
			SourceID:      p.SourceID,
			DestinationID: p.DestinationID,
			Notes:         p.Notes,
			Tags:          p.Tags,
		}},
	}

	data, err := json.Marshal(body)
	if err != nil {
		return Transaction{}, err
	}

	u := fmt.Sprintf("%s/api/v1/transactions", c.baseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(data))
	if err != nil {
		return Transaction{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return Transaction{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return Transaction{}, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(b))
	}

	var tr singleTransactionResponse
	if err := json.NewDecoder(resp.Body).Decode(&tr); err != nil {
		return Transaction{}, fmt.Errorf("decode transfer response: %w", err)
	}
	return toTransaction(tr.Data), nil
}

// CreateExpenseAccount creates a new expense account via the Firefly III API.
func (c *Client) CreateExpenseAccount(ctx context.Context, name string) (Account, error) {
	u := fmt.Sprintf("%s/api/v1/accounts", c.baseURL)
	body := map[string]string{"name": name, "type": "expense"}
	data, err := json.Marshal(body)
	if err != nil {
		return Account{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(data))
	if err != nil {
		return Account{}, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return Account{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return Account{}, fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(b))
	}

	var ar accountResponse
	if err := json.NewDecoder(resp.Body).Decode(&ar); err != nil {
		return Account{}, fmt.Errorf("decode create account response: %w", err)
	}
	return Account{ID: ar.Data.ID, Name: ar.Data.Attributes.Name}, nil
}

// GetCategories fetches all categories, paginating through all pages.
func (c *Client) GetCategories(ctx context.Context) ([]Category, error) {
	var categories []Category
	for page := 1; ; page++ {
		u := fmt.Sprintf("%s/api/v1/categories?page=%d", c.baseURL, page)
		var resp categoriesResponse
		if err := c.get(ctx, u, &resp); err != nil {
			return nil, fmt.Errorf("get categories page %d: %w", page, err)
		}
		for _, item := range resp.Data {
			categories = append(categories, Category{
				ID:    item.ID,
				Name:  item.Attributes.Name,
				Notes: item.Attributes.Notes,
			})
		}
		if page >= resp.Meta.Pagination.TotalPages {
			break
		}
	}
	return categories, nil
}

// GetCategorizedWithdrawals fetches all categorized withdrawals within the lookback window.
func (c *Client) GetCategorizedWithdrawals(ctx context.Context, lookbackDays int) ([]Transaction, error) {
	start := time.Now().AddDate(0, 0, -lookbackDays).Format("2006-01-02")
	params := url.Values{"type": {"withdrawal"}, "start": {start}}
	return c.fetchTransactions(ctx, params, func(s Split) bool {
		return s.CategoryName != ""
	})
}

// GetUncategorizedWithdrawals fetches all withdrawals with no category set.
func (c *Client) GetUncategorizedWithdrawals(ctx context.Context) ([]Transaction, error) {
	params := url.Values{"type": {"withdrawal"}}
	return c.fetchTransactions(ctx, params, func(s Split) bool {
		return !hasCategory(s.CategoryID)
	})
}

// GetAllWithdrawals fetches all withdrawals regardless of categorisation status.
func (c *Client) GetAllWithdrawals(ctx context.Context) ([]Transaction, error) {
	params := url.Values{"type": {"withdrawal"}}
	return c.fetchTransactions(ctx, params, func(_ Split) bool { return true })
}

// ReviewGroups holds the four categories of transactions that need human review.
type ReviewGroups struct {
	NeedsReview      []Transaction
	Assumed          []Transaction
	DestAssumed      []Transaction
	TransferCategory []Transaction
}

// GetReviewGroups fetches only tagged transactions and withdrawals in the
// Transfers category, keeping a group in its highest-priority bucket.
func (c *Client) GetReviewGroups(ctx context.Context) (*ReviewGroups, error) {
	rg := &ReviewGroups{}
	params := url.Values{"type": {"withdrawal"}, "limit": {"100"}}
	seen := make(map[string]bool)
	add := func(path string, into *[]Transaction, matches func(Split) bool) error {
		txns, err := c.fetchTransactionList(ctx, path, params, func(s Split) bool {
			return s.Type == "withdrawal" && matches(s)
		})
		if err != nil {
			return err
		}
		for _, txn := range txns {
			if seen[txn.ID] {
				continue
			}
			for _, s := range txn.Splits {
				if s.Type == "withdrawal" && matches(s) {
					txn.Splits = []Split{s}
					*into = append(*into, txn)
					seen[txn.ID] = true
					break
				}
			}
		}
		return nil
	}

	for _, bucket := range []struct {
		suffix string
		into   *[]Transaction
	}{
		{":needs-review", &rg.NeedsReview},
		{":assumed", &rg.Assumed},
		{":dest-assumed", &rg.DestAssumed},
	} {
		tag := c.tagPrefix + bucket.suffix
		err := add("/tags/"+url.PathEscape(tag)+"/transactions", bucket.into, func(s Split) bool {
			return contains(s.Tags, tag)
		})
		var statusErr *httpStatusError
		if err != nil && !(errors.As(err, &statusErr) && statusErr.code == http.StatusNotFound) {
			return nil, err
		}
	}

	categories, err := c.GetCategories(ctx)
	if err != nil {
		return nil, err
	}
	for _, category := range categories {
		if !strings.EqualFold(category.Name, "Transfers") {
			continue
		}
		if err := add("/categories/"+url.PathEscape(category.ID)+"/transactions", &rg.TransferCategory, func(s Split) bool {
			return s.CategoryID == category.ID
		}); err != nil {
			return nil, err
		}
	}
	return rg, nil
}

// GetNeedsReviewWithdrawals fetches all withdrawals tagged with the needs-review tag.
func (c *Client) GetNeedsReviewWithdrawals(ctx context.Context) ([]Transaction, error) {
	params := url.Values{"type": {"withdrawal"}}
	tag := c.tagPrefix + ":needs-review"
	return c.fetchTransactions(ctx, params, func(s Split) bool {
		return contains(s.Tags, tag)
	})
}

// GetTransferCategoryWithdrawals fetches all withdrawals whose category is
// "Transfers" (case-insensitive). These are candidates for conversion to actual
// Firefly transfer transactions.
func (c *Client) GetTransferCategoryWithdrawals(ctx context.Context) ([]Transaction, error) {
	params := url.Values{"type": {"withdrawal"}}
	return c.fetchTransactions(ctx, params, func(s Split) bool {
		return strings.EqualFold(s.CategoryName, "Transfers")
	})
}

// GetAssumedWithdrawals fetches all withdrawals tagged with the assumed tag.
func (c *Client) GetAssumedWithdrawals(ctx context.Context) ([]Transaction, error) {
	params := url.Values{"type": {"withdrawal"}}
	tag := c.tagPrefix + ":assumed"
	return c.fetchTransactions(ctx, params, func(s Split) bool {
		return contains(s.Tags, tag)
	})
}

// GetDestAssumedWithdrawals fetches all withdrawals tagged with the dest-assumed tag.
func (c *Client) GetDestAssumedWithdrawals(ctx context.Context) ([]Transaction, error) {
	params := url.Values{"type": {"withdrawal"}}
	tag := c.tagPrefix + ":dest-assumed"
	return c.fetchTransactions(ctx, params, func(s Split) bool {
		return contains(s.Tags, tag)
	})
}

// ApplyHumanCategory sets a category on a previously-flagged transaction.
// It removes any AI outcome tags (needs-review, assumed) and adds a reviewed tag.
// When destinationID is non-empty, it also sets the destination expense account.
func (c *Client) ApplyHumanCategory(ctx context.Context, txn Transaction, categoryID, destinationID string) error {
	unlock := c.lockTransaction(txn.ID)
	defer unlock()

	current, err := c.GetTransaction(ctx, txn.ID)
	if err != nil {
		return err
	}
	if len(txn.Splits) == 0 || len(current.Splits) == 0 || current.Splits[0].JournalID != txn.Splits[0].JournalID ||
		current.Splits[0].Description != txn.Splits[0].Description {
		return fmt.Errorf("transaction %s was edited. Reload it and try again", txn.ID)
	}
	txn = current

	aiOutcomeTags := map[string]bool{
		c.tagPrefix + ":needs-review": categoryID != "",
		c.tagPrefix + ":assumed":      categoryID != "",
		c.tagPrefix + ":classified":   categoryID != "",
		c.tagPrefix + ":dest-assumed": destinationID != "",
	}
	reviewedTag := c.tagPrefix + ":reviewed"

	type splitUpdate struct {
		TransactionJournalID string   `json:"transaction_journal_id"`
		Tags                 []string `json:"tags"`
		CategoryID           string   `json:"category_id,omitempty"`
		DestinationID        string   `json:"destination_id,omitempty"`
	}
	type body struct {
		ApplyRules   bool          `json:"apply_rules"`
		FireWebhooks bool          `json:"fire_webhooks"`
		GroupTitle   string        `json:"group_title,omitempty"`
		Transactions []splitUpdate `json:"transactions"`
	}

	b := body{ApplyRules: false, FireWebhooks: false, GroupTitle: groupTitle(txn)}
	for _, s := range txn.Splits {
		tags := make([]string, 0, len(s.Tags))
		for _, t := range s.Tags {
			if !aiOutcomeTags[t] {
				tags = append(tags, t)
			}
		}
		if !contains(tags, reviewedTag) {
			tags = append(tags, reviewedTag)
		}
		su := splitUpdate{
			TransactionJournalID: s.JournalID,
			Tags:                 tags,
			CategoryID:           categoryID,
		}
		if destinationID != "" {
			su.DestinationID = destinationID
		}
		b.Transactions = append(b.Transactions, su)
	}

	u := fmt.Sprintf("%s/api/v1/transactions/%s", c.baseURL, txn.ID)
	return c.put(ctx, u, b)
}

// GetTransactionsByIDs fetches specific transaction groups by ID.
func (c *Client) GetTransactionsByIDs(ctx context.Context, ids []string) ([]Transaction, error) {
	var txns []Transaction
	for _, id := range ids {
		txn, err := c.GetTransaction(ctx, id)
		if err != nil {
			return nil, err
		}
		txns = append(txns, txn)
	}
	return txns, nil
}

func (c *Client) GetTransaction(ctx context.Context, id string) (Transaction, error) {
	u := fmt.Sprintf("%s/api/v1/transactions/%s", c.baseURL, id)
	var resp singleTransactionResponse
	if err := c.get(ctx, u, &resp); err != nil {
		return Transaction{}, fmt.Errorf("get transaction %s: %w", id, err)
	}
	return toTransaction(resp.Data), nil
}

// GetWithdrawalsPage returns a paginated, flat list of withdrawals for the UI.
func (c *Client) GetWithdrawalsPage(ctx context.Context, page, limit int, startDate, endDate string) (TransactionsPage, error) {
	params := url.Values{
		"type":  {"withdrawal"},
		"page":  {fmt.Sprintf("%d", page)},
		"limit": {fmt.Sprintf("%d", limit)},
	}
	if startDate != "" {
		params.Set("start", startDate)
	}
	if endDate != "" {
		params.Set("end", endDate)
	}

	u := fmt.Sprintf("%s/api/v1/transactions?%s", c.baseURL, params.Encode())
	var resp transactionsResponse
	if err := c.get(ctx, u, &resp); err != nil {
		return TransactionsPage{}, fmt.Errorf("get transactions page %d: %w", page, err)
	}

	rows := make([]TransactionRow, 0, len(resp.Data))
	for _, item := range resp.Data {
		txn := toTransaction(item)
		if len(txn.Splits) == 0 {
			continue
		}
		s := txn.Splits[0]
		rows = append(rows, TransactionRow{
			ID:              txn.ID,
			Date:            s.Date,
			Description:     s.Description,
			DestinationName: s.DestinationName,
			Amount:          s.Amount,
			CategoryID:      s.CategoryID,
			CategoryName:    s.CategoryName,
			Tags:            s.Tags,
		})
	}

	return TransactionsPage{
		Data:       rows,
		Page:       page,
		TotalPages: resp.Meta.Pagination.TotalPages,
		Total:      resp.Meta.Pagination.Total,
	}, nil
}

// ErrTransactionChanged indicates that the worker's classification snapshot is stale.
var ErrTransactionChanged = errors.New("its category, description, or splits changed")

// UpdateTransaction writes classification results using the latest Firefly group.
func (c *Client) UpdateTransaction(ctx context.Context, txn Transaction, outcome UpdateOutcome) error {
	return c.updateTransaction(ctx, txn, outcome, false)
}

// MarkClassificationFailed adds the failure tag without changing the classification.
func (c *Client) MarkClassificationFailed(ctx context.Context, txn Transaction) error {
	return c.updateTransaction(ctx, txn, UpdateOutcome{}, true)
}

func (c *Client) updateTransaction(ctx context.Context, txn Transaction, outcome UpdateOutcome, failed bool) error {
	unlock := c.lockTransaction(txn.ID)
	defer unlock()

	current, err := c.GetTransaction(ctx, txn.ID)
	if err != nil {
		return fmt.Errorf("refresh before classification update: %w", err)
	}
	if len(current.Splits) == 0 {
		return fmt.Errorf("transaction %s has no splits to update", txn.ID)
	}

	originalSplits := make(map[string]Split, len(txn.Splits))
	for _, split := range txn.Splits {
		originalSplits[split.JournalID] = split
	}
	tag := c.tagForOutcome(outcome.Outcome)
	failedTag := c.tagPrefix + ":failed"

	type splitUpdate struct {
		TransactionJournalID string   `json:"transaction_journal_id"`
		Tags                 []string `json:"tags"`
		CategoryID           string   `json:"category_id,omitempty"`
		DestinationID        string   `json:"destination_id,omitempty"`
		Notes                string   `json:"notes,omitempty"`
	}
	type body struct {
		ApplyRules   bool          `json:"apply_rules"`
		FireWebhooks bool          `json:"fire_webhooks"`
		GroupTitle   string        `json:"group_title,omitempty"`
		Transactions []splitUpdate `json:"transactions"`
	}

	b := body{ApplyRules: !outcome.SkipRules && outcome.Outcome != "", FireWebhooks: false, GroupTitle: groupTitle(current)}
	updated := 0
	failureTagAdded := false
	for _, s := range current.Splits {
		tags := make([]string, len(s.Tags))
		copy(tags, s.Tags)
		su := splitUpdate{TransactionJournalID: s.JournalID, Tags: tags}
		original, existed := originalSplits[s.JournalID]
		categoryChanged := original.CategoryID != s.CategoryID && (hasCategory(original.CategoryID) || hasCategory(s.CategoryID))
		reviewed := c.tagPrefix + ":reviewed"
		reviewedSinceSnapshot := contains(s.Tags, reviewed) && !contains(original.Tags, reviewed)
		if !existed || categoryChanged || original.Description != s.Description || original.Type != s.Type || reviewedSinceSnapshot {
			// Firefly removes omitted splits. Include new or recategorized splits without applying the stale decision.
			b.Transactions = append(b.Transactions, su)
			continue
		}
		updated++

		if failed {
			if !contains(tags, failedTag) {
				su.Tags = append(tags, failedTag)
				failureTagAdded = true
			}
			b.Transactions = append(b.Transactions, su)
			continue
		}

		if outcome.Outcome != "" {
			kept := tags[:0]
			for _, existing := range tags {
				switch existing {
				case c.tagPrefix + ":classified", c.tagPrefix + ":assumed", c.tagPrefix + ":needs-review", reviewed, failedTag:
				default:
					kept = append(kept, existing)
				}
			}
			tags = append(kept, tag)
		}
		if outcome.DestinationID != "" {
			tags = slices.DeleteFunc(tags, func(tag string) bool {
				return tag == c.tagPrefix+":dest-assumed" || tag == failedTag
			})
		}
		// When destination was assumed (not classified), tag it for human review.
		if outcome.DestConfidence == "ASSUMED" && outcome.DestinationID != "" {
			destTag := c.tagPrefix + ":dest-assumed"
			if !contains(tags, destTag) {
				tags = append(tags, destTag)
			}
		}

		su.Tags = tags
		if outcome.Outcome != "NEEDS_REVIEW" && outcome.CategoryID != "" {
			su.CategoryID = outcome.CategoryID
		}
		if outcome.DestinationID != "" {
			su.DestinationID = outcome.DestinationID
		}
		if notes := buildNotes(s.Notes, outcome); notes != "" {
			su.Notes = notes
		}
		b.Transactions = append(b.Transactions, su)
	}
	if updated == 0 {
		return fmt.Errorf("Classification skipped for transaction %s because %w. Reload it before retrying.", txn.ID, ErrTransactionChanged)
	}
	if failed && !failureTagAdded {
		return nil
	}
	slog.DebugContext(ctx, "refreshed Firefly transaction before classification update",
		"transaction_id", txn.ID, "live_splits", len(current.Splits), "updated_splits", updated, "outcome", outcome.Outcome)

	u := fmt.Sprintf("%s/api/v1/transactions/%s", c.baseURL, txn.ID)
	return c.put(ctx, u, b)
}

// groupTitle returns the title to send with a group update. Firefly requires
// one when the group has more than one split, so fall back to the first
// split's description if the group has none.
func groupTitle(txn Transaction) string {
	if len(txn.Splits) < 2 {
		return ""
	}
	if txn.GroupTitle != "" {
		return txn.GroupTitle
	}
	return txn.Splits[0].Description
}

func (c *Client) tagForOutcome(outcome string) string {
	switch outcome {
	case "CLASSIFIED":
		return c.tagPrefix + ":classified"
	case "ASSUMED":
		return c.tagPrefix + ":assumed"
	default:
		return c.tagPrefix + ":needs-review"
	}
}

func buildNotes(existing string, outcome UpdateOutcome) string {
	var parts []string
	if existing != "" {
		parts = append(parts, existing)
	}
	if outcome.Reason != "" {
		parts = append(parts, "AI: "+outcome.Reason)
	}
	if outcome.Assumption != "" {
		parts = append(parts, "Assumption: "+outcome.Assumption)
	}
	return strings.Join(parts, "\n\n")
}

// fetchTransactions returns whole groups in which at least one split satisfies keep.
func (c *Client) fetchTransactions(ctx context.Context, params url.Values, keep func(Split) bool) ([]Transaction, error) {
	return c.fetchTransactionList(ctx, "/transactions", params, keep)
}

func (c *Client) fetchTransactionList(ctx context.Context, path string, params url.Values, keep func(Split) bool) ([]Transaction, error) {
	var txns []Transaction
	for page := 1; ; page++ {
		p := url.Values{}
		for k, v := range params {
			p[k] = v
		}
		p.Set("page", fmt.Sprintf("%d", page))

		u := fmt.Sprintf("%s/api/v1%s?%s", c.baseURL, path, p.Encode())
		var resp transactionsResponse
		if err := c.get(ctx, u, &resp); err != nil {
			return nil, fmt.Errorf("get %s page %d: %w", path, page, err)
		}

		for _, item := range resp.Data {
			txn := toTransaction(item)
			for _, s := range txn.Splits {
				if keep(s) {
					txns = append(txns, txn)
					break
				}
			}
		}

		if page >= resp.Meta.Pagination.TotalPages {
			break
		}
	}
	return txns, nil
}

func toTransaction(item transactionData) Transaction {
	txn := Transaction{ID: item.ID, GroupTitle: item.Attributes.GroupTitle}
	for _, s := range item.Attributes.Transactions {
		split := Split{
			JournalID:       s.TransactionJournalID,
			Type:            s.Type,
			Date:            s.Date,
			Description:     s.Description,
			SourceName:      s.SourceName,
			SourceID:        s.SourceID,
			DestinationName: s.DestinationName,
			DestinationID:   s.DestinationID,
			Amount:          s.Amount,
			CurrencyCode:    s.CurrencyCode,
			BudgetName:      s.BudgetName,
			CategoryID:      s.CategoryID,
			CategoryName:    s.CategoryName,
			Notes:           s.Notes,
		}
		if s.Tags != nil {
			split.Tags = s.Tags
		}
		txn.Splits = append(txn.Splits, split)
	}
	return txn
}

// --- HTTP helpers ---

type httpStatusError struct {
	code int
	body string
}

func (e *httpStatusError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.code, e.body)
}

func (c *Client) get(ctx context.Context, u string, out interface{}) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return &httpStatusError{code: resp.StatusCode, body: string(body)}
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func (c *Client) put(ctx context.Context, u string, body interface{}) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, string(b))
	}
	return nil
}

func contains(s []string, v string) bool {
	for _, item := range s {
		if item == v {
			return true
		}
	}
	return false
}

// --- Firefly III API response shapes ---

type paginationMeta struct {
	TotalPages int `json:"total_pages"`
	Total      int `json:"total"`
}

type meta struct {
	Pagination paginationMeta `json:"pagination"`
}

type categoryAttributes struct {
	Name  string `json:"name"`
	Notes string `json:"notes"`
}

type categoryData struct {
	ID         string             `json:"id"`
	Attributes categoryAttributes `json:"attributes"`
}

type categoriesResponse struct {
	Data []categoryData `json:"data"`
	Meta meta           `json:"meta"`
}

type accountAttributes struct {
	Name string `json:"name"`
}

type accountData struct {
	ID         string            `json:"id"`
	Attributes accountAttributes `json:"attributes"`
}

type accountsResponse struct {
	Data []accountData `json:"data"`
	Meta meta          `json:"meta"`
}

type accountResponse struct {
	Data accountData `json:"data"`
}

type splitData struct {
	TransactionJournalID string   `json:"transaction_journal_id"`
	Type                 string   `json:"type"`
	Date                 string   `json:"date"`
	Description          string   `json:"description"`
	SourceName           string   `json:"source_name"`
	SourceID             string   `json:"source_id"`
	DestinationName      string   `json:"destination_name"`
	DestinationID        string   `json:"destination_id"`
	Amount               string   `json:"amount"`
	CurrencyCode         string   `json:"currency_code"`
	BudgetName           string   `json:"budget_name"`
	CategoryID           string   `json:"category_id"`
	CategoryName         string   `json:"category_name"`
	Tags                 []string `json:"tags"`
	Notes                string   `json:"notes"`
}

type transactionAttributes struct {
	GroupTitle   string      `json:"group_title"`
	Transactions []splitData `json:"transactions"`
}

type transactionData struct {
	ID         string                `json:"id"`
	Attributes transactionAttributes `json:"attributes"`
}

type transactionsResponse struct {
	Data []transactionData `json:"data"`
	Meta meta              `json:"meta"`
}

type singleTransactionResponse struct {
	Data transactionData `json:"data"`
}

type preferenceAttributes struct {
	Name string      `json:"name"`
	Data interface{} `json:"data"`
}

type preferenceData struct {
	Attributes preferenceAttributes `json:"attributes"`
}

type preferenceResponse struct {
	Data preferenceData `json:"data"`
}
