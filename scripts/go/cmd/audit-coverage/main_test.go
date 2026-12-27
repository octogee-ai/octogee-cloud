package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestDirectCoverage(t *testing.T) {
	root := t.TempDir()
	for file, contents := range map[string]string{
		"app/src/__tests__/a.spec.ts": `
      import("../reload.ts?t=" + Date.now());
      import "../same.ts"// adjacent line comment
      import {View} from "@/view?raw#dev";
      require("@shared/pkg");
      require("../ignored" + suffix);
      // import "../ignored";
      /* import "../hot"; */
    `,
		"app/src/same.ts": "", "app/src/same/index.ts": "", "app/src/reload.ts": "", "app/src/view.tsx": "", "shared/pkg/index.ts": "",
		"app/src/ignored.ts": "", "app/src/hot.ts": "a\nb", "app/src/cold.ts": "",
		"app/dist/out.ts": "", "app/node_modules/x.ts": "", "app/types.d.ts": "",
		"elsewhere/not-scoped.ts": "",
	} {
		name := filepath.Join(root, file)
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	unrelated := filepath.Join(root, "elsewhere")
	if err := os.Chmod(unrelated, 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(unrelated, 0700)
	got, err := audit(root, []string{"app/", "shared/"}, map[string]int{"app/src/same/index.ts": 3, "app/src/hot.ts": 2, "app/src/ignored.ts": 2, "app/src/view.tsx": 10})
	if err != nil {
		t.Fatal(err)
	}
	if got.sources != 8 || got.tests != 1 || got.cold != 1 || !slices.Equal(got.hot, []entry{{"app/src/same/index.ts", 3, 1}, {"app/src/hot.ts", 2, 2}, {"app/src/ignored.ts", 2, 1}}) {
		t.Fatalf("unexpected audit: %+v", got)
	}
}

func TestDirectoryAndAdjacentComments(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "pkg"), 0700); err != nil {
		t.Fatal(err)
	}
	for file, body := range map[string]string{"pkg.ts": "", "pkg/index.ts": "", "unused.ts": "", "x.spec.ts": `require("./pkg/");
 /* disabled */// import("./unused")`} {
		if err := os.WriteFile(filepath.Join(root, file), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := audit(root, nil, map[string]int{"pkg.ts": 3, "pkg/index.ts": 2, "unused.ts": 1})
	if err != nil || !slices.Equal(got.hot, []entry{{"pkg.ts", 3, 1}, {"unused.ts", 1, 1}}) {
		t.Fatalf("directory or comments: %+v %v", got, err)
	}
}
