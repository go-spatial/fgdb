package fgdb

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fixturePaths lists every .gdb directory and .zip under testdata (not
// the golden files).
func fixturePaths(t testing.TB) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir("testdata", func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == "golden" {
			return filepath.SkipDir
		}
		if d.IsDir() && strings.HasSuffix(d.Name(), ".gdb") {
			out = append(out, p)
			return filepath.SkipDir
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".zip") {
			out = append(out, p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func openFixture(t testing.TB, p string) *DB {
	t.Helper()
	db, err := Open(filepath.Join("testdata", filepath.FromSlash(p)))
	if err != nil {
		t.Fatalf("open %s: %v", p, err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func fids(t testing.TB, seq func(func(*Row, error) bool)) []int64 {
	t.Helper()
	var out []int64
	for r, err := range seq {
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, r.FID)
	}
	return out
}

// TestAttributeIndexMatchesScan checks, for every indexed field of every
// fixture, that index lookups agree with a scan of the stored values.
func TestAttributeIndexMatchesScan(t *testing.T) {
	checks, used, unusable := checkAttributeIndexes(t, fixturePaths(t))
	t.Logf("%d lookups: %d answered by an index, %d not usable (checked by scan)", checks, used, unusable)
	if used == 0 {
		t.Error("no index lookup was answered by an index")
	}
}

// checkAttributeIndexes compares lookups through every attribute index of
// the geodatabases with scans.
func checkAttributeIndexes(t *testing.T, paths []string) (checks, used, unusable int) {
	t.Helper()
	for _, p := range paths {
		db, err := Open(p)
		if err != nil {
			continue // fixtures that do not open are covered elsewhere
		}
		for _, ti := range db.AllTables() {
			tbl, err := db.Table(ti.Name)
			if err != nil {
				continue
			}
			ixs, err := tbl.Indexes()
			if err != nil {
				t.Errorf("%s %s: %v", p, ti.Name, err)
				continue
			}
			for _, ix := range ixs {
				if ix.Field == "" {
					continue
				}
				fi := tbl.FieldIndex(ix.Field)
				f := tbl.Fields[fi]
				var vals []any
				seen := map[string]bool{}
				var rows []*Row
				for r, err := range tbl.Rows() {
					if err != nil {
						t.Fatal(err)
					}
					rows = append(rows, r)
					v := r.Values[fi]
					if v == nil {
						continue
					}
					k := fmt.Sprint(v)
					if !seen[k] && len(vals) < 40 {
						seen[k] = true
						vals = append(vals, v)
					}
				}
				ops := []Op{OpEQ, OpGE, OpLT, OpLE, OpGT, OpNotNull}
				if f.Type == FieldString && strings.HasPrefix(strings.ToUpper(ix.Expression), "LOWER(") {
					ops = []Op{OpILike, OpNotNull}
				}
				for _, v := range vals {
					for _, op := range ops {
						var want []int64
						for _, r := range rows {
							if matchValue(f, op, r.Values[fi], v) {
								want = append(want, r.FID)
							}
						}
						got := fids(t, tbl.Find(ix.Field, op, v))
						if !slices.Equal(got, want) {
							t.Errorf("%s %s.%s %v %v: Find gave %d rows, scan %d", p, ti.Name, ix.Field, op, v, len(got), len(want))
						}
						raw, err := tbl.IndexLookup(ix.Field, op, v)
						checks++
						if errors.Is(err, ErrNoIndex) {
							unusable++
							continue
						}
						if err != nil {
							t.Errorf("%s %s.%s: %v", p, ti.Name, ix.Field, err)
							continue
						}
						used++
						if _, isTime := v.(time.Time); isTime {
							// Decoded values are rounded; the raw index
							// compares the stored doubles. Find (checked
							// above) widens and filters.
							continue
						}
						// The index may return extra candidates only for
						// strings (truncation); it must never miss one.
						for _, w := range want {
							if _, ok := slices.BinarySearch(raw, w); !ok {
								t.Errorf("%s %s.%s %v %v: index misses FID %d", p, ti.Name, ix.Field, op, v, w)
								break
							}
						}
						if f.Type != FieldString && len(raw) != len(want) {
							t.Errorf("%s %s.%s %v %v: index gave %d FIDs, scan %d", p, ti.Name, ix.Field, op, v, len(raw), len(want))
						}
					}
				}
			}
		}
		db.Close()
	}
	return checks, used, unusable
}

// TestSpatialRandomBoxes compares indexed spatial queries with a full scan
// over random boxes, for every table with a usable .spx.
func TestSpatialRandomBoxes(t *testing.T) {
	// The writer's fixture is left out: like GDAL, the writer indexes the
	// cells a geometry covers, not those of its bounding box, so a box
	// over a gap of a multipoint finds nothing through the index. It is
	// checked by TestWriteIndexesMatchScan against the geometries.
	var paths []string
	for _, p := range fixturePaths(t) {
		if !strings.HasPrefix(filepath.ToSlash(p), "testdata/writer/") {
			paths = append(paths, p)
		}
	}
	tables, boxes, rowsMatched := checkSpatialIndexes(t, paths)
	t.Logf("%d tables with a spatial index, %d boxes, %d rows matched", tables, boxes, rowsMatched)
	if tables == 0 {
		t.Error("no table with a usable spatial index")
	}
}

// checkSpatialIndexes compares spatial queries through the .spx of every
// feature class of the geodatabases with scans.
func checkSpatialIndexes(t *testing.T, paths []string) (tables, boxes, rowsMatched int) {
	t.Helper()
	rng := rand.New(rand.NewSource(1))
	for _, p := range paths {
		db, err := Open(p)
		if err != nil {
			continue
		}
		for _, ti := range db.AllTables() {
			tbl, err := db.Table(ti.Name)
			if err != nil || tbl.GeomField < 0 || !tbl.HasSpatialIndex() {
				continue
			}
			ext, ok := tbl.Extent()
			if !ok {
				continue
			}
			tables++
			type cand struct {
				fid  int64
				blob []byte
			}
			var all []cand
			for iRow := int64(0); iRow < tbl.t.totalCount; iRow++ {
				blob, err := tbl.t.readRowBlob(iRow)
				if err != nil {
					t.Fatal(err)
				}
				if blob == nil {
					continue
				}
				g, ok, err := tbl.rawGeometry(blob)
				if err != nil {
					t.Fatal(err)
				}
				if ok {
					all = append(all, cand{iRow + 1, g})
				}
			}
			w, h := ext.MaxX-ext.MinX, ext.MaxY-ext.MinY
			for i := 0; i < 100; i++ {
				var env Envelope
				switch i {
				case 0:
					env = ext
				case 1:
					env = Envelope{ext.MinX - w, ext.MinY - h, ext.MaxX + w, ext.MaxY + h}
				default:
					x0 := ext.MinX - 0.1*w + rng.Float64()*1.2*w
					y0 := ext.MinY - 0.1*h + rng.Float64()*1.2*h
					s := rng.Float64() * rng.Float64()
					env = Envelope{x0, y0, x0 + s*w, y0 + s*h}
				}
				filt := newBBoxFilter(env, tbl.Fields[tbl.GeomField].Geom)
				var want []int64
				for _, c := range all {
					if filt.intersects(c.blob) {
						want = append(want, c.fid)
					}
				}
				got := fids(t, tbl.Query(env))
				boxes++
				rowsMatched += len(got)
				if !slices.Equal(got, want) {
					t.Errorf("%s %s box %d %v: index query %d rows, scan %d", p, ti.Name, i, env, len(got), len(want))
				}
			}
		}
		db.Close()
	}
	return tables, boxes, rowsMatched
}

func TestProjYClamp(t *testing.T) {
	type tcase struct {
		wkt    string
		lo, hi float64
		tol    float64
	}
	tests := map[string]tcase{
		"web mercator": {
			wkt: `PROJCS["WGS_1984_Web_Mercator_Auxiliary_Sphere",GEOGCS["GCS_WGS_1984",DATUM["D_WGS_1984",SPHEROID["WGS_1984",6378137.0,298.257223563]],PRIMEM["Greenwich",0.0],UNIT["Degree",0.0174532925199433]],PROJECTION["Mercator_Auxiliary_Sphere"],PARAMETER["False_Easting",0.0],PARAMETER["False_Northing",0.0],PARAMETER["Central_Meridian",0.0],PARAMETER["Standard_Parallel_1",0.0],PARAMETER["Auxiliary_Sphere_Type",0.0],UNIT["Meter",1.0]]`,
			// GDAL: echo 0 89.9 | gdaltransform -s_srs EPSG:4326 -t_srs EPSG:3857
			lo: -44927335.427, hi: 44927335.427, tol: 0.01,
		},
		"utm 10N": {
			wkt: `PROJCS["NAD_1983_UTM_Zone_10N",GEOGCS["GCS_North_American_1983",DATUM["D_North_American_1983",SPHEROID["GRS_1980",6378137.0,298.257222101]],PRIMEM["Greenwich",0.0],UNIT["Degree",0.0174532925199433]],PROJECTION["Transverse_Mercator"],PARAMETER["False_Easting",500000.0],PARAMETER["False_Northing",0.0],PARAMETER["Central_Meridian",-123.0],PARAMETER["Scale_Factor",0.9996],PARAMETER["Latitude_Of_Origin",0.0],UNIT["Meter",1.0]]`,
			lo:  -9997964.943, hi: 9997964.943, tol: 0.01,
		},
		"geographic": {
			wkt: `GEOGCS["GCS_WGS_1984",DATUM["D_WGS_1984",SPHEROID["WGS_1984",6378137.0,298.257223563]],PRIMEM["Greenwich",0.0],UNIT["Degree",0.0174532925199433]]`,
			lo:  -1.7976931348623157e308, hi: 1.7976931348623157e308,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			lo, hi := projYClamp(tc.wkt)
			if d := lo - tc.lo; d > tc.tol || d < -tc.tol {
				t.Errorf("lo %v, want %v", lo, tc.lo)
			}
			if d := hi - tc.hi; d > tc.tol || d < -tc.tol {
				t.Errorf("hi %v, want %v", hi, tc.hi)
			}
		})
	}
}
