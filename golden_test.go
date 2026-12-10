package fgdb

//go:generate go run ./internal/goldengen -testdata testdata

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

type goldenFile struct {
	GDAL          string                     `json:"gdal"`
	Fixture       string                     `json:"fixture"`
	OpenError     bool                       `json:"open_error"`
	Layers        []goldenLayer              `json:"layers"`
	Domains       map[string]json.RawMessage `json:"domains"`
	Relationships map[string]json.RawMessage `json:"relationships"`
}

type goldenLayer struct {
	Name         string          `json:"name"`
	FeatureCount int64           `json:"feature_count"`
	FIDColumn    string          `json:"fid_column"`
	GeomType     string          `json:"geom_type"`
	GeomField    string          `json:"geom_field"`
	GeomNullable *bool           `json:"geom_nullable"`
	Extent       []float64       `json:"extent"`
	ExtentApprox bool            `json:"extent_approx"` // printed with 6 decimals
	RealsReduced bool            `json:"reals_reduced"` // see ogrJSONDouble
	SRSAuthority string          `json:"srs_authority"`
	SRSCode      string          `json:"srs_code"`
	Fields       []goldenField   `json:"fields"`
	Features     []goldenFeature `json:"features"`
}

type goldenField struct {
	Name            string `json:"name"`
	Type            string `json:"type"`
	SubType         string `json:"subType"`
	Width           int    `json:"width"`
	Nullable        bool   `json:"nullable"`
	DefaultValue    string `json:"defaultValue"`
	DomainName      string `json:"domainName"`
	AlternativeName string `json:"alias"`
}

type goldenFeature struct {
	FID        int64                      `json:"fid"`
	Properties map[string]json.RawMessage `json:"p"`
	WKT        *string                    `json:"wkt"`
	Binary     map[string]string          `json:"bin"`
}

func loadGolden(t testing.TB, name string) *goldenFile {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "golden", name))
	if err != nil {
		t.Fatal(err)
	}
	var g goldenFile
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	return &g
}

// goldenStats accumulates counts over the golden comparison, reported
// at the end of TestGolden.
type goldenStats struct {
	fixtures, layers, features, values, geometries int
	srsMismatch                                    []string
}

func TestGolden(t *testing.T) {
	names, err := filepath.Glob(filepath.Join("testdata", "golden", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(names) == 0 {
		t.Fatal("no golden files; run go generate")
	}
	var st goldenStats
	for _, n := range names {
		g := loadGolden(t, filepath.Base(n))
		t.Run(g.Fixture, func(t *testing.T) {
			compareFixture(t, g, &st)
		})
	}
	t.Logf("golden: %d fixtures, %d layers, %d features, %d values, %d geometries compared",
		st.fixtures, st.layers, st.features, st.values, st.geometries)
	for _, s := range st.srsMismatch {
		t.Logf("SRS code differs from OGR (OGR resolves codes through PROJ): %s", s)
	}
}

func compareFixture(t *testing.T, g *goldenFile, st *goldenStats) {
	db, err := Open(filepath.Join("testdata", filepath.FromSlash(g.Fixture)))
	if g.OpenError {
		if err == nil {
			db.Close()
		}
		t.Skipf("OGR cannot open this fixture")
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	st.fixtures++

	// Same set of tables as OGR with LIST_ALL_TABLES=YES (compressed
	// tables, which OGR leaves out, aside).
	var mine []string
	for _, ti := range db.AllTables() {
		if !ti.Compressed {
			mine = append(mine, ti.Name)
		}
	}
	var theirs []string
	for _, l := range g.Layers {
		theirs = append(theirs, l.Name)
	}
	sort.Strings(mine)
	sort.Strings(theirs)
	if strings.Join(mine, ",") != strings.Join(theirs, ",") {
		t.Errorf("tables:\n got %v\nwant %v", mine, theirs)
	}

	compareDomains(t, db, g)
	compareRelationships(t, db, g)

	for _, gl := range g.Layers {
		t.Run(gl.Name, func(t *testing.T) {
			if why, ok := knownDisagreements[g.Fixture+":"+gl.Name]; ok {
				t.Skip(why)
			}
			tbl, err := db.Table(gl.Name)
			if err != nil {
				t.Fatal(err)
			}
			st.layers++
			compareLayer(t, tbl, &gl, st)
		})
	}
}

// knownDisagreements lists layers where this package and the GDAL used to
// generate the golden files disagree, and this package was found right
// (from the format and the current GDAL source). Each is also covered by
// a ported test.
var knownDisagreements = map[string]string{
	"filegdb/openfilegdb_nonEditable_default.gdb.zip:test": "GDAL 3.13 rejects this table (field flags of non editable fields with a default value); " +
		"GDAL's development source reads it, as does this package (TestOpenFileGDBNonEditableDefault)",
}

// dropEmptyMembers removes empty members of multi geometries, which OGR's
// WKT writer leaves out.
func dropEmptyMembers(g *Geometry) *Geometry {
	if g == nil {
		return nil
	}
	switch g.Type {
	case GeomMultiPoint, GeomMultiLineString, GeomMultiPolygon, GeomMultiCurve, GeomMultiSurface, GeomGeometryCollection:
		c := *g
		c.Parts = nil
		for _, p := range g.Parts {
			if !p.IsEmpty() {
				c.Parts = append(c.Parts, dropEmptyMembers(p))
			}
		}
		return &c
	}
	return g
}

func ogrGeomTypeName(t *Table) string {
	if t.GeometryType == GeomNone {
		return ""
	}
	s := t.GeometryType.String()
	if t.GeometryType == GeomUnknown {
		s = "Unknown"
	}
	if t.HasZ {
		s += "Z"
	}
	if t.HasM {
		s += "M"
	}
	return s
}

func ogrFieldType(f *Field) (typ, sub string) {
	switch f.Type {
	case FieldInt16:
		return "Integer", "Int16"
	case FieldInt32:
		return "Integer", ""
	case FieldInt64:
		return "Integer64", ""
	case FieldFloat32:
		return "Real", "Float32"
	case FieldFloat64:
		return "Real", ""
	case FieldString, FieldGUID, FieldGlobalID, FieldXML:
		return "String", ""
	case FieldDateTime, FieldDateTimeWithOffset:
		return "DateTime", ""
	case FieldDate:
		return "Date", ""
	case FieldTime:
		return "Time", ""
	case FieldBinary:
		if f.Name == "Xml" {
			return "String", ""
		}
		return "Binary", ""
	case FieldRaster:
		switch f.RasterKind {
		case RasterManaged:
			return "Integer", ""
		case RasterExternal:
			return "String", ""
		}
		return "Binary", ""
	}
	return "?", ""
}

func compareLayer(t reporter, tbl *Table, gl *goldenLayer, st *goldenStats) {
	if tbl.RowCount() != gl.FeatureCount {
		t.Errorf("count %d, want %d", tbl.RowCount(), gl.FeatureCount)
	}
	fid := ""
	if tbl.OIDField >= 0 {
		fid = tbl.Fields[tbl.OIDField].Name
	}
	if fid != gl.FIDColumn {
		t.Errorf("fid column %q, want %q", fid, gl.FIDColumn)
	}
	if got := ogrGeomTypeName(tbl); got != gl.GeomType {
		t.Errorf("geometry type %q, want %q", got, gl.GeomType)
	}
	if gl.GeomType != "" {
		if tbl.ShapeFieldName != gl.GeomField {
			t.Errorf("geometry field %q, want %q", tbl.ShapeFieldName, gl.GeomField)
		}
		if gl.GeomNullable != nil && tbl.GeomNullable != *gl.GeomNullable {
			t.Errorf("geometry nullable %v, want %v", tbl.GeomNullable, *gl.GeomNullable)
		}
		ext, ok := tbl.Extent()
		if len(gl.Extent) == 4 {
			want := Envelope{gl.Extent[0], gl.Extent[1], gl.Extent[2], gl.Extent[3]}
			near := func(a, b float64) bool { return math.Abs(a-b) <= 1e-6 }
			if !ok || (!gl.ExtentApprox && ext != want) || (gl.ExtentApprox && !(near(ext.MinX, want.MinX) &&
				near(ext.MinY, want.MinY) && near(ext.MaxX, want.MaxX) && near(ext.MaxY, want.MaxY))) {
				t.Errorf("extent %v (%v), want %v", ext, ok, want)
			}
		} else if ok {
			t.Errorf("extent %v, want none", ext)
		}
		code := ""
		if tbl.SRS != nil && tbl.SRS.Code != 0 {
			code = tbl.SRS.Authority + ":" + strconv.Itoa(tbl.SRS.Code)
		}
		want := ""
		if gl.SRSCode != "" {
			want = gl.SRSAuthority + ":" + gl.SRSCode
		}
		if code != want {
			st.srsMismatch = append(st.srsMismatch, fmt.Sprintf("%s: %q, OGR %q", t.Name(), code, want))
		}
	}

	// Fields, as OGR lists them (without the OBJECTID and geometry).
	var fields []int
	for i := range tbl.Fields {
		if i != tbl.OIDField && i != tbl.GeomField {
			fields = append(fields, i)
		}
	}
	if len(fields) != len(gl.Fields) {
		t.Fatalf("%d fields, want %d", len(fields), len(gl.Fields))
	}
	for k, i := range fields {
		f, w := tbl.Fields[i], gl.Fields[k]
		typ, sub := ogrFieldType(f)
		width := 0
		if typ == "String" && f.Width < 65536 {
			width = f.Width
		}
		if f.Name != w.Name || typ != w.Type || sub != w.SubType || width != w.Width ||
			f.Nullable != w.Nullable || f.DefaultString != w.DefaultValue ||
			f.Domain != w.DomainName || f.Alias != w.AlternativeName {
			t.Errorf("field %d:\n got name=%q type=%s/%s width=%d nullable=%v default=%q domain=%q alias=%q\nwant name=%q type=%s/%s width=%d nullable=%v default=%q domain=%q alias=%q",
				k, f.Name, typ, sub, width, f.Nullable, f.DefaultString, f.Domain, f.Alias,
				w.Name, w.Type, w.SubType, w.Width, w.Nullable, w.DefaultValue, w.DomainName, w.AlternativeName)
		}
	}

	// Features.
	n := 0
	for row, err := range tbl.Rows() {
		if err != nil {
			t.Fatalf("row %d: %v", n, err)
		}
		if n >= len(gl.Features) {
			t.Fatalf("more rows than OGR (%d)", len(gl.Features))
		}
		gf := &gl.Features[n]
		n++
		st.features++
		if row.FID != gf.FID {
			t.Fatalf("row %d: fid %d, want %d", n-1, row.FID, gf.FID)
		}
		for k, i := range fields {
			f := tbl.Fields[i]
			name := gl.Fields[k].Name
			st.values++
			if gl.Fields[k].Type == "Binary" {
				var got []byte
				switch v := row.Values[i].(type) {
				case []byte:
					got = v
				}
				want, _ := hex.DecodeString(gf.Binary[name])
				if string(got) != string(want) {
					t.Errorf("fid %d field %s: binary %x, want %x", row.FID, name, got, want)
				}
				continue
			}
			raw, present := gf.Properties[name]
			if d := compareValue(tbl, f, row.Values[i], raw, present, gl.RealsReduced); d != "" {
				t.Errorf("fid %d field %s: %s", row.FID, name, d)
			}
		}
		if gl.GeomType != "" {
			st.geometries++
			got := dropEmptyMembers(row.Geometry(tbl).ToMulti())
			if gf.WKT == nil {
				if got != nil {
					t.Errorf("fid %d: geometry %v, want NULL", row.FID, got.Type)
				}
				continue
			}
			want, err := parseWKT(*gf.WKT)
			if err != nil {
				t.Fatalf("fid %d: golden WKT: %v", row.FID, err)
			}
			if d := compareGeom(got, want, "geom"); d != "" {
				t.Errorf("fid %d: %s (geomErr=%v)", row.FID, d, row.GeomErr)
			}
		}
	}
	if n != len(gl.Features) {
		t.Errorf("%d rows, want %d", n, len(gl.Features))
	}
}

// ogrDateTime formats a time as OGRFeature::GetFieldAsString does.
// ogrTimeCarry undoes OGR's printing of a Time value just under a minute
// ("12:14:60", from truncating 59.99999 seconds) as the next minute.
func ogrTimeCarry(s string, f *Field) string {
	if f.Type != FieldTime || !strings.HasSuffix(s, ":60") {
		return s
	}
	t, err := time.Parse("15:04", s[:len(s)-3])
	if err != nil {
		return s
	}
	return t.Add(time.Minute).Format("15:04:05")
}

func ogrDateTime(v time.Time, f *Field, tbl *Table) string {
	sec := float64(v.Second()) + float64(v.Nanosecond())/1e9
	var s string
	switch f.Type {
	case FieldDate:
		return fmt.Sprintf("%04d/%02d/%02d", v.Year(), int(v.Month()), v.Day())
	case FieldTime:
		if v.Nanosecond() != 0 {
			return fmt.Sprintf("%02d:%02d:%06.3f", v.Hour(), v.Minute(), sec)
		}
		return fmt.Sprintf("%02d:%02d:%02d", v.Hour(), v.Minute(), v.Second())
	}
	if v.Nanosecond() != 0 {
		s = fmt.Sprintf("%04d/%02d/%02d %02d:%02d:%06.3f", v.Year(), int(v.Month()), v.Day(), v.Hour(), v.Minute(), sec)
	} else {
		s = fmt.Sprintf("%04d/%02d/%02d %02d:%02d:%02d", v.Year(), int(v.Month()), v.Day(), v.Hour(), v.Minute(), v.Second())
	}
	if f.Type == FieldDateTimeWithOffset {
		_, off := v.Zone()
		sign := "+"
		if off < 0 {
			sign, off = "-", -off
		}
		s += fmt.Sprintf("%s%02d", sign, off/3600)
		if off%3600 != 0 {
			s += fmt.Sprintf(":%02d", (off%3600)/60)
		}
	} else if tbl.TimeInUTC {
		s += "+00"
	}
	return s
}

// ogrJSONDouble formats a double as GDAL's GeoJSON writer does with
// SIGNIFICANT_FIGURES=17 (OGR_json_double_with_significant_figures_to_string
// in ogr/ogrlibjsonutils.cpp): when the 17 digit form shows "999999" or
// "000000" after the decimal point, 16, 15 or 14 digits are tried in turn.
func ogrJSONDouble(x float64) string {
	bad := func(s string) bool {
		i := strings.IndexByte(s, '.')
		return i >= 0 && (strings.Contains(s[i:], "999999") || strings.Contains(s[i:], "000000"))
	}
	s := strconv.FormatFloat(x, 'g', 17, 64)
	if !bad(s) {
		return s
	}
	for p := 16; p >= 14; p-- {
		t := strconv.FormatFloat(x, 'g', p, 64)
		if strings.IndexByte(t, '.') >= 0 && !bad(t) {
			return t
		}
	}
	return s
}

func parsesTo(s string, want float64) bool {
	v, err := strconv.ParseFloat(s, 64)
	return err == nil && v == want
}

func compareValue(tbl *Table, f *Field, v any, raw json.RawMessage, present, realsReduced bool) string {
	if !present || string(raw) == "null" {
		if v != nil {
			return fmt.Sprintf("%v, want NULL", v)
		}
		return ""
	}
	if v == nil {
		return fmt.Sprintf("NULL, want %s", raw)
	}
	switch x := v.(type) {
	case int16, int32, int64:
		want, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil || fmt.Sprint(x) != strconv.FormatInt(want, 10) {
			return fmt.Sprintf("%v, want %s", x, raw)
		}
	case float32:
		want, err := strconv.ParseFloat(string(raw), 64)
		if err != nil || !(float64(x) == want || math.Abs(float64(x)-want) <= 1e-7*math.Abs(want)) {
			return fmt.Sprintf("%v, want %s", x, raw)
		}
	case float64:
		want, err := strconv.ParseFloat(string(raw), 64)
		if err != nil || !(x == want || math.IsNaN(x) && math.IsNaN(want) ||
			realsReduced && parsesTo(ogrJSONDouble(x), want)) {
			return fmt.Sprintf("%v, want %s", x, raw)
		}
	case string:
		var want string
		if err := json.Unmarshal(raw, &want); err != nil || x != want {
			return fmt.Sprintf("%q, want %s", x, raw)
		}
	case []byte:
		var want string
		if err := json.Unmarshal(raw, &want); err != nil || strings.TrimRight(string(x), "\x00") != want {
			return fmt.Sprintf("%q, want %s", x, raw)
		}
	case time.Time:
		var want string
		if err := json.Unmarshal(raw, &want); err != nil || ogrDateTime(x, f, tbl) != ogrTimeCarry(want, f) {
			return fmt.Sprintf("%q, want %s", ogrDateTime(x, f, tbl), raw)
		}
	default:
		return fmt.Sprintf("unexpected %T", v)
	}
	return ""
}

func compareDomains(t reporter, db *DB, g *goldenFile) {
	for name, raw := range g.Domains {
		var w struct {
			Description string                     `json:"description"`
			Type        string                     `json:"type"`
			CodedValues map[string]json.RawMessage `json:"codedValues"`
			MinValue    json.RawMessage            `json:"minValue"`
			MaxValue    json.RawMessage            `json:"maxValue"`
		}
		if err := json.Unmarshal(raw, &w); err != nil {
			t.Fatalf("%v", err)
		}
		// ogrinfo -json splits codes containing '/' into nested objects,
		// as it does names: join them back.
		coded := map[string]string{}
		var flatten func(prefix string, m map[string]json.RawMessage)
		flatten = func(prefix string, m map[string]json.RawMessage) {
			for k, v := range m {
				var s string
				if json.Unmarshal(v, &s) == nil {
					coded[prefix+k] = s
					continue
				}
				var sub map[string]json.RawMessage
				if json.Unmarshal(v, &sub) == nil {
					flatten(prefix+k+"/", sub)
				}
			}
		}
		flatten("", w.CodedValues)
		if w.Type == "" {
			// ogrinfo -json splits names containing '/' into nested
			// objects; such names cannot be compared.
			continue
		}
		d := db.Domain(name)
		if d == nil {
			t.Errorf("domain %s missing", name)
			continue
		}
		if d.Description != w.Description {
			t.Errorf("domain %s: description %q, want %q", name, d.Description, w.Description)
		}
		switch w.Type {
		case "coded":
			if d.Type != DomainCoded || len(d.Coded) != len(coded) {
				t.Errorf("domain %s: %d coded values, want %d", name, len(d.Coded), len(coded))
				continue
			}
			for _, cv := range d.Coded {
				if coded[cv.Code] != cv.Name {
					t.Errorf("domain %s: code %s = %q, want %q", name, cv.Code, cv.Name, coded[cv.Code])
				}
			}
		case "range":
			same := func(v any, raw json.RawMessage) bool {
				var s string
				if json.Unmarshal(raw, &s) == nil {
					// Dates, as OGR prints them.
					tv, ok := v.(time.Time)
					return ok && tv.UTC().Format("2006-01-02T15:04:05") == s
				}
				n := json.Number(raw)
				if fmt.Sprint(v) == n.String() {
					return true
				}
				a, err1 := strconv.ParseFloat(fmt.Sprint(v), 64)
				b, err2 := n.Float64()
				return err1 == nil && err2 == nil && a == b
			}
			if d.Type != DomainRange || !same(d.Min, w.MinValue) || !same(d.Max, w.MaxValue) {
				t.Errorf("domain %s: range %v..%v, want %s..%s", name, d.Min, d.Max, w.MinValue, w.MaxValue)
			}
		}
	}
}

func compareRelationships(t reporter, db *DB, g *goldenFile) {
	got := map[string]*Relationship{}
	for _, r := range db.Relationships() {
		got[r.Name] = r
	}
	if len(got) != len(g.Relationships) {
		t.Errorf("%d relationships, want %d", len(got), len(g.Relationships))
	}
	for name, raw := range g.Relationships {
		r := got[name]
		if r == nil {
			t.Errorf("relationship %s missing", name)
			continue
		}
		var w struct {
			Type                    string   `json:"type"`
			RelatedTableType        string   `json:"related_table_type"`
			Cardinality             string   `json:"cardinality"`
			LeftTableName           string   `json:"left_table_name"`
			RightTableName          string   `json:"right_table_name"`
			LeftTableFields         []string `json:"left_table_fields"`
			RightTableFields        []string `json:"right_table_fields"`
			MappingTableName        string   `json:"mapping_table_name"`
			LeftMappingTableFields  []string `json:"left_mapping_table_fields"`
			RightMappingTableFields []string `json:"right_mapping_table_fields"`
			ForwardPathLabel        string   `json:"forward_path_label"`
			BackwardPathLabel       string   `json:"backward_path_label"`
		}
		if err := json.Unmarshal(raw, &w); err != nil {
			t.Fatalf("%v", err)
		}
		typ := "Association"
		if r.Composite {
			typ = "Composite"
		}
		j := func(s []string) string { return strings.Join(s, ",") }
		if typ != w.Type || r.RelatedTableType != w.RelatedTableType || r.Cardinality.String() != w.Cardinality ||
			r.LeftTable != w.LeftTableName || r.RightTable != w.RightTableName ||
			j(r.LeftFields) != j(w.LeftTableFields) || j(r.RightFields) != j(w.RightTableFields) ||
			r.MappingTable != w.MappingTableName || (r.MappingTable != "" && j(r.LeftMappingFields) != j(w.LeftMappingTableFields)) ||
			(r.MappingTable != "" && j(r.RightMappingFields) != j(w.RightMappingTableFields)) ||
			r.ForwardPathLabel != w.ForwardPathLabel || r.BackwardPathLabel != w.BackwardPathLabel {
			t.Errorf("relationship %s:\n got %+v\nwant %s", name, *r, raw)
		}
	}
}

// reporter is the part of testing.TB the comparisons use, so that the
// local sample comparison can count differences instead of printing them.
type reporter interface {
	Errorf(format string, args ...any)
	Fatalf(format string, args ...any)
	Name() string
}
