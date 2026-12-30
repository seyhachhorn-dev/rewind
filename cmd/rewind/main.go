// Command rewind captures, compares, and restores development workspace state.
package main

import (
	"os"

	"github.com/seyhachhorn-dev/rewind/internal/cli"
)

func main() {
	os.Exit(cli.Execute())
}
