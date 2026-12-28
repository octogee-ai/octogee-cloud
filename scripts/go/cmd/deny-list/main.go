// Command deny-list refuses a tree that carries private identities or product wording.
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/denylist"
)

func main() {
	root := "."
	if len(os.Args) > 1 {
		root = os.Args[1]
	}
	root, err := filepath.Abs(root)
	if err != nil {
		fail(err)
	}
	files, hits, err := denylist.Scan(root)
	if err != nil {
		fail(err)
	}
	if len(hits) > 0 {
		fail(denylist.Refusal(hits))
	}
	fmt.Printf("deny list: clean across %d files in %s\n", files, root)
}

func fail(reason any) {
	fmt.Fprintln(os.Stderr, reason)
	os.Exit(1)
}
