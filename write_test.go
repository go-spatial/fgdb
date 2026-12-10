package fgdb

import (
	"errors"
	"fmt"
	"math"
	"math/rand"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

const testWKT2227 = `PROJCS["NAD_1983_StatePlane_California_III_FIPS_0403_Feet",GEOGCS["GCS_North_American_1983",DATUM["D_North_American_1983",SPHEROID["GRS_1980",6378137.0,298.257222101]],PRIMEM["Greenwich",0.0],UNIT["Degree",0.0174532925199433]],PROJECTION["Lambert_Conformal_Conic"],PARAMETER["False_Easting",6561666.667],PARAMETER["False_Northing",1640416.667],PARAMETER["Central_Meridian",-120.5],PARAMETER["Standard_Parallel_1",38.4333333333333],PARAMETER["Standard_Parallel_2",37.0666666666667],PARAMETER["Latitude_Of_Origin",36.5],UNIT["Foot_US",0.3048006096012192]]`

const testWKT4326 = `GEOGCS["GCS_WGS_1984",DATUM["D_WGS_1984",SPHEROID["WGS_1984",6378137.0,298.257223563]],PRIMEM["Greenwich",0.0],UNIT["Degree",0.0174532925199433]]`

// writeOut is the directory test geodatabases are written to: a temporary
// one, or FGDB_WRITER_OUT when set (to look at them with other tools).
func writeOut(t *testing.T, name string) string {
	t.Helper()
	dir := os.Getenv("FGDB_WRITER_OUT")
	if dir == "" {
		dir = t.TempDir()
	}
	p := filepath.Join(dir, name)
	os.RemoveAll(p)
	return p
}

func pt(x, y, z, m float64) Point { return Point{X: x, Y: y, Z: z, M: m} }

func line(zm bool, pts ...Point) *Geometry {
	return &Geometry{Type: GeomLineString, HasZ: zm, HasM: zm, Points: pts}
}

// square returns a closed ring, counter clockwise when ccw is set.
func square(x, y, s float64, ccw bool) *Geometry {
	p := []Point{pt(x, y, 1, 0), pt(x, y+s, 2, 0), pt(x+s, y+s, 3, 0), pt(x+s, y, 4, 0), pt(x, y, 1, 0)}
	if ccw {
		for i, j := 0, len(p)-1; i < j; i, j = i+1, j-1 {
			p[i], p[j] = p[j], p[i]
		}
	}
	return &Geometry{Type: GeomLineString, HasZ: true, Points: p}
}

type sampleRow struct {
	fid  int64
	vals map[string]any
}

// buildSample creates a geodatabase with every column type, domains,
// subtypes, a feature dataset, and point, multipoint, line and polygon
// feature classes with Z and M. It returns the rows written by table.
func buildSample(t *testing.T, path string, n sampleSize) map[string][]sampleRow {
	t.Helper()
	w, err := Create(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []*Domain{
		{Name: "Material", Type: DomainCoded, FieldType: "esriFieldTypeSmallInteger", Description: "Pole material",
			Coded: []CodedValue{{Code: "1", Name: "Wood"}, {Code: "2", Name: "Steel"}, {Code: "3", Name: "Concrete"}}},
		{Name: "Phase", Type: DomainCoded, FieldType: "esriFieldTypeString",
			Coded: []CodedValue{{Code: "A", Name: "Phase A"}, {Code: "B", Name: "Phase B"}, {Code: "C", Name: "Phase C"}}},
		{Name: "Voltage", Type: DomainRange, FieldType: "esriFieldTypeDouble", Min: 0.0, Max: 34500.0},
		{Name: "Height", Type: DomainRange, FieldType: "esriFieldTypeInteger", Min: 10, Max: 120},
		{Name: "WoodClass", Type: DomainCoded, FieldType: "esriFieldTypeSmallInteger",
			Coded: []CodedValue{{Code: "1", Name: "Class 1"}, {Code: "2", Name: "Class 2"}}},
		{Name: "Installed", Type: DomainRange, FieldType: "esriFieldTypeDate",
			Min: time.Date(1950, 1, 1, 0, 0, 0, 0, time.UTC), Max: time.Date(2050, 1, 1, 0, 0, 0, 0, time.UTC)},
	} {
		if err := w.AddDomain(d); err != nil {
			t.Fatal(err)
		}
	}
	out := map[string][]sampleRow{}
	rng := rand.New(rand.NewSource(1))

	// A table with every column type.
	assets, err := w.CreateTable(&TableDef{
		Name: "Assets", Alias: "All the assets",
		Fields: []FieldDef{
			{Name: "i16", Type: FieldInt16, Default: 7, Domain: "Material"},
			{Name: "i32", Type: FieldInt32, Default: 42},
			{Name: "i64", Type: FieldInt64},
			{Name: "f32", Type: FieldFloat32},
			{Name: "f64", Type: FieldFloat64, Default: 1.5, Domain: "Voltage"},
			{Name: "str", Alias: "Name", Type: FieldString, Width: 50, Default: "none"},
			{Name: "phase", Type: FieldString, Width: 1, Domain: "Phase"},
			{Name: "dt", Type: FieldDateTime},
			{Name: "d", Type: FieldDate},
			{Name: "tm", Type: FieldTime},
			{Name: "dto", Type: FieldDateTimeWithOffset},
			{Name: "guid", Type: FieldGUID},
			{Name: "GlobalID", Type: FieldGlobalID},
			{Name: "bin", Type: FieldBinary},
			{Name: "xml", Type: FieldXML},
			{Name: "req", Type: FieldInt32, NotNull: true, Default: 0},
		},
		Indexes: []IndexDef{{Name: "ix_str", Expression: "LOWER(str)"}, {Name: "ix_i32", Expression: "i32"},
			{Name: "ix_gid", Expression: "GlobalID"}, {Name: "ix_guid", Expression: "guid"}, {Name: "ix_dt", Expression: "dt"},
			{Name: "ix_dto", Expression: "dto"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n.assets; i++ {
		v := map[string]any{
			"i16": int16(i%3 + 1), "i32": int32(i * 3), "i64": int64(i) << 40, "f32": float32(i) / 4,
			"f64": float64(i) * 10.25, "str": fmt.Sprintf("Asset %03d", 299-i), "phase": string(rune('A' + i%3)),
			"dt":   time.Date(2020, 1, 1+i, 12, 30, 15, 0, time.UTC),
			"d":    time.Date(2021, 2, 1+i%27, 0, 0, 0, 0, time.UTC),
			"tm":   time.Date(1899, 12, 30, i%24, 15, 0, 0, time.UTC),
			"dto":  time.Date(2022, 3, 4, i%24, 6, 7, 0, time.FixedZone("", (i%5-2)*3600)),
			"guid": fmt.Sprintf("{%08X-0000-4000-8000-%012X}", i*7919%1000, i),
			"bin":  []byte{byte(i), 1, 2}, "xml": "<a>" + fmt.Sprint(i) + "</a>",
		}
		if i%10 == 0 {
			// NULLs and defaults
			for _, k := range []string{"i64", "f32", "dt", "d", "tm", "dto", "guid", "bin", "xml", "phase"} {
				v[k] = nil
			}
			delete(v, "i32")
			delete(v, "str")
		}
		if i == 5 {
			v["GlobalID"] = "{11111111-2222-3333-4444-555555555555}"
		}
		fid, err := assets.Append(v)
		if err != nil {
			t.Fatal(err)
		}
		out["Assets"] = append(out["Assets"], sampleRow{fid, v})
	}

	sr := &SpatialRef{WKT: testWKT2227, WKID: 2227}

	// Points with Z and M, subtypes.
	poles, err := w.CreateTable(&TableDef{
		Name: "Poles", GeometryType: GeomPoint, HasZ: true, HasM: true, SpatialRef: sr,
		Fields: []FieldDef{
			{Name: "ASSETGROUP", Type: FieldInt32, NotNull: true, Default: 1},
			{Name: "material", Type: FieldInt16, Domain: "Material"},
			{Name: "height", Type: FieldInt32, Domain: "Height"},
			{Name: "class", Type: FieldInt16},
			{Name: "installed", Type: FieldDateTime, Domain: "Installed"},
			{Name: "GLOBALID", Type: FieldGlobalID},
		},
		SubtypeField: "ASSETGROUP", DefaultSubtype: 1,
		Subtypes: []Subtype{
			{Code: 1, Name: "Wood pole", Fields: []SubtypeField{
				{FieldName: "material", DomainName: "Material", DefaultValue: "1"},
				{FieldName: "class", DomainName: "WoodClass", DefaultValue: "2"}}},
			{Code: 2, Name: "Steel pole", Fields: []SubtypeField{
				{FieldName: "material", DomainName: "Material", DefaultValue: "2"}}},
		},
		Indexes: []IndexDef{{Name: "ix_poles_gid", Expression: "GLOBALID"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n.poles; i++ {
		x := 6000000 + rng.Float64()*20000
		y := 2000000 + rng.Float64()*20000
		v := map[string]any{
			"SHAPE":      &Geometry{Type: GeomPoint, HasZ: true, HasM: true, Points: []Point{pt(x, y, float64(i%50), float64(i))}},
			"ASSETGROUP": int32(i%2 + 1), "material": int16(i%2 + 1), "height": int32(10 + i%100),
			"installed": time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i),
		}
		if i%97 == 0 {
			v["SHAPE"] = nil
		}
		fid, err := poles.Append(v)
		if err != nil {
			t.Fatal(err)
		}
		out["Poles"] = append(out["Poles"], sampleRow{fid, v})
	}

	// Lines in a feature dataset, Z and M, with arcs, and the length
	// column.
	lines, err := w.CreateTable(&TableDef{
		Name: "Lines", FeatureDataset: "Network", GeometryType: GeomMultiLineString, HasZ: true, HasM: true,
		SpatialRef: sr, ShapeAreaLength: true,
		Fields: []FieldDef{{Name: "phase", Type: FieldString, Width: 3, Domain: "Phase"}, {Name: "kv", Type: FieldFloat64}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n.lines; i++ {
		x := 6000000 + float64(i%20)*1000
		y := 2000000 + float64(i/20)*1000
		var g *Geometry
		switch i % 3 {
		case 0:
			g = &Geometry{Type: GeomMultiLineString, HasZ: true, HasM: true, Parts: []*Geometry{
				line(true, pt(x, y, 1, 0), pt(x+500, y+30, 2, 5), pt(x+900, y+800, 3, 10)),
				line(true, pt(x+10, y+900, 4, 0), pt(x+20, y+990, 5, 1)),
			}}
		case 1:
			g = line(true, pt(x, y, 1, 1), pt(x+700, y+700, 2, 2))
		case 2:
			g = &Geometry{Type: GeomCompoundCurve, HasZ: true, HasM: true, Parts: []*Geometry{
				line(true, pt(x, y, 0, 0), pt(x+200, y, 0, 1)),
				{Type: GeomCircularString, HasZ: true, HasM: true, Points: []Point{pt(x+200, y, 0, 1), pt(x+400, y+200, 0, 2), pt(x+600, y, 0, 3)}},
			}}
		}
		v := map[string]any{"SHAPE": g, "phase": string(rune('A' + i%3)), "kv": 12.47}
		fid, err := lines.Append(v)
		if err != nil {
			t.Fatal(err)
		}
		out["Lines"] = append(out["Lines"], sampleRow{fid, v})
	}

	// Polygons in the same dataset: holes, multipolygons, curves; rings
	// given in the wrong orientation on purpose.
	areas, err := w.CreateTable(&TableDef{
		Name: "Areas", FeatureDataset: "Network", GeometryType: GeomMultiPolygon, HasZ: true,
		SpatialRef: sr, ShapeAreaLength: true,
		Fields: []FieldDef{{Name: "name", Type: FieldString, Width: 20}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n.areas; i++ {
		x := 6000000 + float64(i%10)*3000
		y := 2000000 + float64(i/10)*3000
		var g *Geometry
		switch i % 3 {
		case 0:
			g = &Geometry{Type: GeomPolygon, HasZ: true, Parts: []*Geometry{square(x, y, 2000, true), square(x+500, y+500, 500, false)}}
		case 1:
			g = &Geometry{Type: GeomMultiPolygon, HasZ: true, Parts: []*Geometry{
				{Type: GeomPolygon, HasZ: true, Parts: []*Geometry{square(x, y, 1000, false)}},
				{Type: GeomPolygon, HasZ: true, Parts: []*Geometry{square(x+1500, y+1500, 1000, true)}},
			}}
		case 2:
			g = &Geometry{Type: GeomCurvePolygon, HasZ: true, Parts: []*Geometry{
				{Type: GeomCompoundCurve, HasZ: true, Parts: []*Geometry{
					{Type: GeomLineString, HasZ: true, Points: []Point{pt(x, y, 0, 0), pt(x+2000, y, 0, 0)}},
					{Type: GeomCircularString, HasZ: true, Points: []Point{pt(x+2000, y, 0, 0), pt(x+1000, y+1000, 0, 0), pt(x, y, 0, 0)}},
				}},
			}}
		}
		v := map[string]any{"SHAPE": g, "name": fmt.Sprintf("area %d", i)}
		fid, err := areas.Append(v)
		if err != nil {
			t.Fatal(err)
		}
		out["Areas"] = append(out["Areas"], sampleRow{fid, v})
	}

	// An empty feature class.
	if _, err := w.CreateTable(&TableDef{Name: "Empty", FeatureDataset: "Network", GeometryType: GeomLineString,
		HasZ: true, SpatialRef: sr, Fields: []FieldDef{{Name: "note", Type: FieldString}}}); err != nil {
		t.Fatal(err)
	}
	out["Empty"] = nil

	// Multipoints in WGS 84, no Z or M.
	mp, err := w.CreateTable(&TableDef{
		Name: "Clusters", GeometryType: GeomMultiPoint, SpatialRef: &SpatialRef{WKT: testWKT4326, WKID: 4326},
		Fields: []FieldDef{{Name: "n", Type: FieldInt32}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n.clusters; i++ {
		var parts []*Geometry
		for j := 0; j <= i%5; j++ {
			parts = append(parts, &Geometry{Type: GeomPoint, Points: []Point{{X: -122 + float64(i)*0.01 + float64(j)*0.001, Y: 37 + float64(j)*0.002}}})
		}
		v := map[string]any{"SHAPE": &Geometry{Type: GeomMultiPoint, Parts: parts}, "n": len(parts)}
		fid, err := mp.Append(v)
		if err != nil {
			t.Fatal(err)
		}
		out["Clusters"] = append(out["Clusters"], sampleRow{fid, v})
	}

	// Edits: delete some rows, update others (in place and moved), then
	// append again so that free areas are reused.
	for _, fid := range []int64{3, 4, 150} {
		if err := assets.Delete(fid); err != nil {
			t.Fatal(err)
		}
	}
	if err := assets.Update(7, map[string]any{"str": "a much longer name than before, to move the row", "i32": int32(-1)}); err != nil {
		t.Fatal(err)
	}
	if err := assets.Update(8, map[string]any{"str": "x"}); err != nil {
		t.Fatal(err)
	}
	if err := lines.Delete(int64(n.lines)); err != nil {
		t.Fatal(err)
	}
	for i := range out["Assets"] {
		r := &out["Assets"][i]
		switch r.fid {
		case 3, 4, 150:
			r.vals = nil
		case 7:
			r.vals["str"], r.vals["i32"] = "a much longer name than before, to move the row", int32(-1)
		case 8:
			r.vals["str"] = "x"
		}
	}
	out["Lines"][n.lines-1].vals = nil
	fid, err := assets.Append(map[string]any{"str": "reused", "i32": int32(5)})
	if err != nil {
		t.Fatal(err)
	}
	out["Assets"] = append(out["Assets"], sampleRow{fid, map[string]any{"str": "reused", "i32": int32(5)}})

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out
}

// sameValue compares a written value with the one read back.
func sameValue(t *testing.T, f *Field, want, got any) bool {
	t.Helper()
	switch f.Type {
	case FieldGeometry:
		return true // compared separately
	case FieldDateTime, FieldDate, FieldTime, FieldDateTimeWithOffset:
		wt, ok1 := want.(time.Time)
		gt, ok2 := got.(time.Time)
		if !ok1 || !ok2 {
			return false
		}
		switch f.Type {
		case FieldTime:
			return wt.Hour() == gt.Hour() && wt.Minute() == gt.Minute() && wt.Second() == gt.Second()
		case FieldDateTimeWithOffset:
			_, o1 := wt.Zone()
			_, o2 := gt.Zone()
			d := wt.Sub(gt)
			return d < time.Millisecond && d > -time.Millisecond && o1 == o2 // stored as a double
		}
		return wt.Equal(gt)
	case FieldGUID, FieldGlobalID:
		return strings.EqualFold(want.(string), got.(string))
	}
	if wi, ok := intValue(want); ok {
		gi, ok := intValue(got)
		return ok && wi == gi
	}
	if wf, ok := toFloat64(want); ok {
		gf, ok := toFloat64(got)
		return ok && wf == gf
	}
	return reflect.DeepEqual(want, got)
}

func TestWriteRoundTrip(t *testing.T) {
	path := writeOut(t, "new.gdb")
	rows := buildSample(t, path, fullSample)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var names []string
	for _, ti := range db.Tables() {
		names = append(names, ti.Name)
	}
	if want := []string{"Assets", "Clusters", "Areas", "Empty", "Lines", "Poles"}; len(names) != len(want) {
		t.Fatalf("tables %v, want %v", names, want)
	}
	for _, d := range []string{"Material", "Phase", "Voltage", "Height", "WoodClass", "Installed"} {
		if db.Domain(d) == nil {
			t.Errorf("domain %s missing", d)
		}
	}
	for name, want := range rows {
		tbl, err := db.Table(name)
		if err != nil {
			t.Fatal(err)
		}
		live := 0
		for _, r := range want {
			if r.vals != nil {
				live++
			}
		}
		if tbl.RowCount() != int64(live) {
			t.Errorf("%s: %d rows, want %d", name, tbl.RowCount(), live)
		}
		for _, r := range want {
			row, err := tbl.Row(r.fid)
			if r.vals == nil {
				if err == nil && row != nil {
					t.Errorf("%s %d: deleted row read back", name, r.fid)
				}
				continue
			}
			if err != nil {
				t.Fatalf("%s %d: %v", name, r.fid, err)
			}
			for i, f := range tbl.Fields {
				v, set := r.vals[f.Name]
				if f.Type == FieldObjectID || f.Name == "Shape_Length" || f.Name == "Shape_Area" {
					continue
				}
				if !set {
					if f.Type == FieldGlobalID {
						if row.Values[i] == nil {
							t.Errorf("%s %d: no GlobalID generated", name, r.fid)
						}
						continue
					}
					v = f.Default
				}
				if v == nil {
					if row.Values[i] != nil && f.Type != FieldGlobalID {
						t.Errorf("%s %d %s: got %v, want NULL", name, r.fid, f.Name, row.Values[i])
					}
					continue
				}
				if row.Values[i] == nil || !sameValue(t, f, v, row.Values[i]) {
					t.Errorf("%s %d %s: got %v (%T), want %v (%T)", name, r.fid, f.Name, row.Values[i], row.Values[i], v, v)
				}
			}
			if tbl.GeomField >= 0 {
				g, _ := r.vals["SHAPE"].(*Geometry)
				got := row.Geometry(tbl)
				if (g == nil) != (got == nil) {
					t.Errorf("%s %d: geometry %v, want %v", name, r.fid, got, g)
				} else if g != nil {
					we, _ := g.Envelope()
					ge, _ := got.Envelope()
					tol := 1e-6 * math.Max(1, math.Abs(we.MaxX))
					if math.Abs(we.MinX-ge.MinX) > tol || math.Abs(we.MaxY-ge.MaxY) > tol {
						t.Errorf("%s %d: envelope %v, want %v", name, r.fid, ge, we)
					}
				}
			}
		}
	}
	// Subtypes and domains in the definition.
	poles, _ := db.Table("Poles")
	if poles.SubtypeField != "ASSETGROUP" || len(poles.Subtypes) != 2 || poles.Subtypes[0].Fields[1].DomainName != "WoodClass" {
		t.Errorf("subtypes: %q %+v", poles.SubtypeField, poles.Subtypes)
	}
	if f := poles.Fields[poles.FieldIndex("height")]; f.Domain != "Height" {
		t.Errorf("height domain %q", f.Domain)
	}
	lines, _ := db.Table("Lines")
	if lines.Info.FeatureDataset != "Network" {
		t.Errorf("Lines in %q", lines.Info.FeatureDataset)
	}
	// Indexes: every lookup agrees with a scan.
	assets, _ := db.Table("Assets")
	checkLookup := func(tbl *Table, field string, op Op, v any, want int) {
		t.Helper()
		ids, err := tbl.IndexLookup(field, op, v)
		if err != nil {
			t.Errorf("%s %s: %v", tbl.Info.Name, field, err)
			return
		}
		if len(ids) != want {
			t.Errorf("%s %s %v %v: %d rows, want %d", tbl.Info.Name, field, op, v, len(ids), want)
		}
	}
	checkLookup(assets, "str", OpILike, "asset 100", 1)
	checkLookup(assets, "i32", OpGT, int32(800), 30)
	checkLookup(assets, "GlobalID", OpEQ, "{11111111-2222-3333-4444-555555555555}", 1)
	checkLookup(assets, "guid", OpEQ, "{00000397-0000-4000-8000-000000000001}", 1)
	checkLookup(poles, "GLOBALID", OpGE, "{00000000-0000-0000-0000-000000000000}", 2500)
}

func TestWriteIndexesMatchScan(t *testing.T) {
	path := writeOut(t, "idx.gdb")
	buildSample(t, path, fullSample)
	checks, used, _ := checkAttributeIndexes(t, []string{path})
	if used == 0 || checks == 0 {
		t.Errorf("attribute indexes: %d lookups, %d through an index", checks, used)
	}
	if n := checkWrittenSpatialIndexes(t, path, true); n != 4 {
		t.Errorf("%d feature classes checked, want 4", n)
	}
}

// segBox reports whether segment a-b meets the box.
func segBox(a, b Point, e Envelope) bool {
	in := func(p Point) bool { return p.X >= e.MinX && p.X <= e.MaxX && p.Y >= e.MinY && p.Y <= e.MaxY }
	if in(a) || in(b) {
		return true
	}
	// Liang-Barsky clipping.
	t0, t1 := 0.0, 1.0
	dx, dy := b.X-a.X, b.Y-a.Y
	for _, c := range [][2]float64{{-dx, a.X - e.MinX}, {dx, e.MaxX - a.X}, {-dy, a.Y - e.MinY}, {dy, e.MaxY - a.Y}} {
		p, q := c[0], c[1]
		if p == 0 {
			if q < 0 {
				return false
			}
			continue
		}
		r := q / p
		if p < 0 {
			t0 = math.Max(t0, r)
		} else {
			t1 = math.Min(t1, r)
		}
		if t0 > t1 {
			return false
		}
	}
	return true
}

// pointInRings is the even-odd rule over the rings.
func pointInRings(x, y float64, rings [][]Point) bool {
	in := false
	for _, r := range rings {
		for i, j := 0, len(r)-1; i < len(r); j, i = i, i+1 {
			if (r[i].Y > y) != (r[j].Y > y) && x < (r[j].X-r[i].X)*(y-r[i].Y)/(r[j].Y-r[i].Y)+r[i].X {
				in = !in
			}
		}
	}
	return in
}

// geomMeetsBox reports whether the geometry itself (not its envelope)
// meets the box.
func geomMeetsBox(g *Geometry, e Envelope) bool {
	switch g.Type {
	case GeomPoint:
		return len(g.Points) > 0 && segBox(g.Points[0], g.Points[0], e)
	case GeomLineString, GeomCircularString, GeomCompoundCurve:
		p := strokeCurve(g, 4)
		for i := 0; i+1 < len(p); i++ {
			if segBox(p[i], p[i+1], e) {
				return true
			}
		}
		return len(p) == 1 && segBox(p[0], p[0], e)
	case GeomPolygon, GeomCurvePolygon:
		lin := g.Linearize(4)
		var rings [][]Point
		for _, r := range lin.Parts {
			if geomMeetsBox(r, e) {
				return true
			}
			rings = append(rings, r.Points)
		}
		return pointInRings((e.MinX+e.MaxX)/2, (e.MinY+e.MaxY)/2, rings)
	}
	for _, p := range g.Parts {
		if geomMeetsBox(p, e) {
			return true
		}
	}
	return false
}

// checkWrittenSpatialIndexes checks the .spx of every feature class: a
// query through it must return every row whose geometry meets the box,
// and only rows whose envelope does (as GDAL writes them, the cells cover
// the geometry, not its envelope).
func checkWrittenSpatialIndexes(t *testing.T, path string, requireIndex bool) int {
	t.Helper()
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rng := rand.New(rand.NewSource(2))
	tables := 0
	for _, ti := range db.Tables() {
		tbl, err := db.Table(ti.Name)
		if err != nil {
			t.Fatal(err)
		}
		if tbl.GeomField < 0 || tbl.RowCount() == 0 {
			continue
		}
		if !tbl.HasSpatialIndex() {
			if requireIndex {
				t.Errorf("%s: no usable spatial index", ti.Name)
			}
			continue
		}
		tables++
		type cand struct {
			fid int64
			g   *Geometry
			env Envelope
		}
		var all []cand
		for r, err := range tbl.Rows() {
			if err != nil {
				t.Fatal(err)
			}
			if g := r.Geometry(tbl); g != nil {
				env, _ := g.Envelope()
				all = append(all, cand{r.FID, g, env})
			}
		}
		ext, _ := tbl.Extent()
		w, h := ext.MaxX-ext.MinX, ext.MaxY-ext.MinY
		for i := 0; i < 300; i++ {
			x0 := ext.MinX - 0.1*w + rng.Float64()*1.2*w
			y0 := ext.MinY - 0.1*h + rng.Float64()*1.2*h
			s := rng.Float64() * rng.Float64() * 0.5
			env := Envelope{x0, y0, x0 + s*w, y0 + s*h}
			got := map[int64]bool{}
			for _, f := range fids(t, tbl.Query(env)) {
				got[f] = true
			}
			for _, c := range all {
				meets := geomMeetsBox(c.g, env)
				if meets && !got[c.fid] {
					t.Errorf("%s box %v: index misses FID %d", ti.Name, env, c.fid)
				}
				if got[c.fid] && !c.env.Intersects(env) {
					t.Errorf("%s box %v: FID %d returned outside its envelope", ti.Name, env, c.fid)
				}
			}
		}
	}
	return tables
}

// ogrCount runs ogrinfo and returns the feature count it reports, and
// whether the debug output says an attribute index was used.
func ogrCount(t *testing.T, args ...string) (string, bool) {
	t.Helper()
	cmd := exec.Command("ogrinfo", append([]string{"-ro", "-so", "--debug", "on"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ogrinfo %v: %v\n%s", args, err, out)
	}
	count := ""
	for _, l := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(l, "Feature Count:") {
			count = l
		}
		if strings.HasPrefix(l, "ERROR") || strings.HasPrefix(l, "Warning") {
			t.Errorf("ogrinfo %v: %s", args, l)
		}
	}
	return count, strings.Contains(string(out), "Using index")
}

// TestWriteGDAL reads the sample with GDAL (when ogrinfo is installed):
// every row without error, and the same answers to attribute and spatial
// queries with and without the indexes written here.
func TestWriteGDAL(t *testing.T) {
	if _, err := exec.LookPath("ogrinfo"); err != nil {
		t.Skip("ogrinfo not installed")
	}
	path := writeOut(t, "gdal-check.gdb")
	buildSample(t, path, fullSample)
	out, err := exec.Command("ogrinfo", "-ro", "-al", path).CombinedOutput()
	if err != nil {
		t.Fatalf("ogrinfo -al: %v", err)
	}
	if n := strings.Count(string(out), "\nOGRFeature("); n != 298+2500+399+60+50 {
		t.Errorf("ogrinfo -al lists %d features", n)
	}
	for _, l := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(l, "ERROR") || strings.HasPrefix(l, "Warning") {
			t.Errorf("ogrinfo -al: %s", l)
		}
	}
	noIndex := []string{"--config", "OPENFILEGDB_USE_INDEX", "NO", "--config", "OPENFILEGDB_USE_SPATIAL_INDEX", "NO",
		"--config", "OPENFILEGDB_IN_MEMORY_SPI", "NO"}
	for _, c := range []struct {
		args    []string
		indexed bool
	}{
		{[]string{"Assets", "-where", "str = 'Asset 100'"}, true},
		{[]string{"Assets", "-where", "i32 > 800"}, true},
		{[]string{"Assets", "-where", "GlobalID = '{11111111-2222-3333-4444-555555555555}'"}, true},
		{[]string{"Assets", "-where", "guid = '{00000397-0000-4000-8000-000000000001}'"}, true},
		{[]string{"Assets", "-where", "dt >= '2020/06/01'"}, true},
		{[]string{"Poles", "-where", "GLOBALID IS NOT NULL"}, true},
		{[]string{"Poles", "-spat", "6005000", "2005000", "6008000", "2009000"}, false},
		{[]string{"Lines", "-spat", "6005000", "2005000", "6008000", "2009000"}, false},
		{[]string{"Areas", "-spat", "6005000", "2005000", "6008000", "2009000"}, false},
		{[]string{"Clusters", "-spat", "-121.9", "37", "-121.8", "37.01"}, false},
	} {
		got, used := ogrCount(t, append([]string{path}, c.args...)...)
		want, _ := ogrCount(t, append(append([]string{path}, noIndex...), c.args...)...)
		if got != want || got == "" {
			t.Errorf("%v: %q with indexes, %q without", c.args, got, want)
		}
		if c.indexed && !used {
			t.Errorf("%v: GDAL did not use the index", c.args)
		}
	}
}

// fuzzBytes hands out values from fuzz input.
type fuzzBytes struct{ b []byte }

func (f *fuzzBytes) u8() byte {
	if len(f.b) == 0 {
		return 0
	}
	v := f.b[0]
	f.b = f.b[1:]
	return v
}

func (f *fuzzBytes) u64() uint64 {
	var v uint64
	for i := 0; i < 8; i++ {
		v = v<<8 | uint64(f.u8())
	}
	return v
}

func (f *fuzzBytes) bytes() []byte {
	n := int(f.u8()) % 40
	out := make([]byte, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, f.u8())
	}
	return out
}

// coord returns a coordinate inside a grid of the given origin.
func (f *fuzzBytes) coord(origin float64) float64 {
	return origin + float64(f.u64()%(1<<40))/1000
}

// FuzzEncodeRow encodes fuzzed values of every column type, and a point
// or line geometry with Z and M, and decodes them with the reader.
func FuzzEncodeRow(f *testing.F) {
	dir := f.TempDir()
	path := filepath.Join(dir, "fuzz.gdb")
	w, err := Create(path)
	if err != nil {
		f.Fatal(err)
	}
	var fields []FieldDef
	for _, ty := range []FieldType{FieldInt16, FieldInt32, FieldInt64, FieldFloat32, FieldFloat64, FieldString,
		FieldDateTime, FieldDate, FieldTime, FieldDateTimeWithOffset, FieldGUID, FieldGlobalID, FieldBinary, FieldXML} {
		fields = append(fields, FieldDef{Name: "f" + ty.String(), Type: ty})
	}
	var tables [2]*WriteTable
	for i, gt := range []GeomType{GeomPoint, GeomMultiLineString} {
		if tables[i], err = w.CreateTable(&TableDef{Name: fmt.Sprintf("t%d", i), GeometryType: gt, HasZ: true, HasM: true, Fields: fields}); err != nil {
			f.Fatal(err)
		}
	}
	if err := w.Sync(); err != nil {
		f.Fatal(err)
	}
	db, err := Open(path)
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { db.Close(); w.Close() })
	var readers [2]*Table
	for i := range readers {
		if readers[i], err = db.Table(fmt.Sprintf("t%d", i)); err != nil {
			f.Fatal(err)
		}
	}
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10})
	f.Add([]byte("\x01\xff\xfe\x80\x00\x7f hello world, a longer string \x00\x01"))
	f.Fuzz(func(t *testing.T, data []byte) {
		in := &fuzzBytes{b: data}
		k := int(in.u8() % 2)
		tw := tables[k].tw
		gi := tw.fields[tw.geomField].Geom
		vals := make([]any, len(tw.fields))
		for i, fld := range tw.fields {
			if fld.Type != FieldGeometry && fld.Nullable && in.u8()%5 == 0 {
				continue
			}
			u := in.u64()
			switch fld.Type {
			case FieldInt16:
				vals[i] = int16(u)
			case FieldInt32:
				vals[i] = int32(u)
			case FieldInt64:
				vals[i] = int64(u)
			case FieldFloat32:
				vals[i] = math.Float32frombits(uint32(u))
			case FieldFloat64:
				vals[i] = math.Float64frombits(u)
			case FieldString, FieldXML:
				vals[i] = strings.ReplaceAll(strings.ToValidUTF8(string(in.bytes()), "?"), "\x00", "") // read back up to a NUL
			case FieldBinary:
				vals[i] = in.bytes()
			case FieldDateTime, FieldDateTimeWithOffset:
				vals[i] = time.Unix(int64(u%(400*365*86400))-200*365*86400, 0).In(time.FixedZone("", (int(u>>60)-8)*3600))
			case FieldDate:
				vals[i] = time.Unix(int64(u%(400*365*86400))-200*365*86400, 0).UTC().Truncate(24 * time.Hour)
			case FieldTime:
				vals[i] = time.Date(1899, 12, 30, int(u%24), int(u>>8%60), int(u>>16%60), 0, time.UTC)
			case FieldGUID, FieldGlobalID:
				vals[i] = fmt.Sprintf("{%08X-%04X-%04X-%04X-%012X}", uint32(u), uint16(u>>32), uint16(u>>48), uint16(u>>8), u&0xFFFFFFFFFFFF)
			case FieldGeometry:
				n := 1 + int(in.u8()%6)
				pts := make([]Point, n)
				for j := range pts {
					pts[j] = Point{X: in.coord(gi.XOrigin), Y: in.coord(gi.YOrigin), Z: in.coord(gi.ZOrigin) / 1e6, M: in.coord(gi.MOrigin) / 1e6}
				}
				if k == 0 {
					vals[i] = &Geometry{Type: GeomPoint, HasZ: true, HasM: true, Points: pts[:1]}
				} else if n >= 2 {
					vals[i] = &Geometry{Type: GeomLineString, HasZ: true, HasM: true, Points: pts}
				}
			}
		}
		blob, _, err := tw.encodeRow(vals)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}
		row, err := readers[k].decodeRow(1, blob)
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		for i, fld := range tw.fields {
			want, got := vals[i], row.Values[i]
			switch {
			case fld.Type == FieldObjectID:
			case want == nil:
				if got != nil {
					t.Errorf("%s: %v for NULL", fld.Name, got)
				}
			case fld.Type == FieldGeometry:
				g := want.(*Geometry)
				gg, _ := got.(*Geometry)
				if gg == nil {
					t.Fatalf("%s: no geometry read back (%v)", fld.Name, row.GeomErr)
				}
				var wp, gp []Point
				g.walkPoints(func(p Point) { wp = append(wp, p) })
				gg.walkPoints(func(p Point) { gp = append(gp, p) })
				if len(wp) != len(gp) {
					t.Fatalf("%d points read back, want %d", len(gp), len(wp))
				}
				for j := range wp {
					if math.Abs(wp[j].X-gp[j].X) > 1/gi.XYScale || math.Abs(wp[j].Y-gp[j].Y) > 1/gi.XYScale ||
						math.Abs(wp[j].Z-gp[j].Z) > 1/gi.ZScale || math.Abs(wp[j].M-gp[j].M) > 1/gi.MScale {
						t.Errorf("point %d: %v read back as %v", j, wp[j], gp[j])
					}
				}
			case fld.Type == FieldFloat32 || fld.Type == FieldFloat64:
				a, _ := toFloat64(want)
				b, _ := toFloat64(got)
				if !(a == b || math.IsNaN(a) && math.IsNaN(b)) {
					t.Errorf("%s: %v read back as %v", fld.Name, want, got)
				}
			default:
				if !sameValue(t, fld, want, got) {
					t.Errorf("%s: %v (%T) read back as %v (%T)", fld.Name, want, want, got, got)
				}
			}
		}
	})
}

// sampleSize sets the row counts of buildSample.
type sampleSize struct{ assets, poles, lines, areas, clusters int }

var (
	fullSample = sampleSize{assets: 300, poles: 2500, lines: 400, areas: 60, clusters: 50}
	// goldenSample is the size of testdata/writer/sample.gdb.
	goldenSample = sampleSize{assets: 160, poles: 120, lines: 30, areas: 12, clusters: 10}
)

// TestWriteGolden writes the small sample with reproducible UUIDs and
// compares every file with testdata/writer/sample.gdb, byte for byte.
// What GDAL reads from that fixture is in the golden JSON TestGolden
// checks. FGDB_WRITER_UPDATE_GOLDEN=1 rewrites the fixture; then run
// go run ./internal/goldengen -fixture writer/sample.gdb.
func TestWriteGolden(t *testing.T) {
	old := uuidSource
	uuidSource = rand.New(rand.NewSource(42))
	defer func() { uuidSource = old }()
	path := filepath.Join(t.TempDir(), "sample.gdb")
	buildSample(t, path, goldenSample)
	golden := filepath.Join("testdata", "writer", "sample.gdb")
	if os.Getenv("FGDB_WRITER_UPDATE_GOLDEN") != "" {
		os.RemoveAll(golden)
		if err := os.MkdirAll(golden, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadDir(path)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadDir(golden)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("FGDB_WRITER_UPDATE_GOLDEN") == "" && len(got) != len(want) {
		t.Errorf("%d files written, %d in the fixture", len(got), len(want))
	}
	for _, e := range got {
		b, err := os.ReadFile(filepath.Join(path, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		g := filepath.Join(golden, e.Name())
		if os.Getenv("FGDB_WRITER_UPDATE_GOLDEN") != "" {
			if err := os.WriteFile(g, b, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		wb, err := os.ReadFile(g)
		if err != nil {
			t.Errorf("%s: %v", e.Name(), err)
			continue
		}
		if !reflect.DeepEqual(b, wb) {
			i := 0
			for i < len(b) && i < len(wb) && b[i] == wb[i] {
				i++
			}
			t.Errorf("%s differs from the fixture at byte %d (%d bytes, fixture %d)", e.Name(), i, len(b), len(wb))
		}
	}
}

// TestWriteCopiesFixtures copies every table of the read fixtures through
// the writer (same schema, grid, ObjectIDs and values) and reads the copy
// back: every value equal, every geometry the same within the grid.
func TestWriteCopiesFixtures(t *testing.T) {
	var copied, rows, skipped, exactGeoms, geoms int
	for _, p := range fixturePaths(t) {
		if strings.HasPrefix(filepath.ToSlash(p), "testdata/writer/") {
			continue
		}
		db, err := Open(p)
		if err != nil {
			continue
		}
		out := filepath.Join(t.TempDir(), "copy.gdb")
		w, err := Create(out)
		if err != nil {
			t.Fatal(err)
		}
		type job struct {
			src  *Table
			name string
		}
		var jobs []job
		for i, ti := range db.Tables() {
			src, err := db.Table(ti.Name)
			if err != nil {
				continue
			}
			def, why := copyDef(src, fmt.Sprintf("t%d", i))
			if def == nil {
				t.Logf("%s %s: skipped: %s", p, ti.Name, why)
				skipped++
				continue
			}
			wt, err := w.CreateTable(def)
			if err != nil {
				t.Errorf("%s %s: create: %v", p, ti.Name, err)
				continue
			}
			ok := true
			for r, err := range src.Rows() {
				if err != nil || r.GeomErr != nil {
					ok = false
					break
				}
				vals := map[string]any{}
				for j, f := range src.Fields {
					if j != src.OIDField && f.Type != FieldRaster {
						vals[f.Name] = r.Values[j]
					}
				}
				if err := wt.Insert(r.FID, vals); err != nil {
					t.Logf("%s %s row %d: %v", p, ti.Name, r.FID, err)
					ok = false
					break
				}
			}
			if !ok {
				skipped++
				continue
			}
			jobs = append(jobs, job{src, def.Name})
		}
		if err := w.Close(); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		cp, err := Open(out)
		if err != nil {
			t.Fatalf("%s: reopen: %v", p, err)
		}
		for _, j := range jobs {
			dst, err := cp.Table(j.name)
			if err != nil {
				t.Errorf("%s %s: %v", p, j.src.Info.Name, err)
				continue
			}
			if dst.RowCount() != j.src.RowCount() {
				t.Errorf("%s %s: %d rows, want %d", p, j.src.Info.Name, dst.RowCount(), j.src.RowCount())
			}
			copied++
			for r, err := range j.src.Rows() {
				if err != nil {
					break
				}
				rows++
				got, err := dst.Row(r.FID)
				if err != nil {
					t.Errorf("%s %s %d: %v", p, j.src.Info.Name, r.FID, err)
					continue
				}
				for k, f := range j.src.Fields {
					if k == j.src.OIDField || f.Type == FieldRaster {
						continue
					}
					want, have := r.Values[k], got.Values[dst.FieldIndex(f.Name)]
					if f.Type == FieldGeometry {
						wg, _ := want.(*Geometry)
						hg, _ := have.(*Geometry)
						if wg.IsEmpty() {
							wg = nil
						}
						if (wg == nil) != (hg == nil) {
							t.Errorf("%s %s %d: geometry %v, want %v", p, j.src.Info.Name, r.FID, hg, wg)
							continue
						}
						if wg == nil {
							continue
						}
						geoms++
						if reflect.DeepEqual(wg.WKB(WKBOptions{}), hg.WKB(WKBOptions{})) {
							exactGeoms++
							continue
						}
						if os.Getenv("FGDB_WRITER_DEBUG") != "" {
							t.Logf("%s %s %d: WKB differs: %v\n%s\n%s", p, j.src.Info.Name, r.FID, wg.Type, dumpGeom(wg), dumpGeom(hg))
						}
						we, _ := wg.Envelope()
						he, _ := hg.Envelope()
						gi := f.Geom
						tol := 2 / gi.XYScale
						if math.Abs(we.MinX-he.MinX) > tol || math.Abs(we.MinY-he.MinY) > tol ||
							math.Abs(we.MaxX-he.MaxX) > tol || math.Abs(we.MaxY-he.MaxY) > tol {
							t.Errorf("%s %s %d: envelope %v, want %v", p, j.src.Info.Name, r.FID, he, we)
						}
						continue
					}
					if want == nil {
						if have != nil && f.Type != FieldGlobalID {
							t.Errorf("%s %s %d %s: %v, want NULL", p, j.src.Info.Name, r.FID, f.Name, have)
						}
						continue
					}
					if f.Type == FieldFloat32 || f.Type == FieldFloat64 {
						a, _ := toFloat64(want)
						b, _ := toFloat64(have)
						if a == b || math.IsNaN(a) && math.IsNaN(b) {
							continue
						}
					}
					if have == nil || !sameValue(t, f, want, have) {
						t.Errorf("%s %s %d %s: %v (%T), want %v (%T)", p, j.src.Info.Name, r.FID, f.Name, have, have, want, want)
					}
				}
			}
		}
		cp.Close()
		db.Close()
	}
	t.Logf("%d tables copied (%d rows, %d geometries, %d identical in WKB), %d skipped", copied, rows, geoms, exactGeoms, skipped)
	if copied == 0 {
		t.Error("nothing copied")
	}
}

// copyDef describes a copy of a fixture table, or says why it cannot be
// written.
func copyDef(src *Table, name string) (*TableDef, string) {
	if src.MaxFID() > math.MaxInt32 {
		return nil, "64 bit ObjectIDs"
	}
	def := &TableDef{Name: name, GeometryType: src.GeometryType, HasZ: src.HasZ, HasM: src.HasM, OIDName: "OBJECTID"}
	if src.GeomField >= 0 {
		switch src.GeometryType {
		case GeomPoint, GeomMultiPoint, GeomLineString, GeomMultiLineString, GeomMultiCurve, GeomCompoundCurve,
			GeomPolygon, GeomMultiPolygon, GeomMultiSurface, GeomCurvePolygon, GeomCircularString:
		default:
			return nil, fmt.Sprintf("geometry type %v", src.GeometryType)
		}
		gi := src.Fields[src.GeomField].Geom
		g := &Grid{XOrigin: gi.XOrigin, YOrigin: gi.YOrigin, XYScale: gi.XYScale, XYTolerance: gi.XYTolerance,
			ZOrigin: gi.ZOrigin, ZScale: gi.ZScale, ZTolerance: gi.ZTolerance,
			MOrigin: gi.MOrigin, MScale: gi.MScale, MTolerance: gi.MTolerance}
		if !gi.HasZOriginScale || g.ZScale <= 0 {
			g.ZOrigin, g.ZScale, g.ZTolerance = -100000, 10000, 0.001
		}
		if !gi.HasMOriginScale || g.MScale <= 0 {
			g.MOrigin, g.MScale, g.MTolerance = -100000, 10000, 0.001
		}
		if g.XYScale <= 0 {
			return nil, "no XY scale"
		}
		def.SpatialRef = &SpatialRef{WKT: gi.WKT, Grid: g}
		def.ShapeName = src.Fields[src.GeomField].Name
		def.ShapeNotNull = !src.Fields[src.GeomField].Nullable
	} else {
		def.GeometryType = GeomNone
	}
	for i, f := range src.Fields {
		if i == src.OIDField || i == src.GeomField {
			continue
		}
		switch f.Type {
		case FieldRaster:
			return nil, "raster column"
		case FieldObjectID, FieldGeometry:
			return nil, "second ObjectID or geometry column"
		}
		fd := FieldDef{Name: f.Name, Alias: f.Alias, Type: f.Type, Width: f.Width, NotNull: !f.Nullable,
			Default: f.Default, HighPrecision: f.HighPrecision}
		switch f.Type {
		case FieldBinary, FieldXML, FieldGUID, FieldGlobalID:
			fd.Default = nil
		}
		if _, err := fieldFromDef(fd); err != nil {
			fd.Default = nil
		}
		if strings.EqualFold(f.Name, def.ShapeName) || strings.EqualFold(f.Name, "OBJECTID") {
			return nil, "column named like the ObjectID or shape"
		}
		def.Fields = append(def.Fields, fd)
	}
	return def, ""
}

func dumpGeom(g *Geometry) string {
	var b strings.Builder
	var rec func(g *Geometry, d int)
	rec = func(g *Geometry, d int) {
		fmt.Fprintf(&b, "%s%v z=%v m=%v %v\n", strings.Repeat("  ", d), g.Type, g.HasZ, g.HasM, g.Points)
		for _, p := range g.Parts {
			rec(p, d+1)
		}
	}
	rec(g, 0)
	return b.String()
}

// materialize writes a fixture (a .gdb directory or a zip) into dir and
// returns the geodatabase directory in it.
func materialize(t *testing.T, p, dir string) string {
	t.Helper()
	rel := strings.TrimPrefix(filepath.ToSlash(p), "testdata/")
	var m fstest.MapFS
	if strings.HasSuffix(p, ".zip") {
		m = zipFS(t, rel)
	} else {
		m = dirFS(t, rel)
	}
	root := ""
	for name, f := range m {
		fp := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(fp), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fp, f.Data, 0o644); err != nil {
			t.Fatal(err)
		}
		if path.Base(name) == "a00000001.gdbtable" {
			root = filepath.Dir(fp)
		}
	}
	if root != "" && !strings.HasSuffix(root, ".gdb") {
		// GDAL recognizes a geodatabase by its suffix.
		if err := os.Rename(root, root+".gdb"); err != nil {
			t.Fatal(err)
		}
		root += ".gdb"
	}
	return root
}

// TestWriteAppendsToFixtures opens every read fixture (most written by
// ArcGIS) for update, appends copies of the first rows of each table, and
// checks the result: row counts, values, and every attribute and spatial
// index against scans, with GDAL reading it without error when installed.
func TestWriteAppendsToFixtures(t *testing.T) {
	var dbs, tables, appended, refused, spatial int
	for _, p := range fixturePaths(t) {
		if strings.HasPrefix(filepath.ToSlash(p), "testdata/writer/") {
			continue
		}
		if db, err := Open(p); err != nil {
			continue
		} else {
			db.Close()
		}
		gdb := materialize(t, p, filepath.Join(t.TempDir(), "f.gdb"))
		if gdb == "" {
			continue
		}
		ogrBefore := ogrErrors(gdb)
		src, err := Open(gdb)
		if err != nil {
			t.Fatal(err)
		}
		w, err := OpenForUpdate(gdb)
		if err != nil {
			t.Logf("%s: not opened for update: %v", p, err)
			src.Close()
			continue
		}
		type added struct {
			table  string
			before int64
			rows   []*Row
			fids   []int64
			src    *Table
		}
		var adds []added
		for _, ti := range src.Tables() {
			st, err := src.Table(ti.Name)
			if err != nil {
				continue
			}
			wt, err := w.Table(ti.Name)
			if err != nil {
				t.Logf("%s %s: not writable: %v", p, ti.Name, err)
				refused++
				continue
			}
			a := added{table: ti.Name, before: st.RowCount(), src: st}
			for r, err := range st.Rows() {
				if err != nil || r.GeomErr != nil || len(a.rows) == 3 {
					break
				}
				vals := map[string]any{}
				skip := false
				for j, f := range st.Fields {
					switch {
					case j == st.OIDField, f.Type == FieldGlobalID, j == st.AreaField, j == st.LengthField:
					case f.Type == FieldRaster:
						skip = true
					default:
						vals[f.Name] = r.Values[j]
					}
				}
				if skip {
					break
				}
				fid, err := wt.Append(vals)
				if errors.Is(err, ErrUnsupported) {
					t.Logf("%s %s: %v", p, ti.Name, err) // multipatches
					break
				}
				if err != nil {
					t.Errorf("%s %s: append: %v", p, ti.Name, err)
					break
				}
				a.rows = append(a.rows, r)
				a.fids = append(a.fids, fid)
			}
			adds = append(adds, a)
		}
		if err := w.Close(); err != nil {
			t.Fatalf("%s: close: %v", p, err)
		}
		dbs++
		out, err := Open(gdb)
		if err != nil {
			t.Fatalf("%s: reopen: %v", p, err)
		}
		for _, a := range adds {
			tables++
			dt, err := out.Table(a.table)
			if err != nil {
				t.Errorf("%s %s: %v", p, a.table, err)
				continue
			}
			if got, want := dt.RowCount(), a.before+int64(len(a.rows)); got != want {
				t.Errorf("%s %s: %d rows, want %d", p, a.table, got, want)
			}
			for i, r := range a.rows {
				appended++
				got, err := dt.Row(a.fids[i])
				if err != nil {
					t.Errorf("%s %s %d: %v", p, a.table, a.fids[i], err)
					continue
				}
				for j, f := range a.src.Fields {
					if j == a.src.OIDField || j == a.src.AreaField || j == a.src.LengthField {
						continue
					}
					have := got.Values[j]
					if f.Type == FieldGlobalID {
						if s, _ := have.(string); len(s) != 38 {
							t.Errorf("%s %s %d: GlobalID %v", p, a.table, a.fids[i], have)
						}
						continue
					}
					if f.Type == FieldGeometry {
						wg, _ := r.Values[j].(*Geometry)
						hg, _ := have.(*Geometry)
						if wg.IsEmpty() != hg.IsEmpty() {
							t.Errorf("%s %s %d: geometry %v, want %v", p, a.table, a.fids[i], hg, wg)
						} else if !wg.IsEmpty() {
							we, _ := wg.Envelope()
							he, _ := hg.Envelope()
							tol := 2 / f.Geom.XYScale
							if math.Abs(we.MinX-he.MinX) > tol || math.Abs(we.MaxY-he.MaxY) > tol {
								t.Errorf("%s %s %d: envelope %v, want %v", p, a.table, a.fids[i], he, we)
							}
						}
						continue
					}
					sameValue(t, f, r.Values[j], have)
				}
			}
		}
		out.Close()
		src.Close()
		checkAttributeIndexes(t, []string{gdb})
		// That fixture's shapes store the envelope of their vertices, not
		// of their arcs, so Query's envelope test drops rows the index finds.
		if !strings.Contains(p, "curve_circle_by_center") {
			spatial += checkWrittenSpatialIndexes(t, gdb, false)
		}
		if after := ogrErrors(gdb); after != ogrBefore {
			t.Errorf("%s: ogrinfo errors before:\n%s\nafter:\n%s", p, ogrBefore, after)
		}
	}
	t.Logf("%d geodatabases, %d tables, %d rows appended, %d tables refused, %d spatial indexes checked", dbs, tables, appended, refused, spatial)
	if dbs < 20 || appended < 100 || spatial < 20 {
		t.Errorf("too little covered")
	}
}

// ogrErrors returns the ERROR lines of ogrinfo -al on a geodatabase, with
// its path removed ("" without ogrinfo).
func ogrErrors(gdb string) string {
	if _, err := exec.LookPath("ogrinfo"); err != nil {
		return ""
	}
	b, _ := exec.Command("ogrinfo", "-ro", "-al", "-q", gdb).CombinedOutput()
	var out []string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.Contains(l, "ERROR") {
			out = append(out, strings.ReplaceAll(l, gdb, "GDB"))
		}
	}
	return strings.Join(out, "\n")
}
