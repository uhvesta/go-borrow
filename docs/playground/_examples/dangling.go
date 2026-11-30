// E007: dangling borrow.
//
// The borrow points into `name`, which belongs to this function. Returning it
// would let the caller hold a reference to a value nobody owns.
//
// Fix: return the owner itself (own.Own[string]) instead of a borrow.
package main

import (
	"fmt"

	"github.com/uhvesta/go-borrow/own"
)

func greeting(user string) own.Ref[string] {
	name := own.New("hello, " + user)
	return name.Borrow()
}

func main() {
	fmt.Println(greeting("gopher").Deref())
}
