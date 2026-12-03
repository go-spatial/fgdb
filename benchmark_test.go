package fgdb

import (
	"io/fs"
	"strings"
	"testing"
)

// The benchmarks read test_spatial_index (30000 polygons, the largest
// fixture) from memory, so that they measure decoding rather than zip
// inflation or the disk. They report rows/s.

func benchTable(b *testing.B, withSpx bool) *Table {
	b.Helper()
	m := zipFS(b, "filegdb/test_spatial_index.gdb.zip")
	if !withSpx {
		for name := range m {
			if strings.HasSuffix(name, ".spx") {
				delete(m, name)
			}
		}
	}
	sub, err := fs.Sub(m, "test_spatial_index.gdb")
	if err != nil {
		b.Fatal(err)
	}
	db, err := OpenFS(sub)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { db.Close() })
	tbl := mustTable(b, db, "test")
	if tbl.HasSpatialIndex() != withSpx {
		b.Fatalf("spatial index usable: %v", tbl.HasSpatialIndex())
	}
	return tbl
}

// BenchmarkFullScan reads every row with its attributes and decodes every
// geometry.
func BenchmarkFullScan(b *testing.B) {
	benchScan(b, false)
}

// BenchmarkFullScanWKB adds the ISO WKB encoding of every geometry.
func BenchmarkFullScanWKB(b *testing.B) {
	benchScan(b, true)
}

func benchScan(b *testing.B, wkb bool) {
	tbl := benchTable(b, true)
	b.ReportAllocs()
	b.ResetTimer()
	rows := 0
	for range b.N {
		for r, err := range tbl.Rows() {
			if err != nil {
				b.Fatal(err)
			}
			if g := r.Geometry(tbl); g != nil && wkb {
				_ = g.WKB(WKBOptions{})
			}
			rows++
		}
	}
	b.ReportMetric(float64(rows)/b.Elapsed().Seconds(), "rows/s")
}

// BenchmarkQuery runs a bounding box query through the .spx index, the box
// a tenth of the layer extent on each side, at the centre, and decodes the
// geometries it returns.
func BenchmarkQuery(b *testing.B) {
	benchQuery(b, true)
}

// BenchmarkQueryNoIndex runs the same query with the .spx removed: a scan
// with the per-row bounding box test.
func BenchmarkQueryNoIndex(b *testing.B) {
	benchQuery(b, false)
}

func benchQuery(b *testing.B, indexed bool) {
	tbl := benchTable(b, indexed)
	ext, ok := tbl.Extent()
	if !ok {
		b.Fatal("no extent")
	}
	cx, cy := (ext.MinX+ext.MaxX)/2, (ext.MinY+ext.MaxY)/2
	dx, dy := (ext.MaxX-ext.MinX)/20, (ext.MaxY-ext.MinY)/20
	env := Envelope{cx - dx, cy - dy, cx + dx, cy + dy}
	b.ReportAllocs()
	b.ResetTimer()
	rows := 0
	for range b.N {
		for r, err := range tbl.Query(env) {
			if err != nil {
				b.Fatal(err)
			}
			_ = r.Geometry(tbl)
			rows++
		}
	}
	b.ReportMetric(float64(rows)/b.Elapsed().Seconds(), "rows/s")
	b.ReportMetric(float64(rows)/float64(b.N), "rows/op")
}
