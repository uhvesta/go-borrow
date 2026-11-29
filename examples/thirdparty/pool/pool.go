// Package pool simulates a typical third-party connection pool library written
// in plain idiomatic Go without importing any ownership-tracking package.
//
// Ownership, borrowing, and must-drop resource semantics for this package are
// declared externally in the companion pool.borrow.toml schema file.
//
// Buggy caller patterns that go-borrow catches via pool.borrow.toml without
// modifying this package:
//
//	// 1. Leaked connection on early return (error[E008]):
//	conn, err := p.Acquire()
//	if err != nil { return err }
//	if err := conn.Exec("..."); err != nil { return err } // forgot conn.Release()!
//	_ = conn.Release()
//
//	// 2. Use-after-release (error[E001]):
//	_ = conn.Release()
//	_, _ = conn.Query("SELECT 1") // runtime ErrConnReleased, caught statically as E001
//
//	// 3. Mutating Conn while holding an aliased Buffer() slice (error[E004]):
//	b := conn.Buffer()
//	_ = conn.Exec("more") // overwrites/reallocates b's backing array
//	_ = string(b)
package pool

import (
	"errors"
	"fmt"
	"strings"
	"sync"
)

var (
	// ErrPoolExhausted is returned when all connections in the pool are in use.
	ErrPoolExhausted = errors.New("pool: no available connections")
	// ErrConnReleased is returned when an operation is attempted on a released connection.
	ErrConnReleased = errors.New("pool: connection already released")
)

// Pool manages a bounded set of reusable database-like connections.
// Pool is safe for concurrent use by multiple goroutines.
type Pool struct {
	mu      sync.Mutex
	max     int
	inUse   int
	nextID  int
	history []string
}

// NewPool creates a new connection pool allowing at most max concurrent
// connections. If max <= 0, it defaults to 1.
func NewPool(max int) *Pool {
	if max <= 0 {
		max = 1
	}
	return &Pool{
		max: max,
	}
}

// Acquire checks out an exclusive connection from the pool.
// Callers must call Release on the returned Conn when finished.
func (p *Pool) Acquire() (*Conn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.inUse >= p.max {
		return nil, ErrPoolExhausted
	}
	p.inUse++
	p.nextID++
	return &Conn{
		pool: p,
		id:   p.nextID,
		buf:  make([]byte, 0, 64),
	}, nil
}

// Conn represents an exclusively leased connection from a Pool.
// A Conn must not be used after Release is called.
type Conn struct {
	pool     *Pool
	id       int
	released bool
	buf      []byte
}

// Query executes a read-only query using the connection and returns the
// formatted result string.
func (c *Conn) Query(q string) (string, error) {
	if c.released {
		return "", ErrConnReleased
	}
	c.pool.mu.Lock()
	count := len(c.pool.history)
	c.pool.mu.Unlock()

	return fmt.Sprintf("conn#%d result(%s): %d commands recorded", c.id, strings.TrimSpace(q), count), nil
}

// Exec runs a mutating command on the connection, recording it in the pool
// history and appending the command text to the connection's internal buffer.
func (c *Conn) Exec(cmd string) error {
	if c.released {
		return ErrConnReleased
	}
	c.pool.mu.Lock()
	c.pool.history = append(c.pool.history, cmd)
	c.pool.mu.Unlock()

	if len(c.buf) > 0 {
		c.buf = append(c.buf, ';', ' ')
	}
	c.buf = append(c.buf, cmd...)
	return nil
}

// Buffer returns a slice aliasing the connection's internal command buffer.
// Mutating the connection via Exec while holding the returned slice may
// overwrite or reallocate the underlying backing array.
func (c *Conn) Buffer() []byte {
	return c.buf
}

// Release returns the connection to its owning Pool.
// Calling Release consumes the connection; subsequent operations fail with
// ErrConnReleased.
func (c *Conn) Release() error {
	if c.released {
		return ErrConnReleased
	}
	c.released = true
	c.buf = nil

	c.pool.mu.Lock()
	if c.pool.inUse > 0 {
		c.pool.inUse--
	}
	c.pool.mu.Unlock()
	return nil
}
