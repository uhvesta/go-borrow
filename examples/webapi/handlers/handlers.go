// Package handlers implements Gorilla Mux HTTP handlers for the Task API
// under strict go-borrow policy enforcement (no raw pointers, no unsafe or
// reflect, and only schema-annotated imports).
package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/gorilla/mux"

	"github.com/uhvesta/go-borrow/examples/webapi/service"
	"github.com/uhvesta/go-borrow/own"
)

// Handler serves HTTP requests backed by a TaskService.
// Stored and passed by value to avoid raw pointers under strict policy.
type Handler struct {
	svc service.TaskService
	log *slog.Logger
}

type healthResponse struct {
	Status string `json:"status"`
}

type errorResponse struct {
	Error string `json:"error"`
}

// NewRouter constructs a Gorilla Mux router wired to all Task API endpoints.
func NewRouter(svc service.TaskService, logger *slog.Logger) *mux.Router {
	if logger == nil {
		logger = slog.Default()
	}
	h := Handler{
		svc: svc,
		log: logger,
	}

	r := mux.NewRouter()
	r.HandleFunc("/health", h.handleHealth).Methods(http.MethodGet)
	r.HandleFunc("/api/tasks", h.handleListTasks).Methods(http.MethodGet)
	r.HandleFunc("/api/tasks", h.handleCreateTask).Methods(http.MethodPost)
	r.HandleFunc("/api/tasks/{id}", h.handleGetTask).Methods(http.MethodGet)
	r.HandleFunc("/api/tasks/{id}", h.handleUpdateTask).Methods(http.MethodPut)
	r.HandleFunc("/api/tasks/{id}", h.handleDeleteTask).Methods(http.MethodDelete)
	return r
}

func (h Handler) handleHealth(w http.ResponseWriter, _ *http.Request) {
	h.writeJSON(w, http.StatusOK, healthResponse{Status: "ok"})
}

func (h Handler) handleListTasks(w http.ResponseWriter, r *http.Request) {
	tasksOwn, err := h.svc.List(r.Context())
	if err != nil {
		h.log.Error("failed to list tasks", "error", err)
		h.writeError(w, http.StatusInternalServerError, "failed to list tasks")
		return
	}

	tasks := tasksOwn.IntoInner()
	if tasks == nil {
		tasks = []service.Task{}
	}
	h.writeJSON(w, http.StatusOK, tasks)
}

func (h Handler) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	// Buggy without go-borrow (compile-time error[E008]):
	//   Omitting `defer r.Body.Close()` leaks the underlying HTTP connection
	//   body on every error return (enforced by strict_drops in .borrow/).
	defer r.Body.Close()

	body, err := io.ReadAll(r.Body)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "failed to read request body")
		return
	}

	input := own.New(service.CreateTaskInput{})
	// Buggy without go-borrow (compile-time error[E011] / [E013]):
	//   // Smuggling a raw pointer under strict policy (E013):
	//   var raw service.CreateTaskInput
	//   _ = json.Unmarshal(body, &raw) // taking raw address forbidden (E013)
	//   // Or leaking the scoped callback pointer out of own.WithMut (E011):
	//   var escaped *service.CreateTaskInput
	//   _ = own.WithMut(input.BorrowMut(), func(p *service.CreateTaskInput) error {
	//       escaped = p; return nil // raw pointer escapes borrow scope (E011)
	//   })
	if err := own.WithMut(input.BorrowMut(), func(p *service.CreateTaskInput) error {
		return json.Unmarshal(body, p)
	}); err != nil {
		input.Drop()
		h.writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON: %v", err))
		return
	}

	title := own.With(input.Borrow(), func(p *service.CreateTaskInput) string {
		return strings.TrimSpace(p.Title)
	})
	if title == "" {
		input.Drop()
		h.writeError(w, http.StatusBadRequest, "title is required")
		return
	}

	// Buggy without go-borrow (compile-time error[E001]):
	//   created, err := h.svc.Create(r.Context(), own.Move(input))
	//   h.log.Info("created", "title", input.Get().Title) // use-after-move (E001)
	created, err := h.svc.Create(r.Context(), own.Move(input))
	if err != nil {
		h.writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	task := created.IntoInner()
	h.log.Info("task created", "id", task.ID, "title", task.Title)
	h.writeJSON(w, http.StatusCreated, task)
}

func (h Handler) handleGetTask(w http.ResponseWriter, r *http.Request) {
	id, err := parseTaskID(mux.Vars(r)["id"])
	if err != nil {
		h.writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	taskOwn, err := h.svc.Get(r.Context(), id)
	if err != nil {
		if service.IsNotFound(err) {
			h.writeError(w, http.StatusNotFound, "task not found")
			return
		}
		h.log.Error("failed to get task", "id", id, "error", err)
		h.writeError(w, http.StatusInternalServerError, "failed to get task")
		return
	}

	h.writeJSON(w, http.StatusOK, taskOwn.IntoInner())
}

func (h Handler) handleUpdateTask(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()

	id, err := parseTaskID(mux.Vars(r)["id"])
	if err != nil {
		h.writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "failed to read request body")
		return
	}

	input := own.New(service.UpdateTaskInput{})
	if err := own.WithMut(input.BorrowMut(), func(p *service.UpdateTaskInput) error {
		return json.Unmarshal(body, p)
	}); err != nil {
		input.Drop()
		h.writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON: %v", err))
		return
	}

	title := own.With(input.Borrow(), func(p *service.UpdateTaskInput) string {
		return strings.TrimSpace(p.Title)
	})
	if title == "" {
		input.Drop()
		h.writeError(w, http.StatusBadRequest, "title is required")
		return
	}

	updated, err := h.svc.Update(r.Context(), id, own.Move(input))
	if err != nil {
		if service.IsNotFound(err) {
			h.writeError(w, http.StatusNotFound, "task not found")
			return
		}
		h.writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	task := updated.IntoInner()
	h.log.Info("task updated", "id", task.ID, "done", task.Done)
	h.writeJSON(w, http.StatusOK, task)
}

func (h Handler) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	id, err := parseTaskID(mux.Vars(r)["id"])
	if err != nil {
		h.writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if err := h.svc.Delete(r.Context(), id); err != nil {
		if service.IsNotFound(err) {
			h.writeError(w, http.StatusNotFound, "task not found")
			return
		}
		h.log.Error("failed to delete task", "id", id, "error", err)
		h.writeError(w, http.StatusInternalServerError, "failed to delete task")
		return
	}

	h.log.Info("task deleted", "id", id)
	w.WriteHeader(http.StatusNoContent)
}

func (h Handler) writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		h.log.Error("failed to marshal JSON response", "error", err)
		http.Error(w, "internal server error", http.StatusInternalServerError)
		return
	}

	buf := bytes.NewBuffer(nil)
	_, _ = buf.Write(data)
	_ = buf.WriteByte('\n')

	// Non-lexical lifetime (NLL): payload immutably borrows buf. Once w.Write
	// completes, payload is no longer live and buf.Reset() can mutably borrow buf.
	//
	// Buggy without go-borrow (compile-time error[E004]):
	//   payload := buf.Bytes()
	//   buf.Reset()              // mutates buf while payload still aliases it!
	//   _, _ = w.Write(payload)  // sends truncated/corrupted JSON to HTTP client
	payload := buf.Bytes()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if _, err := w.Write(payload); err != nil {
		h.log.Warn("failed to write response", "error", err)
	}
	buf.Reset()
}

func (h Handler) writeError(w http.ResponseWriter, status int, msg string) {
	h.writeJSON(w, status, errorResponse{Error: msg})
}

func parseTaskID(rawID string) (int64, error) {
	if strings.TrimSpace(rawID) == "" {
		return 0, fmt.Errorf("missing task id")
	}
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil || id <= 0 {
		return 0, fmt.Errorf("invalid task id %q", rawID)
	}
	return id, nil
}
