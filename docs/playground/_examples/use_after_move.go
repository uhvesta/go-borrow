// E001: use after move.
//
// Handing a buffer to a worker transfers ownership. The worker may reuse or
// free it, so the caller must not touch it afterwards.
//
// Fix: log before sending, or pass submit a borrow (buf.Borrow()) and keep
// ownership.
package main

import (
	"fmt"

	"github.com/uhvesta/go-borrow/own"
)

type Request struct {
	ID   int
	Body []byte
}

var queue = make(chan Request, 16)

// submit takes ownership of the request.
func submit(req own.Own[Request]) {
	queue <- req.IntoInner()
}

func main() {
	req := own.New(Request{ID: 1, Body: []byte("hello")})
	submit(req)
	fmt.Println("submitted request", req.Get().ID)
}
