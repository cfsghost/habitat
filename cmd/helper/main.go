// Command helper runs inside each Environment container as its main process.
// It is a placeholder until milestone 1a.4.
package main

import (
	"fmt"

	"github.com/cfsghost/habitat/internal/version"
)

func main() {
	fmt.Printf("habitat helper %s (commit %s)\n", version.Version, version.Commit)
}
