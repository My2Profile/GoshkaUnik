package task

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// gateProcessor lets a test control exactly when Process finishes.
// started gets a signal when Process begins; Process then blocks until release is closed.
type gateProcessor struct {
	started chan struct{}
	release chan struct{}
}

func newGate() gateProcessor {
	return gateProcessor{started: make(chan struct{}, 16), release: make(chan struct{})}
}

func (g gateProcessor) Process(ctx context.Context, input string) (*Result, error) {
	g.started <- struct{}{}
	select {
	case <-g.release:
		return &Result{Words: 1}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}

}

// panicProcessor panics on the input "boom" and analyzes anything else normally.
type panicProcessor struct{}

func (panicProcessor) Process(ctx context.Context, input string) (*Result, error) {
	if input == "boom" {
		panic("kaboom")
	}
	return TextAnalyzer{}.Process(ctx, input)
}

func waitStarted(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for a worker to start")
	}
}

func mustCreate(t *testing.T, s *Service, input string) int {
	t.Helper()
	task, err := s.CreateTask(input)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	return task.ID
}

func mustState(t *testing.T, s *Service, id int, want State) {
	t.Helper()
	got, err := s.GetTaskByID(id)
	if err != nil {
		t.Fatalf("GetTaskByID(%d): %v", id, err)
	}
	if got.State != want {
		t.Errorf("task %d state: got %v, want %v", id, got.State, want)
	}
}

// Two workers must be inside Process at the same moment: proves real concurrency.
func TestWorkersOverlap(t *testing.T) {
	g := newGate()
	s := NewService(g)
	s.Start(2, 4, 5*time.Second)

	id1 := mustCreate(t, s, "one")
	id2 := mustCreate(t, s, "two")
	if err := s.Submit(id1); err != nil {
		t.Fatal(err)
	}
	if err := s.Submit(id2); err != nil {
		t.Fatal(err)
	}

	waitStarted(t, g.started) // both signals arrive while neither task has finished
	waitStarted(t, g.started)

	mustState(t, s, id1, Processing)
	mustState(t, s, id2, Processing)

	close(g.release)
	s.Shutdown(context.Background())

	mustState(t, s, id1, Completed)
	mustState(t, s, id2, Completed)
}

// One worker is busy and the queue (size 1) holds one task: the next Submit must be rejected.
func TestQueueFull(t *testing.T) {
	g := newGate()
	s := NewService(g)
	s.Start(1, 1, 5*time.Second)

	id1 := mustCreate(t, s, "a")
	id2 := mustCreate(t, s, "b")
	id3 := mustCreate(t, s, "c")

	if err := s.Submit(id1); err != nil {
		t.Fatal(err)
	}
	waitStarted(t, g.started) // worker took task 1, queue is empty again

	if err := s.Submit(id2); err != nil { // fills the one queue slot
		t.Fatal(err)
	}

	err := s.Submit(id3) // no room left
	if !errors.Is(err, ErrQueueFull) {
		t.Fatalf("got %v, want ErrQueueFull", err)
	}
	mustState(t, s, id3, Pending) // rolled back, not stuck in Queued

	close(g.release)
	s.Shutdown(context.Background())
	mustState(t, s, id1, Completed)
	mustState(t, s, id2, Completed)
	mustState(t, s, id3, Pending)
}

func TestSubmitBeforeStartAndAfterShutdown(t *testing.T) {
	s := NewService(TextAnalyzer{})
	id := mustCreate(t, s, "hello")

	if err := s.Submit(id); !errors.Is(err, ErrNotStarted) {
		t.Errorf("before Start: got %v, want ErrNotStarted", err)
	}

	s.Start(2, 4, 5*time.Second)
	s.Shutdown(context.Background())

	if err := s.Submit(id); !errors.Is(err, ErrStopped) {
		t.Errorf("after Shutdown: got %v, want ErrStopped", err)
	}
	mustState(t, s, id, Pending)
}

func TestShutdownIsIdempotent(t *testing.T) {
	s := NewService(TextAnalyzer{})
	s.Shutdown(context.Background()) // never started: must not panic or hang
	s.Start(2, 4, 5*time.Second)
	s.Shutdown(context.Background())
	s.Shutdown(context.Background()) // second call: must not panic on close
}

// Shutdown must wait for everything that was already queued.
func TestShutdownDrainsQueue(t *testing.T) {
	s := NewService(TextAnalyzer{})
	s.Start(3, 20, 5*time.Second)

	var ids []int
	for i := 0; i < 20; i++ {
		id := mustCreate(t, s, fmt.Sprintf("task number %d", i))
		if err := s.Submit(id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}

	s.Shutdown(context.Background())

	for _, id := range ids {
		mustState(t, s, id, Completed)
	}
}

// A panicking Processor must fail only its own task, and the worker must survive.
func TestProcessorPanicIsContained(t *testing.T) {
	s := NewService(panicProcessor{})
	s.Start(1, 4, 5*time.Second) // ONE worker: if it died, the second task would never finish

	bad := mustCreate(t, s, "boom")
	good := mustCreate(t, s, "fine words here")
	if err := s.Submit(bad); err != nil {
		t.Fatal(err)
	}
	if err := s.Submit(good); err != nil {
		t.Fatal(err)
	}

	s.Shutdown(context.Background())

	mustState(t, s, bad, Failed)
	mustState(t, s, good, Completed)

	got, _ := s.GetTaskByID(bad)
	if got.Err == "" {
		t.Error("failed task should record an error message")
	}
}

// Many goroutines hammering the service at once. Run with -race: any missing lock fails here.
func TestConcurrentUse(t *testing.T) {
	s := NewService(TextAnalyzer{})
	s.Start(4, 100, 5*time.Second)

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			task, err := s.CreateTask(fmt.Sprintf("goroutine %d says hello", n))
			if err != nil {
				t.Errorf("CreateTask: %v", err)
				return
			}
			if err := s.Submit(task.ID); err != nil {
				t.Errorf("Submit: %v", err)
				return
			}
			s.GetTaskByID(task.ID) // concurrent readers too
		}(i)
	}
	wg.Wait()
	s.Shutdown(context.Background())

	for id := 1; id <= 50; id++ {
		mustState(t, s, id, Completed)
	}
}

func TestTaskTimeout(t *testing.T) {
	g := newGate()
	s := NewService(g)
	s.Start(1, 1, 50*time.Millisecond)

	id := mustCreate(t, s, "hello")
	if err := s.Submit(id); err != nil {
		t.Fatal(err)
	}

	s.Shutdown(context.Background())

	mustState(t, s, id, Failed)
	got, _ := s.GetTaskByID(id)
	if got.Err == "" {
		t.Error("timed out task should record an error message")
	}
}

func TestShutdownTimeout(t *testing.T) {
	g := newGate() // release is never closed: the task can only end by cancellation
	s := NewService(g)
	s.Start(1, 1, 5*time.Second) // long task timeout, so it is NOT the task timeout that fires

	id := mustCreate(t, s, "timeout me")
	if err := s.Submit(id); err != nil {
		t.Fatal(err)
	}
	waitStarted(t, g.started) // the task is running when shutdown begins

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	// Shutdown gives up after 50 ms, cancels running tasks and reports the timeout.
	if err := s.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown: got %v, want DeadlineExceeded", err)
	}
	mustState(t, s, id, Failed)

	// Workers are gone now, so a second call has nothing to wait for.
	if err := s.Shutdown(context.Background()); err != nil {
		t.Errorf("second Shutdown: got %v, want nil", err)
	}
}

// A context that is already canceled must stop the task before it runs:
// the task ends Failed with the cancellation error, never Completed.
func TestProcessTaskCanceled(t *testing.T) {
	s := NewService(TextAnalyzer{})
	id := mustCreate(t, s, "never analyzed")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := s.ProcessTask(ctx, id); !errors.Is(err, context.Canceled) {
		t.Fatalf("ProcessTask: got %v, want context.Canceled", err)
	}
	mustState(t, s, id, Failed)
	got, _ := s.GetTaskByID(id)
	if got.Result != nil {
		t.Error("canceled task must not have a result")
	}
}
