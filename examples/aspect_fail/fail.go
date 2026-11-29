// Package aspectfail is a deliberately invalid Go package tagged `manual`
// used to verify that `go_borrow_aspect` rejects borrow violations at build time.
package aspectfail

import (
	"fmt"

	"github.com/uhvesta/go-borrow/own"
)

// BadUseAfterMove moves an owned value and then reads the moved binding.
func BadUseAfterMove() {
	x := own.New(42)
	y := own.Move(x)
	fmt.Println(x.Get(), y.Get())
}
