// Command relay stands in for every fake command of a test.
package main

import (
	"os"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

func main() { os.Exit(scripttest.Relay()) }
