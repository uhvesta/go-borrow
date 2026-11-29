// Package kvstore implements a borrow-checked in-memory key-value store with
// JSON file persistence using own generics and Go standard library types.
package kvstore

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/uhvesta/go-borrow/own"
)

// Record represents a versioned entry stored in a Store.
type Record struct {
	Key     string `json:"key"`
	Value   string `json:"value"`
	Version int    `json:"version"`
}

// Store holds versioned key-value records. Access is governed through own.Own,
// own.Ref, own.Mut, and own.Shared handles.
type Store struct {
	data map[string]Record
}

// NewStore allocates an empty Store wrapped in an exclusive Own[Store] handle.
func NewStore() own.Own[Store] {
	return own.New(Store{
		data: make(map[string]Record),
	})
}

// Put inserts or updates key with val through an exclusive mutable borrow,
// incrementing the record's Version on each write.
//
// Buggy without go-borrow (compile-time error[E011] / [E001]):
//
//	var leaked *Store
//	own.WithMutDo(s, func(st *Store) { leaked = st }) // raw pointer escapes borrow scope (E011)
//	// Or aliasing a mutable borrow:
//	s2 := s
//	Put(s, "a", "1")  // use of moved exclusive Mut handle (E001)
//	Put(s2, "b", "2")
func Put(s own.Mut[Store], key, val string) {
	own.WithMutDo(s, func(st *Store) {
		if st.data == nil {
			st.data = make(map[string]Record)
		}
		nextVersion := 1
		if existing, ok := st.data[key]; ok {
			nextVersion = existing.Version + 1
		}
		st.data[key] = Record{
			Key:     key,
			Value:   val,
			Version: nextVersion,
		}
	})
}

// Get retrieves the Record for key through an immutable shared borrow.
func Get(s own.Ref[Store], key string) (Record, bool) {
	rec, ok := s.Deref().data[key]
	return rec, ok
}

// Count returns the number of records in the store through an immutable borrow.
func Count(s own.Ref[Store]) int {
	return len(s.Deref().data)
}

// SaveToFile persists the store's records as JSON to path.
// It uses os.Create with defer f.Close() and buffers the encoded payload in a
// bytes.Buffer while respecting Non-Lexical Lifetimes on buf.Bytes().
func SaveToFile(s own.Ref[Store], path string) error {
	encoded, err := json.Marshal(s.Deref().data)
	if err != nil {
		return fmt.Errorf("kvstore: marshal records: %w", err)
	}

	var buf bytes.Buffer
	if _, err := buf.Write(encoded); err != nil {
		return fmt.Errorf("kvstore: buffer write: %w", err)
	}
	if err := buf.WriteByte('\n'); err != nil {
		return fmt.Errorf("kvstore: buffer newline: %w", err)
	}

	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("kvstore: create %q: %w", path, err)
	}
	// Buggy without go-borrow (compile-time error[E008]):
	//   // Calling f.Close() only at the end of the function leaks the file
	//   // descriptor whenever f.Write returns an error (caught under -strict-drops).
	defer f.Close()

	// payload borrows immutably from buf; its last use is f.Write(payload),
	// after which NLL releases the borrow so buf.Reset() is safe.
	//
	// Buggy without go-borrow (compile-time error[E004]):
	//   payload := buf.Bytes()
	//   buf.Reset()              // mutates buf while payload aliases its backing slice!
	//   _, _ = f.Write(payload)  // writes corrupted/overwritten bytes to disk
	payload := buf.Bytes()
	if _, err := f.Write(payload); err != nil {
		return fmt.Errorf("kvstore: write %q: %w", path, err)
	}
	buf.Reset()

	return nil
}

// LoadFromFile reads a JSON-persisted store from path and returns a newly owned
// Own[Store] handle.
func LoadFromFile(path string) (own.Own[Store], error) {
	f, err := os.Open(path)
	if err != nil {
		return own.Own[Store]{}, fmt.Errorf("kvstore: open %q: %w", path, err)
	}
	defer f.Close()

	raw, err := io.ReadAll(f)
	if err != nil {
		return own.Own[Store]{}, fmt.Errorf("kvstore: read %q: %w", path, err)
	}

	data := make(map[string]Record)
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &data); err != nil {
			return own.Own[Store]{}, fmt.Errorf("kvstore: unmarshal %q: %w", path, err)
		}
	}

	return own.New(Store{data: data}), nil
}

// IntoSnapshot consumes ownership of s and returns a thread-safe immutable
// Shared handle containing a snapshot of all records.
//
// Buggy without go-borrow (compile-time error[E001]):
//
//	alias := snapshot
//	sh := own.NewShared(snapshot)
//	alias["evil"] = Record{} // mutates map behind supposedly immutable Shared handle (E001)
func IntoSnapshot(s own.Own[Store]) own.Shared[map[string]Record] {
	inner := s.IntoInner()
	snapshot := make(map[string]Record, len(inner.data))
	for k, v := range inner.data {
		snapshot[k] = v
	}
	return own.NewShared(snapshot)
}
