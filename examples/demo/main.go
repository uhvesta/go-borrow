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
	//
	// Buggy without go-borrow (compile-time error[E003] / [E004]):
	//   ref := store.Borrow()
	//   kvstore.Put(store.BorrowMut(), "status", "ready") // mutates while ref is still live!
	//   _ = kvstore.Count(ref)                            // reads stale/racy view through ref
	kvstore.Put(store.BorrowMut(), "status", "ready")

	var buf bytes.Buffer
	updated, _ := kvstore.Get(store.Borrow(), "status")
	fmt.Fprintf(&buf, "Updated record: %s=%s (v%d)", updated.Key, updated.Value, updated.Version)
	summary := buf.Bytes()
	fmt.Println(string(summary))
	// summary is no longer live after fmt.Println, so mutating buf is valid under NLL.
	//
	// Buggy without go-borrow (compile-time error[E004]):
	//   summary := buf.Bytes() // aliases buf's internal []byte backing array
	//   buf.Reset()            // overwrites/invalidates backing array while summary is live!
	//   fmt.Println(string(summary))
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
	//
	// Buggy without go-borrow (compile-time error[E001] / [E009]):
	//   snap := kvstore.IntoSnapshot(own.Move(reloaded))
	//   _ = kvstore.Count(reloaded.Borrow()) // use-after-move (E001)
	//   // Or spawning a goroutine capturing a stack borrow:
	//   ref := store.Borrow()
	//   go func() { _, _ = kvstore.Get(ref, "status") }() // goroutine borrow escape (E009)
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
			// Buggy without go-borrow (compile-time error[E004] / [E010]):
			//   workerSnap.Deref()["status"] = kvstore.Record{} // mutates shared map (E004)
			//   m := workerSnap.Deref(); m["k"] = ...           // shallow-copy alias (E010)
			svc := workerSnap.Deref()["service"]
			st := workerSnap.Deref()["status"]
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
	// Buggy without go-borrow (compile-time error[E008] / [E001]):
	//   // Forgetting defer conn.Release() leaks the leased connection if Exec fails (E008).
	//   // Calling conn.Query(...) after conn.Release() fails at runtime with ErrConnReleased (E001).
	defer conn.Release()

	if err := conn.Exec("SET service = 'billing'"); err != nil {
		return fmt.Errorf("exec 1: %w", err)
	}

	// Buffer borrows immutably from conn; read it before the next mutating Exec.
	//
	// Buggy without go-borrow (compile-time error[E004]):
	//   buffered := conn.Buffer()
	//   _ = conn.Exec("SET status = 'ready'") // reallocates/mutates conn's internal buffer
	//   fmt.Println(string(buffered))         // silently reads stale/corrupted bytes!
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
