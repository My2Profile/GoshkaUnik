# SIS - Checkpoint 3: Text Analyzer HTTP Service

An in-memory Go service that analyzes text. A **task** is one piece of text.
CP2 added a **worker pool** with a bounded queue. CP3 adds an **HTTP API**,
**context cancellation and timeouts**, and **graceful shutdown**.
Golang Application Development course (KBTU, Fall 2026).

## Build and run

Requires Go 1.22+ (developed on 1.27). The race detector on Windows needs gcc.

```
go build -o sis ./cmd/sis
./sis                      # or: go run ./cmd/sis
```

The server listens on `:8080`. Stop it with **Ctrl+C**: it shuts down gracefully.

## HTTP API

### Create a task: `POST /tasks`

```
curl -i -X POST localhost:8080/tasks -d '{"input":"Hello Go world"}'
```

```
HTTP/1.1 202 Accepted
Content-Type: application/json

{"id":1,"status":"Queued"}
```

The handler returns **immediately**; processing happens later in the pool.

### Get a task: `GET /tasks/{id}`

```
curl localhost:8080/tasks/1
```

```
HTTP/1.1 200 OK

{"id":1,"status":"Completed","result":{"words":3,"runes":14,"lines":1,"unique_words":3}}
```

A failed task has `"status":"Failed"` and an `"error"` field (for example
`context deadline exceeded`). `status` is one of `Pending`, `Queued`,
`Processing`, `Completed`, `Failed`.

### Status codes

| Situation                                | Code |
|------------------------------------------|------|
| task accepted                            | 202 Accepted |
| task found                               | 200 OK |
| malformed JSON, empty input, bad id      | 400 Bad Request |
| no task with this id                     | 404 Not Found |
| wrong method (e.g. `DELETE /tasks/1`)    | 405 Method Not Allowed |
| queue full (with `Retry-After: 1`)       | 503 Service Unavailable |
| server shutting down / pool not started  | 503 Service Unavailable |

Every error body is JSON: `{"error":"..."}`.

## How the HTTP API uses the worker pool

```
POST /tasks -> decode JSON -> svc.CreateTask (validate, store, Pending)
            -> svc.Submit (Queued, id into the channel, non-blocking)
            -> 202 with the snapshot
                           worker: <-queue -> ProcessTask -> Completed/Failed
GET /tasks/{id} -> svc.GetTaskByID (RLock, deep copy) -> 200
```

Handlers never call the processor. `Submit` uses `select` with `default`,
so a full queue gives 503 at once instead of blocking the request.
All shared state is behind the service's `RWMutex`, so concurrent requests
are safe (checked with `go test -race`).

## Cancellation and timeouts

```
baseCtx (Service, WithCancel)            canceled on forced shutdown
  └── taskCtx (worker, WithTimeout)      one per task, taskTimeout = 10 s
        └── Processor.Process(ctx, input) checks ctx.Done()
```

- **Per-task timeout:** each worker wraps the task in
  `context.WithTimeout(baseCtx, taskTimeout)`. A task that runs too long gets
  `context.DeadlineExceeded` and ends `Failed`, never `Completed`.
- **Cancellation:** canceling `baseCtx` cancels every running task at once
  (child contexts inherit cancellation). Tasks still in the queue then fail
  right away with `context.Canceled`.
- **The request context is NOT used for tasks.** `r.Context()` ends when the
  202 response is sent; tying the task to it would cancel accepted work.
  Tasks live under the service's own `baseCtx` instead.
- Cancellation is **cooperative**: a processor must check `ctx`.
  `TextAnalyzer` checks it before starting.

## Graceful shutdown

On Ctrl+C / SIGTERM (`signal.NotifyContext`), `main` creates **one**
15-second deadline and then:

1. `http.Server.Shutdown(ctx)`: stop accepting connections, finish in-flight
   requests. After this no handler can submit.
2. `svc.Shutdown(ctx)`: mark stopped and close the queue (under the lock
   `Submit` uses, so no send on a closed channel), then wait for workers.
   Accepted tasks are finished normally.
3. If the deadline passes first: cancel `baseCtx` (running tasks end
   `Failed`), still wait for workers to exit (no goroutine leak), log the
   timeout and exit with code 1.

`wg.Wait()` is not a channel, so a helper goroutine closes a `done` channel
after it returns; `Shutdown` then `select`s on `done` vs `ctx.Done()`.

## Result of a task

| Field         | Meaning                                               |
|---------------|-------------------------------------------------------|
| `Words`       | whitespace-separated words                            |
| `Runes`       | characters (runes, not bytes)                         |
| `Lines`       | lines (count of `\n` plus one)                        |
| `UniqueWords` | distinct words, case-insensitive                      |

## Project structure

```
cmd/sis/main.go          HTTP server, signal handling, graceful shutdown
internal/httpapi/
  handler.go             POST /tasks, GET /tasks/{id}, JSON, status codes
  handler_test.go        httptest tests of the API
internal/task/
  errors.go              sentinel errors
  task.go                Task, State, Result, transition rules, clone
  analyzer.go            Processor interface and TextAnalyzer
  service.go             Service: create/get/process, worker pool, Submit, Shutdown
  *_test.go              unit and concurrency tests
```

## Task lifecycle

```
Pending -> Queued -> Processing -> Completed
   ^         |            |
   +---------+            +-----> Failed
```

| From         | Allowed next        |
|--------------|---------------------|
| `Pending`    | `Queued`, `Processing` |
| `Queued`     | `Processing`, `Pending` |
| `Processing` | `Completed`, `Failed`  |
| `Completed`, `Failed` | none (final)  |

`Pending -> Processing` keeps the synchronous `ProcessTask` from CP1 working.
`Queued -> Pending` is the roll-back when the queue is full.

## Concurrency design

- **Queue:** a buffered `chan int` of task IDs. Its capacity bounds the
  backlog (backpressure). `Submit` never blocks: it uses `select` with
  `default` and returns `ErrQueueFull` when the queue is full, rolling the
  task back to `Pending`.
- **Workers:** `Start(workers, queueSize, taskTimeout)` launches goroutines that
  `range` over the queue. Each worker calls `ProcessTask`.
- **Synchronization:** one `sync.RWMutex` protects the task map and every
  task. Writers take `Lock`, readers take `RLock`.
- **No lock during processing:** `ProcessTask` has three phases - claim the
  task under the lock (`Pending/Queued -> Processing`), run the `Processor`
  with **no lock held** (so workers really overlap), then store the result
  under the lock. Because the state change happens under the lock, two
  workers can never process the same task.
- **Snapshots:** `CreateTask`, `GetTaskByID` and `ProcessTask` return deep
  copies (`clone`, including the `Result`), so callers never share memory
  with the workers.
- **Panic safety:** the `Processor` call is wrapped in `recover`. A panic
  becomes an error, the task is marked `Failed` with the message, and the
  worker keeps running.
- **Shutdown(ctx):** sets `stopped` and closes the queue under the same mutex
  that `Submit` uses (so nobody can send on a closed channel), then **releases
  the lock** and waits for all workers, bounded by `ctx` (see Graceful
  shutdown). It is idempotent. `Submit` after `Shutdown` returns
  `ErrStopped`; `Submit` before `Start` returns `ErrNotStarted`.

## Errors

Wrapped with `%w`; use `errors.Is`:

`ErrEmptyInput`, `ErrNotFound`, `ErrInvalidTransition`, `ErrQueueFull`,
`ErrStopped`, `ErrNotStarted`.

## Tests

```
gofmt -l .
go vet ./...
go test ./...
go test -race ./...
```

No test uses `time.Sleep` to synchronize: blocking fake processors signal
when they start, and `Shutdown` is used as the "all work finished" point.

| Requirement                         | Test |
|-------------------------------------|------|
| create through HTTP, status, JSON   | `TestCreateTask` |
| invalid input, malformed JSON       | `TestCreateTaskBadRequest` |
| retrieve existing task + result     | `TestCreateThenGetResult` |
| nonexistent task, bad id, 405       | `TestGetErrors` |
| HTTP is async through the pool      | `TestHandlerDoesNotWaitForProcessing`, `TestCreateThenGetResult` |
| concurrent HTTP requests            | `TestConcurrentRequests` (50 clients, `-race`) |
| full queue                          | `TestQueueFullHTTP`, `TestQueueFull` |
| cancellation                        | `TestProcessTaskCanceled`, `TestShutdownCancelsRunningTaskHTTP` |
| timeout                             | `TestTaskTimeout` |
| graceful shutdown, workers exit     | `TestShutdownDrainsQueue`, `TestShutdownTimeout`, `TestShutdownIsIdempotent` |
| submit after shutdown               | `TestSubmitAfterShutdownHTTP`, `TestSubmitBeforeStartAndAfterShutdown` |

Earlier checkpoints' tests still pass: transitions, analyzer cases (incl.
Cyrillic), snapshot semantics, workers overlapping, panic containment,
50 goroutines using the service at once.
