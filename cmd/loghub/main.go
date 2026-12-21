// Command loghub onboards EC2 hosts and Python containers onto the LogHub telemetry pipeline.
package main

import (
	"os"

	"github.com/Nick-ui911/loghub-nick-cli/internal/cli"
)

// version is set at release time with -ldflags "-X main.version=v1.2.3".
var version = "dev"

func main() {
	os.Exit(cli.Execute(version))
}
