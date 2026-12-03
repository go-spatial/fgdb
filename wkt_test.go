package fgdb

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// parseWKT parses the ISO WKT OGR writes into a Geometry, for comparison.
func parseWKT(s string) (*Geometry, error) {
	p := &wktParser{s: s}
	g, err := p.geometry(false, false, false)
	if err != nil {
		return nil, err
	}
	p.ws()
	if p.pos != len(p.s) {
		return nil, fmt.Errorf("trailing text at %d", p.pos)
	}
	return g, nil
}

type wktParser struct {
	s   string
	pos int
}

func (p *wktParser) ws() {
	for p.pos < len(p.s) && (p.s[p.pos] == ' ' || p.s[p.pos] == '\n' || p.s[p.pos] == '\t') {
		p.pos++
	}
}

func (p *wktParser) word() string {
	p.ws()
	st := p.pos
	for p.pos < len(p.s) && (p.s[p.pos] >= 'A' && p.s[p.pos] <= 'Z' || p.s[p.pos] >= 'a' && p.s[p.pos] <= 'z') {
		p.pos++
	}
	return strings.ToUpper(p.s[st:p.pos])
}

func (p *wktParser) peek() byte {
	p.ws()
	if p.pos < len(p.s) {
		return p.s[p.pos]
	}
	return 0
}

func (p *wktParser) expect(c byte) error {
	if p.peek() != c {
		return fmt.Errorf("expected %q at %d in %.60q", c, p.pos, p.s[min(p.pos, len(p.s)):])
	}
	p.pos++
	return nil
}

var wktTypes = map[string]GeomType{
	"POINT": GeomPoint, "LINESTRING": GeomLineString, "POLYGON": GeomPolygon,
	"MULTIPOINT": GeomMultiPoint, "MULTILINESTRING": GeomMultiLineString,
	"MULTIPOLYGON": GeomMultiPolygon, "GEOMETRYCOLLECTION": GeomGeometryCollection,
	"CIRCULARSTRING": GeomCircularString, "COMPOUNDCURVE": GeomCompoundCurve,
	"CURVEPOLYGON": GeomCurvePolygon, "MULTICURVE": GeomMultiCurve,
	"MULTISURFACE": GeomMultiSurface, "POLYHEDRALSURFACE": GeomPolyhedralSurface,
	"TIN": GeomTIN, "TRIANGLE": GeomTriangle,
}

// geometry parses a tagged geometry, or (when bare is set) an untagged
// member of type bareType.
func (p *wktParser) geometry(bare bool, z, m bool) (*Geometry, error) {
	return p.typed("", z, m)
}

func (p *wktParser) typed(defaultType string, z, m bool) (*Geometry, error) {
	name := defaultType
	if p.peek() != '(' {
		name = p.word()
		save := p.pos
		switch p.word() {
		case "Z":
			z, m = true, false
		case "M":
			z, m = false, true
		case "ZM":
			z, m = true, true
		default:
			p.pos = save
		}
	}
	t, ok := wktTypes[name]
	if !ok {
		return nil, fmt.Errorf("unknown type %q at %d", name, p.pos)
	}
	g := &Geometry{Type: t, HasZ: z, HasM: m}
	save := p.pos
	if p.word() == "EMPTY" {
		return g, nil
	}
	p.pos = save
	if err := p.expect('('); err != nil {
		return nil, err
	}
	switch t {
	case GeomPoint:
		pt, err := p.coord(z, m)
		if err != nil {
			return nil, err
		}
		g.Points = []Point{pt}
	case GeomLineString, GeomCircularString:
		pts, err := p.coords(z, m)
		if err != nil {
			return nil, err
		}
		g.Points = pts
	default:
		member := map[GeomType]string{
			GeomPolygon: "LINESTRING", GeomTriangle: "LINESTRING", GeomMultiPoint: "POINT",
			GeomMultiLineString: "LINESTRING", GeomMultiPolygon: "POLYGON",
			GeomCompoundCurve: "LINESTRING", GeomCurvePolygon: "LINESTRING",
			GeomMultiCurve: "LINESTRING", GeomMultiSurface: "POLYGON",
			GeomPolyhedralSurface: "POLYGON", GeomTIN: "TRIANGLE",
		}[t]
		for {
			var c *Geometry
			var err error
			if t == GeomMultiPoint && p.peek() != '(' && (p.peek() == '-' || p.peek() == '.' || p.peek() >= '0' && p.peek() <= '9' || p.peek() == 'n' || p.peek() == 'i') {
				pt, err2 := p.coord(z, m)
				if err2 != nil {
					return nil, err2
				}
				c = &Geometry{Type: GeomPoint, HasZ: z, HasM: m, Points: []Point{pt}}
			} else {
				c, err = p.typed(member, z, m)
				if err != nil {
					return nil, err
				}
			}
			g.Parts = append(g.Parts, c)
			if p.peek() == ',' {
				p.pos++
				continue
			}
			break
		}
	}
	if err := p.expect(')'); err != nil {
		return nil, err
	}
	return g, nil
}

func (p *wktParser) coords(z, m bool) ([]Point, error) {
	var out []Point
	for {
		pt, err := p.coord(z, m)
		if err != nil {
			return nil, err
		}
		out = append(out, pt)
		if p.peek() == ',' {
			p.pos++
			continue
		}
		return out, nil
	}
}

func (p *wktParser) num() (float64, error) {
	p.ws()
	st := p.pos
	for p.pos < len(p.s) && strings.IndexByte("0123456789+-.eEnaifINAF", p.s[p.pos]) >= 0 {
		p.pos++
	}
	tok := p.s[st:p.pos]
	switch strings.ToLower(tok) {
	case "nan", "-nan":
		return math.NaN(), nil
	case "inf":
		return math.Inf(1), nil
	case "-inf":
		return math.Inf(-1), nil
	}
	return strconv.ParseFloat(tok, 64)
}

func (p *wktParser) coord(z, m bool) (Point, error) {
	var pt Point
	var err error
	if pt.X, err = p.num(); err != nil {
		return pt, err
	}
	if pt.Y, err = p.num(); err != nil {
		return pt, err
	}
	if z {
		if pt.Z, err = p.num(); err != nil {
			return pt, err
		}
	}
	if m {
		if pt.M, err = p.num(); err != nil {
			return pt, err
		}
	}
	return pt, nil
}

// closeEnough compares coordinates: equal, both NaN, or within 1e-9
// relative.
func closeEnough(a, b float64) bool {
	if a == b || (math.IsNaN(a) && math.IsNaN(b)) {
		return true
	}
	d := math.Abs(a - b)
	return d <= 1e-9*math.Max(math.Abs(a), math.Abs(b)) || d < closeEnoughTol
}

// closeEnoughTol is the absolute tolerance of closeEnough.
var closeEnoughTol = 1e-12

// compareGeom returns "" when g matches want, else a description of the
// first difference.
func compareGeom(got, want *Geometry, path string) string {
	if got == nil || want == nil {
		if got == nil && want == nil {
			return ""
		}
		return fmt.Sprintf("%s: got %v, want %v", path, got != nil, want != nil)
	}
	if got.Type != want.Type || got.HasZ != want.HasZ || got.HasM != want.HasM {
		return fmt.Sprintf("%s: type %v Z=%v M=%v, want %v Z=%v M=%v", path, got.Type, got.HasZ, got.HasM, want.Type, want.HasZ, want.HasM)
	}
	if len(got.Points) != len(want.Points) {
		return fmt.Sprintf("%s: %d points, want %d", path, len(got.Points), len(want.Points))
	}
	for i := range got.Points {
		a, b := got.Points[i], want.Points[i]
		if !closeEnough(a.X, b.X) || !closeEnough(a.Y, b.Y) ||
			(got.HasZ && !closeEnough(a.Z, b.Z)) || (got.HasM && !closeEnough(a.M, b.M)) {
			return fmt.Sprintf("%s: point %d %v, want %v", path, i, a, b)
		}
	}
	if len(got.Parts) != len(want.Parts) {
		return fmt.Sprintf("%s: %d parts, want %d", path, len(got.Parts), len(want.Parts))
	}
	for i := range got.Parts {
		if d := compareGeom(got.Parts[i], want.Parts[i], fmt.Sprintf("%s/%d", path, i)); d != "" {
			return d
		}
	}
	return ""
}
