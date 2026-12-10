package fgdb

import (
	"math/rand"
	"slices"
	"testing"
)

// TestCacheBoxesSameRows: with the box cache, every spatial query gives the
// rows it gives without, on every fixture table with a geometry column, with
// or without a .spx. Boxes include ones that only touch a feature's own
// bounding box at an edge, where the cache's rounding matters.
func TestCacheBoxesSameRows(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	var tables, queries int
	for _, p := range fixturePaths(t) {
		db, err := Open(p)
		if err != nil {
			continue
		}
		for _, ti := range db.AllTables() {
			tbl, err := db.Table(ti.Name)
			if err != nil || tbl.GeomField < 0 {
				continue
			}
			ext, ok := tbl.Extent()
			if !ok {
				continue
			}
			var envs []Envelope
			w, h := ext.MaxX-ext.MinX, ext.MaxY-ext.MinY
			envs = append(envs, ext, Envelope{ext.MinX - w, ext.MinY - h, ext.MaxX + w, ext.MaxY + h})
			for i := 0; i < 40; i++ {
				x0 := ext.MinX - 0.1*w + rng.Float64()*1.2*w
				y0 := ext.MinY - 0.1*h + rng.Float64()*1.2*h
				s := rng.Float64() * rng.Float64()
				envs = append(envs, Envelope{x0, y0, x0 + s*w, y0 + s*h})
			}
			// Boxes at the edges of some features' own boxes.
			n := 0
			for row, err := range tbl.Query(ext) {
				if err != nil || row.Geometry(tbl) == nil {
					continue
				}
				if e, ok := row.Geometry(tbl).Envelope(); ok {
					envs = append(envs, e,
						Envelope{e.MaxX, e.MaxY, e.MaxX + w, e.MaxY + h},
						Envelope{e.MinX - w, e.MinY - h, e.MinX, e.MinY})
				}
				if n++; n == 30 {
					break
				}
			}
			var without [][]int64
			for _, env := range envs {
				without = append(without, fids(t, tbl.Query(env)))
			}
			if err := tbl.CacheBoxes(); err != nil {
				t.Fatalf("%s %s: %v", p, ti.Name, err)
			}
			tables++
			for i, env := range envs {
				queries++
				if got := fids(t, tbl.Query(env)); !slices.Equal(got, without[i]) {
					t.Errorf("%s %s %v: %d rows with the cache, %d without", p, ti.Name, env, len(got), len(without[i]))
				}
			}
		}
		db.Close()
	}
	t.Logf("%d tables, %d queries", tables, queries)
	if tables == 0 {
		t.Error("no table with a geometry column")
	}
}
