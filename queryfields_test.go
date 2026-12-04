package fgdb

import (
	"reflect"
	"testing"
)

// TestQueryFields checks that QueryFields yields the rows of Query with
// the geometry and the listed fields equal and every other value nil.
func TestQueryFields(t *testing.T) {
	db := openFixture(t, "filegdb/test_spatial_index.gdb.zip")
	tbl := mustTable(t, db, "test")
	ext, ok := tbl.Extent()
	if !ok {
		t.Fatal("no extent")
	}
	// the middle of the table's extent
	env := Envelope{
		MinX: ext.MinX + (ext.MaxX-ext.MinX)/4, MinY: ext.MinY + (ext.MaxY-ext.MinY)/4,
		MaxX: ext.MaxX - (ext.MaxX-ext.MinX)/4, MaxY: ext.MaxY - (ext.MaxY-ext.MinY)/4,
	}
	id := tbl.FieldIndex("id")
	if id < 0 {
		t.Fatal("no id field")
	}
	var all []*Row
	for r, err := range tbl.Query(env) {
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, r)
	}
	if len(all) == 0 {
		t.Fatal("the query matched nothing")
	}
	n := 0
	for r, err := range tbl.QueryFields(env, []int{id, -1, len(tbl.Fields)}) {
		if err != nil {
			t.Fatal(err)
		}
		if n >= len(all) {
			t.Fatalf("more rows than Query's %d", len(all))
		}
		want := all[n]
		n++
		if r.FID != want.FID {
			t.Fatalf("row %d: FID %d, want %d", n, r.FID, want.FID)
		}
		for i := range tbl.Fields {
			switch {
			case i == id || i == tbl.GeomField:
				if !reflect.DeepEqual(r.Values[i], want.Values[i]) {
					t.Fatalf("FID %d field %s: %v, want %v", r.FID, tbl.Fields[i].Name, r.Values[i], want.Values[i])
				}
			case r.Values[i] != nil:
				t.Fatalf("FID %d field %s: %v, want nil", r.FID, tbl.Fields[i].Name, r.Values[i])
			}
		}
	}
	if n != len(all) {
		t.Fatalf("%d rows, want %d", n, len(all))
	}
}
