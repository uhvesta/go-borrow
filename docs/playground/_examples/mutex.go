// A clean program: this one passes.
//
// own.Mutex hands out a mutable borrow only inside WithLock, so every write
// happens under the lock and there is no Unlock to forget. Each goroutine
// gets its own handle from Clone().
//
// Try sharing a plain own.Own[Counter] with the goroutines instead.
package main

import (
	"fmt"
	"sync"

	"github.com/uhvesta/go-borrow/own"
)

type Counter struct{ N int }

func main() {
	counter := own.NewMutex(Counter{})

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		c := counter.Clone()
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.WithLock(func(m own.Mut[Counter]) {
				m.Ptr().N++
			})
		}()
	}
	wg.Wait()

	total := own.WithLock(counter, func(m own.Mut[Counter]) int {
		return m.Ptr().N
	})
	fmt.Println("total:", total)
}
