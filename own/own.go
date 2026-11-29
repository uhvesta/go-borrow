// Package own provides lightweight generic ownership and borrowing primitives
// for expressing single-owner, shared-borrow, exclusive-mutable-borrow, and
// thread-safe immutable shared semantics in standard Go.
//
// All types in this package compile with standard `go build` and have minimal
// runtime overhead. Static borrow-checking tools can analyze calls to these
// constructors and methods to enforce ownership and aliasing invariants at
// compile time.
package own

import "sync"

// Own represents exclusive single ownership of a value of type T.
//
// An Own[T] value should have a single owner at any point in time. Ownership
// can be transferred via Move, consumed via IntoInner or Drop, or temporarily
// loaned via Borrow (immutable) and BorrowMut (exclusive mutable).
type Own[T any] struct {
	val T
}

// New wraps v in a newly owned Own[T] handle.
func New[T any](v T) Own[T] {
	return Own[T]{val: v}
}

// Borrow creates an immutable, shared borrow of the owned value.
// Multiple Ref[T] borrows may coexist as long as no Mut[T] borrow is active.
func (o *Own[T]) Borrow() Ref[T] {
	return Ref[T]{ptr: &o.val}
}

// BorrowMut creates an exclusive mutable borrow of the owned value.
// While a Mut[T] borrow is active, no other borrows or direct accesses to the
// owner should occur.
func (o *Own[T]) BorrowMut() Mut[T] {
	return Mut[T]{ptr: &o.val}
}

// Get returns a copy of the owned value.
// Intended for copyable values or non-mutably-borrowed read access.
func (o *Own[T]) Get() T {
	return o.val
}

// Set replaces the owned value with v.
// Requires exclusive access to the owner.
func (o *Own[T]) Set(v T) {
	o.val = v
}

// Replace swaps the owned value with v and returns the previous value.
// Requires exclusive access to the owner.
func (o *Own[T]) Replace(v T) T {
	old := o.val
	o.val = v
	return old
}

// IntoInner consumes the Own[T] handle, zeros the stored slot, and returns the
// inner value.
func (o *Own[T]) IntoInner() T {
	v := o.val
	var zero T
	o.val = zero
	return v
}

// Drop explicitly consumes and releases the owned value by resetting it to the
// zero value of T.
func (o *Own[T]) Drop() {
	var zero T
	o.val = zero
}

// Move explicitly transfers ownership of o to the caller.
// In static ownership analysis, the source binding is considered moved after
// calling Move.
func Move[T any](o Own[T]) Own[T] {
	return o
}

// Clone creates a new Own[T] by cloning the value referenced by r using fn.
// If fn is nil, T must be a copyable value type containing no reference fields
// (slices, maps, pointers, channels, functions, or interfaces); for reference-
// bearing types, pass an explicit deep-clone function so the new owner does not
// alias the borrowed storage.
func Clone[T any](r Ref[T], fn func(T) T) Own[T] {
	if fn == nil {
		return Own[T]{val: *r.ptr}
	}
	return Own[T]{val: fn(*r.ptr)}
}

// Ref represents an immutable, shared borrow of a value of type T.
// Multiple Ref[T] values may alias the same underlying data simultaneously.
type Ref[T any] struct {
	ptr *T
}

// Deref returns a copy of the borrowed value.
func (r Ref[T]) Deref() T {
	return *r.ptr
}

// Reborrow creates another immutable borrow referencing the same underlying
// value.
func (r Ref[T]) Reborrow() Ref[T] {
	return Ref[T]{ptr: r.ptr}
}

// BorrowField projects an immutable borrow of a struct to an immutable borrow
// of one of its fields using the projection function proj.
func BorrowField[T any, F any](r Ref[T], proj func(*T) *F) Ref[F] {
	return Ref[F]{ptr: proj(r.ptr)}
}

// BorrowSlice creates an immutable borrow of the subslice [low:high] from an
// immutable slice borrow. The resulting subslice capacity is capped at high to
// prevent capacity aliasing.
func BorrowSlice[T any](r Ref[[]T], low, high int) Ref[[]T] {
	sub := (*r.ptr)[low:high:high]
	return Ref[[]T]{ptr: &sub}
}

// With invokes fn with a read-only pointer to the borrowed value and returns
// its result. This allows inspecting non-copyable inner values (such as slices,
// maps, or structs with pointer fields) without shallow-copying the value or
// escaping a raw *T beyond the callback scope.
func With[T any, R any](r Ref[T], fn func(*T) R) R {
	return fn(r.ptr)
}

// Mut represents an exclusive mutable borrow of a value of type T.
// Only one Mut[T] borrow of a given value should be active at any time.
type Mut[T any] struct {
	ptr *T
}

// Deref returns a copy of the currently stored value.
func (m Mut[T]) Deref() T {
	return *m.ptr
}

// Set overwrites the borrowed value with v.
func (m Mut[T]) Set(v T) {
	*m.ptr = v
}

// Ptr returns a pointer to the borrowed value for in-place mutation (such as
// updating struct fields directly).
func (m Mut[T]) Ptr() *T {
	return m.ptr
}

// AsRef downgrades an exclusive mutable borrow to an immutable shared borrow.
func (m Mut[T]) AsRef() Ref[T] {
	return Ref[T]{ptr: m.ptr}
}

// ReborrowMut creates a nested exclusive mutable borrow referencing the same
// underlying value.
func (m Mut[T]) ReborrowMut() Mut[T] {
	return Mut[T]{ptr: m.ptr}
}

// BorrowFieldMut projects an exclusive mutable borrow of a struct to an
// exclusive mutable borrow of one of its fields using proj.
func BorrowFieldMut[T any, F any](m Mut[T], proj func(*T) *F) Mut[F] {
	return Mut[F]{ptr: proj(m.ptr)}
}

// WithMut invokes fn with exclusive mutable access to the borrowed value and
// returns its result. This allows mutating non-copyable inner values in place
// without escaping a raw *T beyond the callback scope.
func WithMut[T any, R any](m Mut[T], fn func(*T) R) R {
	return fn(m.ptr)
}

// WithMutDo invokes fn with exclusive mutable access to the borrowed value for
// in-place mutation without returning a value.
func WithMutDo[T any](m Mut[T], fn func(*T)) {
	fn(m.ptr)
}

// Shared represents a thread-safe, immutable shared handle to a value of type T.
// Because the underlying value is never mutated through Shared[T], handles can
// be freely cloned and read concurrently across goroutines.
type Shared[T any] struct {
	ptr *T
}

// NewShared allocates an immutable shared handle containing v.
func NewShared[T any](v T) Shared[T] {
	val := v
	return Shared[T]{ptr: &val}
}

// Clone returns a new Shared[T] handle pointing to the same immutable value.
func (s Shared[T]) Clone() Shared[T] {
	return Shared[T]{ptr: s.ptr}
}

// Deref returns a copy of the shared immutable value.
func (s Shared[T]) Deref() T {
	return *s.ptr
}

type mutexInner[T any] struct {
	mu  sync.Mutex
	val T
}

// Mutex represents a thread-safe, shared handle owning a mutable value of type
// T protected by a sync.Mutex (analogous to Rust's Arc<Mutex<T>>).
//
// Handles can be freely cloned and shared across goroutines; access to the
// underlying value is only permitted inside WithLock callbacks, where the
// scoped Mut[T] guard cannot escape past the unlock.
type Mutex[T any] struct {
	inner *mutexInner[T]
}

// NewMutex allocates a new Mutex[T] taking ownership of v.
func NewMutex[T any](v T) Mutex[T] {
	return Mutex[T]{inner: &mutexInner[T]{val: v}}
}

// Clone returns a new Mutex[T] handle sharing the same lock and protected value.
func (m Mutex[T]) Clone() Mutex[T] {
	return Mutex[T]{inner: m.inner}
}

// WithLock acquires the mutex, invokes fn with a scoped exclusive Mut[T] guard
// to the protected value, and releases the mutex before returning.
func (m Mutex[T]) WithLock(fn func(Mut[T])) {
	m.inner.mu.Lock()
	defer m.inner.mu.Unlock()
	fn(Mut[T]{ptr: &m.inner.val})
}

// WithLock acquires the mutex on m, invokes fn with a scoped exclusive Mut[T]
// guard, releases the mutex, and returns fn's result.
func WithLock[T any, R any](m Mutex[T], fn func(Mut[T]) R) R {
	m.inner.mu.Lock()
	defer m.inner.mu.Unlock()
	return fn(Mut[T]{ptr: &m.inner.val})
}

type rwMutexInner[T any] struct {
	mu  sync.RWMutex
	val T
}

// RWMutex represents a thread-safe, shared handle owning a mutable value of
// type T protected by a sync.RWMutex (analogous to Rust's Arc<RwLock<T>>).
//
// Multiple goroutines may concurrently read through WithRLock (receiving a
// scoped read-only Ref[T] guard), while writers acquire exclusive access
// through WithLock (receiving a scoped exclusive Mut[T] guard).
type RWMutex[T any] struct {
	inner *rwMutexInner[T]
}

// NewRWMutex allocates a new RWMutex[T] taking ownership of v.
func NewRWMutex[T any](v T) RWMutex[T] {
	return RWMutex[T]{inner: &rwMutexInner[T]{val: v}}
}

// Clone returns a new RWMutex[T] handle sharing the same lock and protected value.
func (rw RWMutex[T]) Clone() RWMutex[T] {
	return RWMutex[T]{inner: rw.inner}
}

// WithRLock acquires a shared read lock, invokes fn with a scoped read-only
// Ref[T] guard, and releases the read lock before returning.
func (rw RWMutex[T]) WithRLock(fn func(Ref[T])) {
	rw.inner.mu.RLock()
	defer rw.inner.mu.RUnlock()
	fn(Ref[T]{ptr: &rw.inner.val})
}

// WithLock acquires an exclusive write lock, invokes fn with a scoped
// exclusive Mut[T] guard, and releases the write lock before returning.
func (rw RWMutex[T]) WithLock(fn func(Mut[T])) {
	rw.inner.mu.Lock()
	defer rw.inner.mu.Unlock()
	fn(Mut[T]{ptr: &rw.inner.val})
}

// WithRLock acquires a shared read lock on rw, invokes fn with a scoped
// read-only Ref[T] guard, releases the lock, and returns fn's result.
func WithRLock[T any, R any](rw RWMutex[T], fn func(Ref[T]) R) R {
	rw.inner.mu.RLock()
	defer rw.inner.mu.RUnlock()
	return fn(Ref[T]{ptr: &rw.inner.val})
}

// WithRWLock acquires an exclusive write lock on rw, invokes fn with a scoped
// exclusive Mut[T] guard, releases the lock, and returns fn's result.
func WithRWLock[T any, R any](rw RWMutex[T], fn func(Mut[T]) R) R {
	rw.inner.mu.Lock()
	defer rw.inner.mu.Unlock()
	return fn(Mut[T]{ptr: &rw.inner.val})
}
