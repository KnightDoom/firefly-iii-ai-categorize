package worker

import (
	"context"
	"errors"
	"log/slog"
	"sync"
)

// Task is a unit of work submitted to a Pool.
type Task struct {
	JobID   string
	Execute func(ctx context.Context) error
}

// Pool is a bounded goroutine pool that processes Tasks from a channel.
// Tasks always run with context.Background() so that HTTP request cancellations
// do not abort queued classification work.
type Pool struct {
	tasks       chan Task
	concurrency int
	changed     *sync.Cond
	active      int
	started     bool
	closed      bool
}

func NewPool(concurrency, queueSize int) *Pool {
	return &Pool{
		tasks:       make(chan Task, queueSize),
		concurrency: concurrency,
		changed:     sync.NewCond(&sync.Mutex{}),
	}
}

func (p *Pool) Start() {
	p.changed.L.Lock()
	defer p.changed.L.Unlock()
	if !p.closed {
		p.started = true
		p.dispatch()
	}
}

// SetConcurrency changes the limit for new work. Running tasks finish normally.
func (p *Pool) SetConcurrency(concurrency int) {
	p.changed.L.Lock()
	defer p.changed.L.Unlock()
	p.concurrency = max(concurrency, 1)
	p.dispatch()
}

func (p *Pool) Submit(t Task) {
	p.changed.L.Lock()
	defer p.changed.L.Unlock()
	for !p.closed {
		if p.started && p.active < p.concurrency {
			p.start(t)
			return
		}
		select {
		case p.tasks <- t:
			return
		default:
			p.changed.Wait()
		}
	}
}

// Shutdown stops accepting new tasks and waits for all queued tasks to finish.
func (p *Pool) Shutdown() {
	p.changed.L.Lock()
	defer p.changed.L.Unlock()
	p.closed = true
	p.changed.Broadcast()
	for p.active > 0 {
		p.changed.Wait()
	}
}

// dispatch starts the oldest queued tasks first. The caller holds the pool lock.
func (p *Pool) dispatch() {
	for p.started && p.active < p.concurrency && len(p.tasks) > 0 {
		p.start(<-p.tasks)
	}
	p.changed.Broadcast()
}

func (p *Pool) start(task Task) {
	p.active++
	go func() {
		if err := task.Execute(context.Background()); err != nil && !errors.Is(err, context.Canceled) {
			slog.Error("task failed", "job_id", task.JobID, "error", err)
		}
		p.changed.L.Lock()
		defer p.changed.L.Unlock()
		p.active--
		p.dispatch()
	}()
}
