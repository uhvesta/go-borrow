// A quick tour: three real bugs the Go compiler accepts and go-borrow rejects.
//
// Press Check (or Ctrl/Cmd+Enter) to see them, then try fixing each one.
package main

import (
	"fmt"
	"os"
	"sync"
)

type Counter struct{ Hits int }

func countHits() int {
	// 1. Data race: multiple goroutines increment Hits without a mutex.
	c := &Counter{}
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c.Hits++
		}()
	}
	wg.Wait()
	return c.Hits
}

func readSize(path string) (int64, error) {
	// 2. Double close: defer already owns closing f, so closing it again runs Close twice.
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	f.Close()
	return info.Size(), nil
}

func loadConfig(path string) error {
	// 3. Leaked file descriptor: f is never closed on return.
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	var buf [64]byte
	_, err = f.Read(buf[:])
	return err
}

func main() {
	fmt.Println("hits:", countHits())
	fmt.Println(readSize("config.json"))
	fmt.Println(loadConfig("config.json"))
}
