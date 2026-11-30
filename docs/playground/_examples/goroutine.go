// E009: goroutine borrow escape.
//
// The goroutine can outlive main's borrow of `stats`, and nothing orders its
// read against main's later write.
//
// Fix: share the value with own.NewShared and give the goroutine its own
// Clone(), or move ownership into the goroutine.
package main

import (
	"fmt"
	"sync"

	"github.com/uhvesta/go-borrow/own"
)

type Stats struct{ Hits int }

func main() {
	stats := own.New(Stats{})
	view := stats.Borrow()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		fmt.Println("hits:", view.Deref().Hits)
	}()
	wg.Wait()
}
