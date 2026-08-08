//go:build !windows

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "UniHV Hyper-V Agent requires Windows Server with the Hyper-V role")
	os.Exit(1)
}
