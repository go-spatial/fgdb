package fgdb

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
)

// fuzzSeedTables returns the .gdbtable and .gdbtablx contents of every
// table of the fixtures stored as directories, at most maxBytes each.
func fuzzSeedTables(t testing.TB, maxBytes int) [][2][]byte {
	var out [][2][]byte
	for _, p := range fixturePaths(t) {
		if strings.HasSuffix(p, ".zip") {
			continue
		}
		files, _ := filepath.Glob(filepath.Join(p, "*.gdbtable"))
		for _, f := range files {
			tb, err := os.ReadFile(f)
			if err != nil || len(tb) > maxBytes {
				continue
			}
			tx, _ := os.ReadFile(strings.TrimSuffix(f, ".gdbtable") + ".gdbtablx")
			if len(tx) > maxBytes {
				tx = nil
			}
			out = append(out, [2][]byte{tb, tx})
		}
	}
	return out
}

// exercise reads everything a caller can read from a table, with bounds
// so that a fuzzed row count does not make it run for long.
func exercise(tbl *Table) {
	n := 0
	for r, err := range tbl.Rows() {
		if err != nil || n > 2000 {
			break
		}
		n++
		if g := r.Geometry(tbl); g != nil {
			g.WKB(WKBOptions{})
			g.WKB(WKBOptions{Linearize: true})
			g.Envelope()
			g.ToMulti()
		}
	}
	if tbl.GeomField >= 0 {
		n = 0
		for _, err := range tbl.Query(Envelope{-1e9, -1e9, 1e9, 1e9}) {
			if err != nil || n > 2000 {
				break
			}
			n++
		}
	}
	tbl.Row(1)
	tbl.Row(tbl.MaxFID())
}

// FuzzTableOpen opens a table from fuzzed .gdbtable and .gdbtablx
// contents (an empty .gdbtablx means none, which makes the reader scan
// the .gdbtable for rows) and reads all of it.
func FuzzTableOpen(f *testing.F) {
	for _, s := range fuzzSeedTables(f, 1<<16) {
		f.Add(s[0], s[1])
	}
	f.Fuzz(func(t *testing.T, gdbtable, gdbtablx []byte) {
		m := fstest.MapFS{"a00000009.gdbtable": &fstest.MapFile{Data: gdbtable}}
		if len(gdbtablx) > 0 {
			m["a00000009.gdbtablx"] = &fstest.MapFile{Data: gdbtablx}
		}
		src := &source{fsys: m, dir: "."}
		defer src.close()
		tf, err := openTableFile(src, "a00000009")
		if err != nil {
			return
		}
		tbl, err := newTable(tf)
		if err != nil {
			return
		}
		exercise(tbl)
	})
}

var (
	fuzzTablesOnce sync.Once
	fuzzTables     []*Table
	fuzzDBs        []*DB
)

// rowFuzzTables opens a set of fixture tables covering every field type
// and geometry kind, kept open for the life of the test binary.
func rowFuzzTables(t testing.TB) []*Table {
	fuzzTablesOnce.Do(func() {
		for _, spec := range []struct{ fixture, table string }{
			{"filegdb/testopenfilegdb.gdb.zip", "point"},
			{"filegdb/testopenfilegdb.gdb.zip", "multipolygon"},
			{"filegdb/testopenfilegdb.gdb.zip", "multipatch"},
			{"filegdb/testopenfilegdb.gdb.zip", "multipolygonzm"},
			{"filegdb/testopenfilegdb.gdb.zip", "multipointzm"},
			{"filegdb/curves.gdb", "polygon"},
			{"filegdb/curves.gdb", "line"},
			{"filegdb/arcgis_pro_32_types.gdb", "date_types"},
			{"filegdb/arcgis_pro_32_types.gdb", "big_int"},
			{"filegdb/field_alias.gdb", "aliases"},
		} {
			db, err := Open(filepath.Join("testdata", filepath.FromSlash(spec.fixture)))
			if err != nil {
				continue
			}
			fuzzDBs = append(fuzzDBs, db)
			if tbl, err := db.Table(spec.table); err == nil {
				fuzzTables = append(fuzzTables, tbl)
			}
		}
	})
	if len(fuzzTables) == 0 {
		t.Fatal("no fuzz tables")
	}
	return fuzzTables
}

// FuzzRowDecode decodes a fuzzed row blob against the schema of one of a
// set of tables (chosen by the first byte), geometry included.
func FuzzRowDecode(f *testing.F) {
	tables := rowFuzzTables(f)
	for i, tbl := range tables {
		for iRow := int64(0); iRow < tbl.t.totalCount && iRow < 4; iRow++ {
			blob, err := tbl.t.readRowBlob(iRow)
			if err != nil || blob == nil {
				continue
			}
			f.Add(append([]byte{byte(i)}, blob...))
		}
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) == 0 {
			return
		}
		tbl := tables[int(data[0])%len(tables)]
		blob := data[1:]
		r, err := tbl.decodeRow(1, blob)
		if err == nil {
			if g := r.Geometry(tbl); g != nil {
				g.WKB(WKBOptions{})
				g.WKB(WKBOptions{Linearize: true})
				g.ToMulti()
			}
		}
		if g, ok, err := tbl.rawGeometry(blob); err == nil && ok && tbl.GeomField >= 0 {
			newBBoxFilter(Envelope{0, 0, 1, 1}, tbl.Fields[tbl.GeomField].Geom).intersects(g)
			tbl.dec.decode(g)
		}
	})
}
