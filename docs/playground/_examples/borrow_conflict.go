// E003: borrow conflict.
//
// A config reload takes a mutable borrow while a reader still holds a shared
// one. Borrows are non-lexical: `view` stays live until its last use below.
//
// Fix: move the Println above the reload, so the shared borrow ends first.
package main

import (
	"fmt"

	"github.com/uhvesta/go-borrow/own"
)

type Settings struct {
	Addr    string
	Retries int
}

func reload(s own.Mut[Settings]) {
	s.Ptr().Retries = 5
}

func main() {
	settings := own.New(Settings{Addr: ":8080", Retries: 3})

	view := settings.Borrow()
	reload(settings.BorrowMut())
	fmt.Println("serving on", view.Deref().Addr)
}
