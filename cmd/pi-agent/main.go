// Command pi-agent runs the node agent. It is the same code as
// `pi --role client`, kept for existing installs.
package main

import (
	"fmt"
	"os"

	"github.com/dsyorkd/pi-controller/internal/cli/agentcmd"
)

var (
	version = "dev"
	commit  = "unknown"
	date    = "unknown"
)

func main() {
	agentcmd.SetBuildInfo(version, commit, date)
	if err := agentcmd.Command().Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
