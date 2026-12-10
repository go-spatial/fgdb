// Command goldengen writes the golden files the tests compare against. It
// runs GDAL's ogrinfo and ogr2ogr (which must be on PATH) on every
// geodatabase under testdata and records what OGR reports (see package
// gdalref).
//
// The tests themselves read only the golden files and do not need GDAL.
//
// Usage (from the module root, through go generate):
//
//	go run ./internal/goldengen -testdata testdata
//
// -fixture limits the run to one fixture (a path under testdata, such as
// writer/sample.gdb).
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"github.com/go-spatial/fgdb/internal/gdalref"
)

func main() {
	testdata := flag.String("testdata", "testdata", "testdata directory")
	only := flag.String("fixture", "", "only this fixture (path under testdata)")
	flag.Parse()
	version, err := gdalref.Version()
	if err != nil {
		fail("ogrinfo not found: %v", err)
	}
	fixtures, err := gdalref.Fixtures(*testdata)
	if err != nil {
		fail("%v", err)
	}
	outDir := filepath.Join(*testdata, "golden")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		fail("%v", err)
	}
	for _, fx := range fixtures {
		if *only != "" && fx != *only {
			continue
		}
		g, err := gdalref.Build(filepath.Join(*testdata, filepath.FromSlash(fx)), fx, version)
		if err != nil {
			fail("%s: %v", fx, err)
		}
		b, err := json.MarshalIndent(g, "", " ")
		if err != nil {
			fail("%v", err)
		}
		name := gdalref.GoldenName(fx)
		if err := os.WriteFile(filepath.Join(outDir, name), append(b, '\n'), 0o644); err != nil {
			fail("%v", err)
		}
		n := 0
		for _, l := range g.Layers {
			n += len(l.Features)
		}
		fmt.Printf("%s: %d layers, %d features\n", name, len(g.Layers), n)
	}
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "goldengen: "+format+"\n", args...)
	os.Exit(1)
}
