package job

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Event reports changes to the Jobs feed to SSE subscribers.
type Event struct {
	Type   string   `json:"type"` // "created" | "updated" | "cleared" | "canceled"
	Job    *Job     `json:"job,omitempty"`
	JobIDs []string `json:"job_ids,omitempty"`
	Jobs   []Job    `json:"jobs,omitempty"`
}

// Registry is a thread-safe in-memory store for Jobs with pub/sub support.
type Registry struct {
	mu         sync.RWMutex
	jobs       map[string]Job
	latest     map[transactionKey]string
	webhooks   map[transactionKey]string
	running    map[string]context.CancelFunc
	canceledAt time.Time

	subMu       sync.Mutex
	subscribers []chan Event
}

type transactionKey struct {
	instance string
	id       string
}

type Request struct {
	Instance        string
	TransactionID   string
	BatchID         string
	DestinationName string
	Description     string
	Amount          *float64
	Webhook         bool
	SubmittedAt     time.Time // captured before loading the transaction from Firefly
	RetryOf         string    // require this job to still be an eligible failure
}

func NewRegistry() *Registry {
	return &Registry{
		jobs: make(map[string]Job), latest: make(map[transactionKey]string), webhooks: make(map[transactionKey]string),
		running: make(map[string]context.CancelFunc),
	}
}

// WebhookJobID returns an existing attempt for a repeated transaction-created event.
func (r *Registry) WebhookJobID(instance, transactionID string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.webhooks[transactionKey{instance, transactionID}]
}

// Enqueue gives each transaction at most one active job. Repeated webhook
// deliveries reuse their original attempt, while explicit retries can run again.
// A submission interrupted by CancelAll returns an empty job.
func (r *Registry) Enqueue(req Request) (Job, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !req.SubmittedAt.IsZero() && !req.SubmittedAt.After(r.canceledAt) {
		return Job{}, false
	}
	key := transactionKey{req.Instance, req.TransactionID}
	previous, exists := r.jobs[r.latest[key]]
	if req.RetryOf != "" && (previous.ID != req.RetryOf || !previous.canRetryInBulk()) {
		return previous, false
	}
	if exists {
		if previous.Status == StatusQueued || previous.Status == StatusInProgress ||
			(!req.SubmittedAt.IsZero() && previous.UpdatedAt.After(req.SubmittedAt)) {
			return previous, false
		}
	}
	if req.Webhook {
		if id := r.webhooks[key]; id != "" {
			return r.jobs[id], false
		}
	}
	now := time.Now()
	j := Job{
		ID:              uuid.New().String(),
		BatchID:         req.BatchID,
		Status:          StatusQueued,
		CreatedAt:       now,
		UpdatedAt:       now,
		TransactionID:   req.TransactionID,
		DestinationName: req.DestinationName,
		Description:     req.Description,
		Amount:          req.Amount,
		retried:         previous.retried || previous.Status == StatusFailed,
	}
	r.jobs[j.ID] = j
	r.latest[key] = j.ID
	if req.Webhook {
		r.webhooks[key] = j.ID
	}
	r.publish(Event{Type: "created", Job: &j})
	return j, true
}

func (j Job) canRetryInBulk() bool {
	return j.Status == StatusFailed && !j.retried
}

// FailedForRetry returns current failures that have never been retried.
func (r *Registry) FailedForRetry(instance string) []Job {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var failed []Job
	for key, id := range r.latest {
		if j := r.jobs[id]; key.instance == instance && j.canRetryInBulk() {
			failed = append(failed, j)
		}
	}
	return failed
}

// Start runs a queued job with a context that CancelAll can stop.
func (r *Registry) Start(ctx context.Context, id string) (context.Context, context.CancelFunc, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j, ok := r.jobs[id]
	if !ok || j.Status != StatusQueued {
		return nil, nil, false
	}
	ctx, cancel := context.WithCancel(ctx)
	r.running[id] = cancel
	j.Status = StatusInProgress
	j.UpdatedAt = time.Now()
	r.jobs[id] = j
	r.publish(Event{Type: "updated", Job: &j})
	return ctx, cancel, true
}

// CancelAll stops running jobs and marks queued jobs so they cannot start.
func (r *Registry) CancelAll() []Job {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.canceledAt = time.Now()
	canceled := make([]Job, 0)
	for id, j := range r.jobs {
		if j.Status != StatusQueued && j.Status != StatusInProgress {
			continue
		}
		if cancel := r.running[id]; cancel != nil {
			cancel()
			delete(r.running, id)
		}
		j.Status = StatusCanceled
		j.UpdatedAt = r.canceledAt
		r.jobs[id] = j
		canceled = append(canceled, j)
	}
	if len(canceled) > 0 {
		r.publish(Event{Type: "canceled", Jobs: canceled})
	}
	return canceled
}

func (r *Registry) SetFinished(id, outcome, category, reason, assumption, rawPrompt, rawResponse, destAccount, destAction string) {
	r.update(id, func(j *Job) {
		j.Status = StatusFinished
		j.Outcome = outcome
		j.Category = category
		j.Reason = reason
		j.Assumption = assumption
		j.RawPrompt = rawPrompt
		j.RawResponse = rawResponse
		j.DestinationAccount = destAccount
		j.DestinationAction = destAction
	})
}

func (r *Registry) SetFailed(id, errMsg string) {
	r.update(id, func(j *Job) {
		j.Status = StatusFailed
		j.Error = errMsg
	})
}

func (r *Registry) Get(id string) (*Job, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	j, ok := r.jobs[id]
	if !ok {
		return nil, false
	}
	return &j, true
}

func (r *Registry) List() []*Job {
	r.mu.RLock()
	defer r.mu.RUnlock()
	jobs := make([]*Job, 0, len(r.jobs))
	for _, j := range r.jobs {
		if !j.cleared {
			jobs = append(jobs, &j)
		}
	}
	return jobs
}

// ClearCompleted removes terminal jobs from the feed. Their
// records still support retry eligibility, webhook deduplication and batch lookups.
func (r *Registry) ClearCompleted() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	ids := make([]string, 0)
	for id, j := range r.jobs {
		if j.cleared || (j.Status != StatusFinished && j.Status != StatusFailed && j.Status != StatusCanceled) {
			continue
		}
		j.cleared = true
		r.jobs[id] = j
		ids = append(ids, id)
	}
	if len(ids) > 0 {
		r.publish(Event{Type: "cleared", JobIDs: ids})
	}
	return ids
}

func (r *Registry) ListByBatch(batchID string) []*Job {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var jobs []*Job
	for _, j := range r.jobs {
		if j.BatchID == batchID {
			jobs = append(jobs, &j)
		}
	}
	return jobs
}

// Subscribe returns a channel that receives all future job events.
func (r *Registry) Subscribe() chan Event {
	ch := make(chan Event, 64)
	r.subMu.Lock()
	r.subscribers = append(r.subscribers, ch)
	r.subMu.Unlock()
	return ch
}

// Unsubscribe removes the channel and closes it.
func (r *Registry) Unsubscribe(ch chan Event) {
	r.subMu.Lock()
	defer r.subMu.Unlock()
	for i, sub := range r.subscribers {
		if sub == ch {
			r.subscribers = append(r.subscribers[:i], r.subscribers[i+1:]...)
			close(ch)
			return
		}
	}
}

func (r *Registry) update(id string, fn func(*Job)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	j, ok := r.jobs[id]
	if !ok || j.Status == StatusCanceled {
		return
	}
	fn(&j)
	delete(r.running, id)
	j.UpdatedAt = time.Now()
	r.jobs[id] = j
	if !j.cleared {
		r.publish(Event{Type: "updated", Job: &j})
	}
}

func (r *Registry) publish(e Event) {
	r.subMu.Lock()
	defer r.subMu.Unlock()
	for _, ch := range r.subscribers {
		select {
		case ch <- e:
		default: // drop if subscriber is slow
		}
	}
}
