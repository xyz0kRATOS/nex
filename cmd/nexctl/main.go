// Command nexctl is the nex admin CLI. Token and user management arrive in M3.
package main

import (
	"fmt"
	"io"
	"os"

	"github.com/xyz0kRATOS/nex/internal/version"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && args[0] == "version" {
		fmt.Fprintf(stdout, "nexctl %s\n", version.Get())
		return 0
	}
	fmt.Fprintln(stderr, "usage: nexctl version\n\n(token and user commands arrive in milestone M3)")
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		return 0
	}
	return 2
}
