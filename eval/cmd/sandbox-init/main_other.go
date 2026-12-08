//go:build !linux

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "sandbox-init: unsupported platform (linux only)")
	os.Exit(1)
}
