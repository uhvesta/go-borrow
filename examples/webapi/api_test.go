package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/uhvesta/go-borrow/examples/webapi/handlers"
	_ "github.com/uhvesta/go-borrow/examples/webapi/memdb"
	"github.com/uhvesta/go-borrow/examples/webapi/service"
	"github.com/uhvesta/go-borrow/own"
)

func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()

	dsn := fmt.Sprintf("tasks_%s", t.Name())
	db, err := sql.Open("memdb", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() {
		_ = db.Close()
	})

	cfg := own.NewShared(service.Config{MaxTitleLen: 120})
	svc, err := service.NewTaskService(db, cfg)
	if err != nil {
		t.Fatalf("NewTaskService: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	router := handlers.NewRouter(svc, logger)
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)
	return srv
}

func TestHealthEndpoint(t *testing.T) {
	srv := newTestServer(t)

	resp, err := srv.Client().Get(srv.URL + "/health")
	if err != nil {
		t.Fatalf("GET /health: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusOK)
	}

	var body map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if body["status"] != "ok" {
		t.Fatalf("status field = %q, want %q", body["status"], "ok")
	}
}

func TestTaskCRUDLifecycle(t *testing.T) {
	srv := newTestServer(t)
	client := srv.Client()

	// 1. POST /api/tasks
	createPayload := `{"title":"Write borrow checker docs"}`
	resp, err := client.Post(srv.URL+"/api/tasks", "application/json", bytes.NewBufferString(createPayload))
	if err != nil {
		t.Fatalf("POST /api/tasks: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /api/tasks status = %d, want %d", resp.StatusCode, http.StatusCreated)
	}

	var created service.Task
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatalf("decode created task: %v", err)
	}
	if created.ID <= 0 {
		t.Fatalf("created.ID = %d, want > 0", created.ID)
	}
	if created.Title != "Write borrow checker docs" {
		t.Fatalf("created.Title = %q, want %q", created.Title, "Write borrow checker docs")
	}
	if created.Done {
		t.Fatalf("created.Done = true, want false")
	}

	taskURL := fmt.Sprintf("%s/api/tasks/%d", srv.URL, created.ID)

	// 2. GET /api/tasks/{id}
	getResp, err := client.Get(taskURL)
	if err != nil {
		t.Fatalf("GET %s: %v", taskURL, err)
	}
	defer getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/tasks/{id} status = %d, want %d", getResp.StatusCode, http.StatusOK)
	}
	var fetched service.Task
	if err := json.NewDecoder(getResp.Body).Decode(&fetched); err != nil {
		t.Fatalf("decode fetched task: %v", err)
	}
	if fetched.ID != created.ID || fetched.Title != created.Title {
		t.Fatalf("fetched = %+v, want %+v", fetched, created)
	}

	// 3. GET /api/tasks
	listResp, err := client.Get(srv.URL + "/api/tasks")
	if err != nil {
		t.Fatalf("GET /api/tasks: %v", err)
	}
	defer listResp.Body.Close()
	if listResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/tasks status = %d, want %d", listResp.StatusCode, http.StatusOK)
	}
	var tasks []service.Task
	if err := json.NewDecoder(listResp.Body).Decode(&tasks); err != nil {
		t.Fatalf("decode task list: %v", err)
	}
	if len(tasks) != 1 || tasks[0].ID != created.ID {
		t.Fatalf("list = %+v, want 1 task with ID %d", tasks, created.ID)
	}

	// 4. PUT /api/tasks/{id}
	updateReq, err := http.NewRequest(http.MethodPut, taskURL, bytes.NewBufferString(`{"title":"Publish borrow checker docs","done":true}`))
	if err != nil {
		t.Fatalf("NewRequest PUT: %v", err)
	}
	updateReq.Header.Set("Content-Type", "application/json")
	updateResp, err := client.Do(updateReq)
	if err != nil {
		t.Fatalf("PUT %s: %v", taskURL, err)
	}
	defer updateResp.Body.Close()
	if updateResp.StatusCode != http.StatusOK {
		t.Fatalf("PUT /api/tasks/{id} status = %d, want %d", updateResp.StatusCode, http.StatusOK)
	}
	var updated service.Task
	if err := json.NewDecoder(updateResp.Body).Decode(&updated); err != nil {
		t.Fatalf("decode updated task: %v", err)
	}
	if updated.Title != "Publish borrow checker docs" || !updated.Done {
		t.Fatalf("updated = %+v, want title updated and done=true", updated)
	}

	// 5. DELETE /api/tasks/{id}
	delReq, err := http.NewRequest(http.MethodDelete, taskURL, nil)
	if err != nil {
		t.Fatalf("NewRequest DELETE: %v", err)
	}
	delResp, err := client.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE %s: %v", taskURL, err)
	}
	defer delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /api/tasks/{id} status = %d, want %d", delResp.StatusCode, http.StatusNoContent)
	}

	// 6. GET /api/tasks/{id} after delete -> 404
	missingResp, err := client.Get(taskURL)
	if err != nil {
		t.Fatalf("GET deleted task: %v", err)
	}
	defer missingResp.Body.Close()
	if missingResp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET deleted task status = %d, want %d", missingResp.StatusCode, http.StatusNotFound)
	}
}

func TestValidationAndErrorResponses(t *testing.T) {
	srv := newTestServer(t)
	client := srv.Client()

	cases := []struct {
		name       string
		method     string
		path       string
		body       string
		wantStatus int
	}{
		{
			name:       "empty title on create",
			method:     http.MethodPost,
			path:       "/api/tasks",
			body:       `{"title":"   "}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "malformed JSON on create",
			method:     http.MethodPost,
			path:       "/api/tasks",
			body:       `{"title":`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "bad ID on get",
			method:     http.MethodGet,
			path:       "/api/tasks/abc",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "not found on get",
			method:     http.MethodGet,
			path:       "/api/tasks/99999",
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "bad ID on update",
			method:     http.MethodPut,
			path:       "/api/tasks/not-a-number",
			body:       `{"title":"x","done":false}`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "malformed JSON on update",
			method:     http.MethodPut,
			path:       "/api/tasks/1",
			body:       `{bad json`,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "not found on update",
			method:     http.MethodPut,
			path:       "/api/tasks/99999",
			body:       `{"title":"Updated","done":true}`,
			wantStatus: http.StatusNotFound,
		},
		{
			name:       "bad ID on delete",
			method:     http.MethodDelete,
			path:       "/api/tasks/0",
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "not found on delete",
			method:     http.MethodDelete,
			path:       "/api/tasks/99999",
			wantStatus: http.StatusNotFound,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, srv.URL+tc.path, bytes.NewBufferString(tc.body))
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("Do: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != tc.wantStatus {
				b, _ := io.ReadAll(resp.Body)
				t.Fatalf("status = %d, want %d (body: %s)", resp.StatusCode, tc.wantStatus, string(b))
			}
		})
	}
}

func TestConcurrentRequests(t *testing.T) {
	srv := newTestServer(t)
	client := srv.Client()

	const workers = 12
	var wg sync.WaitGroup
	errs := make(chan error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()

			// Create a task
			payload := fmt.Sprintf(`{"title":"Concurrent task %d"}`, idx)
			resp, err := client.Post(srv.URL+"/api/tasks", "application/json", bytes.NewBufferString(payload))
			if err != nil {
				errs <- fmt.Errorf("worker %d POST: %w", idx, err)
				return
			}
			var task service.Task
			decodeErr := json.NewDecoder(resp.Body).Decode(&task)
			resp.Body.Close()
			if resp.StatusCode != http.StatusCreated {
				errs <- fmt.Errorf("worker %d POST status = %d", idx, resp.StatusCode)
				return
			}
			if decodeErr != nil {
				errs <- fmt.Errorf("worker %d decode POST: %w", idx, decodeErr)
				return
			}

			// List tasks concurrently
			listResp, err := client.Get(srv.URL + "/api/tasks")
			if err != nil {
				errs <- fmt.Errorf("worker %d GET list: %w", idx, err)
				return
			}
			_, _ = io.Copy(io.Discard, listResp.Body)
			listResp.Body.Close()
			if listResp.StatusCode != http.StatusOK {
				errs <- fmt.Errorf("worker %d GET list status = %d", idx, listResp.StatusCode)
				return
			}

			// Update the task
			taskURL := fmt.Sprintf("%s/api/tasks/%d", srv.URL, task.ID)
			putReq, err := http.NewRequest(http.MethodPut, taskURL, bytes.NewBufferString(fmt.Sprintf(`{"title":"Done task %d","done":true}`, idx)))
			if err != nil {
				errs <- fmt.Errorf("worker %d NewRequest PUT: %w", idx, err)
				return
			}
			putResp, err := client.Do(putReq)
			if err != nil {
				errs <- fmt.Errorf("worker %d PUT: %w", idx, err)
				return
			}
			_, _ = io.Copy(io.Discard, putResp.Body)
			putResp.Body.Close()
			if putResp.StatusCode != http.StatusOK {
				errs <- fmt.Errorf("worker %d PUT status = %d", idx, putResp.StatusCode)
				return
			}

			// Delete the task
			delReq, err := http.NewRequest(http.MethodDelete, taskURL, nil)
			if err != nil {
				errs <- fmt.Errorf("worker %d NewRequest DELETE: %w", idx, err)
				return
			}
			delResp, err := client.Do(delReq)
			if err != nil {
				errs <- fmt.Errorf("worker %d DELETE: %w", idx, err)
				return
			}
			delResp.Body.Close()
			if delResp.StatusCode != http.StatusNoContent {
				errs <- fmt.Errorf("worker %d DELETE status = %d", idx, delResp.StatusCode)
				return
			}
		}(i)
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		t.Error(err)
	}
}
