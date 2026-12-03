package fgdb

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/go-spatial/fgdb/internal/gdalref"
)

// TestLocalSamples compares every row of local geodatabases with what
// GDAL reports, live (GDAL must be on PATH). It runs only when
// FGDB_LOCAL_SAMPLES lists .gdb paths or glob patterns, separated by the
// OS path list separator. Samples may be licensed or confidential, so the
// test logs counts only: samples are numbered, and no table name, field
// name or value is printed. FGDB_LOCAL_VERBOSE=1 prints the differences
// themselves to stderr for investigation. FGDB_LOCAL_FORCE_TEXT=1 builds
// the reference from ogrinfo's text output even where its JSON works (to
// check that path on the fixtures).
func TestLocalSamples(t *testing.T) {
	env := os.Getenv("FGDB_LOCAL_SAMPLES")
	if env == "" {
		t.Skip("FGDB_LOCAL_SAMPLES not set")
	}
	if _, err := exec.LookPath("ogrinfo"); err != nil {
		t.Skip("ogrinfo not on PATH")
	}
	var paths []string
	for _, e := range filepath.SplitList(env) {
		m, err := filepath.Glob(e)
		if err != nil || len(m) == 0 {
			m = []string{e}
		}
		paths = append(paths, m...)
	}
	sort.Strings(paths)
	verbose := os.Getenv("FGDB_LOCAL_VERBOSE") == "1"
	total := map[string]int{}
	for i, p := range paths {
		r := &countingReporter{name: fmt.Sprintf("local sample %d", i+1), kinds: map[string]int{}, verbose: verbose}
		st := &goldenStats{}
		compareLocal(r, p, st)
		var kinds []string
		for k, n := range r.kinds {
			kinds = append(kinds, fmt.Sprintf("%s=%d", k, n))
			total[k] += n
		}
		sort.Strings(kinds)
		diff := "none"
		if len(kinds) > 0 {
			diff = strings.Join(kinds, " ")
		}
		mode := "ogrinfo JSON"
		if r.text {
			mode = "ogrinfo text and ogr2ogr GeoJSONSeq/CSV, no domains or relationships"
		}
		t.Logf("%s (%s): %d tables, %d rows, %d values, %d geometries compared; SRS code differences %d; differences: %s",
			r.name, mode, st.layers, st.features, st.values, st.geometries, len(st.srsMismatch), diff)
		if verbose {
			for _, s := range st.srsMismatch {
				fmt.Fprintf(os.Stderr, "%s: SRS %s\n", r.name, s)
			}
		}
	}
	for k, n := range total {
		t.Errorf("%d differences of kind %s", n, k)
	}
}

func compareLocal(r *countingReporter, p string, st *goldenStats) {
	db, err := Open(p)
	gp := gdalref.GDALPath(p)
	var g *gdalref.Golden
	var gerr error
	if os.Getenv("FGDB_LOCAL_FORCE_TEXT") != "1" {
		g, gerr = gdalref.Summary(gp)
	}
	if g == nil || g.OpenError {
		// ogrinfo's JSON output crashes on some geodatabases with GDAL
		// 3.13; fall back to its text output and ogr2ogr.
		g, gerr = gdalref.SummaryText(gp)
		if gerr == nil && !g.OpenError {
			r.text = true
		}
	}
	if gerr != nil {
		r.count("reference error", gerr.Error())
		return
	}
	if err != nil {
		if !g.OpenError {
			r.count("open error (GDAL opens it)", err.Error())
		}
		return
	}
	defer db.Close()
	if g.OpenError {
		r.count("opened (GDAL cannot)", "")
		return
	}
	// Table sets.
	mine := map[string]bool{}
	for _, ti := range db.AllTables() {
		if !ti.Compressed {
			mine[ti.Name] = true
		}
	}
	theirs := map[string]bool{}
	for _, l := range g.Layers {
		theirs[l.Name] = true
		if !mine[l.Name] {
			r.count("table only in GDAL", l.Name)
		}
	}
	for n := range mine {
		if !theirs[n] {
			r.count("table only here", n)
		}
	}
	// Domains and relationships, through the golden file types.
	var gf goldenFile
	b, _ := json.Marshal(struct {
		Domains       json.RawMessage `json:"domains,omitempty"`
		Relationships json.RawMessage `json:"relationships,omitempty"`
	}{g.Domains, g.Relationships})
	if err := json.Unmarshal(b, &gf); err != nil {
		r.count("reference error", err.Error())
		return
	}
	if !r.text {
		r.run(func() { compareDomains(r, db, &gf) })
		r.run(func() { compareRelationships(r, db, &gf) })
	}

	for li := range g.Layers {
		l := &g.Layers[li]
		if !mine[l.Name] {
			continue
		}
		tbl, err := db.Table(l.Name)
		if err != nil {
			r.count("table open error", err.Error())
			continue
		}
		features := gdalref.Features
		if r.text {
			features = gdalref.FeaturesGeoJSON
		}
		if err := features(gp, l); err != nil {
			r.count("reference error", err.Error())
			continue
		}
		var gl goldenLayer
		b, err := json.Marshal(l)
		if err == nil {
			err = json.Unmarshal(b, &gl)
		}
		l.Features = nil
		if err != nil {
			r.count("reference error", err.Error())
			continue
		}
		st.layers++
		r.layer = li + 1
		r.run(func() { compareLayer(r, tbl, &gl, st) })
	}
}

// countingReporter counts differences by kind, classifying the format
// string of each report (never its arguments).
type countingReporter struct {
	name    string
	layer   int
	kinds   map[string]int
	verbose bool
	text    bool // reference from ogrinfo text and ogr2ogr output
}

type stopLayer struct{}

func (r *countingReporter) Name() string { return fmt.Sprintf("%s table %d", r.name, r.layer) }

func (r *countingReporter) Errorf(format string, args ...any) {
	r.count(classify(format), fmt.Sprintf(format, args...))
}

func (r *countingReporter) Fatalf(format string, args ...any) {
	r.count(classify(format)+" (table comparison stopped)", fmt.Sprintf(format, args...))
	panic(stopLayer{})
}

func (r *countingReporter) count(kind, detail string) {
	r.kinds[kind]++
	if r.verbose {
		fmt.Fprintf(os.Stderr, "%s: %s: %s\n", r.Name(), kind, detail)
	}
}

func (r *countingReporter) run(f func()) {
	defer func() {
		if v := recover(); v != nil {
			if _, ok := v.(stopLayer); !ok {
				panic(v)
			}
		}
	}()
	f()
}

func classify(format string) string {
	switch {
	case strings.HasPrefix(format, "count "):
		return "row count"
	case strings.HasPrefix(format, "fid column"), strings.HasPrefix(format, "geometry type"),
		strings.HasPrefix(format, "geometry field"), strings.HasPrefix(format, "geometry nullable"):
		return "layer definition"
	case strings.HasPrefix(format, "extent"):
		return "extent"
	case strings.HasPrefix(format, "field %d:"), strings.HasPrefix(format, "%d fields"):
		return "field definition"
	case strings.HasPrefix(format, "row %d: %v"):
		return "read error"
	case strings.HasPrefix(format, "more rows"), strings.HasPrefix(format, "row %d: fid"), strings.HasPrefix(format, "%d rows"):
		return "row set"
	case strings.HasPrefix(format, "fid %d field %s: binary"):
		return "binary value"
	case strings.HasPrefix(format, "fid %d field %s:"):
		return "value"
	case strings.HasPrefix(format, "fid %d: golden WKT"):
		return "reference error"
	case strings.HasPrefix(format, "fid %d:"):
		return "geometry"
	case strings.HasPrefix(format, "domain"):
		return "domain"
	case strings.Contains(format, "relationship"):
		return "relationship"
	}
	return "other"
}
