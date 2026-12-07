package main

import (
	"context"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/openaccountants/firefly-iii-ai-categorize/internal/api"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/cache"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/classifier"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/config"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/firefly"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/job"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/pipeline"
	"github.com/openaccountants/firefly-iii-ai-categorize/internal/worker"
)

func main() {
	batchMode := flag.Bool("batch", false, "categorize all uncategorized withdrawals and exit")
	flag.Parse()

	logLevel := slog.LevelInfo
	if strings.EqualFold(os.Getenv("DEBUG"), "true") {
		logLevel = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel})))
	slog.Debug("debug logging enabled")

	cfg, store, err := config.Load()
	if err != nil {
		slog.Error("config", "error", err)
		os.Exit(1)
	}

	reg := job.NewRegistry()
	webhookPool := worker.NewPool(cfg.WorkerConcurrency, 1000)
	batchPool := worker.NewPool(cfg.BatchConcurrency, 10000)

	webhookPool.Start()
	batchPool.Start()

	if *batchMode {
		runBatch(cfg, store, reg, batchPool)
		return
	}

	handler, err := api.New(cfg, store, reg, webhookPool, batchPool)
	if err != nil {
		slog.Error("handler init", "error", err)
		os.Exit(1)
	}

	// reqCtx is the base context for every HTTP request. Cancelling it propagates
	// into r.Context() for all in-flight handlers (including long-lived SSE
	// connections), so they exit promptly on SIGINT/SIGTERM rather than waiting
	// for the 30-second Shutdown timeout to expire.
	reqCtx, cancelReqs := context.WithCancel(context.Background())
	defer cancelReqs()

	srv := &http.Server{
		Addr:        ":" + cfg.Port,
		Handler:     handler.Router(),
		BaseContext: func(_ net.Listener) context.Context { return reqCtx },
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		slog.Info("server starting",
			"port", cfg.Port,
			"ui", cfg.EnableUI,
			"configured", cfg.IsConfigured(),
		)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("server", "error", err)
			os.Exit(1)
		}
	}()

	<-sigCtx.Done()
	slog.Info("shutting down")

	// Cancel all request contexts first so SSE and other long-lived handlers
	// return immediately, then give the server a short window to flush responses.
	cancelReqs()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_ = srv.Shutdown(shutdownCtx)
	webhookPool.Shutdown()
	batchPool.Shutdown()
}

func runBatch(cfg *config.Config, store *config.Store, reg *job.Registry, pool *worker.Pool) {
	if !cfg.IsConfigured() {
		slog.Error("batch: not configured — set required environment variables")
		pool.Shutdown()
		os.Exit(1)
	}

	cl, err := classifier.Build(classifier.BuildParams{
		Provider:              cfg.AIProvider,
		OpenAIKey:             cfg.OpenAIKey,
		OpenAIModel:           cfg.OpenAIModel,
		OpenAIBaseURL:         cfg.OpenAIBaseURL,
		OpenAITemperature:     cfg.OpenAITemperature,
		OpenAIReasoningEffort: cfg.OpenAIReasoningEffort,
		GeminiKey:             cfg.GeminiKey,
		GeminiModel:           cfg.GeminiModel,
		DeepseekKey:           cfg.DeepseekKey,
		DeepseekModel:         cfg.DeepseekModel,
		CustomContext:         cfg.ClassificationContext(),
	})
	if err != nil {
		slog.Error("batch: classifier init failed", "error", err)
		pool.Shutdown()
		os.Exit(1)
	}

	fc := firefly.New(cfg.FireflyURL, cfg.FireflyToken, cfg.TagPrefix)
	ca := cache.New(fc, cfg.HistoryCacheTTL, cfg.HistoryLookbackDays)
	pipe := pipeline.New(fc, cl, ca, reg, cfg.HistoryContextLimit, cfg.DestinationMatchEnabled, func(description string) string {
		return store.CategoryOverride(fc.Instance(), description)
	})

	ctx := context.Background()

	slog.Info("batch: fetching uncategorized withdrawals")
	txns, err := fc.GetUncategorizedWithdrawals(ctx)
	if err != nil {
		slog.Error("batch: fetch failed", "error", err)
		pool.Shutdown()
		os.Exit(1)
	}
	slog.Info("batch: enqueuing", "count", len(txns))

	seen := make(map[string]bool, len(txns))
	for _, txn := range txns {
		if len(txn.Splits) == 0 || seen[txn.ID] {
			continue
		}
		seen[txn.ID] = true
		first := txn.Splits[0]

		var amount *float64
		if v, err := strconv.ParseFloat(first.Amount, 64); err == nil {
			amount = &v
		}

		j, queued := reg.Enqueue(job.Request{
			Instance: fc.Instance(), TransactionID: txn.ID, BatchID: "cli-batch",
			DestinationName: first.DestinationName, Description: first.Description, Amount: amount,
		})
		if !queued {
			continue
		}

		pool.Submit(worker.Task{
			JobID: j.ID,
			Execute: func(ctx context.Context) error {
				return pipe.Run(ctx, &j, txn)
			},
		})
	}

	pool.Shutdown()

	finished, failed := 0, 0
	for _, j := range reg.List() {
		switch j.Status {
		case job.StatusFinished:
			finished++
		case job.StatusFailed:
			failed++
		}
	}
	slog.Info("batch complete", "finished", finished, "failed", failed, "total", len(txns))
}
