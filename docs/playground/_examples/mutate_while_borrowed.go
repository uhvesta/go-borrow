// E004: mutate while borrowed.
//
// `first` borrows a window of the list. Replacing the owner's value while
// that window is still in use would leave `first` viewing data the owner no
// longer holds: Go's classic slice-aliasing bug.
//
// Fix: finish reading `first` before calling Set.
package main

import (
	"fmt"

	"github.com/uhvesta/go-borrow/own"
)

func main() {
	items := own.New([]string{"a", "b", "c"})

	first := own.BorrowSlice(items.Borrow(), 0, 2)
	items.Set([]string{"x", "y"})
	fmt.Println(first.Deref())
}
