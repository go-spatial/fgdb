package fgdb

// Read tests ported from GDAL autotest/ogr/ogr_openfilegdb.py (MIT,
// Copyright (c) 2014, Even Rouault). Each TestOGROpenFileGDB* function
// carries the name of the Python test it ports. Tests that exercise
// writing, OGR SQL, raster, HTTP or the test_ogrsf utility are listed in
// TestOGROpenFileGDBSkipped with the reason.

import (
	"archive/zip"
	"encoding/csv"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// --- helpers ---------------------------------------------------------------

func mustTable(t testing.TB, db *DB, name string) *Table {
	t.Helper()
	tbl, err := db.Table(name)
	if err != nil {
		t.Fatalf("table %s: %v", name, err)
	}
	return tbl
}

func firstRow(t testing.TB, tbl *Table) *Row {
	t.Helper()
	for r, err := range tbl.Rows() {
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	t.Fatal("no row")
	return nil
}

func allRows(t testing.TB, tbl *Table) []*Row {
	t.Helper()
	var out []*Row
	for r, err := range tbl.Rows() {
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func value(t testing.TB, tbl *Table, r *Row, field string) any {
	t.Helper()
	i := tbl.FieldIndex(field)
	if i < 0 {
		t.Fatalf("no field %s", field)
	}
	return r.Values[i]
}

func field(t testing.TB, tbl *Table, name string) *Field {
	t.Helper()
	i := tbl.FieldIndex(name)
	if i < 0 {
		t.Fatalf("no field %s", name)
	}
	return tbl.Fields[i]
}

// zipFS loads a zip archive into a MapFS (through archive/zip), so tests
// can alter or drop files without touching the disk.
func zipFS(t testing.TB, p string) fstest.MapFS {
	t.Helper()
	zr, err := zip.OpenReader(filepath.Join("testdata", filepath.FromSlash(p)))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	m := fstest.MapFS{}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		m[f.Name] = &fstest.MapFile{Data: b, Mode: 0o644}
	}
	return m
}

// dirFS loads a directory into a MapFS.
func dirFS(t testing.TB, p string) fstest.MapFS {
	t.Helper()
	root := filepath.Join("testdata", filepath.FromSlash(p))
	m := fstest.MapFS{}
	err := filepath.WalkDir(root, func(fp string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(fp)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, fp)
		m[filepath.ToSlash(rel)] = &fstest.MapFile{Data: b, Mode: 0o644}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func cloneFS(m fstest.MapFS) fstest.MapFS {
	c := fstest.MapFS{}
	for k, v := range m {
		c[k] = &fstest.MapFile{Data: slices.Clone(v.Data), Mode: v.Mode}
	}
	return c
}

func fsKey(t testing.TB, m fstest.MapFS, base string) string {
	t.Helper()
	for k := range m {
		if filepath.Base(k) == base {
			return k
		}
	}
	t.Fatalf("no %s", base)
	return ""
}

func fidsOf(t testing.TB, seq func(func(*Row, error) bool)) []int64 {
	t.Helper()
	out := []int64{}
	for r, err := range seq {
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, r.FID)
	}
	return out
}

func compareGeomTol(got, want *Geometry, tol float64) string {
	saved := closeEnoughTol
	closeEnoughTol = tol
	defer func() { closeEnoughTol = saved }()
	return compareGeom(got, want, "")
}

// checkGeom compares a decoded geometry, promoted as OGR does, with WKT.
func checkGeom(t testing.TB, g *Geometry, wkt string, tol float64) {
	t.Helper()
	want, err := parseWKT(wkt)
	if err != nil {
		t.Fatalf("parse %q: %v", wkt, err)
	}
	if g == nil {
		t.Fatalf("no geometry, want %s", wkt)
	}
	if d := compareGeomTol(dropEmptyMembers(g.ToMulti()), want, tol); d != "" {
		t.Errorf("geometry: %s (want %.120s)", d, wkt)
	}
}

const ogrDate = "2006/01/02 15:04:05"

// --- test_ogr_openfilegdb_1 ------------------------------------------------

func TestOGROpenFileGDB1(t *testing.T) {
	type layer struct {
		name     string
		geomType string // OGR name with the promotion OGR applies
		wkt      string // "" for no geometry
	}
	layers := []layer{
		{"none", "", ""},
		{"point", "Point", "POINT (1 2)"},
		{"multipoint", "MultiPoint", "MULTIPOINT (1 2,3 4)"},
		{"linestring", "MultiLineString", "MULTILINESTRING ((1 2,3 4))"},
		{"multilinestring", "MultiLineString", "MULTILINESTRING ((1 2,3 4))"},
		{"multilinestring_multipart", "MultiLineString", "MULTILINESTRING ((1 2,3 4),(5 6,7 8))"},
		{"polygon", "MultiPolygon", "MULTIPOLYGON (((0 0,0 1,1 1,1 0,0 0)))"},
		{"multipolygon", "MultiPolygon", "MULTIPOLYGON (((0 0,0 1,1 1,1 0,0 0),(0.25 0.25,0.75 0.25,0.75 0.75,0.25 0.75,0.25 0.25)),((2 0,2 1,3 1,3 0,2 0)))"},
		{"point25D", "PointZ", "POINT Z (1 2 3)"},
		{"multipoint25D", "MultiPointZ", "MULTIPOINT Z (1 2 -10,3 4 -20)"},
		{"linestring25D", "MultiLineStringZ", "MULTILINESTRING Z ((1 2 -10,3 4 -20))"},
		{"multilinestring25D", "MultiLineStringZ", "MULTILINESTRING Z ((1 2 -10,3 4 -20))"},
		{"multilinestring25D_multipart", "MultiLineStringZ", "MULTILINESTRING Z ((1 2 -10,3 4 -20),(5 6 -30,7 8 -40))"},
		{"polygon25D", "MultiPolygonZ", "MULTIPOLYGON Z (((0 0 -10,0 1 -10,1 1 -10,1 0 -10,0 0 -10)))"},
		{"multipolygon25D", "MultiPolygonZ", "MULTIPOLYGON Z (((0 0 -10,0 1 -10,1 1 -10,1 0 -10,0 0 -10)))"},
		{"multipatch", "GeometryCollectionZ", "GEOMETRYCOLLECTION Z (TIN Z (((0.0 0.0 0,0.0 1.0 0,1.0 0.0 0,0.0 0.0 0)),((0.0 1.0 0,1.0 0.0 0,1.0 1.0 0,0.0 1.0 0))),TIN Z (((10.0 0.0 0,10.0 1.0 0,11.0 0.0 0,10.0 0.0 0)),((10.0 0.0 0,11.0 0.0 0,10.0 -1.0 0,10.0 0.0 0))),TIN Z (((5.0 0.0 0,5.0 1.0 0,6.0 0.0 0,5.0 0.0 0))),MULTIPOLYGON Z (((100.0 0.0 0,100.0 1.0 0,101.0 1.0 0,101.0 0.0 0,100.0 0.0 0),(100.25 0.25 0,100.75 0.25 0,100.75 0.75 0,100.75 0.25 0,100.25 0.25 0))))"},
		{"null_polygon", "MultiPolygon", "-"},
		{"empty_polygon", "MultiPolygon", "-"},
		{"empty_multipoint", "MultiPoint", "-"},
	}
	layersM := []layer{
		{"pointm", "PointM", "POINT M (1 2 3)"},
		{"pointzm", "PointZM", "POINT ZM (1 2 3 4)"},
		{"multipointm", "MultiPointM", "MULTIPOINT M ((1 2 3),(4 5 6))"},
		{"multipointzm", "MultiPointZM", "MULTIPOINT ZM ((1 2 3 4),(5 6 7 8))"},
		{"linestringm", "MultiLineStringM", "MULTILINESTRING M ((1 2 3,4 5 6))"},
		{"linestringzm", "MultiLineStringZM", "MULTILINESTRING ZM ((1 2 3 4,5 6 7 8))"},
		{"multilinestringm", "MultiLineStringM", "MULTILINESTRING M ((1 2 3,4 5 6))"},
		{"multilinestringzm", "MultiLineStringZM", "MULTILINESTRING ZM ((1 2 3 4,5 6 7 8))"},
		{"polygonm", "MultiPolygonM", "MULTIPOLYGON M (((0 0 1,0 1 2,1 1 3,1 0 4,0 0 1)))"},
		{"polygonzm", "MultiPolygonZM", "MULTIPOLYGON ZM (((0 0 1 -1,0 1 2 -2,1 1 3 -3,1 0 4 -4,0 0 1 -1)))"},
		{"multipolygonm", "MultiPolygonM", "MULTIPOLYGON M (((0 0 1,0 1 2,1 1 3,1 0 4,0 0 1)))"},
		{"multipolygonzm", "MultiPolygonZM", "MULTIPOLYGON ZM (((0 0 1 -1,0 1 2 -2,1 1 3 -3,1 0 4 -4,0 0 1 -1)))"},
		{"empty_polygonm", "MultiPolygonM", "-"},
	}
	type tcase struct {
		src       string
		version10 bool
	}
	tests := map[string]tcase{
		"v10":  {"filegdb/testopenfilegdb.gdb.zip", true},
		"v9.2": {"filegdb/testopenfilegdb92.gdb.zip", false},
		"v9.3": {"filegdb/testopenfilegdb93.gdb.zip", false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			db := openFixture(t, tc.src)
			if db.IsV9() == tc.version10 {
				t.Errorf("IsV9 = %v", db.IsV9())
			}
			for _, l := range layers {
				if !tc.version10 && strings.HasSuffix(l.name, "_multipart") {
					continue
				}
				tbl := mustTable(t, db, l.name)
				if got := ogrGeomTypeName(tbl); got != l.geomType {
					t.Errorf("%s: geometry type %q, want %q", l.name, got, l.geomType)
				}
				if l.geomType != "" && !tbl.GeomNullable {
					t.Errorf("%s: geometry not nullable", l.name)
				}
				if f := field(t, tbl, "str"); f.Width != 0 && f.Width < 65536 {
					t.Errorf("%s: str width %d", l.name, f.Width)
				}
				if f := field(t, tbl, "smallint"); f.Type != FieldInt16 {
					t.Errorf("%s: smallint is %v", l.name, f.Type)
				}
				if f := field(t, tbl, "float"); f.Type != FieldFloat32 {
					t.Errorf("%s: float is %v", l.name, f.Type)
				}
				if l.geomType != "" && (tbl.SRS == nil || tbl.SRS.Authority != "EPSG" || tbl.SRS.Code != 4326) {
					t.Errorf("%s: SRS %+v, want EPSG:4326", l.name, tbl.SRS)
				}
				r := firstRow(t, tbl)
				g := r.Geometry(tbl)
				switch l.wkt {
				case "":
				case "-":
					if g != nil && !g.IsEmpty() {
						t.Errorf("%s: geometry %v, want none or empty", l.name, g.Type)
					}
				default:
					checkGeom(t, g, l.wkt, 1e-9)
				}
				adate, _ := value(t, tbl, r, "adate").(time.Time)
				if value(t, tbl, r, "id") != int32(1) ||
					value(t, tbl, r, "smallint") != int16(-13) ||
					value(t, tbl, r, "int") != int32(123) ||
					value(t, tbl, r, "float") != float32(1.5) ||
					value(t, tbl, r, "real") != 4.56 ||
					adate.Format(ogrDate) != "2013/12/26 12:34:56" ||
					value(t, tbl, r, "guid") != "{12345678-9ABC-DEF0-1234-567890ABCDEF}" ||
					(tc.version10 && value(t, tbl, r, "xml") != "<foo></foo>") ||
					!slices.Equal(value(t, tbl, r, "binary").([]byte), []byte{0x00, 0xff, 0x7f}) ||
					!slices.Equal(value(t, tbl, r, "binary2").([]byte), []byte{0x12, 0x34, 0x56}) {
					t.Errorf("%s: values %v", l.name, r.Values)
				}
				if tc.version10 && tbl.Definition == "" {
					t.Errorf("%s: no layer definition (GetLayerDefinition)", l.name)
				}
			}
			if tc.version10 {
				if _, err := db.Table("foo"); !errors.Is(err, ErrNoTable) {
					t.Errorf("Table(foo): %v", err)
				}
				for _, l := range layersM {
					tbl := mustTable(t, db, l.name)
					if got := ogrGeomTypeName(tbl); got != l.geomType {
						t.Errorf("%s: geometry type %q, want %q", l.name, got, l.geomType)
					}
					g := firstRow(t, tbl).Geometry(tbl)
					if l.wkt == "-" {
						if g != nil && !g.IsEmpty() {
							t.Errorf("%s: geometry %v, want empty", l.name, g.Type)
						}
						continue
					}
					checkGeom(t, g, l.wkt, 1e-9)
				}
			}
		})
	}
}

// --- test_ogr_openfilegdb_3 ------------------------------------------------

func TestOGROpenFileGDB3(t *testing.T) {
	// GDAL opens a single .gdbtable as a one layer dataset; this package
	// opens the geodatabase the file belongs to. The table and the system
	// tables are reachable either way.
	m := zipFS(t, "filegdb/testopenfilegdb.gdb.zip")
	dir := filepath.Dir(fsKey(t, m, "a00000009.gdbtable"))
	sub, err := fs.Sub(m, dir)
	if err != nil {
		t.Fatal(err)
	}
	db, err := OpenFS(sub)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var name string
	for _, ti := range db.AllTables() {
		if ti.FileName == "a00000009" {
			name = ti.Name
		}
	}
	if name != "none" {
		t.Errorf("a00000009 is %q, want none", name)
	}
	tbl := mustTable(t, db, "GDB_SystemCatalog")
	if v := value(t, tbl, firstRow(t, tbl), "Name"); v != "GDB_SystemCatalog" {
		t.Errorf("first Name %v", v)
	}
}

// --- test_ogr_openfilegdb_4 ------------------------------------------------

// pred is one comparison of an OGR SQL where clause.
type pred struct {
	field string
	op    Op
	v     any
	not   bool // NOT(...), or <> and IS NULL
}

// where evaluates an OR of ANDs of predicates with Find, returning the
// FIDs, and whether every predicate could use an attribute index.
func where(t testing.TB, tbl *Table, or [][]pred) ([]int64, int) {
	t.Helper()
	all := fidsOf(t, tbl.Rows())
	set := map[int64]bool{}
	used, total := 0, 0
	for _, and := range or {
		cur := map[int64]bool{}
		for _, f := range all {
			cur[f] = true
		}
		for _, p := range and {
			total++
			if _, err := tbl.IndexLookup(p.field, p.op, p.v); err == nil {
				used++
			} else if !errors.Is(err, ErrNoIndex) {
				t.Fatal(err)
			}
			got := map[int64]bool{}
			for _, f := range fidsOf(t, tbl.Find(p.field, p.op, p.v)) {
				got[f] = true
			}
			for f := range cur {
				if got[f] == p.not {
					delete(cur, f)
				}
			}
		}
		for f := range cur {
			set[f] = true
		}
	}
	out := []int64{}
	for f := range set {
		out = append(out, f)
	}
	slices.Sort(out)
	use := 0
	if used == total && total > 0 {
		use = 2
	} else if used > 0 {
		use = 1
	}
	return out, use
}

func p(field string, op Op, v any) []pred { return []pred{{field: field, op: op, v: v}} }
func notp(field string, op Op, v any) []pred {
	return []pred{{field: field, op: op, v: v, not: true}}
}

func TestOGROpenFileGDB4(t *testing.T) {
	db := openFixture(t, "filegdb/testopenfilegdb.gdb.zip")
	adate := time.Date(2013, 12, 26, 12, 34, 56, 0, time.UTC)
	guid := "{12345678-9ABC-DEF0-1234-567890ABCDEF}"
	all := []int64{1, 2, 3, 4, 5}
	none := []int64{}
	type tcase struct {
		where [][]pred
		fids  []int64
		use   int // GetLayerAttrIndexUse: 2 full, 1 partial (strings are post filtered), 0 none
	}
	// The Python where clauses, as OR-of-AND predicate lists. Clauses
	// whose expected index use relies on OGR SQL planning (fid, xml,
	// expressions) keep their row expectations only (use -1).
	tests := map[string]tcase{
		"id = 1":                              {[][]pred{p("id", OpEQ, 1)}, []int64{1}, 2},
		"id = 5":                              {[][]pred{p("id", OpEQ, 5)}, []int64{5}, 2},
		"id = 0":                              {[][]pred{p("id", OpEQ, 0)}, none, 2},
		"id = 6":                              {[][]pred{p("id", OpEQ, 6)}, none, 2},
		"id <= 1":                             {[][]pred{p("id", OpLE, 1)}, []int64{1}, 2},
		"id >= 5":                             {[][]pred{p("id", OpGE, 5)}, []int64{5}, 2},
		"id < 1":                              {[][]pred{p("id", OpLT, 1)}, none, 2},
		"id >= 1":                             {[][]pred{p("id", OpGE, 1)}, all, 2},
		"id > 0":                              {[][]pred{p("id", OpGT, 0)}, all, 2},
		"id <= 5":                             {[][]pred{p("id", OpLE, 5)}, all, 2},
		"id < 6":                              {[][]pred{p("id", OpLT, 6)}, all, 2},
		"id <> 0":                             {[][]pred{notp("id", OpEQ, 0)}, all, 2},
		"id IS NOT NULL":                      {[][]pred{p("id", OpNotNull, nil)}, all, 2},
		"id IS NULL":                          {[][]pred{notp("id", OpNotNull, nil)}, none, 2},
		"nullint IS NOT NULL":                 {[][]pred{p("nullint", OpNotNull, nil)}, none, 2},
		"nullint IS NULL":                     {[][]pred{notp("nullint", OpNotNull, nil)}, all, 2},
		"str = 'foo_e'":                       {[][]pred{p("str", OpEQ, "foo_e")}, none, 2},
		"str = 'foo_é'":                       {[][]pred{p("str", OpEQ, "foo_é")}, all, 2},
		"str <= 'foo_é'":                      {[][]pred{p("str", OpLE, "foo_é")}, all, 0},
		"str >= 'foo_é'":                      {[][]pred{p("str", OpGE, "foo_é")}, all, 2},
		"str <> 'foo_é'":                      {[][]pred{notp("str", OpEQ, "foo_é")}, none, 2},
		"str < 'foo_é'":                       {[][]pred{p("str", OpLT, "foo_é")}, none, 0},
		"str > 'foo_é'":                       {[][]pred{p("str", OpGT, "foo_é")}, none, 0},
		"smallint = -13":                      {[][]pred{p("smallint", OpEQ, -13)}, all, 2},
		"smallint <= -13":                     {[][]pred{p("smallint", OpLE, -13)}, all, 2},
		"smallint >= -13":                     {[][]pred{p("smallint", OpGE, -13)}, all, 2},
		"smallint < -13":                      {[][]pred{p("smallint", OpLT, -13)}, none, 2},
		"smallint > -13":                      {[][]pred{p("smallint", OpGT, -13)}, none, 2},
		"int = 123":                           {[][]pred{p("int", OpEQ, 123)}, all, 2},
		"int <= 123":                          {[][]pred{p("int", OpLE, 123)}, all, 2},
		"int >= 123":                          {[][]pred{p("int", OpGE, 123)}, all, 2},
		"int < 123":                           {[][]pred{p("int", OpLT, 123)}, none, 2},
		"int > 123":                           {[][]pred{p("int", OpGT, 123)}, none, 2},
		"float = 1.5":                         {[][]pred{p("float", OpEQ, 1.5)}, all, 2},
		"float <= 1.5":                        {[][]pred{p("float", OpLE, 1.5)}, all, 2},
		"float >= 1.5":                        {[][]pred{p("float", OpGE, 1.5)}, all, 2},
		"float < 1.5":                         {[][]pred{p("float", OpLT, 1.5)}, none, 2},
		"float > 1.5":                         {[][]pred{p("float", OpGT, 1.5)}, none, 2},
		"real = 4.56":                         {[][]pred{p("real", OpEQ, 4.56)}, all, 2},
		"real <= 4.56":                        {[][]pred{p("real", OpLE, 4.56)}, all, 2},
		"real >= 4.56":                        {[][]pred{p("real", OpGE, 4.56)}, all, 2},
		"real < 4.56":                         {[][]pred{p("real", OpLT, 4.56)}, none, 2},
		"real > 4.56":                         {[][]pred{p("real", OpGT, 4.56)}, none, 2},
		"adate = '2013/12/26 12:34:56'":       {[][]pred{p("adate", OpEQ, adate)}, all, 2},
		"adate <= '2013/12/26 12:34:56'":      {[][]pred{p("adate", OpLE, adate)}, all, 2},
		"adate >= '2013/12/26 12:34:56'":      {[][]pred{p("adate", OpGE, adate)}, all, 2},
		"adate < '2013/12/26 12:34:56'":       {[][]pred{p("adate", OpLT, adate)}, none, 2},
		"adate > '2013/12/26 12:34:56'":       {[][]pred{p("adate", OpGT, adate)}, none, 2},
		"guid = '{12345678-...}'":             {[][]pred{p("guid", OpEQ, guid)}, all, 2},
		"guid <= '{12345678-...}'":            {[][]pred{p("guid", OpLE, guid)}, all, 2},
		"guid >= '{12345678-...}'":            {[][]pred{p("guid", OpGE, guid)}, all, 2},
		"guid < '{12345678-...}'":             {[][]pred{p("guid", OpLT, guid)}, none, 2},
		"guid > '{12345678-...}'":             {[][]pred{p("guid", OpGT, guid)}, none, 2},
		"guid = '{'":                          {[][]pred{p("guid", OpEQ, "{")}, none, 2},
		"guid > '{'":                          {[][]pred{p("guid", OpGT, "{")}, all, 2},
		"NOT(id = 1)":                         {[][]pred{notp("id", OpEQ, 1)}, []int64{2, 3, 4, 5}, 2},
		"id = 1 OR id = -1":                   {[][]pred{p("id", OpEQ, 1), p("id", OpEQ, -1)}, []int64{1}, 2},
		"id = -1 OR id = 1":                   {[][]pred{p("id", OpEQ, -1), p("id", OpEQ, 1)}, []int64{1}, 2},
		"id = 1 OR id = 1":                    {[][]pred{p("id", OpEQ, 1), p("id", OpEQ, 1)}, []int64{1}, 2},
		"id = 1 OR id = 2":                    {[][]pred{p("id", OpEQ, 1), p("id", OpEQ, 2)}, []int64{1, 2}, 2},
		"id < 3 OR id > 3":                    {[][]pred{p("id", OpLT, 3), p("id", OpGT, 3)}, []int64{1, 2, 4, 5}, 2},
		"id > 3 OR id < 3":                    {[][]pred{p("id", OpGT, 3), p("id", OpLT, 3)}, []int64{1, 2, 4, 5}, 2},
		"id <= 3 OR id >= 4":                  {[][]pred{p("id", OpLE, 3), p("id", OpGE, 4)}, all, 2},
		"id >= 4 OR id <= 3":                  {[][]pred{p("id", OpGE, 4), p("id", OpLE, 3)}, all, 2},
		"id < 3 OR id >= 3":                   {[][]pred{p("id", OpLT, 3), p("id", OpGE, 3)}, all, 2},
		"id <= 3 OR id >= 3":                  {[][]pred{p("id", OpLE, 3), p("id", OpGE, 3)}, all, 2},
		"id <= 5 OR id >= 1":                  {[][]pred{p("id", OpLE, 5), p("id", OpGE, 1)}, all, 2},
		"id <= 1.5 OR id >= 2":                {[][]pred{p("id", OpLE, 1.5), p("id", OpGE, 2)}, all, -1},
		"id IS NULL OR id IS NOT NULL":        {[][]pred{notp("id", OpNotNull, nil), p("id", OpNotNull, nil)}, all, 2},
		"float < 1.5 OR float > 1.5":          {[][]pred{p("float", OpLT, 1.5), p("float", OpGT, 1.5)}, none, 2},
		"float <= 1.5 OR float >= 1.5":        {[][]pred{p("float", OpLE, 1.5), p("float", OpGE, 1.5)}, all, 2},
		"float < 1.5 OR float > 2":            {[][]pred{p("float", OpLT, 1.5), p("float", OpGT, 2)}, none, 2},
		"float < 1 OR float > 2.5":            {[][]pred{p("float", OpLT, 1), p("float", OpGT, 2.5)}, none, 2},
		"str < 'foo_é' OR str > 'z'":          {[][]pred{p("str", OpLT, "foo_é"), p("str", OpGT, "z")}, none, 0},
		"adate < ... OR adate > '2014/01/01'": {[][]pred{p("adate", OpLT, adate), p("adate", OpGT, time.Date(2014, 1, 1, 0, 0, 0, 0, time.UTC))}, none, 2},
		"id = 1 AND id = -1":                  {[][]pred{{{field: "id", op: OpEQ, v: 1}, {field: "id", op: OpEQ, v: -1}}}, none, 2},
		"id = 1 AND id = 1":                   {[][]pred{{{field: "id", op: OpEQ, v: 1}, {field: "id", op: OpEQ, v: 1}}}, []int64{1}, 2},
		"id = 1 AND id = 2":                   {[][]pred{{{field: "id", op: OpEQ, v: 1}, {field: "id", op: OpEQ, v: 2}}}, none, 2},
		"id <= 5 AND id >= 1":                 {[][]pred{{{field: "id", op: OpLE, v: 5}, {field: "id", op: OpGE, v: 1}}}, all, 2},
		"id <= 3 AND id >= 3":                 {[][]pred{{{field: "id", op: OpLE, v: 3}, {field: "id", op: OpGE, v: 3}}}, []int64{3}, 2},
		"id = 1 AND float = 1.5":              {[][]pred{{{field: "id", op: OpEQ, v: 1}, {field: "float", op: OpEQ, v: 1.5}}}, []int64{1}, 2},
		"id BETWEEN 1 AND 5":                  {[][]pred{{{field: "id", op: OpGE, v: 1}, {field: "id", op: OpLE, v: 5}}}, all, 2},
		"id IN (1)":                           {[][]pred{p("id", OpEQ, 1)}, []int64{1}, 2},
		"id IN (5,4,3,2,1)":                   {[][]pred{p("id", OpEQ, 5), p("id", OpEQ, 4), p("id", OpEQ, 3), p("id", OpEQ, 2), p("id", OpEQ, 1)}, all, 2},
		"fid = 1":                             {[][]pred{p("OBJECTID", OpEQ, 1)}, []int64{1}, 0},
		"fid IS NOT NULL":                     {[][]pred{p("OBJECTID", OpNotNull, nil)}, all, 0},
		"xml <> ''":                           {[][]pred{notp("xml", OpEQ, "")}, all, 0},
		"id = 1 AND xml <> ''":                {[][]pred{{{field: "id", op: OpEQ, v: 1}, {field: "xml", op: OpEQ, v: "", not: true}}}, []int64{1}, 1},
		"id = 1 OR xml <> ''":                 {[][]pred{p("id", OpEQ, 1), notp("xml", OpEQ, "")}, all, 1},
	}
	tbl := mustTable(t, db, "point")
	for name, tc := range tests {
		t.Run("point/"+name, func(t *testing.T) {
			got, use := where(t, tbl, tc.where)
			if !slices.Equal(got, tc.fids) {
				t.Errorf("fids %v, want %v", got, tc.fids)
			}
			want := tc.use
			if want == 2 && strings.HasPrefix(name, "str ") {
				want = 2 // a string index answers, Find post filters
			}
			if tc.use >= 0 && use != want {
				t.Errorf("index use %d, want %d", use, want)
			}
		})
	}

	tbl = mustTable(t, db, "none")
	noneTests := map[string]tcase{
		"id = 1":                       {[][]pred{p("id", OpEQ, 1)}, []int64{1}, 2},
		"id IS NULL":                   {[][]pred{notp("id", OpNotNull, nil)}, []int64{6}, 2},
		"id IS NOT NULL":               {[][]pred{p("id", OpNotNull, nil)}, all, 2},
		"id IS NULL OR id IS NOT NULL": {[][]pred{notp("id", OpNotNull, nil), p("id", OpNotNull, nil)}, []int64{1, 2, 3, 4, 5, 6}, 2},
		"id = 1 OR id IS NULL":         {[][]pred{p("id", OpEQ, 1), notp("id", OpNotNull, nil)}, []int64{1, 6}, 2},
	}
	for name, tc := range noneTests {
		t.Run("none/"+name, func(t *testing.T) {
			got, use := where(t, tbl, tc.where)
			if !slices.Equal(got, tc.fids) {
				t.Errorf("fids %v, want %v", got, tc.fids)
			}
			if use != tc.use {
				t.Errorf("index use %d, want %d", use, tc.use)
			}
		})
	}

	tbl = mustTable(t, db, "big_layer")
	type bigcase struct {
		op    Op
		v     float64
		count int
		start int64 // 0: not checked
	}
	bigTests := map[string]bigcase{
		"real = 0":  {OpEQ, 0, 86, 1},
		"real = 1":  {OpEQ, 1, 85, 2},
		"real = 2":  {OpEQ, 2, 85, 3},
		"real = 3":  {OpEQ, 3, 85, 4},
		"real >= 0": {OpGE, 0, 86 + 3*85, 0},
		"real < 4":  {OpLT, 4, 86 + 3*85, 0},
		"real < 0":  {OpLT, 0, 0, 0},
	}
	for name, tc := range bigTests {
		t.Run("big_layer/"+name, func(t *testing.T) {
			got := fidsOf(t, tbl.Find("real", tc.op, tc.v))
			if len(got) != tc.count {
				t.Fatalf("%d rows, want %d", len(got), tc.count)
			}
			if tc.start != 0 {
				for i, f := range got {
					if f != int64(i)*4+tc.start {
						t.Fatalf("row %d is FID %d", i, f)
					}
				}
			}
			if _, err := tbl.IndexLookup("real", tc.op, tc.v); err != nil {
				t.Errorf("index not used: %v", err)
			}
		})
	}
	t.Run("big_layer/real > 1 AND real < 2", func(t *testing.T) {
		got, _ := where(t, tbl, [][]pred{{{field: "real", op: OpGT, v: 1}, {field: "real", op: OpLT, v: 2}}})
		if len(got) != 0 {
			t.Errorf("%d rows", len(got))
		}
	})
}

// --- test_ogr_openfilegdb_str_indexed_truncated ----------------------------

func TestOGROpenFileGDBStrIndexedTruncated(t *testing.T) {
	db := openFixture(t, "filegdb/test_str_indexed_truncated.gdb")
	tbl := mustTable(t, db, "test")
	const used, notUsed = 1, 0
	type tcase struct {
		where [][]pred
		fids  []int64
		use   int
	}
	tests := map[string]tcase{
		"str = 'a'":              {[][]pred{p("str", OpEQ, "a")}, []int64{1}, used},
		"str = 'aa'":             {[][]pred{p("str", OpEQ, "aa")}, []int64{2}, used},
		"str != 'aa'":            {[][]pred{notp("str", OpEQ, "aa")}, []int64{1, 3}, used},
		"str = 'aaa'":            {[][]pred{p("str", OpEQ, "aaa")}, []int64{3}, used},
		"str >= 'aaa'":           {[][]pred{p("str", OpGE, "aaa")}, []int64{3}, used},
		"str > 'aaa'":            {[][]pred{p("str", OpGT, "aaa")}, []int64{}, notUsed},
		"str > 'aa_'":            {[][]pred{p("str", OpGT, "aa_")}, []int64{3}, notUsed},
		"str <= 'aab'":           {[][]pred{p("str", OpLE, "aab")}, []int64{1, 2, 3}, notUsed},
		"str = 'aaa '":           {[][]pred{p("str", OpEQ, "aaa ")}, []int64{}, used},
		"str <= 'aaa '":          {[][]pred{p("str", OpLE, "aaa ")}, []int64{1, 2, 3}, notUsed},
		"str <= 'aaaX'":          {[][]pred{p("str", OpLE, "aaaX")}, []int64{1, 2, 3}, notUsed},
		"str >= 'aaa '":          {[][]pred{p("str", OpGE, "aaa ")}, []int64{}, used},
		"str = 'aaaX'":           {[][]pred{p("str", OpEQ, "aaaX")}, []int64{}, used},
		"str = 'aaaXX'":          {[][]pred{p("str", OpEQ, "aaaXX")}, []int64{}, used},
		"str = 'aaa  '":          {[][]pred{p("str", OpEQ, "aaa  ")}, []int64{}, used},
		"str IN ('a', 'b')":      {[][]pred{p("str", OpEQ, "a"), p("str", OpEQ, "b")}, []int64{1}, used},
		"str IN ('aaa')":         {[][]pred{p("str", OpEQ, "aaa")}, []int64{3}, used},
		"str IN ('aaa', 'aaa ')": {[][]pred{p("str", OpEQ, "aaa"), p("str", OpEQ, "aaa ")}, []int64{3}, used},
		"str IN ('aaa ')":        {[][]pred{p("str", OpEQ, "aaa ")}, []int64{}, used},
		"str IN ('aaaX')":        {[][]pred{p("str", OpEQ, "aaaX")}, []int64{}, used},
		"str ILIKE 'a'":          {[][]pred{p("str", OpILike, "a")}, []int64{1}, notUsed},
		"str ILIKE 'aaa  '":      {[][]pred{p("str", OpILike, "aaa  ")}, []int64{}, notUsed},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, use := where(t, tbl, tc.where)
			if !slices.Equal(got, tc.fids) {
				t.Errorf("fids %v, want %v", got, tc.fids)
			}
			if (use > 0) != (tc.use > 0) {
				t.Errorf("index use %d, want %d", use, tc.use)
			}
		})
	}
	// "str ILIKE 'a%'": LIKE patterns are not supported (no SQL).
}

// --- test_ogr_openfilegdb_ilike --------------------------------------------

func TestOGROpenFileGDBIlike(t *testing.T) {
	db, err := Open(filepath.Join("testdata", "filegdb", "Domains.gdb", "a00000001.gdbtable"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tbl := mustTable(t, db, "GDB_SystemCatalog")
	tests := map[string]struct {
		op    Op
		v     string
		count int
	}{
		"Name = 'Roads'":      {OpEQ, "Roads", 1},
		"Name ILIKE 'Roads'":  {OpILike, "Roads", 1},
		"Name ILIKE 'roads'":  {OpILike, "roads", 1},
		"Name = 'Roadsx'":     {OpEQ, "Roadsx", 0},
		"Name ILIKE 'Roadsx'": {OpILike, "Roadsx", 0},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if got := fidsOf(t, tbl.Find("Name", tc.op, tc.v)); len(got) != tc.count {
				t.Errorf("%d rows, want %d", len(got), tc.count)
			}
		})
	}
}

// --- test_ogr_openfilegdb_5 ------------------------------------------------

func TestOGROpenFileGDB5(t *testing.T) {
	// An unzipped dataset: the archive is unpacked in memory and opened
	// through OpenFS.
	db, err := OpenFS(zipFS(t, "filegdb/testopenfilegdb.gdb.zip"))
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
}

// --- test_ogr_openfilegdb_8 ------------------------------------------------

func TestOGROpenFileGDB8(t *testing.T) {
	m := zipFS(t, "filegdb/testopenfilegdb.gdb.zip")
	counts := func(m fstest.MapFS) map[string]int64 {
		db, err := OpenFS(m)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		out := map[string]int64{}
		for _, ti := range db.Tables() {
			out[ti.Name] = mustTable(t, db, ti.Name).RowCount()
		}
		return out
	}
	want := counts(m)
	noX := cloneFS(m)
	for k := range noX {
		if strings.HasSuffix(k, ".gdbtablx") {
			delete(noX, k)
		}
	}
	got := counts(noX)
	if len(got) != len(want) {
		t.Fatalf("%d layers without .gdbtablx, %d with", len(got), len(want))
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %d rows without .gdbtablx, %d with", k, got[k], v)
		}
	}
	db, err := OpenFS(noX)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tbl := mustTable(t, db, "hole")
	// Not in the order one might expect, but the order of the .gdbtable.
	wantStr := []any{"fid13", "fid2", "fid3", "fid4", "fid5", "fid6", "fid7", "fid8", "fid9", "fid10", "fid11", nil}
	var gotStr []any
	for _, r := range allRows(t, tbl) {
		gotStr = append(gotStr, value(t, tbl, r, "str"))
	}
	if !slices.Equal(gotStr, wantStr) {
		t.Errorf("str values %v, want %v", gotStr, wantStr)
	}
}

// --- test_ogr_openfilegdb_10 -----------------------------------------------

func TestOGROpenFileGDB10(t *testing.T) {
	// Each listed byte is inverted in turn; GDAL reports an error for
	// each. This package must not panic, and must report an error or
	// return rows.
	base := zipFS(t, "filegdb/testopenfilegdb.gdb.zip")
	type tcase struct {
		file    string
		offsets []int
		attr    bool // query GDB_Items through its PhysicalName index
	}
	tests := map[string]tcase{
		"a00000001.gdbtable":                   {"a00000001.gdbtable", []int{4, 5, 6, 7, 32, 33, 41, 42, 52, 59, 60, 63, 64, 72, 73, 77, 78, 79, 80, 81, 101, 102, 104, 105, 111, 180}, false},
		"a00000001.gdbtablx":                   {"a00000001.gdbtablx", []int{4, 7, 11, 12, 16, 31, 5136, 5140, 5142, 5144}, false},
		"a00000004.gdbindexes":                 {"a00000004.gdbindexes", []int{0, 4, 5, 44, 45, 66, 67, 100, 101, 116, 117, 148, 149, 162, 163, 206, 207, 220, 221, 224, 280, 281}, true},
		"a00000004.CatItemsByPhysicalName.atx": {"a00000004.CatItemsByPhysicalName.atx", []int{4, 12, 8196, 8300, 8460, 8620, 8780, 8940, 9100, 12290, 12294, 12298}, true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			key := fsKey(t, base, tc.file)
			detected := 0
			for _, off := range tc.offsets {
				m := cloneFS(base)
				d := m[key].Data
				if off >= len(d) {
					t.Fatalf("offset %d beyond %d", off, len(d))
				}
				d[off] = 255 - d[off]
				problem := func() bool {
					db, err := OpenFS(m)
					if err != nil {
						return true
					}
					defer db.Close()
					if !tc.attr {
						tbl, err := db.Table("GDB_SystemCatalog")
						if err != nil {
							return true
						}
						for _, err := range tbl.Rows() {
							return err != nil
						}
						return true
					}
					tbl, err := db.Table("GDB_Items")
					if err != nil {
						return true
					}
					_, err = tbl.IndexLookup("PhysicalName", OpEQ, "NO_FIELD")
					for _, err := range tbl.Find("PhysicalName", OpEQ, "NO_FIELD") {
						if err != nil {
							return true
						}
					}
					return err != nil
				}()
				if problem {
					detected++
				}
			}
			t.Logf("%d of %d alterations detected", detected, len(tc.offsets))
		})
	}
}

// --- test_ogr_openfilegdb_in_memory_spatial_filter, spx_spatial_filter ----

func TestOGROpenFileGDBSpxSpatialFilter(t *testing.T) {
	db := openFixture(t, "filegdb/testopenfilegdb.gdb.zip")
	type tcase struct {
		layer string
		env   Envelope
		count int
	}
	// GDAL's counts for multipolygon are 0 with GEOS and 5 without: the
	// box lies in a hole. Query is an envelope test, the no GEOS case.
	tests := map[string]tcase{
		"several_polygons small":   {"several_polygons", Envelope{0.25, 0.25, 0.5, 0.5}, 1},
		"several_polygons column":  {"several_polygons", Envelope{0, 2, 1, 5}, 2},
		"several_polygons all":     {"several_polygons", Envelope{-1e9, -1e9, 1e9, 1e9}, 9},
		"multipolygon in the hole": {"multipolygon", Envelope{1.4, 0.4, 1.6, 0.6}, 5},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			tbl := mustTable(t, db, tc.layer)
			if got := fidsOf(t, tbl.Query(tc.env)); len(got) != tc.count {
				t.Errorf("%d rows %v, want %d", len(got), got, tc.count)
			}
		})
	}

	t.Run("test_spatial_index", func(t *testing.T) {
		db := openFixture(t, "filegdb/test_spatial_index.gdb.zip")
		tbl := mustTable(t, db, "test")
		if !tbl.HasSpatialIndex() {
			t.Fatal("spatial index not usable")
		}
		inter := func(env Envelope) []int64 {
			q := fidsOf(t, tbl.Query(env))
			a := fidsOf(t, tbl.Find("id", OpEQ, 1))
			out := []int64{}
			for _, f := range q {
				if slices.Contains(a, f) {
					out = append(out, f)
				}
			}
			return out
		}
		if got := inter(Envelope{400000, 0, 500100, 4500100}); len(got) != 1 {
			t.Errorf("id = 1 and box: %v", got)
		}
		if got := inter(Envelope{500100, 4500000, 500200, 4500100}); len(got) != 0 {
			t.Errorf("id = 1 and disjoint box: %v", got)
		}
		// GDAL counts 154 with its exact (GEOS) test; the envelope test
		// counts every polygon whose bounding box meets the box.
		env := Envelope{500100, 4500000, 500200, 4500100}
		got := fidsOf(t, tbl.Query(env))
		var want []int64
		for _, r := range allRows(t, tbl) {
			if g := r.Geometry(tbl); g != nil {
				if e, ok := g.Envelope(); ok && e.Intersects(env) {
					want = append(want, r.FID)
				}
			}
		}
		if !slices.Equal(got, want) || len(got) < 154 {
			t.Errorf("box: %d rows, envelope scan %d, GDAL exact 154", len(got), len(want))
		}
	})
}

// --- test_ogr_openfilegdb_spx_spatial_filter_web_mercator ------------------

func TestOGROpenFileGDBSpxSpatialFilterWebMercator(t *testing.T) {
	db := openFixture(t, "filegdb/test_web_mercator_spatial_index.gdb.zip")
	tests := map[string]struct {
		layer string
		env   Envelope
	}{
		"north": {"north", Envelope{-8836500, 5410000, -8835500, 5411000}},
		"south": {"south", Envelope{999500, -4000500, 1000500, -3999500}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			tbl := mustTable(t, db, tc.layer)
			if !tbl.HasSpatialIndex() {
				t.Error("spatial index not usable")
			}
			if got := fidsOf(t, tbl.Query(tc.env)); !slices.Equal(got, []int64{1}) {
				t.Errorf("rows %v, want [1]", got)
			}
			raw, err := tbl.SpatialIndexLookup(tc.env)
			if err != nil || !slices.Contains(raw, 1) {
				t.Errorf("index lookup %v %v", raw, err)
			}
		})
	}
}

// --- test_ogr_openfilegdb_read_broken_spx_wrong_index_depth ----------------

func TestOGROpenFileGDBReadBrokenSpxWrongIndexDepth(t *testing.T) {
	// GDAL builds its own layer; here the depth 2 .spx of the 30000
	// polygon fixture is patched to depth 1.
	m := zipFS(t, "filegdb/test_spatial_index.gdb.zip")
	db, err := OpenFS(m)
	if err != nil {
		t.Fatal(err)
	}
	tbl := mustTable(t, db, "test")
	key := fsKey(t, m, tbl.Info.FileName+".spx")
	env := Envelope{450000, 4450000, 470000, 4470000}
	want := fidsOf(t, tbl.Query(env))
	db.Close()
	d := m[key].Data
	pos := len(d) - 22 + 6
	if d[pos] != 2 {
		t.Skipf("index depth is %d, not 2", d[pos])
	}
	d[pos] = 1
	db, err = OpenFS(m)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tbl = mustTable(t, db, "test")
	if tbl.HasSpatialIndex() {
		t.Error("broken spatial index accepted")
	}
	if _, err := tbl.SpatialIndexLookup(env); err == nil || !strings.Contains(err.Error(), "suspicious") {
		t.Errorf("lookup error %v", err)
	}
	if got := fidsOf(t, tbl.Query(env)); !slices.Equal(got, want) || len(want) == 0 {
		t.Errorf("%d rows, want %d", len(got), len(want))
	}
}

// --- test_ogr_openfilegdb_12 to 21 -----------------------------------------

func TestOGROpenFileGDB12(t *testing.T) {
	db := openFixture(t, "filegdb/test3005.gdb.zip")
	tbl := mustTable(t, db, db.Tables()[0].Name)
	if tbl.SRS == nil || tbl.SRS.Authority != "EPSG" || tbl.SRS.Code != 3005 {
		t.Errorf("SRS %+v, want EPSG:3005", tbl.SRS)
	}
}

func TestOGROpenFileGDB13(t *testing.T) {
	db := openFixture(t, "filegdb/ESSENCE_NAIPF_ORI_PROV_sub93.gdb.zip")
	ti := db.Tables()[0]
	if ti.Name != "DDE_ESSEN_NAIPF_ORI_VUE" {
		t.Errorf("first layer %q", ti.Name)
	}
	tbl := mustTable(t, db, ti.Name)
	if tbl.SRS != nil || tbl.GeometryType != GeomNone {
		t.Errorf("SRS %v geometry %v", tbl.SRS, tbl.GeometryType)
	}
	if v := value(t, tbl, firstRow(t, tbl), "GEOCODE"); v != "-673985,22+745574,77" {
		t.Errorf("GEOCODE %v", v)
	}
}

func TestOGROpenFileGDB14(t *testing.T) {
	db := openFixture(t, "filegdb/testopenfilegdb.gdb.zip")
	tbl := mustTable(t, db, "testnotnullable")
	if field(t, tbl, "field_not_nullable").Nullable || !field(t, tbl, "field_nullable").Nullable || tbl.GeomNullable {
		t.Error("nullability")
	}
}

func TestOGROpenFileGDB15(t *testing.T) {
	db := openFixture(t, "filegdb/test_default_val.gdb.zip")
	tbl := mustTable(t, db, db.Tables()[0].Name)
	tests := map[string]struct {
		field, prefix string
		exact         bool
	}{
		"STR":      {"STR", "'default_val'", true},
		"INT32":    {"INT32", "123456788", true},
		"INT16":    {"INT16", "12345", true},
		"FLOAT32":  {"FLOAT32", "1.23", false},
		"FLOAT64":  {"FLOAT64", "1.23456", false},
		"DATETIME": {"DATETIME", "'2015/06/30 12:34:56'", true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			d := field(t, tbl, tc.field).DefaultString
			if tc.exact && d != tc.prefix || !strings.HasPrefix(d, tc.prefix) {
				t.Errorf("default %q, want %q", d, tc.prefix)
			}
		})
	}
	if w := field(t, tbl, "STR").Width; w != 50 {
		t.Errorf("STR width %d", w)
	}
}

func TestOGROpenFileGDB16(t *testing.T) {
	db := openFixture(t, "filegdb/sparse.gdb.zip")
	tbl := mustTable(t, db, db.Tables()[0].Name)
	got := fidsOf(t, tbl.Rows())
	want := []int64{2, 3, 4, 7, 8, 9, 10, 2049, 8191, 16384, 10000000, 10000001}
	if !slices.Equal(got, want) {
		t.Errorf("fids %v, want %v", got, want)
	}
	for _, fid := range []int64{100000, 10000000 - 1} {
		if _, err := tbl.Row(fid); !errors.Is(err, ErrNoRow) {
			t.Errorf("Row(%d): %v", fid, err)
		}
	}
	if _, err := tbl.Row(16384); err != nil {
		t.Errorf("Row(16384): %v", err)
	}
}

func TestOGROpenFileGDB17(t *testing.T) {
	db := openFixture(t, "filegdb/multilinestringzm_with_dummy_m_array.gdb.zip")
	tbl := mustTable(t, db, db.Tables()[0].Name)
	if firstRow(t, tbl).Geometry(tbl) == nil {
		t.Error("no geometry")
	}
}

// readRefCSV reads the WKT column of a reference CSV written by OGR.
func readRefCSV(t testing.TB, name string) []string {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "filegdb", name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	recs, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range recs[1:] {
		out = append(out, r[0])
	}
	return out
}

func checkAgainstCSV(t *testing.T, gdb, layer, ref string) {
	db := openFixture(t, gdb)
	if layer == "" {
		layer = db.Tables()[0].Name
	}
	tbl := mustTable(t, db, layer)
	wkts := readRefCSV(t, ref)
	rows := allRows(t, tbl)
	if len(rows) != len(wkts) {
		t.Fatalf("%d rows, %d reference geometries", len(rows), len(wkts))
	}
	for i, r := range rows {
		// check_feature_geometry's default tolerance; the CSV holds
		// 15 significant digits.
		checkGeom(t, r.Geometry(tbl), wkts[i], 1e-4)
	}
}

func TestOGROpenFileGDB18(t *testing.T) {
	tests := map[string]struct{ gdb, layer, ref string }{
		"line":                   {"filegdb/curves.gdb", "line", "curves_line.csv"},
		"polygon":                {"filegdb/curves.gdb", "polygon", "curves_polygon.csv"},
		"curve_circle_by_center": {"filegdb/curve_circle_by_center.gdb", "", "curve_circle_by_center.csv"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) { checkAgainstCSV(t, tc.gdb, tc.layer, tc.ref) })
	}
}

func TestOGROpenFileGDB19(t *testing.T) {
	db, err := Open(filepath.Join("testdata", "filegdb", "curves.gdb", "."))
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
}

func TestOGROpenFileGDB20(t *testing.T) {
	tests := map[string]struct{ gdb, ref string }{
		"m not closing": {"filegdb/filegdb_polygonzm_m_not_closing_with_curves.gdb", "filegdb_polygonzm_m_not_closing_with_curves.gdb.csv"},
		"nan m":         {"filegdb/filegdb_polygonzm_nan_m_with_curves.gdb", "filegdb_polygonzm_nan_m_with_curves.gdb.csv"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) { checkAgainstCSV(t, tc.gdb, "", tc.ref) })
	}
}

func TestOGROpenFileGDB21(t *testing.T) {
	db := openFixture(t, "filegdb/curves.gdb")
	tbl := mustTable(t, db, "polygon")
	if r, err := tbl.Row(2); err != nil || r.FID != 2 {
		t.Errorf("Row(2): %v", err)
	}
	if got := fidsOf(t, tbl.Find("OBJECTID", OpEQ, 2)); !slices.Equal(got, []int64{2}) {
		t.Errorf("OBJECTID = 2: %v", got)
	}
}

// --- remaining read tests --------------------------------------------------

func TestOGROpenFileGDBWeirdWindingOrder(t *testing.T) {
	db := openFixture(t, "filegdb/weird_winding_order_fgdb.zip")
	tbl := mustTable(t, db, db.Tables()[0].Name)
	g := firstRow(t, tbl).Geometry(tbl).ToMulti()
	if len(g.Parts) != 1 || len(g.Parts[0].Parts) != 17 {
		t.Errorf("%d polygons, first with %d rings; want 1 with 17", len(g.Parts), len(g.Parts[0].Parts))
	}
}

func TestOGROpenFileGDBUTCDatetime(t *testing.T) {
	db := openFixture(t, "filegdb/testdatetimeutc.gdb")
	tbl := mustTable(t, db, db.Tables()[0].Name)
	v, _ := value(t, tbl, firstRow(t, tbl), "EditDate").(time.Time)
	if !tbl.TimeInUTC || v.Format(ogrDate) != "2020/06/22 07:49:36" {
		t.Errorf("EditDate %v, UTC %v; want 2020/06/22 07:49:36+00", v, tbl.TimeInUTC)
	}
}

func TestOGRFGDBAlias(t *testing.T) {
	db := openFixture(t, "filegdb/field_alias.gdb")
	tbl := mustTable(t, db, db.Tables()[0].Name)
	tests := map[string]string{
		"text": "My Text Field", "short_int": "My Short Int Field", "long_int": "My Long Int Field",
		"float": "My Float Field", "double": "My Double Field", "date": "My Date Field",
		"blob": "My Blob Field", "guid": "My GUID field", "raster": "My Raster Field",
		"SHAPE_Length": "",
	}
	for name, want := range tests {
		t.Run(name, func(t *testing.T) {
			if got := field(t, tbl, name).Alias; got != want {
				t.Errorf("alias %q, want %q", got, want)
			}
		})
	}
}

func TestOGROpenFileGDBReadDomains(t *testing.T) {
	db := openFixture(t, "filegdb/Domains.gdb")
	var names []string
	for _, d := range db.Domains() {
		names = append(names, d.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"MedianType", "RoadSurfaceType", "SpeedLimit"}) {
		t.Errorf("domains %v", names)
	}
	if db.Domain("i_dont_exist") != nil {
		t.Error("unknown domain found")
	}
	tbl := mustTable(t, db, db.Tables()[0].Name)
	if f := field(t, tbl, "MaxSpeed"); f.Domain != "SpeedLimit" {
		t.Errorf("MaxSpeed domain %q", f.Domain)
	}
	d := db.Domain("SpeedLimit")
	if d == nil || d.Description != "The maximun speed of the road" || d.Type != DomainRange {
		t.Fatalf("SpeedLimit %+v", d)
	}
	if toF := func(v any) float64 { x, _ := toFloat64(v); return x }; toF(d.Min) != 40 || toF(d.Max) != 100 {
		t.Errorf("range %v..%v", d.Min, d.Max)
	}
	if f := field(t, tbl, "MedianType"); f.Domain != "MedianType" {
		t.Errorf("MedianType domain %q", f.Domain)
	}
	d = db.Domain("MedianType")
	if d == nil || d.Description != "Road median types." || d.Type != DomainCoded {
		t.Fatalf("MedianType %+v", d)
	}
	if !slices.Equal(d.Coded, []CodedValue{{"0", "None"}, {"1", "Cement"}}) {
		t.Errorf("coded values %v", d.Coded)
	}
}

func TestOGROpenFileGDBReadLayerHierarchy(t *testing.T) {
	db := openFixture(t, "filegdb/featuredataset.gdb")
	fds := db.FeatureDatasets()
	var names []string
	byName := map[string][]string{}
	for _, fd := range fds {
		names = append(names, fd.Name)
		byName[fd.Name] = fd.Tables
	}
	if !slices.Equal(names, []string{"fd1", "fd2"}) {
		t.Errorf("feature datasets %v", names)
	}
	if !slices.Equal(byName["fd1"], []string{"fd1_lyr1", "fd1_lyr2"}) || !slices.Equal(byName["fd2"], []string{"fd2_lyr"}) {
		t.Errorf("tables %v", byName)
	}
	var root []string
	for _, ti := range db.Tables() {
		if ti.FeatureDataset == "" {
			root = append(root, ti.Name)
		}
	}
	if !slices.Equal(root, []string{"standalone"}) {
		t.Errorf("root tables %v", root)
	}
}

func TestOGROpenFileGDBListAllTables(t *testing.T) {
	type tcase struct {
		src           string
		tables, all   int
		system, users []string
	}
	tests := map[string]tcase{
		"test_ogr_openfilegdb_list_all_tables_v10": {
			"filegdb/testopenfilegdb.gdb.zip", 37, 44,
			[]string{"GDB_DBTune", "GDB_ItemRelationshipTypes", "GDB_ItemRelationships", "GDB_ItemTypes", "GDB_Items", "GDB_SpatialRefs", "GDB_SystemCatalog"},
			[]string{"linestring", "point", "multipoint"},
		},
		"test_ogr_openfilegdb_list_all_tables_v9": {
			"filegdb/testopenfilegdb93.gdb.zip", 22, 31,
			[]string{"GDB_DBTune", "GDB_FeatureClasses", "GDB_FeatureDataset", "GDB_FieldInfo", "GDB_ObjectClasses", "GDB_Release", "GDB_SpatialRefs", "GDB_SystemCatalog", "GDB_UserMetadata"},
			[]string{"linestring", "point", "multipoint"},
		},
		"test_ogr_openfilegdb_non_spatial_table_outside_gdb_items": {
			"filegdb/table_outside_gdbitems.gdb", 3, 10,
			[]string{"GDB_DBTune", "GDB_ItemRelationshipTypes", "GDB_ItemRelationships", "GDB_ItemTypes", "GDB_Items", "GDB_SpatialRefs", "GDB_SystemCatalog"},
			[]string{"aquaduct", "flat_table1", "flat_table2"},
		},
		"test_ogr_openfilegdb_vsizip_random_zip_name_and_no_gdb_subdir": {
			"filegdb/testopenfilegdb.zip", 37, 44, nil, nil,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			db := openFixture(t, tc.src)
			if n := len(db.Tables()); n != tc.tables {
				t.Errorf("%d tables, want %d", n, tc.tables)
			}
			if n := len(db.AllTables()); n != tc.all {
				t.Errorf("%d tables with system tables, want %d", n, tc.all)
			}
			listed := map[string]bool{}
			for _, ti := range db.Tables() {
				listed[ti.Name] = true
			}
			system := map[string]bool{}
			for _, ti := range db.AllTables() {
				system[ti.Name] = ti.System
			}
			for _, n := range tc.system {
				if listed[n] {
					t.Errorf("%s listed by default", n)
				}
				if s, ok := system[n]; !ok || !s {
					t.Errorf("%s: present %v, system %v", n, ok, s)
				}
			}
			for _, n := range tc.users {
				if !listed[n] || system[n] {
					t.Errorf("%s: listed %v, system %v", n, listed[n], system[n])
				}
			}
		})
	}
}

func TestOGROpenFileGDBStringsUTF16(t *testing.T) {
	db := openFixture(t, "filegdb/test_utf16.gdb.zip")
	tbl := mustTable(t, db, db.Tables()[0].Name)
	var first *Field
	for i, f := range tbl.Fields {
		if i != tbl.OIDField && i != tbl.GeomField {
			first = f
			break
		}
	}
	if first.DefaultString != "'éven'" {
		t.Errorf("default %q", first.DefaultString)
	}
	if v := value(t, tbl, firstRow(t, tbl), "str"); v != "évenéven" {
		t.Errorf("str %v", v)
	}
}

func TestOGROpenFileGDBInconsistentCRSFeatureDatasetAndFeatureTable(t *testing.T) {
	db := openFixture(t, "filegdb/inconsistent_crs_feature_dataset_and_feature_table.gdb")
	tbl := mustTable(t, db, db.Tables()[0].Name)
	if tbl.SRS == nil || tbl.SRS.Code != 4326 {
		t.Errorf("SRS %+v", tbl.SRS)
	}
}

func TestOGROpenFileGDBSpxZeroInValueCountTrailer(t *testing.T) {
	db := openFixture(t, "filegdb/spx_zero_in_value_count_trailer.gdb")
	tbl := mustTable(t, db, db.Tables()[0].Name)
	if !tbl.HasSpatialIndex() {
		t.Error("spatial index not usable")
	}
	if got := fidsOf(t, tbl.Query(Envelope{1, 1, 2, 2})); len(got) != 1 {
		t.Errorf("rows %v", got)
	}
}

func TestOGROpenFileGDBShapeLengthShapeAreaAsDefaultInFieldDefn(t *testing.T) {
	db := openFixture(t, "filegdb/filegdb_polygonzm_m_not_closing_with_curves.gdb")
	tbl := mustTable(t, db, db.Tables()[0].Name)
	if d := field(t, tbl, "Shape_Area").DefaultString; d != "FILEGEODATABASE_SHAPE_AREA" {
		t.Errorf("Shape_Area default %q", d)
	}
	if d := field(t, tbl, "Shape_Length").DefaultString; d != "FILEGEODATABASE_SHAPE_LENGTH" {
		t.Errorf("Shape_Length default %q", d)
	}
}

func TestOGROpenFileGDBReadRelationships(t *testing.T) {
	if n := len(openFixture(t, "filegdb/Domains.gdb").Relationships()); n != 0 {
		t.Errorf("Domains.gdb: %d relationships", n)
	}
	db := openFixture(t, "filegdb/relationships.gdb")
	byName := map[string]*Relationship{}
	var names []string
	for _, r := range db.Relationships() {
		byName[r.Name] = r
		names = append(names, r.Name)
	}
	slices.Sort(names)
	want := []string{"composite_many_to_many", "composite_one_to_many", "composite_one_to_one", "points__ATTACHREL",
		"simple_attributed", "simple_backward_message_direction", "simple_both_message_direction",
		"simple_forward_message_direction", "simple_many_to_many", "simple_one_to_many", "simple_relationship_one_to_one"}
	if !slices.Equal(names, want) {
		t.Errorf("relationships %v", names)
	}
	type tcase struct {
		left, right, mapping string
		card                 Cardinality
		composite            bool
		leftF, rightF        []string
		leftMF, rightMF      []string
		fwd, bwd             string
		related              string
	}
	tests := map[string]tcase{
		"simple_relationship_one_to_one": {"table1", "table2", "", OneToOne, false, []string{"pk"}, []string{"parent_pk"}, nil, nil, "my forward path label", "my backward path label", "features"},
		"simple_one_to_many":             {"table1", "table2", "", OneToMany, false, []string{"pk"}, []string{"parent_pk"}, nil, nil, "", "", "features"},
		"simple_many_to_many":            {"table1", "table2", "simple_many_to_many", ManyToMany, false, []string{"pk"}, []string{"parent_pk"}, []string{"origin_foreign_key"}, []string{"destination_foreign_key"}, "", "", "features"},
		"composite_one_to_one":           {"table1", "table3", "", OneToOne, true, []string{"pk"}, []string{"parent_pk"}, nil, nil, "", "", "features"},
		"composite_one_to_many":          {"table5", "table4", "", OneToMany, true, []string{"pk"}, []string{"parent_pk"}, nil, nil, "", "", "features"},
		"composite_many_to_many":         {"table6", "table7", "composite_many_to_many", ManyToMany, true, []string{"pk"}, []string{"parent_pk"}, []string{"origin_foreign_key"}, []string{"dest_foreign_key"}, "", "", "features"},
		"points__ATTACHREL":              {"points", "points__ATTACH", "", OneToMany, true, []string{"OBJECTID"}, []string{"REL_OBJECTID"}, nil, nil, "attachment", "object", "media"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := byName[name]
			if r == nil {
				t.Fatal("missing")
			}
			if r.LeftTable != tc.left || r.RightTable != tc.right || r.MappingTable != tc.mapping ||
				r.Cardinality != tc.card || r.Composite != tc.composite || r.RelatedTableType != tc.related ||
				!slices.Equal(r.LeftFields, tc.leftF) || !slices.Equal(r.RightFields, tc.rightF) {
				t.Errorf("got %+v", r)
			}
			if tc.mapping != "" && (!slices.Equal(r.LeftMappingFields, tc.leftMF) || !slices.Equal(r.RightMappingFields, tc.rightMF)) {
				t.Errorf("mapping fields %v %v", r.LeftMappingFields, r.RightMappingFields)
			}
			if tc.fwd != "" && (r.ForwardPathLabel != tc.fwd || r.BackwardPathLabel != tc.bwd) {
				t.Errorf("path labels %q %q", r.ForwardPathLabel, r.BackwardPathLabel)
			}
		})
	}
}

func TestOGROpenFileGDBReadInt64(t *testing.T) {
	db := openFixture(t, "filegdb/arcgis_pro_32_types.gdb")
	tbl := mustTable(t, db, "big_int")
	f := field(t, tbl, "big")
	if f.Type != FieldInt64 || f.DefaultString != "1234567890123456" {
		t.Errorf("big: %v default %q", f.Type, f.DefaultString)
	}
	rows := allRows(t, tbl)
	approx := func(a, b float64) bool { return math.Abs(a-b) <= 1e-6*math.Abs(b) }
	type tcase struct {
		row     int
		short   int16
		long    int32
		big     int64
		f32, f6 float64
	}
	tests := map[string]tcase{
		"max": {0, 32767, 2147483647, 9007199254740991, 3.4e38, 1.7976931348623e308},
		"min": {1, -32768, -2147483647, -9007199254740991, -3.4e38, -1.7976931348623e308},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			r := rows[tc.row]
			f32, _ := value(t, tbl, r, "float").(float32)
			f64, _ := value(t, tbl, r, "double").(float64)
			if value(t, tbl, r, "short") != tc.short || value(t, tbl, r, "long") != tc.long ||
				value(t, tbl, r, "big") != tc.big || !approx(float64(f32), tc.f32) || !approx(f64, tc.f6) {
				t.Errorf("values %v", r.Values)
			}
		})
	}
	for op, want := range map[Op]int64{OpGT: 9007199254740991, OpLT: -9007199254740991} {
		got := allFind(t, tbl, "big", op, 0)
		if len(got) != 1 || value(t, tbl, got[0], "big") != want {
			t.Errorf("big %v 0: %v", op, got)
		}
	}
}

func allFind(t testing.TB, tbl *Table, f string, op Op, v any) []*Row {
	t.Helper()
	var out []*Row
	for r, err := range tbl.Find(f, op, v) {
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func TestOGROpenFileGDBReadNewDatetimeTypes(t *testing.T) {
	db := openFixture(t, "filegdb/arcgis_pro_32_types.gdb")
	type row struct{ date, dateOnly, timeOnly, offset string }
	type tcase struct {
		defaults [4]string
		rows     []row
		dateFmt  string
	}
	tests := map[string]tcase{
		"date_types": {
			[4]string{"'2023/02/01 04:05:06'", "'2023/02/01'", "'04:05:06'", "'2023/02/01 04:05:06.000+06:00'"},
			[]row{{"2023/11/29 13:14:15", "2023/11/29", "13:14:15", "2023/11/29 13:14:15-05"}, {"2023/12/31 00:01:01", "2023/12/31", "00:01:01", "2023/12/31 00:01:01+10"}},
			ogrDate,
		},
		"date_types_high_precision": {
			[4]string{"'2023/01/02 04:05:06'", "'2023/01/02'", "'04:05:06'", "'2023/01/02 04:05:06.000+06:00'"},
			[]row{{"2023/11/29 13:14:15.678", "2023/11/29", "13:14:15", "2023/11/29 13:14:15-05"}, {"2023/12/31 00:01:01.001", "2023/12/31", "00:01:01", "2023/12/31 00:01:01+10"}},
			"2006/01/02 15:04:05.000",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			tbl := mustTable(t, db, name)
			types := []FieldType{FieldDateTime, FieldDate, FieldTime, FieldDateTimeWithOffset}
			for i, fn := range []string{"date", "date_only", "time_only", "timestamp_offset"} {
				f := field(t, tbl, fn)
				if f.Type != types[i] || f.DefaultString != tc.defaults[i] {
					t.Errorf("%s: %v default %q, want %v %q", fn, f.Type, f.DefaultString, types[i], tc.defaults[i])
				}
			}
			rows := allRows(t, tbl)
			for i, want := range tc.rows {
				r := rows[i]
				get := func(n string) time.Time { v, _ := value(t, tbl, r, n).(time.Time); return v }
				off := get("timestamp_offset")
				_, secs := off.Zone()
				offStr := off.Format(ogrDate) + signedHours(secs)
				got := row{get("date").Format(tc.dateFmt), get("date_only").Format("2006/01/02"), get("time_only").Format("15:04:05"), offStr}
				if got != want {
					t.Errorf("row %d: %+v, want %+v", i, got, want)
				}
			}
		})
	}
}

func signedHours(secs int) string {
	s := "+"
	if secs < 0 {
		s, secs = "-", -secs
	}
	h, m := secs/3600, secs%3600/60
	out := s + twoDigits(h)
	if m != 0 {
		out += ":" + twoDigits(m)
	}
	return out
}

func twoDigits(n int) string { return string([]byte{byte('0' + n/10), byte('0' + n%10)}) }

func TestOGROpenFileGDBGetExtentGetExtent3D(t *testing.T) {
	db := openFixture(t, "filegdb/testopenfilegdb.gdb.zip")
	type tcase struct {
		layer      string
		env        Envelope
		ok         bool
		zmin, zmax float64
	}
	tests := map[string]tcase{
		"point":    {"point", Envelope{1, 2, 1, 2}, true, math.Inf(1), math.Inf(-1)},
		"point25D": {"point25D", Envelope{1, 2, 1, 2}, true, 3, 3},
		"none":     {"none", Envelope{}, false, 0, 0},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			tbl := mustTable(t, db, tc.layer)
			env, ok := tbl.Extent()
			if ok != tc.ok || env != tc.env {
				// GDAL's GetExtent returns (minx, maxx, miny, maxy):
				// (1, 1, 2, 2) is x 1..1, y 2..2.
				t.Errorf("extent %v %v, want %v %v", env, ok, tc.env, tc.ok)
			}
			if tc.ok && tbl.HasZ {
				gi := tbl.Fields[tbl.GeomField].Geom
				if gi.ZMin != tc.zmin || gi.ZMax != tc.zmax {
					t.Errorf("z %v..%v, want %v..%v", gi.ZMin, gi.ZMax, tc.zmin, tc.zmax)
				}
			}
		})
	}
	db2 := openFixture(t, "filegdb/arcgis_pro_32_types.gdb")
	env, ok := mustTable(t, db2, "date_types").Extent()
	want := Envelope{-109.26723474299996, 40.407842636000055, -104.69136945899999, 41.69941751400006}
	if !ok || math.Abs(env.MinX-want.MinX) > 1e-9 || math.Abs(env.MaxY-want.MaxY) > 1e-9 ||
		math.Abs(env.MaxX-want.MaxX) > 1e-9 || math.Abs(env.MinY-want.MinY) > 1e-9 {
		t.Errorf("date_types extent %v, want %v", env, want)
	}
}

func TestOGROpenFileGDBReadCDF(t *testing.T) {
	// GDAL refuses the whole dataset with one message; this package opens
	// it, leaves the compressed table out of Tables, and reports it as
	// unsupported when asked for.
	db := openFixture(t, "filegdb/with_cdf.gdb")
	for _, ti := range db.Tables() {
		if ti.Compressed {
			t.Errorf("compressed table %s listed", ti.Name)
		}
	}
	var cdf string
	for _, ti := range db.AllTables() {
		if ti.Compressed {
			cdf = ti.Name
		}
	}
	if cdf == "" {
		t.Fatal("no compressed table in the catalog")
	}
	_, err := db.Table(cdf)
	if !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "Compressed Data Format") {
		t.Errorf("Table(%s): %v", cdf, err)
	}
}

func TestOGROpenFileGDBReadObjectID64bitNonSparse(t *testing.T) {
	db := openFixture(t, "filegdb/objectid64/3features.gdb")
	tbl := mustTable(t, db, db.Tables()[0].Name)
	if tbl.RowCount() != 3 || tbl.Version() != 4 {
		t.Errorf("count %d version %d", tbl.RowCount(), tbl.Version())
	}
	want := [][2]float64{{3140.05912327677, 217981.09775568}, {3078.7376875286, 538056.426171967}, {3330.7300497069, 631040.074244291}}
	rows := allRows(t, tbl)
	if len(rows) != 3 {
		t.Fatalf("%d rows", len(rows))
	}
	for i, r := range rows {
		l, _ := value(t, tbl, r, "Shape_Length").(float64)
		a, _ := value(t, tbl, r, "Shape_Area").(float64)
		if r.FID != int64(i+1) || math.Abs(l-want[i][0]) > 1e-6*l || math.Abs(a-want[i][1]) > 1e-6*a || r.Geometry(tbl) == nil {
			t.Errorf("row %d: fid %d length %v area %v", i, r.FID, l, a)
		}
	}
	e, _ := rows[0].Geometry(tbl).Envelope()
	x, y := (e.MinX+e.MaxX)/2, (e.MinY+e.MaxY)/2
	if got := fidsOf(t, tbl.Query(Envelope{x, y, x, y})); len(got) != 1 {
		t.Errorf("point query: %v", got)
	}
}

func TestOGROpenFileGDBReadObjectID64bitSparse(t *testing.T) {
	db := openFixture(t, "filegdb/objectid64/with_holes_8.gdb")
	// For c to f GDAL documents the FIDs as wrong ("This should be
	// 12345678") because the sparse block map is not understood; this
	// package returns the same values and reports ReliableFIDs false.
	tests := map[string]struct {
		fids     []int64
		reliable bool
	}{
		"with_holes_8_a": {[]int64{123456}, true},
		"with_holes_8_b": {[]int64{1234567}, true},
		"with_holes_8_c": {[]int64{334}, false},
		"with_holes_8_d": {[]int64{277}, false},
		"with_holes_8_e": {[]int64{722}, false},
		"with_holes_8_f": {[]int64{576, 1671, 2382, 3349, 4818}, false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			tbl := mustTable(t, db, name)
			if got := fidsOf(t, tbl.Rows()); !slices.Equal(got, tc.fids) {
				t.Errorf("fids %v, want %v", got, tc.fids)
			}
			if tbl.RowCount() != int64(len(tc.fids)) || tbl.ReliableFIDs() != tc.reliable {
				t.Errorf("count %d reliable %v", tbl.RowCount(), tbl.ReliableFIDs())
			}
		})
	}
}

func TestOGROpenFileGDBArcInteriorPointBugLine(t *testing.T) {
	db := openFixture(t, "filegdb/arc_segment_interior_point_but_line.gdb.zip")
	tbl := mustTable(t, db, db.Tables()[0].Name)
	checkGeom(t, firstRow(t, tbl).Geometry(tbl), "MULTILINESTRING ((37252520.1717 7431529.9154,38549084.9654 758964.7573))", 1e-4)
}

func TestOGROpenFileGDBWeirdGdbindexes(t *testing.T) {
	db := openFixture(t, "filegdb/corrupted_gdbindexes.gdb")
	tbl := mustTable(t, db, db.Tables()[0].Name)
	if got := fidsOf(t, tbl.Find("id", OpEQ, "1")); len(got) == 0 {
		t.Error("id = '1': no row")
	}
}

func TestOGROpenFileGDBNonEditableFieldWithDefaultValue(t *testing.T) {
	// GDAL 3.13 fails to open this table; its development source and this
	// package read it (see knownDisagreements in golden_test.go).
	db := openFixture(t, "filegdb/openfilegdb_nonEditable_default.gdb.zip")
	tbl := mustTable(t, db, "test")
	if tbl.RowCount() != 3 {
		t.Errorf("count %d", tbl.RowCount())
	}
	var names []string
	for i, f := range tbl.Fields {
		if i != tbl.OIDField && i != tbl.GeomField {
			names = append(names, f.Name)
		}
	}
	if !slices.Equal(names, []string{"ASSOCIATIONSTATUS", "ISSUBNETWORKCONTROLLER"}) {
		t.Errorf("fields %v", names)
	}
	var got [][2]any
	for _, r := range allRows(t, tbl) {
		got = append(got, [2]any{value(t, tbl, r, "ASSOCIATIONSTATUS"), value(t, tbl, r, "ISSUBNETWORKCONTROLLER")})
	}
	want := [][2]any{{int16(1), int16(0)}, {int16(2), int16(1)}, {int16(3), int16(0)}}
	if len(got) != 3 {
		t.Fatalf("rows %v", got)
	}
	for i := range want {
		a, _ := toInt64(got[i][0])
		b, _ := toInt64(got[i][1])
		wa, _ := toInt64(want[i][0])
		wb, _ := toInt64(want[i][1])
		if a != wa || b != wb {
			t.Errorf("row %d: %v, want %v", i, got[i], want[i])
		}
	}
}

// TestOGROpenFileGDBSkipped lists the tests of ogr_openfilegdb.py that are
// not ported, with the reason.
func TestOGROpenFileGDBSkipped(t *testing.T) {
	skipped := map[string]string{
		"test_ogr_openfilegdb_2":                                         "runs the test_ogrsf utility",
		"test_ogr_openfilegdb_6":                                         "OGR SQL MIN/MAX/COUNT/SUM/AVG; SQL is out of scope",
		"test_ogr_openfilegdb_7":                                         "OGR SQL ORDER BY; SQL is out of scope",
		"test_ogr_openfilegdb_9":                                         "a lone .gdbtable outside a .gdb directory: Open needs the system catalog (a00000001)",
		"test_ogr_openfilegdb_read_stale_attribute_index":                "builds the stale index by writing with GDAL; the stale check itself runs in TestAttributeIndexMatchesScan fixtures",
		"test_ogr_openfilegdb_write_domains_from_other_gdb":              "writing",
		"test_ogr_openfilegdb_read_readonly_in_update_mode":              "update mode",
		"test_ogr_openfilegdb_try_identify_vector_as_raster":             "raster driver identification",
		"test_ogr_openfilegdb_read_objectid_64bit_non_sparse_test_ogrsf": "runs the test_ogrsf utility",
		"test_ogr_openfilegdb_read_objectid_64bit_sparse_test_ogrsf":     "runs the test_ogrsf utility",
		"test_ogr_openfilegdb_read_from_http":                            "HTTP; this package reads files and fs.FS",
		"test_ogr_openfilegdb_in_memory_spatial_filter (index states)":   "GDAL's in memory spatial index states; the query results are in TestOGROpenFileGDBSpxSpatialFilter",
		"test_ogr_openfilegdb_str_indexed_truncated (ILIKE 'a%')":        "LIKE patterns need SQL",
		"test_ogr_openfilegdb_4 (expressions)":                           "\"id = id\", \"id = 1 + 0\": SQL expressions",
	}
	for name, why := range skipped {
		t.Logf("not ported: %s: %s", name, why)
	}
}
