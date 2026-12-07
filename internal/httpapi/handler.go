// Package httpapi exposes the task Service over HTTP.
//
// Handlers never process tasks themselves: POST only creates a task and
// submits it to the worker pool, then returns 202 right away.
package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"sis/internal/task"
)

// maxBodyBytes limits the request body so one client cannot send gigabytes.
const maxBodyBytes = 1 << 20 // 1 MiB

type createRequest struct {
	Input string `json:"input"`
}

type resultResponse struct {
	Words       int `json:"words"`
	Runes       int `json:"runes"`
	Lines       int `json:"lines"`
	UniqueWords int `json:"unique_words"`
}

type taskResponse struct {
	ID     int             `json:"id"`
	Status string          `json:"status"`
	Result *resultResponse `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

type errorResponse struct {
	Error string `json:"error"`
}

type handler struct {
	svc *task.Service
}

// NewHandler returns the router with all endpoints.
// Method + path patterns ("POST /tasks") need Go 1.22+;
// a wrong method gets 405 from ServeMux automatically.
func NewHandler(svc *task.Service) http.Handler {
	h := &handler{svc: svc}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /tasks", h.createTask)
	mux.HandleFunc("GET /tasks/{id}", h.getTask)
	return mux
}

// createTask: decode -> validate/create -> submit to the pool -> 202.
func (h *handler) createTask(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)

	var req createRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "malformed JSON: " + err.Error()})
		return
	}

	t, err := h.svc.CreateTask(req.Input)
	if err != nil {
		if errors.Is(err, task.ErrEmptyInput) {
			writeJSON(w, http.StatusBadRequest, errorResponse{Error: err.Error()})
			return
		}
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: err.Error()})
		return
	}

	// Submit only puts the id into the queue (non-blocking) and returns.
	// We deliberately do NOT pass r.Context(): the request ends as soon as we
	// answer 202, and that must not cancel a task the pool already accepted.
	if err := h.svc.Submit(t.ID); err != nil {
		switch {
		case errors.Is(err, task.ErrQueueFull):
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusServiceUnavailable, errorResponse{Error: err.Error()})
		case errors.Is(err, task.ErrStopped), errors.Is(err, task.ErrNotStarted):
			writeJSON(w, http.StatusServiceUnavailable, errorResponse{Error: err.Error()})
		default:
			writeJSON(w, http.StatusInternalServerError, errorResponse{Error: err.Error()})
		}
		return
	}

	// Snapshot of the current state: usually Queued, maybe already Processing.
	snap, err := h.svc.GetTaskByID(t.ID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusAccepted, toResponse(snap))
}

// getTask: parse id -> look up -> 200, or 400 / 404.
func (h *handler) getTask(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, errorResponse{Error: "id must be an integer"})
		return
	}

	t, err := h.svc.GetTaskByID(id)
	if err != nil {
		if errors.Is(err, task.ErrNotFound) {
			writeJSON(w, http.StatusNotFound, errorResponse{Error: err.Error()})
			return
		}
		writeJSON(w, http.StatusInternalServerError, errorResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, toResponse(t))
}

// toResponse converts the domain Task into the JSON shape of the API.
func toResponse(t *task.Task) taskResponse {
	resp := taskResponse{ID: t.ID, Status: t.State.String(), Error: t.Err}
	if t.Result != nil {
		resp.Result = &resultResponse{
			Words:       t.Result.Words,
			Runes:       t.Result.Runes,
			Lines:       t.Result.Lines,
			UniqueWords: t.Result.UniqueWords,
		}
	}
	return resp
}

// writeJSON sets the header, the status code, then the body, in that order.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // the client may be gone; nothing useful to do on error
}
