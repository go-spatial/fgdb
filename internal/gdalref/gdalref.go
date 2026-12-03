// Package gdalref records what GDAL's OpenFileGDB driver reports for a
// geodatabase, by running GDAL's ogrinfo and ogr2ogr (which must be on
// PATH): layers, fields, feature counts, extents, SRS codes, every
// attribute value at full precision, every geometry as ISO WKT with 17
// significant digits, binary values as hex, domains and relationships.
//
// The golden file generator and the live comparison against local samples
// use it; the regular tests read golden files and do not need GDAL.
package gdalref

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Golden is what GDAL reports for one geodatabase.
type Golden struct {
	GDAL          string          `json:"gdal"`
	Fixture       string          `json:"fixture"`
	OpenError     bool            `json:"open_error,omitempty"`
	TextSummary   bool            `json:"text_summary,omitempty"`
	Layers        []Layer         `json:"layers"`
	Domains       json.RawMessage `json:"domains,omitempty"`
	Relationships json.RawMessage `json:"relationships,omitempty"`
}

// Layer is one layer.
type Layer struct {
	Name         string    `json:"name"`
	FeatureCount int64     `json:"feature_count"`
	FIDColumn    string    `json:"fid_column"`
	GeomType     string    `json:"geom_type,omitempty"`
	GeomField    string    `json:"geom_field,omitempty"`
	GeomNullable *bool     `json:"geom_nullable,omitempty"`
	Extent       []float64 `json:"extent,omitempty"`
	ExtentApprox bool      `json:"extent_approx,omitempty"`
	// RealsReduced is set when Real values come from the GeoJSON writer,
	// which prints fewer than 17 significant figures when the 17 digit
	// form shows "999999" or "000000" after the decimal point.
	RealsReduced bool              `json:"reals_reduced,omitempty"`
	SRSAuthority string            `json:"srs_authority,omitempty"`
	SRSCode      string            `json:"srs_code,omitempty"`
	Fields       []json.RawMessage `json:"fields"`
	Features     []Feature         `json:"features"`
}

// Feature is one feature.
type Feature struct {
	FID        int64                      `json:"fid"`
	Properties map[string]json.RawMessage `json:"p"`
	WKT        *string                    `json:"wkt"` // nil for a NULL geometry
	Binary     map[string]string          `json:"bin,omitempty"`
}

type ogrLayer struct {
	Name           string `json:"name"`
	FeatureCount   int64  `json:"featureCount"`
	FIDColumnName  string `json:"fidColumnName"`
	GeometryFields []struct {
		Name             string    `json:"name"`
		Type             string    `json:"type"`
		Nullable         bool      `json:"nullable"`
		Extent           []float64 `json:"extent"`
		CoordinateSystem *struct {
			ProjJSON *struct {
				ID *struct {
					Authority string          `json:"authority"`
					Code      json.RawMessage `json:"code"`
				} `json:"id"`
				Components []struct {
					ID *struct {
						Authority string          `json:"authority"`
						Code      json.RawMessage `json:"code"`
					} `json:"id"`
				} `json:"components"`
			} `json:"projjson"`
		} `json:"coordinateSystem"`
	} `json:"geometryFields"`
	Fields   []json.RawMessage `json:"fields"`
	Features []struct {
		FID        int64                      `json:"fid"`
		Properties map[string]json.RawMessage `json:"properties"`
	} `json:"features"`
}

type ogrInfo struct {
	Layers        []ogrLayer      `json:"layers"`
	Domains       json.RawMessage `json:"domains"`
	Relationships json.RawMessage `json:"relationships"`
}

var wktConfig = []string{"--config", "OGR_WKT_PRECISION", "17", "--config", "OGR_WKT_ROUND", "NO"}

// Version returns the output of ogrinfo --version.
func Version() (string, error) {
	out, err := exec.Command("ogrinfo", "--version").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func ogrinfo(args ...string) (*ogrInfo, error) {
	cmd := exec.Command("ogrinfo", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ogrinfo: %v", err)
	}
	var info ogrInfo
	dec := json.NewDecoder(bytes.NewReader(out))
	dec.UseNumber()
	if err := dec.Decode(&info); err != nil {
		return nil, fmt.Errorf("ogrinfo json: %w", err)
	}
	return &info, nil
}

// Summary returns the layers (without features), domains and
// relationships GDAL reports for the geodatabase at path (a GDAL path:
// see GDALPath). OpenError is set when GDAL cannot open it.
func Summary(gdalPath string) (*Golden, error) {
	g := &Golden{}
	info, err := ogrinfo("-json", "-so", "-oo", "LIST_ALL_TABLES=YES", gdalPath)
	if err != nil {
		g.OpenError = true
		return g, nil
	}
	if len(info.Domains) > 0 && string(info.Domains) != "null" {
		g.Domains = info.Domains
	}
	if len(info.Relationships) > 0 && string(info.Relationships) != "null" {
		g.Relationships = info.Relationships
	}
	for _, l := range info.Layers {
		gl := Layer{Name: l.Name, FeatureCount: l.FeatureCount, FIDColumn: l.FIDColumnName, Fields: l.Fields}
		if gl.Fields == nil {
			gl.Fields = []json.RawMessage{}
		}
		if len(l.GeometryFields) > 0 {
			gf := l.GeometryFields[0]
			gl.GeomType = gf.Type
			gl.GeomField = gf.Name
			nb := gf.Nullable
			gl.GeomNullable = &nb
			gl.Extent = gf.Extent
			if cs := gf.CoordinateSystem; cs != nil && cs.ProjJSON != nil {
				id := cs.ProjJSON.ID
				if id == nil && len(cs.ProjJSON.Components) > 0 {
					id = cs.ProjJSON.Components[0].ID
				}
				if id != nil {
					gl.SRSAuthority = id.Authority
					gl.SRSCode = strings.Trim(string(id.Code), `"`)
				}
			}
		}
		gl.Features = []Feature{}
		g.Layers = append(g.Layers, gl)
	}
	return g, nil
}

// Features fills l.Features with every feature of the layer.
func Features(gdalPath string, l *Layer) error {
	args := append([]string{"-json", "-features", "-oo", "LIST_ALL_TABLES=YES"}, wktConfig...)
	args = append(args, gdalPath, l.Name)
	info, err := ogrinfo(args...)
	if err != nil {
		return err
	}
	if len(info.Layers) != 1 {
		return fmt.Errorf("layer %s: ogrinfo listed %d layers", l.Name, len(info.Layers))
	}
	ol := info.Layers[0]
	var binFields []string
	for _, f := range l.Fields {
		var fd struct {
			Name string `json:"name"`
			Type string `json:"type"`
		}
		if err := json.Unmarshal(f, &fd); err == nil && fd.Type == "Binary" {
			binFields = append(binFields, fd.Name)
		}
	}
	hasGeom := l.GeomType != ""
	var csvRows [][]string
	if len(ol.Features) > 0 && (hasGeom || len(binFields) > 0) {
		csvRows, err = geometries(gdalPath, l.Name, binFields)
		if err != nil {
			return fmt.Errorf("layer %s: %w", l.Name, err)
		}
		if len(csvRows) != len(ol.Features) {
			return fmt.Errorf("layer %s: %d CSV rows for %d features", l.Name, len(csvRows), len(ol.Features))
		}
	}
	l.Features = make([]Feature, 0, len(ol.Features))
	for i, f := range ol.Features {
		gf := Feature{FID: f.FID, Properties: f.Properties}
		if gf.Properties == nil {
			gf.Properties = map[string]json.RawMessage{}
		}
		if csvRows != nil {
			row := csvRows[i]
			col := 0
			if hasGeom {
				if row[0] != "" {
					w := row[0]
					gf.WKT = &w
				}
				col = 1
			}
			col++ // the FID column
			for j, name := range binFields {
				if v := row[col+j]; v != "" {
					if _, err := hex.DecodeString(v); err == nil {
						if gf.Binary == nil {
							gf.Binary = map[string]string{}
						}
						gf.Binary[name] = strings.ToUpper(v)
					}
				}
			}
		}
		l.Features = append(l.Features, gf)
	}
	return nil
}

// Build records everything for the geodatabase at file path p, naming it
// fixture.
func Build(p, fixture, version string) (*Golden, error) {
	gp := GDALPath(p)
	g, err := Summary(gp)
	if err != nil {
		return nil, err
	}
	g.GDAL, g.Fixture = version, fixture
	for i := range g.Layers {
		if err := Features(gp, &g.Layers[i]); err != nil {
			return nil, err
		}
	}
	return g, nil
}

// Fixtures lists the geodatabases under testdata, relative to it: every
// *.gdb directory and every zip.
func Fixtures(testdata string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(testdata, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(testdata, p)
		if d.IsDir() && rel == "golden" {
			return filepath.SkipDir
		}
		if d.IsDir() && strings.HasSuffix(p, ".gdb") {
			out = append(out, filepath.ToSlash(rel))
			return filepath.SkipDir
		}
		if !d.IsDir() && strings.HasSuffix(p, ".zip") {
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

// GoldenName is the golden file name of a fixture.
func GoldenName(fixture string) string {
	return strings.NewReplacer("/", "__").Replace(fixture) + ".json"
}

// GDALPath returns the path GDAL should open: for a zip, the /vsizip/
// path of the directory holding a00000001.gdbtable.
func GDALPath(p string) string {
	if !strings.HasSuffix(p, ".zip") {
		return p
	}
	zr, err := zip.OpenReader(p)
	if err != nil {
		return p
	}
	defer zr.Close()
	for _, f := range zr.File {
		if path.Base(f.Name) == "a00000001.gdbtable" {
			dir := path.Dir(f.Name)
			if dir == "." {
				return "/vsizip/" + p
			}
			return "/vsizip/" + p + "/" + dir
		}
	}
	return p
}

// geometries returns, per feature, [WKT (when the layer has geometry),
// FID, binary fields as hex...].
func geometries(gdalPath, layer string, binFields []string) ([][]string, error) {
	cols := []string{`FID AS "__fid"`}
	for _, b := range binFields {
		cols = append(cols, `"`+b+`"`)
	}
	sql := "SELECT " + strings.Join(cols, ", ") + ` FROM "` + layer + `"`
	args := append([]string{"-q", "-f", "CSV", "/vsistdout/", gdalPath, "-oo", "LIST_ALL_TABLES=YES",
		"-lco", "GEOMETRY=AS_WKT", "-sql", sql}, wktConfig...)
	cmd := exec.Command("ogr2ogr", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ogr2ogr: %v: %s", err, stderr.String())
	}
	r := csv.NewReader(bytes.NewReader(out))
	r.FieldsPerRecord = -1
	recs, err := r.ReadAll()
	if err != nil {
		return nil, err
	}
	if len(recs) == 0 {
		return nil, nil
	}
	return recs[1:], nil
}

// SummaryText builds the summary from ogrinfo's text output, for
// geodatabases on which its JSON output fails (GDAL 3.13 crashes writing
// the JSON of some geodatabases). Extents are printed with 6 decimals
// there (ExtentApprox is set), and domains and relationships are not
// available.
func SummaryText(gdalPath string) (*Golden, error) {
	cmd := exec.Command("ogrinfo", "-ro", "-so", "-al", "-oo", "LIST_ALL_TABLES=YES", gdalPath)
	out, err := cmd.Output()
	if err != nil {
		return &Golden{OpenError: true}, nil
	}
	g := &Golden{TextSummary: true}
	var cur *Layer
	inSRS := false
	for _, line := range strings.Split(string(out), "\n") {
		switch {
		case strings.HasPrefix(line, "Layer name: "):
			g.Layers = append(g.Layers, Layer{Name: strings.TrimPrefix(line, "Layer name: "), Fields: []json.RawMessage{}, Features: []Feature{}})
			cur = &g.Layers[len(g.Layers)-1]
			inSRS = false
			continue
		case cur == nil:
			continue
		case strings.HasPrefix(line, "Geometry: "):
			cur.GeomType = textGeomType(strings.TrimPrefix(line, "Geometry: "))
		case strings.HasPrefix(line, "Feature Count: "):
			fmt.Sscan(strings.TrimPrefix(line, "Feature Count: "), &cur.FeatureCount)
		case strings.HasPrefix(line, "Extent: "):
			var a, b, c, d float64
			if _, err := fmt.Sscanf(line, "Extent: (%f, %f) - (%f, %f)", &a, &b, &c, &d); err == nil {
				cur.Extent = []float64{a, b, c, d}
				cur.ExtentApprox = true
			}
		case strings.HasPrefix(line, "Layer SRS WKT:"):
			inSRS = true
		case strings.HasPrefix(line, "Data axis to CRS axis mapping"), inSRS && line == "(unknown)":
			inSRS = false
		case inSRS:
			if i := strings.LastIndex(line, `ID["`); i >= 0 && !strings.HasPrefix(line, "        ") {
				parts := strings.SplitN(strings.TrimRight(line[i+4:], "]"), `",`, 2)
				if len(parts) == 2 {
					cur.SRSAuthority, cur.SRSCode = parts[0], strings.Trim(parts[1], `"`)
				}
			}
		case strings.HasPrefix(line, "FID Column = "):
			cur.FIDColumn = strings.TrimPrefix(line, "FID Column = ")
		case strings.HasPrefix(line, "Geometry Column NOT NULL = "):
			cur.GeomField = strings.TrimPrefix(line, "Geometry Column NOT NULL = ")
			f := false
			cur.GeomNullable = &f
		case strings.HasPrefix(line, "Geometry Column = "):
			cur.GeomField = strings.TrimPrefix(line, "Geometry Column = ")
			tr := true
			cur.GeomNullable = &tr
		case strings.Contains(line, ": ") && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "INFO"):
			if f, ok := textField(line); ok {
				cur.Fields = append(cur.Fields, f)
			}
		}
	}
	for i := range g.Layers {
		if g.Layers[i].GeomType == "None" {
			g.Layers[i].GeomType = ""
			g.Layers[i].GeomNullable = nil
		}
	}
	return g, nil
}

func textGeomType(s string) string {
	z, m := false, false
	if strings.HasPrefix(s, "3D ") {
		z, s = true, s[3:]
	}
	if strings.HasPrefix(s, "Measured ") {
		m, s = true, s[9:]
	}
	s = strings.TrimSuffix(s, " (any)")
	s = strings.ReplaceAll(s, " ", "")
	if z {
		s += "Z"
	}
	if m {
		s += "M"
	}
	return s
}

// textField parses "name: Type(SubType) (w.p) NOT NULL DEFAULT v,
// domain name=d, alternative name="a"".
func textField(line string) (json.RawMessage, bool) {
	i := strings.Index(line, ": ")
	name, rest := line[:i], line[i+2:]
	f := map[string]any{"name": name, "nullable": true}
	// ogrinfo prints "[DEFAULT v][, alternative name="a"][, domain name=d]".
	if j := strings.LastIndex(rest, ", domain name="); j >= 0 {
		f["domainName"] = rest[j+len(", domain name="):]
		rest = rest[:j]
	}
	if j := strings.LastIndex(rest, `, alternative name="`); j >= 0 && strings.HasSuffix(rest, `"`) {
		f["alias"] = rest[j+len(`, alternative name="`) : len(rest)-1]
		rest = rest[:j]
	}
	typ := rest
	if j := strings.IndexAny(rest, " "); j >= 0 {
		typ, rest = rest[:j], rest[j+1:]
	} else {
		rest = ""
	}
	switch strings.TrimSuffix(strings.SplitN(typ, "(", 2)[0], ",") {
	case "Integer", "Integer64", "Real", "String", "Date", "Time", "DateTime", "Binary",
		"IntegerList", "Integer64List", "RealList", "StringList":
	default:
		return nil, false
	}
	if k := strings.Index(typ, "("); k >= 0 {
		f["subType"] = strings.TrimSuffix(typ[k+1:], ")")
		typ = typ[:k]
	}
	f["type"] = typ
	if strings.HasPrefix(rest, "(") {
		k := strings.Index(rest, ")")
		var w, p int
		fmt.Sscanf(rest[1:k], "%d.%d", &w, &p)
		if w != 0 {
			f["width"] = w
		}
		rest = strings.TrimPrefix(rest[k+1:], " ")
	}
	if strings.HasPrefix(rest, "NOT NULL") {
		f["nullable"] = false
		rest = strings.TrimPrefix(strings.TrimPrefix(rest, "NOT NULL"), " ")
	}
	if strings.HasPrefix(rest, "DEFAULT ") {
		f["defaultValue"] = strings.TrimPrefix(rest, "DEFAULT ")
	}
	b, err := json.Marshal(f)
	return b, err == nil
}

// FeaturesGeoJSON fills l.Features from ogr2ogr's GeoJSONSeq output (for
// the attribute values, at 17 significant digits, with dates converted
// back to OGR's string form) and its CSV output (for the geometry as ISO
// WKT and binary values as hex).
func FeaturesGeoJSON(gdalPath string, l *Layer) error {
	args := []string{"-q", "-f", "GeoJSONSeq", "/vsistdout/", gdalPath, "-oo", "LIST_ALL_TABLES=YES",
		"-preserve_fid", "-lco", "RS=NO", "-lco", "SIGNIFICANT_FIGURES=17", "-lco", "COORDINATE_PRECISION=0",
		// GeoJSON has no multipatch or TIN: with -skipfailures such rows
		// are written with a null geometry (geometries come from the CSV
		// below), instead of ending the translation. A row dropped
		// anyway shows as a row set difference.
		"-nlt", "NONE", "-skipfailures", l.Name}
	cmd := exec.Command("ogr2ogr", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("ogr2ogr GeoJSONSeq: %v", err)
	}
	types := map[string]string{}
	var binFields []string
	for _, f := range l.Fields {
		var fd struct {
			Name string `json:"name"`
			Type string `json:"type"`
		}
		if json.Unmarshal(f, &fd) == nil {
			types[fd.Name] = fd.Type
			if fd.Type == "Binary" {
				binFields = append(binFields, fd.Name)
			}
		}
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	dec.UseNumber()
	l.Features = []Feature{}
	l.RealsReduced = true
	for dec.More() {
		var f struct {
			ID         int64                      `json:"id"`
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := dec.Decode(&f); err != nil {
			return fmt.Errorf("GeoJSONSeq: %w", err)
		}
		props := map[string]json.RawMessage{}
		for k, v := range f.Properties {
			switch types[k] {
			case "DateTime", "Date", "Time":
				var s string
				if string(v) != "null" && json.Unmarshal(v, &s) == nil {
					b, _ := json.Marshal(isoToOGR(s))
					v = b
				}
			}
			props[k] = v
		}
		l.Features = append(l.Features, Feature{FID: f.ID, Properties: props})
	}
	if len(l.Features) == 0 || (l.GeomType == "" && len(binFields) == 0) {
		return nil
	}
	rows, err := geometries(gdalPath, l.Name, binFields)
	if err != nil {
		return err
	}
	if len(rows) != len(l.Features) {
		return fmt.Errorf("layer %s: %d CSV rows for %d features", l.Name, len(rows), len(l.Features))
	}
	for i := range l.Features {
		row := rows[i]
		col := 0
		if l.GeomType != "" {
			if row[0] != "" {
				w := row[0]
				l.Features[i].WKT = &w
			}
			col = 1
		}
		col++
		for j, name := range binFields {
			if v := row[col+j]; v != "" {
				if l.Features[i].Binary == nil {
					l.Features[i].Binary = map[string]string{}
				}
				l.Features[i].Binary[name] = strings.ToUpper(v)
			}
		}
	}
	return nil
}

// isoToOGR converts an ISO 8601 date, time or date time as the GeoJSON
// driver writes it to OGR's string form.
func isoToOGR(s string) string {
	if len(s) >= 10 && s[4] == '-' && s[7] == '-' {
		date := strings.ReplaceAll(s[:10], "-", "/")
		if len(s) == 10 {
			return date
		}
		t := s[11:]
		tz := ""
		switch {
		case strings.HasSuffix(t, "Z"):
			t, tz = t[:len(t)-1], "+00"
		case len(t) > 6 && (t[len(t)-6] == '+' || t[len(t)-6] == '-'):
			tz = t[len(t)-6:]
			t = t[:len(t)-6]
			tz = strings.TrimSuffix(tz, ":00")
		}
		return date + " " + t + tz
	}
	return s
}
