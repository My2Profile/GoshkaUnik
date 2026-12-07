package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"sis/internal/task"
)

// blockingProcessor holds every task until release is closed (or ctx ends),
// so tests decide exactly when processing finishes. No time.Sleep needed.
type blockingProcessor struct {
	started chan struct{}
	release chan struct{}
}

func newBlocking() blockingProcessor {
	return blockingProcessor{started: make(chan struct{}, 16), release: make(chan struct{})}
}

func (b blockingProcessor) Process(ctx context.Context, input string) (*task.Result, error) {
	b.started <- struct{}{}
	select {
	case <-b.release:
		return &task.Result{Words: 1}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// newTestServer starts a service with the real analyzer and returns its handler.
func newTestServer(t *testing.T, p task.Processor, workers, queue int) (*task.Service, http.Handler) {
	t.Helper()
	svc := task.NewService(p)
	svc.Start(workers, queue, 5*time.Second)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = svc.Shutdown(ctx)
	})
	return svc, NewHandler(svc)
}

func do(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) taskResponse {
	t.Helper()
	var resp taskResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode response %q: %v", rec.Body.String(), err)
	}
	return resp
}

func waitStarted(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for a worker to start")
	}
}

// 1, 5. POST returns 202, JSON content type, an id and a status.
func TestCreateTask(t *testing.T) {
	_, h := newTestServer(t, task.TextAnalyzer{}, 1, 10)

	rec := do(h, http.MethodPost, "/tasks", `{"input":"hello go world"}`)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("status: got %d, want 202, body %s", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type: got %q", ct)
	}
	resp := decode(t, rec)
	if resp.ID != 1 {
		t.Errorf("id: got %d, want 1", resp.ID)
	}
	if resp.Status == "" {
		t.Error("status must be set")
	}
}

// 2. Bad requests get 400 and an error message.
func TestCreateTaskBadRequest(t *testing.T) {
	_, h := newTestServer(t, task.TextAnalyzer{}, 1, 10)

	tests := []struct {
		name string
		body string
	}{
		{"malformed JSON", `{"input":`},
		{"not JSON at all", `hello`},
		{"empty input", `{"input":""}`},
		{"whitespace input", `{"input":"   "}`},
		{"missing field", `{}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(h, http.MethodPost, "/tasks", tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status: got %d, want 400", rec.Code)
			}
			var e errorResponse
			if err := json.NewDecoder(rec.Body).Decode(&e); err != nil || e.Error == "" {
				t.Errorf("want a JSON error message, got %q", rec.Body.String())
			}
		})
	}
}

// 3, 6. Full flow through the pool: POST, wait for the pool, GET the result.
func TestCreateThenGetResult(t *testing.T) {
	svc, h := newTestServer(t, task.TextAnalyzer{}, 2, 10)

	id := decode(t, do(h, http.MethodPost, "/tasks", `{"input":"Go go GO\nbye"}`)).ID

	// Shutdown waits until workers finished every accepted task: our sync point.
	if err := svc.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	rec := do(h, http.MethodGet, fmt.Sprintf("/tasks/%d", id), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d, want 200", rec.Code)
	}
	resp := decode(t, rec)
	if resp.Status != "Completed" {
		t.Fatalf("status: got %q, want Completed", resp.Status)
	}
	want := resultResponse{Words: 4, Runes: 12, Lines: 2, UniqueWords: 2}
	if resp.Result == nil || *resp.Result != want {
		t.Errorf("result: got %+v, want %+v", resp.Result, want)
	}
}

// 4. Unknown id -> 404, non-numeric id -> 400, wrong method -> 405.
func TestGetErrors(t *testing.T) {
	_, h := newTestServer(t, task.TextAnalyzer{}, 1, 10)

	tests := []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/tasks/999", http.StatusNotFound},
		{http.MethodGet, "/tasks/abc", http.StatusBadRequest},
		{http.MethodDelete, "/tasks/1", http.StatusMethodNotAllowed},
	}
	for _, tc := range tests {
		rec := do(h, tc.method, tc.path, "")
		if rec.Code != tc.want {
			t.Errorf("%s %s: got %d, want %d", tc.method, tc.path, rec.Code, tc.want)
		}
	}
}

// 6. The handler answers while the task is still running: it does not wait.
func TestHandlerDoesNotWaitForProcessing(t *testing.T) {
	b := newBlocking()
	_, h := newTestServer(t, b, 1, 10)
	defer close(b.release)

	rec := do(h, http.MethodPost, "/tasks", `{"input":"slow"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status: got %d, want 202", rec.Code)
	}
	waitStarted(t, b.started) // the worker holds the task right now...

	got := decode(t, do(h, http.MethodGet, "/tasks/1", "")) // ...and GET still answers
	if got.Status != "Processing" {
		t.Errorf("status: got %q, want Processing", got.Status)
	}
}

// 7. Many clients at once: all accepted, every id unique. Run with -race.
func TestConcurrentRequests(t *testing.T) {
	const n = 50
	_, h := newTestServer(t, task.TextAnalyzer{}, 4, n)

	var wg sync.WaitGroup
	ids := make(chan int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rec := do(h, http.MethodPost, "/tasks", fmt.Sprintf(`{"input":"text %d"}`, i))
			if rec.Code != http.StatusAccepted {
				t.Errorf("status: got %d, want 202", rec.Code)
				return
			}
			var resp taskResponse
			if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
				t.Error(err)
				return
			}
			ids <- resp.ID
		}()
	}
	wg.Wait()
	close(ids)

	seen := map[int]bool{}
	for id := range ids {
		if seen[id] {
			t.Errorf("duplicate id %d", id)
		}
		seen[id] = true
	}
	if len(seen) != n {
		t.Errorf("got %d unique ids, want %d", len(seen), n)
	}
}

// 8. One worker busy + queue of 1 full -> the next POST gets 503.
func TestQueueFullHTTP(t *testing.T) {
	b := newBlocking()
	_, h := newTestServer(t, b, 1, 1)
	defer close(b.release)

	if rec := do(h, http.MethodPost, "/tasks", `{"input":"a"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("first: got %d", rec.Code)
	}
	waitStarted(t, b.started) // worker took task 1, queue is empty again

	if rec := do(h, http.MethodPost, "/tasks", `{"input":"b"}`); rec.Code != http.StatusAccepted {
		t.Fatalf("second: got %d", rec.Code) // fills the only queue slot
	}

	rec := do(h, http.MethodPost, "/tasks", `{"input":"c"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("third: got %d, want 503", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Error("503 for a full queue should carry Retry-After")
	}
}

// 12. After shutdown began, POST is rejected with 503; GET still works.
func TestSubmitAfterShutdownHTTP(t *testing.T) {
	svc, h := newTestServer(t, task.TextAnalyzer{}, 1, 10)

	if err := svc.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}

	rec := do(h, http.MethodPost, "/tasks", `{"input":"too late"}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status: got %d, want 503", rec.Code)
	}
}

// 9, 11. Forced shutdown cancels a running task: it ends Failed, never Completed.
func TestShutdownCancelsRunningTaskHTTP(t *testing.T) {
	b := newBlocking() // release never closed: only cancellation can end the task
	svc, h := newTestServer(t, b, 1, 10)

	do(h, http.MethodPost, "/tasks", `{"input":"stuck"}`)
	waitStarted(t, b.started)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := svc.Shutdown(ctx); err == nil {
		t.Fatal("Shutdown: want a deadline error, got nil")
	}

	got := decode(t, do(h, http.MethodGet, "/tasks/1", ""))
	if got.Status != "Failed" || got.Error == "" {
		t.Errorf("got status %q error %q, want Failed with an error", got.Status, got.Error)
	}
}
