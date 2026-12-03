package fgdb

import (
	"slices"
	"sync"
	"testing"
)

// TestConcurrentReaders reads one table from several goroutines at once
// (full scans, indexed and spatial queries, random access, and opening
// tables), comparing each result with a sequential run. Run with -race.
func TestConcurrentReaders(t *testing.T) {
	db := openFixture(t, "filegdb/test_spatial_index.gdb.zip")
	tbl := mustTable(t, db, "test")
	env := Envelope{450000, 4450000, 480000, 4480000}
	wantScan := fidsOf(t, tbl.Rows())
	wantQuery := fidsOf(t, tbl.Query(env))
	wantFind := fidsOf(t, tbl.Find("id", OpLT, 500))
	var wg sync.WaitGroup
	errs := make(chan string, 64)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			collect := func(seq func(func(*Row, error) bool)) []int64 {
				var out []int64
				for r, err := range seq {
					if err != nil {
						errs <- err.Error()
						return nil
					}
					out = append(out, r.FID)
				}
				return out
			}
			if _, err := db.Table("GDB_Items"); err != nil {
				errs <- err.Error()
			}
			switch g % 3 {
			case 0:
				if !slices.Equal(collect(tbl.Rows()), wantScan) {
					errs <- "scan differs"
				}
			case 1:
				if !slices.Equal(collect(tbl.Query(env)), wantQuery) {
					errs <- "query differs"
				}
			case 2:
				if !slices.Equal(collect(tbl.Find("id", OpLT, 500)), wantFind) {
					errs <- "find differs"
				}
			}
			for fid := int64(1 + g); fid < 30000; fid += 997 {
				if r, err := tbl.Row(fid); err != nil || r.FID != fid {
					errs <- "row differs"
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}
