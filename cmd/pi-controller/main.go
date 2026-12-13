// Command pi-controller runs the control plane. It is the same code as
// `pi --role control-plane`, kept for existing installs.
package main

import (
	"fmt"
	"os"

	"github.com/dsyorkd/pi-controller/internal/cli/controller"
)

var (
	version = "dev"
	commit  = "unknown"
	date    = "unknown"
)

func main() {
	controller.SetBuildInfo(version, commit, date)
	if err := controller.Command().Execute(); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}
