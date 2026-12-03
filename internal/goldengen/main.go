// Command goldengen writes the golden files the tests compare against. It
// runs GDAL's ogrinfo and ogr2ogr (which must be on PATH) on every
// geodatabase under testdata and records what OGR reports: layers,
// fields, feature counts, extents, SRS codes, every attribute value at
// full precision, every geometry as ISO WKT with 17 significant digits,
// domains and relationships.
//
// The tests themselves read only the golden files and do not need GDAL.
//
// Usage (from the module root, through go generate):
//
//	go run ./internal/goldengen -testdata testdata
package main

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Golden is the content of one golden file.
type Golden struct {
	GDAL          string          `json:"gdal"`
	Fixture       string          `json:"fixture"`
	OpenError     bool            `json:"open_error,omitempty"`
	Layers        []Layer         `json:"layers"`
	Domains       json.RawMessage `json:"domains,omitempty"`
	Relationships json.RawMessage `json:"relationships,omitempty"`
}

// Layer is one layer of a golden file.
type Layer struct {
	Name         string            `json:"name"`
	FeatureCount int64             `json:"feature_count"`
	FIDColumn    string            `json:"fid_column"`
	GeomType     string            `json:"geom_type,omitempty"`
	GeomField    string            `json:"geom_field,omitempty"`
	GeomNullable *bool             `json:"geom_nullable,omitempty"`
	Extent       []float64         `json:"extent,omitempty"`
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

type ogrInfo struct {
	Layers []struct {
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
	} `json:"layers"`
	Domains       json.RawMessage `json:"domains"`
	Relationships json.RawMessage `json:"relationships"`
}

var wktConfig = []string{"--config", "OGR_WKT_PRECISION", "17", "--config", "OGR_WKT_ROUND", "NO"}

func main() {
	testdata := flag.String("testdata", "testdata", "testdata directory")
	flag.Parse()
	ver, err := exec.Command("ogrinfo", "--version").Output()
	if err != nil {
		fmt.Fprintln(os.Stderr, "goldengen: ogrinfo not found:", err)
		os.Exit(1)
	}
	version := strings.TrimSpace(string(ver))
	fixtures, err := Fixtures(*testdata)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	outDir := filepath.Join(*testdata, "golden")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for _, fx := range fixtures {
		g, err := build(*testdata, fx, version)
		if err != nil {
			fmt.Fprintf(os.Stderr, "goldengen: %s: %v\n", fx, err)
			os.Exit(1)
		}
		b, err := json.MarshalIndent(g, "", " ")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		name := GoldenName(fx)
		if err := os.WriteFile(filepath.Join(outDir, name), append(b, '\n'), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		n := 0
		for _, l := range g.Layers {
			n += len(l.Features)
		}
		fmt.Printf("%s: %d layers, %d features\n", name, len(g.Layers), n)
	}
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

func build(testdata, fx, version string) (*Golden, error) {
	path := gdalPath(filepath.Join(testdata, fx))
	g := &Golden{GDAL: version, Fixture: fx}
	args := append([]string{"-json", "-features", "-oo", "LIST_ALL_TABLES=YES"}, wktConfig...)
	args = append(args, path)
	out, err := exec.Command("ogrinfo", args...).Output()
	if err != nil {
		g.OpenError = true
		return g, nil
	}
	var info ogrInfo
	dec := json.NewDecoder(bytes.NewReader(out))
	dec.UseNumber()
	if err := dec.Decode(&info); err != nil {
		return nil, fmt.Errorf("ogrinfo json: %w", err)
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
		var csvRows [][]string
		if len(l.Features) > 0 && (len(l.GeometryFields) > 0 || len(binFields) > 0) {
			csvRows, err = geometries(path, l.Name, binFields)
			if err != nil {
				return nil, fmt.Errorf("layer %s: %w", l.Name, err)
			}
			if len(csvRows) != len(l.Features) {
				return nil, fmt.Errorf("layer %s: %d CSV rows for %d features", l.Name, len(csvRows), len(l.Features))
			}
		}
		for i, f := range l.Features {
			gf := Feature{FID: f.FID, Properties: f.Properties}
			if gf.Properties == nil {
				gf.Properties = map[string]json.RawMessage{}
			}
			if csvRows != nil {
				row := csvRows[i]
				col := 0
				if len(l.GeometryFields) > 0 {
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
			gl.Features = append(gl.Features, gf)
		}
		if gl.Features == nil {
			gl.Features = []Feature{}
		}
		g.Layers = append(g.Layers, gl)
	}
	return g, nil
}

// gdalPath returns the path GDAL should open: for a zip, the /vsizip/
// path of the directory holding a00000001.gdbtable.
func gdalPath(p string) string {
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
func geometries(path, layer string, binFields []string) ([][]string, error) {
	cols := []string{`FID AS "__fid"`}
	for _, b := range binFields {
		cols = append(cols, `"`+b+`"`)
	}
	sql := "SELECT " + strings.Join(cols, ", ") + ` FROM "` + layer + `"`
	args := append([]string{"-q", "-f", "CSV", "/vsistdout/", path, "-oo", "LIST_ALL_TABLES=YES",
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
