// E008: must-drop leak (turn on "Strict drops").
//
// *os.File must be closed. The early return for an empty file skips the
// Close at the bottom, leaking the file descriptor.
//
// Fix: `defer f.Close()` right after the error check.
package main

import (
	"bufio"
	"fmt"
	"os"
)

func firstLine(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}

	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return "", fmt.Errorf("%s is empty", path)
	}
	line := sc.Text()
	f.Close()
	return line, nil
}

func main() {
	line, err := firstLine("go.mod")
	fmt.Println(line, err)
}
