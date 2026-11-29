// Command demo demonstrates ownership, Non-Lexical Lifetimes (NLL), thread-safe
// shared snapshots, stdlib borrow checking, and retroactive third-party schemas
// in standard Go.
package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/uhvesta/go-borrow/examples/kvstore"
	"github.com/uhvesta/go-borrow/examples/thirdparty/pool"
	"github.com/uhvesta/go-borrow/own"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "demo failed: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	fmt.Println("=== 1. Non-Lexical Lifetimes (NLL) with kvstore & bytes.Buffer ===")
	store := kvstore.NewStore()
	kvstore.Put(store.BorrowMut(), "service", "billing")
	kvstore.Put(store.BorrowMut(), "status", "starting")

	// Take an immutable shared borrow and read through it.
	ref := store.Borrow()
	rec, ok := kvstore.Get(ref, "status")
	if ok {
		fmt.Printf("Initial record: %s=%s (v%d), total=%d\n", rec.Key, rec.Value, rec.Version, kvstore.Count(ref))
	}
	// Last use of ref was above; NLL ends the shared borrow here so a mutable
	// borrow is immediately valid in the same lexical scope.
	kvstore.Put(store.BorrowMut(), "status", "ready")

	var buf bytes.Buffer
	updated, _ := kvstore.Get(store.Borrow(), "status")
	fmt.Fprintf(&buf, "Updated record: %s=%s (v%d)", updated.Key, updated.Value, updated.Version)
	summary := buf.Bytes()
	fmt.Println(string(summary))
	// summary is no longer live after fmt.Println, so mutating buf is valid under NLL.
	buf.Reset()

	fmt.Println("\n=== 2. File Persistence (os.Create / os.Open with defer Close) ===")
	tmpDir, err := os.MkdirTemp("", "go-borrow-demo-*")
	if err != nil {
		return fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	storePath := filepath.Join(tmpDir, "store.json")
	if err := kvstore.SaveToFile(store.Borrow(), storePath); err != nil {
		return err
	}
	reloaded, err := kvstore.LoadFromFile(storePath)
	if err != nil {
		return err
	}
	fmt.Printf("Reloaded %d records from %s\n", kvstore.Count(reloaded.Borrow()), storePath)

	fmt.Println("\n=== 3. Ownership Move into Shared Snapshot Across Goroutines ===")
	// Explicitly transfer ownership of reloaded into IntoSnapshot; reloaded is
	// moved and cannot be accessed afterwards.
	var snap own.Shared[map[string]kvstore.Record] = kvstore.IntoSnapshot(own.Move(reloaded))
	readSnapshotConcurrently(snap, 3)

	fmt.Println("\n=== 4. Third-Party Pool with Retroactive pool.borrow.toml Schema ===")
	if err := runPoolDemo(); err != nil {
		return err
	}

	return nil
}

func readSnapshotConcurrently(snap own.Shared[map[string]kvstore.Record], workers int) {
	var wg sync.WaitGroup
	for id := 1; id <= workers; id++ {
		workerID := id
		workerSnap := snap.Clone()
		wg.Add(1)
		go func() {
			defer wg.Done()
			records := workerSnap.Deref()
			svc := records["service"]
			st := records["status"]
			fmt.Printf("  [worker %d] service=%s (v%d), status=%s (v%d)\n",
				workerID, svc.Value, svc.Version, st.Value, st.Version)
		}()
	}
	wg.Wait()
}

func runPoolDemo() error {
	p := pool.NewPool(2)

	conn, err := p.Acquire()
	if err != nil {
		return fmt.Errorf("acquire connection: %w", err)
	}
	defer conn.Release()

	if err := conn.Exec("SET service = 'billing'"); err != nil {
		return fmt.Errorf("exec 1: %w", err)
	}

	// Buffer borrows immutably from conn; read it before the next mutating Exec.
	buffered := conn.Buffer()
	fmt.Printf("Connection buffer after exec 1: %q\n", string(buffered))

	// Under NLL, buffered is no longer live, so mutating conn via Exec is safe.
	if err := conn.Exec("SET status = 'ready'"); err != nil {
		return fmt.Errorf("exec 2: %w", err)
	}

	res, err := conn.Query("SELECT status")
	if err != nil {
		return fmt.Errorf("query: %w", err)
	}
	fmt.Println("Query output:", res)
	return nil
}
