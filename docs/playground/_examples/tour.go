// A quick tour: three bugs the Go compiler accepts and go-borrow rejects.
//
// Press Check (or Ctrl/Cmd+Enter) to see them, then try fixing each one.
package main

import (
	"fmt"
	"os"

	"github.com/uhvesta/go-borrow/own"
)

type Config struct{ Port int }

func main() {
	cfg := own.New(Config{Port: 8080})

	// 1. A shared borrow is still in use when we take a mutable one.
	r := cfg.Borrow()
	m := cfg.BorrowMut()
	m.Ptr().Port = 9090
	fmt.Println(r.Deref().Port)

	// 2. cfg is read after ownership moved to `moved`.
	moved := own.Move(cfg)
	fmt.Println(cfg.Get().Port, moved.Get().Port)

	// 3. The file is never closed (needs "Strict drops").
	f, err := os.Open("config.json")
	if err != nil {
		return
	}
	_ = f
}
