// Command staticelf refuses any argument that is not a static linux/amd64
// executable, for checking a binary by hand.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/selamy-labs/software-factory-engine/tools/deploy"
)

func main() { os.Exit(run(os.Args[1:], os.Stderr)) }

// run checks every path and returns the exit code. No path is an error: a
// caller whose list came up empty has checked nothing.
func run(paths []string, stderr io.Writer) int {
	if len(paths) == 0 {
		fmt.Fprintln(stderr, "refuse: no binaries to check")
		return 1
	}
	for _, path := range paths {
		if err := check(path); err != nil {
			fmt.Fprintf(stderr, "refuse: %s: %v\n", path, err)
			return 1
		}
	}
	return 0
}

func check(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return deploy.CheckStaticExecutable(f)
}
