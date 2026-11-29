// Command server runs the Task Web API HTTP server backed by the in-memory
// database/sql driver and strict borrow-checked Gorilla Mux handlers.
package main

import (
	"database/sql"
	"flag"
	"log/slog"
	"net/http"
	"os"

	"github.com/uhvesta/go-borrow/examples/webapi/handlers"
	_ "github.com/uhvesta/go-borrow/examples/webapi/memdb"
	"github.com/uhvesta/go-borrow/examples/webapi/service"
	"github.com/uhvesta/go-borrow/own"
)

func main() {
	addr := flag.String("addr", ":8080", "HTTP listen address")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	db, err := sql.Open("memdb", "tasks")
	if err != nil {
		logger.Error("failed to open database", "error", err)
		os.Exit(1)
	}
	// Buggy without go-borrow (compile-time error[E008]):
	//   Omitting `defer db.Close()` leaks the database pool on error exits
	//   (e.g. if NewTaskService fails below).
	defer db.Close()
	db.SetMaxOpenConns(1)

	// Buggy without go-borrow (data race / compile-time error[E013] in handlers):
	//   Passing a raw mutable `*service.Config` to concurrent HTTP handlers lets
	//   one handler mutate settings while another reads them; own.Shared[Config]
	//   enforces read-only sharing across goroutines.
	cfg := own.NewShared(service.Config{MaxTitleLen: 120})
	svc, err := service.NewTaskService(db, cfg)
	if err != nil {
		logger.Error("failed to initialize task service", "error", err)
		os.Exit(1)
	}

	router := handlers.NewRouter(svc, logger)
	logger.Info("starting task API server", "addr", *addr)
	if err := http.ListenAndServe(*addr, router); err != nil {
		logger.Error("server exited with error", "error", err)
		os.Exit(1)
	}
}
