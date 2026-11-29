// Package service implements the borrow-checked task domain service backed by
// database/sql.
package service

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/uhvesta/go-borrow/own"
)

// NotFoundError is returned when a requested task ID does not exist.
type NotFoundError struct {
	ID int64
}

func (e NotFoundError) Error() string {
	return fmt.Sprintf("task %d not found", e.ID)
}

// IsNotFound reports whether err represents a missing task.
func IsNotFound(err error) bool {
	_, ok := err.(NotFoundError)
	return ok
}

// Config holds immutable runtime settings shared across service operations.
type Config struct {
	MaxTitleLen int
}

// Task represents a persisted task record.
type Task struct {
	ID        int64  `json:"id"`
	Title     string `json:"title"`
	Done      bool   `json:"done"`
	CreatedAt string `json:"created_at"`
}

// CreateTaskInput holds the fields required to create a new task.
type CreateTaskInput struct {
	Title string `json:"title"`
}

// UpdateTaskInput holds the fields required to update an existing task.
type UpdateTaskInput struct {
	Title string `json:"title"`
	Done  bool   `json:"done"`
}

// TaskService coordinates transactional CRUD operations on tasks.
// It is a value type holding schema-annotated *sql.DB and own.Shared[Config]
// handles so callers never need raw pointers to the service.
type TaskService struct {
	db  *sql.DB
	cfg own.Shared[Config]
}

// NewTaskService initializes the tasks table and returns a ready TaskService.
func NewTaskService(db *sql.DB, cfg own.Shared[Config]) (TaskService, error) {
	_, err := db.Exec(`CREATE TABLE IF NOT EXISTS tasks (
		id INTEGER PRIMARY KEY,
		title TEXT NOT NULL,
		done BOOLEAN NOT NULL,
		created_at TEXT NOT NULL
	)`)
	if err != nil {
		return TaskService{}, fmt.Errorf("create tasks table: %w", err)
	}
	return TaskService{
		db:  db,
		cfg: cfg,
	}, nil
}

// Create validates and inserts a new task inside a transaction, returning
// exclusive ownership of the created Task.
func (s TaskService) Create(ctx context.Context, in own.Own[CreateTaskInput]) (own.Own[Task], error) {
	// Buggy without go-borrow (compile-time error[E001]):
	//   input := in.IntoInner()
	//   _ = in.Get() // use of moved value "in" (E001)
	input := in.IntoInner()
	title, err := s.validateTitle(input.Title)
	if err != nil {
		return own.Own[Task]{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return own.Own[Task]{}, fmt.Errorf("begin create tx: %w", err)
	}
	// Buggy without go-borrow (compile-time error[E008]):
	//   Omitting `defer tx.Rollback()` leaks the open DB transaction and its
	//   connection lock whenever tx.ExecContext or res.LastInsertId fails.
	defer tx.Rollback()

	createdAt := time.Now().UTC().Format(time.RFC3339)
	res, err := tx.ExecContext(ctx, "INSERT INTO tasks (title, done, created_at) VALUES (?, ?, ?)", title, false, createdAt)
	if err != nil {
		return own.Own[Task]{}, fmt.Errorf("insert task: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return own.Own[Task]{}, fmt.Errorf("last insert id: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return own.Own[Task]{}, fmt.Errorf("commit create tx: %w", err)
	}

	return own.New(Task{
		ID:        id,
		Title:     title,
		Done:      false,
		CreatedAt: createdAt,
	}), nil
}

// List returns all tasks ordered by ID as an owned slice.
func (s TaskService) List(ctx context.Context) (own.Own[[]Task], error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id, title, done, created_at FROM tasks ORDER BY id")
	if err != nil {
		return own.Own[[]Task]{}, fmt.Errorf("query tasks: %w", err)
	}
	// Buggy without go-borrow (compile-time error[E008]):
	//   Omitting `defer rows.Close()` leaks the SQL cursor and pins a DB pool
	//   connection whenever rows.Scan returns an error mid-iteration.
	defer rows.Close()

	tasks := make([]Task, 0)
	for rows.Next() {
		var t Task
		if err := rows.Scan(&t.ID, &t.Title, &t.Done, &t.CreatedAt); err != nil {
			return own.Own[[]Task]{}, fmt.Errorf("scan task: %w", err)
		}
		tasks = append(tasks, t)
	}
	if err := rows.Err(); err != nil {
		return own.Own[[]Task]{}, fmt.Errorf("iterate tasks: %w", err)
	}

	return own.New(tasks), nil
}

// Get retrieves a single task by ID or returns NotFoundError.
func (s TaskService) Get(ctx context.Context, id int64) (own.Own[Task], error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id, title, done, created_at FROM tasks WHERE id = ?", id)
	if err != nil {
		return own.Own[Task]{}, fmt.Errorf("query task %d: %w", id, err)
	}
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return own.Own[Task]{}, fmt.Errorf("iterate task %d: %w", id, err)
		}
		return own.Own[Task]{}, NotFoundError{ID: id}
	}

	var t Task
	if err := rows.Scan(&t.ID, &t.Title, &t.Done, &t.CreatedAt); err != nil {
		return own.Own[Task]{}, fmt.Errorf("scan task %d: %w", id, err)
	}
	if err := rows.Err(); err != nil {
		return own.Own[Task]{}, fmt.Errorf("finish task %d: %w", id, err)
	}

	return own.New(t), nil
}

// Update modifies an existing task inside a transaction and returns the updated
// task, or NotFoundError if no task with the given ID exists.
func (s TaskService) Update(ctx context.Context, id int64, in own.Own[UpdateTaskInput]) (own.Own[Task], error) {
	input := in.IntoInner()
	title, err := s.validateTitle(input.Title)
	if err != nil {
		return own.Own[Task]{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return own.Own[Task]{}, fmt.Errorf("begin update tx: %w", err)
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, "UPDATE tasks SET title = ?, done = ? WHERE id = ?", title, input.Done, id)
	if err != nil {
		return own.Own[Task]{}, fmt.Errorf("update task %d: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return own.Own[Task]{}, fmt.Errorf("rows affected: %w", err)
	}
	if affected == 0 {
		return own.Own[Task]{}, NotFoundError{ID: id}
	}

	rows, err := tx.QueryContext(ctx, "SELECT id, title, done, created_at FROM tasks WHERE id = ?", id)
	if err != nil {
		return own.Own[Task]{}, fmt.Errorf("reload task %d: %w", id, err)
	}

	hasRow := rows.Next()
	var updated Task
	var scanErr error
	if hasRow {
		scanErr = rows.Scan(&updated.ID, &updated.Title, &updated.Done, &updated.CreatedAt)
	}
	rowsErr := rows.Err()
	// Buggy without go-borrow (compile-time error[E008] / [E001]):
	//   // Returning on scanErr before calling rows.Close() leaks rows (E008).
	//   // Calling rows.Next() or rows.Err() after rows.Close() is use-after-close (E001).
	if err := rows.Close(); err != nil {
		return own.Own[Task]{}, fmt.Errorf("close updated task rows %d: %w", id, err)
	}
	if scanErr != nil {
		return own.Own[Task]{}, fmt.Errorf("scan updated task %d: %w", id, scanErr)
	}
	if rowsErr != nil {
		return own.Own[Task]{}, fmt.Errorf("finish updated task %d: %w", id, rowsErr)
	}
	if !hasRow {
		return own.Own[Task]{}, NotFoundError{ID: id}
	}

	if err := tx.Commit(); err != nil {
		return own.Own[Task]{}, fmt.Errorf("commit update tx: %w", err)
	}

	return own.New(updated), nil
}

// Delete removes a task by ID inside a transaction, or returns NotFoundError if
// no task with that ID exists.
func (s TaskService) Delete(ctx context.Context, id int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete tx: %w", err)
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, "DELETE FROM tasks WHERE id = ?", id)
	if err != nil {
		return fmt.Errorf("delete task %d: %w", id, err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected: %w", err)
	}
	if affected == 0 {
		return NotFoundError{ID: id}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete tx: %w", err)
	}
	return nil
}

func (s TaskService) validateTitle(raw string) (string, error) {
	title := strings.TrimSpace(raw)
	if title == "" {
		return "", fmt.Errorf("title must not be empty")
	}
	maxLen := s.cfg.Deref().MaxTitleLen
	if maxLen > 0 && len(title) > maxLen {
		return "", fmt.Errorf("title exceeds maximum length of %d", maxLen)
	}
	return title, nil
}
