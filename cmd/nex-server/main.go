// Command nex-server is the nex observability server.
package main

import (
	"os"

	"github.com/xyz0kRATOS/nex/internal/cli"
	"github.com/xyz0kRATOS/nex/internal/server"
)

func main() {
	os.Exit(cli.Main(server.App, os.Args[1:], os.Stdout, os.Stderr))
}
