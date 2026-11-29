package kvstore

import (
	"path/filepath"
	"sync"
	"testing"
)

func TestPutGetCountAndNLL(t *testing.T) {
	store := NewStore()

	Put(store.BorrowMut(), "alpha", "v1")
	Put(store.BorrowMut(), "beta", "v1")

	// Shared borrow used for reads; NLL ends the borrow after Count(ref).
	ref := store.Borrow()
	rec, ok := Get(ref, "alpha")
	if !ok {
		t.Fatalf("expected key %q to exist", "alpha")
	}
	if rec.Key != "alpha" || rec.Value != "v1" || rec.Version != 1 {
		t.Fatalf("unexpected record: %+v", rec)
	}
	if got := Count(ref); got != 2 {
		t.Fatalf("Count = %d, want 2", got)
	}

	// Mutable borrow immediately after the last use of ref (valid under NLL).
	Put(store.BorrowMut(), "alpha", "v2")

	updated, ok := Get(store.Borrow(), "alpha")
	if !ok {
		t.Fatalf("expected key %q after update", "alpha")
	}
	if updated.Value != "v2" || updated.Version != 2 {
		t.Fatalf("updated record = %+v, want Value=v2 Version=2", updated)
	}

	if _, ok := Get(store.Borrow(), "missing"); ok {
		t.Fatalf("expected missing key lookup to return ok=false")
	}
}

func TestSaveAndLoadFromFile(t *testing.T) {
	store := NewStore()
	Put(store.BorrowMut(), "host", "localhost")
	Put(store.BorrowMut(), "port", "8080")
	Put(store.BorrowMut(), "port", "9090")

	path := filepath.Join(t.TempDir(), "kvstore.json")
	if err := SaveToFile(store.Borrow(), path); err != nil {
		t.Fatalf("SaveToFile failed: %v", err)
	}

	loaded, err := LoadFromFile(path)
	if err != nil {
		t.Fatalf("LoadFromFile failed: %v", err)
	}

	if got := Count(loaded.Borrow()); got != 2 {
		t.Fatalf("loaded Count = %d, want 2", got)
	}

	host, ok := Get(loaded.Borrow(), "host")
	if !ok || host.Value != "localhost" || host.Version != 1 {
		t.Fatalf("loaded host = (%+v, %v), want Value=localhost Version=1", host, ok)
	}

	port, ok := Get(loaded.Borrow(), "port")
	if !ok || port.Value != "9090" || port.Version != 2 {
		t.Fatalf("loaded port = (%+v, %v), want Value=9090 Version=2", port, ok)
	}
}

func TestIntoSnapshotConcurrentReads(t *testing.T) {
	store := NewStore()
	Put(store.BorrowMut(), "env", "prod")
	Put(store.BorrowMut(), "region", "us-west")

	// Move ownership of store into an immutable Shared snapshot.
	snap := IntoSnapshot(store)

	const workers = 4
	var wg sync.WaitGroup
	errs := make(chan string, workers)

	for i := 0; i < workers; i++ {
		workerSnap := snap.Clone()
		wg.Add(1)
		go func() {
			defer wg.Done()
			records := workerSnap.Deref()
			if len(records) != 2 {
				errs <- "unexpected snapshot length"
				return
			}
			if records["env"].Value != "prod" {
				errs <- "unexpected env value"
				return
			}
			if records["region"].Value != "us-west" {
				errs <- "unexpected region value"
				return
			}
		}()
	}

	wg.Wait()
	close(errs)

	for msg := range errs {
		t.Fatal(msg)
	}
}
