package fgdb

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestOpenTableFilePath opens a geodatabase from the path of one of its
// table files written with the platform's separator (backslashes on
// Windows), which must be split with filepath, not path.
func TestOpenTableFilePath(t *testing.T) {
	p := filepath.Join("testdata", "filegdb", "Domains.gdb", "a00000001.gdbtable")
	if runtime.GOOS == "windows" && !strings.Contains(p, `\`) {
		t.Fatalf("%s: expected backslashes", p)
	}
	db, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if db.Domain("MedianType") == nil {
		t.Fatal("MedianType domain not read through a table file path")
	}
}
