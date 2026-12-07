package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"sis/internal/httpapi"
	"sis/internal/task"
)

const (
	addr            = ":8080"
	workers         = 4
	queueSize       = 100
	taskTimeout     = 10 * time.Second // per task: a stuck task fails instead of blocking a worker
	shutdownTimeout = 15 * time.Second // whole shutdown: never wait forever
)

func main() {
	// 1. Start the worker pool.
	svc := task.NewService(task.TextAnalyzer{})
	svc.Start(workers, queueSize, taskTimeout)

	srv := &http.Server{
		Addr:              addr,
		Handler:           httpapi.NewHandler(svc),
		ReadHeaderTimeout: 5 * time.Second,
	}

	// 2. ctx is canceled when the user presses Ctrl+C (SIGINT) or on SIGTERM.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// 3. Run the server in its own goroutine; main waits for a signal or an error.
	serverErr := make(chan error, 1) // buffer 1: the goroutine can always finish
	go func() {
		log.Printf("listening on %s", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	select {
	case <-ctx.Done():
		log.Println("shutdown signal received")
	case err := <-serverErr:
		log.Printf("server error: %v", err)
	}

	// 4. Graceful shutdown with ONE deadline for both steps.
	// A fresh context from Background: ctx above is already canceled.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	// 4a. HTTP first: stop accepting connections, finish in-flight requests.
	//     After this no handler can call Submit anymore.
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("http shutdown: %v", err)
	}

	// 4b. Then the pool: close the queue, let workers finish accepted tasks.
	//     If the deadline passes, running tasks are canceled (they end Failed).
	if err := svc.Shutdown(shutdownCtx); err != nil {
		log.Printf("worker pool shutdown: %v (unfinished tasks were canceled)", err)
		os.Exit(1)
	}
	log.Println("shutdown complete")
}
