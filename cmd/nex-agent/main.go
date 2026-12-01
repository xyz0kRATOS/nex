// Command nex-agent is the nex telemetry agent.
package main

import (
	"os"

	"github.com/xyz0kRATOS/nex/internal/agent"
	"github.com/xyz0kRATOS/nex/internal/cli"
)

func main() {
	os.Exit(cli.Main(agent.App, os.Args[1:], os.Stdout, os.Stderr))
}
