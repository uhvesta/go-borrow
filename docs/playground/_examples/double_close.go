// E002: double drop.
//
// The deferred Close already owns the job of closing f. Closing it again by
// hand runs Close twice.
//
// Fix: keep only one of the two Close calls.
package main

import (
	"fmt"
	"os"
)

func size(path string) (int64, error) {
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

func main() {
	n, err := size("go.mod")
	fmt.Println(n, err)
}
