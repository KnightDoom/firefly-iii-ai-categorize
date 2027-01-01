package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openaccountants/firefly-iii-ai-categorize/internal/cache"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/classifier"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/firefly"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/job"
)

const categoryTTL = 5 * time.Minute

// historyMatchLookup is how many past entries to fetch when checking for a
// confident history-based match (larger than the AI prompt context limit).
const historyMatchLookup = 20

// destinationHistoryMinCount is the minimum number of agreeing past transactions
// required to match a destination account from history.
const destinationHistoryMinCount = 2

// historyMatchMaxRatio is the maximum ratio between the new transaction amount
// and a historical amount for the two to be considered "same ballpark".
// 2.0 means the amounts may differ by at most 2× in either direction.
const historyMatchMaxRatio = 2.0

// Pipeline runs the classify-and-update flow for a single transaction.
// It is shared by both the webhook handler and the batch runner.
type Pipeline struct {
	firefly          *firefly.Client
	classifier       classifier.Classifier
	cache            *cache.Cache
	registry         *job.Registry
	contextN         int
	categoryOverride func(string) string

	destinationMatch bool

	// Short-lived category cache to avoid re-fetching on every job in a batch.
	catMu      sync.RWMutex
	catCache   []firefly.Category
	catFetched time.Time

	// Short-lived expense-account cache (only used when destinationMatch is true).
	acctMu      sync.RWMutex
	acctCache   []firefly.Account
	acctFetched time.Time
}

func New(
	fc *firefly.Client,
	cl classifier.Classifier,
	ca *cache.Cache,
	reg *job.Registry,
	contextN int,
	destinationMatch bool,
	categoryOverride func(string) string,
) *Pipeline {
	return &Pipeline{
		firefly:          fc,
		classifier:       cl,
		cache:            ca,
		registry:         reg,
		contextN:         contextN,
		destinationMatch: destinationMatch,
		categoryOverride: categoryOverride,
	}
}

// DestinationMatchEnabled returns whether destination matching is enabled in config.
func (p *Pipeline) DestinationMatchEnabled() bool {
	return p.destinationMatch
}

// RunOptions controls which parts of the pipeline execute.
type RunOptions struct {
	ClassifyCategory      bool // if true, run category classification
	MatchDestination      bool // if true, run destination matching
	IgnoreCategoryHistory bool // forced reclassification still honors explicit overrides
}

// Run executes the full classification pipeline for a queued job.
func (p *Pipeline) Run(ctx context.Context, j *job.Job, txn firefly.Transaction) error {
	return p.RunWithOptions(ctx, j, txn, RunOptions{
		ClassifyCategory: true,
		MatchDestination: p.destinationMatch,
	})
}

// RunWithOptions executes the classification pipeline with fine-grained control
// over which parts (category classification vs destination matching) are active.
// txn contains the splits observed when the job was queued.
func (p *Pipeline) RunWithOptions(ctx context.Context, j *job.Job, txn firefly.Transaction, opts RunOptions) error {
	ctx, cancel, started := p.registry.Start(ctx, j.ID)
	if !started {
		return nil
	}
	defer cancel()
	transactionID := txn.ID
	slog.DebugContext(ctx, "classification job started", "job_id", j.ID, "transaction_id", transactionID,
		"classify_category", opts.ClassifyCategory, "match_destination", opts.MatchDestination)

	first := txn.Splits[0]
	descriptionKey := classifier.DescriptionKey(first.Description)
	amount, amountErr := strconv.ParseFloat(first.Amount, 64)
	var transactionAmount *float64
	if amountErr == nil {
		transactionAmount = &amount
	}
	overrideID := ""
	if opts.ClassifyCategory && descriptionKey != "" && p.categoryOverride != nil {
		overrideID = p.categoryOverride(descriptionKey)
	}
	var history []classifier.HistoricalEntry
	if (opts.ClassifyCategory && overrideID == "" && !opts.IgnoreCategoryHistory) || opts.MatchDestination {
		history = excludeTransaction(p.cache.GetHistory(ctx, descriptionKey, max(historyMatchLookup, p.contextN)+1), transactionID)
	}
	var outcome firefly.UpdateOutcome
	var rawPrompts, rawResponses []string
	record := func(result classifier.Result) {
		rawPrompts = append(rawPrompts, result.RawPrompt)
		rawResponses = append(rawResponses, result.RawResponse)
	}
	if opts.ClassifyCategory {
		categories, err := p.getCategories(ctx)
		if err != nil {
			p.failJob(ctx, j, txn, err)
			return fmt.Errorf("get categories: %w", err)
		}
		historyCategory, count := "", 0
		if !opts.IgnoreCategoryHistory {
			historyCategory, count = tryHistoryMatch(history)
		}
		for _, c := range categories {
			if overrideID == c.ID && overrideID != "" {
				outcome = firefly.UpdateOutcome{
					Outcome: string(classifier.Classified), CategoryID: c.ID, Category: c.Name,
					Reason: "Used your saved category for this description.", SkipRules: true,
				}
				break
			}
			if historyCategory == c.Name {
				reason := "Auto-matched from a previous transaction with the same description."
				if count > 1 {
					reason = fmt.Sprintf("Auto-matched from %d previous transactions with the same description.", count)
				}
				outcome = firefly.UpdateOutcome{
					Outcome: string(classifier.Classified), CategoryID: c.ID, Category: c.Name,
					Reason: reason,
				}
			}
		}
		if descriptionKey == "" {
			outcome = firefly.UpdateOutcome{Outcome: string(classifier.NeedsReview), Reason: "The transaction has no description."}
		}
		if outcome.Outcome == "" {
			clCats := make([]classifier.Category, len(categories))
			for i, c := range categories {
				clCats[i] = classifier.Category{Name: c.Name, Notes: c.Notes}
			}
			var promptHistory []classifier.HistoricalEntry
			if !opts.IgnoreCategoryHistory {
				for _, entry := range history {
					if len(promptHistory) >= p.contextN {
						break
					}
					if entry.CategoryName != "" {
						promptHistory = append(promptHistory, entry)
					}
				}
			}
			result, err := p.classifier.Classify(ctx, classifier.Request{
				Categories: clCats, Description: first.Description, History: promptHistory,
			})
			if err != nil {
				p.failJob(ctx, j, txn, err)
				return fmt.Errorf("classify category: %w", err)
			}
			record(result)
			outcome.Outcome = string(result.Outcome)
			outcome.Category = result.Category
			outcome.Reason = result.Reason
			outcome.Assumption = result.Assumption
			for _, c := range categories {
				if c.Name == result.Category {
					outcome.CategoryID = c.ID
					break
				}
			}
		}
	}

	var expenseAccounts []firefly.Account
	var result classifier.Result
	if opts.MatchDestination {
		var err error
		expenseAccounts, err = p.getExpenseAccounts(ctx)
		if err != nil {
			slog.Warn("failed to fetch expense accounts, continuing without destination matching", "error", err)
		}
		historyDestID, _ := tryDestinationHistoryMatch(history, transactionAmount)
		for _, account := range expenseAccounts {
			if account.ID == historyDestID {
				result.Destination = &classifier.DestinationResult{Name: account.Name, Action: "MATCH", Confidence: "CLASSIFIED"}
				break
			}
		}
		if result.Destination == nil && err == nil {
			clAccounts := make([]classifier.AccountCandidate, len(expenseAccounts))
			for i, a := range expenseAccounts {
				clAccounts[i] = classifier.AccountCandidate{ID: a.ID, Name: a.Name}
			}
			result, err = p.classifier.Classify(ctx, classifier.Request{
				Description: first.Description, DestinationName: first.DestinationName, Amount: transactionAmount,
				ExpenseAccounts: clAccounts, DestinationMatching: true,
			})
			if err != nil {
				p.failJob(ctx, j, txn, err)
				return fmt.Errorf("match destination: %w", err)
			}
			record(result)
		}
	}
	// Process destination account result (when enabled and valid).
	var destAccount string
	var destAction string
	if result.Destination != nil {
		destAccount = result.Destination.Name
		destAction = result.Destination.Action

		switch result.Destination.Action {
		case "MATCH":
			for _, a := range expenseAccounts {
				if strings.EqualFold(a.Name, result.Destination.Name) {
					outcome.DestinationID = a.ID
					break
				}
			}
			if outcome.DestinationID == "" {
				slog.Warn("destination MATCH failed to find account", "name", result.Destination.Name)
				destAccount = ""
				destAction = ""
			} else {
				outcome.DestConfidence = result.Destination.Confidence
			}
		case "CREATE":
			if result.Destination.Confidence != "CLASSIFIED" {
				// CREATE is only attempted when the LLM is confident.
				slog.Info("destination CREATE skipped — confidence is ASSUMED", "name", result.Destination.Name)
				destAccount = ""
				destAction = ""
				break
			}
			created, err := p.firefly.CreateExpenseAccount(ctx, result.Destination.Name)
			if err != nil {
				slog.Error("failed to create expense account", "name", result.Destination.Name, "error", err)
				destAccount = ""
				destAction = ""
				break
			}
			outcome.DestinationID = created.ID
			outcome.DestConfidence = result.Destination.Confidence
			slog.Info("created expense account", "name", created.Name, "id", created.ID)

			// Append to in-memory cache so subsequent jobs in the same batch
			// see the new account without waiting for the 5-minute TTL.
			p.acctMu.Lock()
			p.acctCache = append(p.acctCache, created)
			p.acctMu.Unlock()
		}
	}

	if err := p.firefly.UpdateTransaction(ctx, txn, outcome); err != nil {
		if errors.Is(err, firefly.ErrTransactionChanged) {
			p.registry.SetFinished(j.ID, "SKIPPED", "", err.Error(), "",
				strings.Join(rawPrompts, "\n\n"), strings.Join(rawResponses, "\n\n"), "", "")
			return nil
		}
		p.failJob(ctx, j, txn, err)
		return fmt.Errorf("update transaction: %w", err)
	}

	finishedOutcome, finishedReason := outcome.Outcome, outcome.Reason
	if !opts.ClassifyCategory {
		finishedOutcome = string(classifier.Classified)
		finishedReason = "Destination matching completed."
	}
	category := outcome.Category
	uncertainCategory := outcome.Outcome == string(classifier.Assumed) || outcome.Outcome == string(classifier.NeedsReview)
	if outcome.CategoryID == "" {
		category = first.CategoryName
		uncertainCategory = uncertainCategory || p.firefly.CategoryNeedsReview(first)
	}
	if category != "" || outcome.DestinationID != "" {
		p.cache.Append(classifier.HistoricalEntry{
			TransactionID:        transactionID,
			Description:          first.Description,
			CategoryName:         category,
			UncertainCategory:    uncertainCategory,
			GroupKey:             descriptionKey,
			Amount:               derefAmount(transactionAmount),
			DestinationAccountID: outcome.DestinationID,
		})
	}
	p.registry.SetFinished(j.ID, finishedOutcome, outcome.Category, finishedReason, outcome.Assumption,
		strings.Join(rawPrompts, "\n\n"), strings.Join(rawResponses, "\n\n"), destAccount, destAction)
	slog.Info("transaction classified", "id", transactionID, "outcome", finishedOutcome, "category", outcome.Category)
	return nil
}

func (p *Pipeline) failJob(ctx context.Context, j *job.Job, txn firefly.Transaction, cause error) {
	if ctx.Err() == nil {
		if err := p.firefly.MarkClassificationFailed(ctx, txn); err != nil {
			slog.WarnContext(ctx, "could not tag failed transaction", "transaction_id", txn.ID, "error", err)
		}
	}
	p.registry.SetFailed(j.ID, cause.Error())
}

// tryHistoryMatch reuses a category if at least one confident entry matches
// and the other confident entries agree.
func tryHistoryMatch(history []classifier.HistoricalEntry) (category string, count int) {
	for _, h := range history {
		if h.CategoryName == "" || h.UncertainCategory {
			continue
		}
		if category != "" && category != h.CategoryName {
			return "", 0
		}
		category = h.CategoryName
		count++
	}
	return category, count
}

// tryDestinationHistoryMatch returns the best destination account ID from history
// if enough entries agree on it with no tie. Amounts must be in the same ballpark when known.
func tryDestinationHistoryMatch(history []classifier.HistoricalEntry, amount *float64) (accountID string, count int) {
	votes := make(map[string]int)
	for _, h := range history {
		if h.DestinationAccountID == "" {
			continue
		}
		if amount != nil && *amount > 0 && h.Amount > 0 {
			hi := math.Max(*amount, h.Amount)
			lo := math.Min(*amount, h.Amount)
			if hi/lo > historyMatchMaxRatio {
				continue
			}
		}
		votes[h.DestinationAccountID]++
	}

	best, bestCount := "", 0
	for id, n := range votes {
		if n > bestCount {
			best, bestCount = id, n
		}
	}
	if bestCount < destinationHistoryMinCount {
		return "", 0
	}
	for id, n := range votes {
		if id != best && n >= bestCount {
			return "", 0
		}
	}
	return best, bestCount
}

func derefAmount(a *float64) float64 {
	if a == nil {
		return 0
	}
	return *a
}

// excludeTransaction removes any history entries that belong to the transaction
// currently being classified, preventing it from influencing its own result
// during re-categorization runs.
func excludeTransaction(history []classifier.HistoricalEntry, transactionID string) []classifier.HistoricalEntry {
	filtered := history[:0]
	for _, h := range history {
		if h.TransactionID != transactionID {
			filtered = append(filtered, h)
		}
	}
	return filtered
}

// getCategories returns cached categories, re-fetching when the TTL expires.
func (p *Pipeline) getCategories(ctx context.Context) ([]firefly.Category, error) {
	p.catMu.RLock()
	if !p.catFetched.IsZero() && time.Since(p.catFetched) < categoryTTL {
		cats := p.catCache
		p.catMu.RUnlock()
		return cats, nil
	}
	p.catMu.RUnlock()

	p.catMu.Lock()
	defer p.catMu.Unlock()

	if !p.catFetched.IsZero() && time.Since(p.catFetched) < categoryTTL {
		return p.catCache, nil
	}

	cats, err := p.firefly.GetCategories(ctx)
	if err != nil {
		return nil, err
	}
	p.catCache = cats
	p.catFetched = time.Now()
	return cats, nil
}

// getExpenseAccounts returns cached expense accounts, re-fetching when the TTL expires.
func (p *Pipeline) getExpenseAccounts(ctx context.Context) ([]firefly.Account, error) {
	p.acctMu.RLock()
	if !p.acctFetched.IsZero() && time.Since(p.acctFetched) < categoryTTL {
		accts := p.acctCache
		p.acctMu.RUnlock()
		return accts, nil
	}
	p.acctMu.RUnlock()

	p.acctMu.Lock()
	defer p.acctMu.Unlock()

	if !p.acctFetched.IsZero() && time.Since(p.acctFetched) < categoryTTL {
		return p.acctCache, nil
	}

	accts, err := p.firefly.GetExpenseAccounts(ctx)
	if err != nil {
		return nil, err
	}
	p.acctCache = accts
	p.acctFetched = time.Now()
	return accts, nil
}

// TransferSuggestion is the result of suggesting a destination asset account
// for a transfer conversion.
type TransferSuggestion struct {
	AccountName string
	RawResponse string
}

// SuggestTransfer asks the LLM to pick the best destination asset account for
// a transfer, given the transaction description and a list of available accounts.
func (p *Pipeline) SuggestTransfer(ctx context.Context, description string, accounts []classifier.AccountCandidate) (TransferSuggestion, error) {
	var acctList string
	for _, a := range accounts {
		acctList += "  - " + a.Name + "\n"
	}

	result, err := p.classifier.Classify(ctx, classifier.Request{
		SystemPromptOverride: fmt.Sprintf(
			"You select the best destination asset account for a transfer.\n"+
				"The transaction description is: %q\n\n"+
				"Available asset accounts:\n%s\n"+
				"Pick the most likely destination account.\n"+
				"Respond with ONLY valid JSON: {\"account\": \"<exact account name from the list>\"}",
			description, acctList,
		),
	})
	if err != nil {
		return TransferSuggestion{}, err
	}

	var parsed struct {
		Account string `json:"account"`
	}
	cleaned := strings.TrimSpace(result.RawResponse)
	if strings.HasPrefix(cleaned, "```") {
		end := strings.Index(cleaned[3:], "\n")
		if end >= 0 {
			cleaned = cleaned[3+end+1:]
		}
		if idx := strings.LastIndex(cleaned, "```"); idx >= 0 {
			cleaned = cleaned[:idx]
		}
		cleaned = strings.TrimSpace(cleaned)
	}
	if err := json.Unmarshal([]byte(cleaned), &parsed); err != nil {
		return TransferSuggestion{}, fmt.Errorf("parse transfer suggestion: %w (raw: %s)", err, result.RawResponse)
	}

	return TransferSuggestion{
		AccountName: parsed.Account,
		RawResponse: result.RawResponse,
	}, nil
}
