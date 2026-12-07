package task

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
)

type Service struct {
	baseCtx     context.Context
	baseCancel  context.CancelFunc
	taskTimeout time.Duration

	mu      sync.RWMutex
	tasks   map[int]*Task
	nextID  int
	process Processor
	queue   chan int
	wg      sync.WaitGroup
	started bool
	stopped bool
}

func NewService(process Processor) *Service {

	ctx, cancel := context.WithCancel(context.Background())

	return &Service{
		baseCtx:     ctx,
		baseCancel:  cancel,
		taskTimeout: 10 * time.Second,
		tasks:       make(map[int]*Task),
		nextID:      1,
		process:     process,
	}
}

func (s *Service) CreateTask(input string) (*Task, error) {

	if strings.TrimSpace(input) == "" {
		return nil, ErrEmptyInput
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	task := &Task{ID: s.nextID, Input: input, State: Pending}
	s.tasks[task.ID] = task
	s.nextID++

	return task.clone(), nil
}

func (s *Service) GetTaskByID(id int) (*Task, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	task, err := s.get(id)
	if err != nil {
		return nil, err
	}

	return task.clone(), nil

}

func (s *Service) get(id int) (*Task, error) {
	task, ok := s.tasks[id]
	if !ok {
		return nil, fmt.Errorf("task %d: %w", id, ErrNotFound)
	}

	return task, nil
}

func (s *Service) ProcessTask(ctx context.Context, id int) (*Task, error) {

	s.mu.Lock()
	task, err := s.get(id)
	if err != nil {
		s.mu.Unlock()
		return nil, err
	}

	if err := task.transition(Processing); err != nil {
		s.mu.Unlock()
		return nil, err
	}

	input := task.Input
	s.mu.Unlock()

	result, procErr := s.safeProcess(ctx, input)

	s.mu.Lock()
	defer s.mu.Unlock()

	if procErr != nil {
		task.State = Failed
		task.Err = procErr.Error()
		return nil, fmt.Errorf("task %d: processing failed: %w", id, procErr)
	}

	task.Result = result
	if err := task.transition(Completed); err != nil {
		return nil, err
	}

	return task.clone(), nil

}

func (s *Service) Start(workers, queueSize int, taskTimeout time.Duration) {

	s.taskTimeout = taskTimeout

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.started {
		return
	}

	s.queue = make(chan int, queueSize)
	s.started = true

	for i := 0; i < workers; i++ {
		s.wg.Add(1)
		go s.worker(s.queue)
	}
}

func (s *Service) worker(queue <-chan int) {
	defer s.wg.Done()

	for id := range queue {
		taskCtx, cancel := context.WithTimeout(s.baseCtx, s.taskTimeout)
		s.ProcessTask(taskCtx, id)
		cancel()
	}

}

func (s *Service) Submit(id int) error {

	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.started {
		return ErrNotStarted
	}

	if s.stopped {
		return ErrStopped
	}

	task, err := s.get(id)
	if err != nil {
		return err
	}

	if err := task.transition(Queued); err != nil {
		return err
	}

	select {
	case s.queue <- id:
		return nil
	default:
		task.State = Pending
		return fmt.Errorf("task %d: %w", id, ErrQueueFull)
	}

}

// safe	 runs the Processor and turns a panic into an ordinary error,
// so one bad task can never kill a worker goroutine.
func (s *Service) safeProcess(ctx context.Context, input string) (result *Result, err error) {
	defer func() {
		if r := recover(); r != nil {
			result = nil
			err = fmt.Errorf("processor panic: %v", r)
		}
	}()

	return s.process.Process(ctx, input)
}

// Shutdown stops accepting new tasks and waits for the workers to finish
// everything already queued. If ctx ends first (too slow), it cancels all
// running tasks, waits for the workers to exit, and returns ctx.Err().
// It is safe to call more than once.
func (s *Service) Shutdown(ctx context.Context) error {
	// 1. Stop the intake. Same lock as Submit, so nobody sends on a closed queue.
	s.mu.Lock()
	if !s.started {
		s.mu.Unlock()
		return nil
	}
	if !s.stopped {
		s.stopped = true
		close(s.queue)
	}
	s.mu.Unlock()

	// 2. wg.Wait() is not a channel, so a helper goroutine turns
	//    "all workers exited" into "done is closed". Now select can use it.
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	// 3. Whichever happens first.
	select {
	case <-done: // polite path: everything finished in time
		s.baseCancel() // release the base context (always cancel what you create)
		return nil
	case <-ctx.Done(): // too slow: force it
		s.baseCancel() // every running task's ctx closes, processors return
		<-done         // wait until workers really exit: no goroutine leak
		return ctx.Err()
	}
}
