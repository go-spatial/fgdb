// Polygon ring organization.
//
// Ported from GDAL ogr/ogrgeometryfactory.cpp
// (OGRGeometryFactory::organizePolygons, fast version, methods NORMAL and
// ONLY_CCW), ogr/ogrlinearring.cpp (isPointInRing,
// isPointOnRingBoundary) and ogr/ogrlinestring.cpp (get_LinearArea,
// isClockwise).
// Original authors: Frank Warmerdam, Even Rouault.
// Copyright (c) 1999, Frank Warmerdam
// Copyright (c) 2008-2014, Even Rouault <even dot rouault at spatialys.com>
// Licensed under the MIT licence; see LICENSE.
//
// Not ported: the GEOS based repair that OGR applies (when built with GEOS)
// to an exterior ring with repeated vertices that is valid under the
// "self touching ring forming a hole" rule; OGR then splits it with
// MakeValid before organizing.

package fgdb

import (
	"math"
	"sort"
)

type organizeMethod int

const (
	methodNormal organizeMethod = iota
	methodOnlyCCW
)

// linearArea is OGRSimpleCurve::get_LinearArea. checkClosed is false for
// linear rings (whose WkbSize() is 0 in OGR) and true for line strings.
func linearArea(p []Point, checkClosed bool) float64 {
	n := len(p)
	if n < 2 || (checkClosed && (p[0].X != p[n-1].X || p[0].Y != p[n-1].Y)) {
		return 0
	}
	sum := p[0].X * (p[1].Y - p[n-1].Y)
	for i := 1; i < n-1; i++ {
		sum += p[i].X * (p[i+1].Y - p[i-1].Y)
	}
	sum += p[n-1].X * (p[0].Y - p[n-2].Y)
	return 0.5 * math.Abs(sum)
}

// isClockwise is OGRLineString::isClockwise (minPoints 2) and
// OGRCurve::isClockwise (minPoints 3).
func isClockwise(p []Point, minPoints int) bool {
	n := len(p)
	if n < minPoints {
		return true
	}
	fallback := false
	v := 0
	for i := 1; i < n-1; i++ {
		if p[i].Y < p[v].Y || (p[i].Y == p[v].Y && p[i].X > p[v].X) {
			v = i
			fallback = false
		} else if p[i].Y == p[v].Y && p[i].X == p[v].X {
			fallback = true
		}
	}
	const eps = 1e-5
	near := func(a, b Point) bool { return math.Abs(a.X-b.X) < eps && math.Abs(a.Y-b.Y) < eps }
	next := v - 1
	if next < 0 {
		next = n - 1 - 1
	}
	if near(p[next], p[v]) {
		fallback = true
	}
	dx0 := p[next].X - p[v].X
	dy0 := p[next].Y - p[v].Y
	next = v + 1
	if next >= n-1 {
		next = 0
	}
	if near(p[next], p[v]) {
		fallback = true
	}
	dx1 := p[next].X - p[v].X
	dy1 := p[next].Y - p[v].Y
	cross := dx1*dy0 - dx0*dy1
	if !fallback {
		if cross > 0 {
			return false
		} else if cross < 0 {
			return true
		}
	}
	sum := p[0].X * (p[1].Y - p[n-1].Y)
	for i := 1; i < n-1; i++ {
		sum += p[i].X * (p[i+1].Y - p[i-1].Y)
	}
	sum += p[n-1].X * (p[0].Y - p[n-2].Y)
	return sum < 0
}

// isPointInRing is OGRLinearRing::isPointInRing without the envelope test
// (strict inclusion, ray crossing).
func isPointInRing(ring []Point, x, y float64) bool {
	if len(ring) < 4 || math.IsNaN(x) {
		return false
	}
	crossings := 0
	px := ring[0].X - x
	py := ring[0].Y - y
	for i := 1; i < len(ring); i++ {
		x1 := ring[i].X - x
		y1 := ring[i].Y - y
		x2, y2 := px, py
		if (y1 > 0 && y2 <= 0) || (y2 > 0 && y1 <= 0) {
			if (x1*y2-x2*y1)/(y2-y1) > 0 {
				crossings++
			}
		}
		px, py = x1, y1
	}
	return crossings%2 != 0
}

// isPointOnRingBoundary is OGRLinearRing::isPointOnRingBoundary without the
// envelope test.
func isPointOnRingBoundary(ring []Point, x, y float64) bool {
	if len(ring) < 4 {
		return false
	}
	pdx := x - ring[0].X
	pdy := y - ring[0].Y
	for i := 1; i < len(ring); i++ {
		dx1 := x - ring[i].X
		dy1 := y - ring[i].Y
		dx2, dy2 := pdx, pdy
		if dx1*dy2-dx2*dy1 == 0 {
			if !(dx1 == dx2 && dy1 == dy2) {
				sx := ring[i].X - ring[i-1].X
				sy := ring[i].Y - ring[i-1].Y
				cp := dx2*sx + dy2*sy
				if cp >= 0 && cp <= sx*sx+sy*sy {
					return true
				}
			}
		}
		pdx, pdy = dx1, dy1
	}
	return false
}

type polyEx struct {
	poly      *Geometry // Polygon or CurvePolygon with one ring
	test      []Point   // linear exterior ring used for point tests
	env       Envelope
	start     Point
	hasStart  bool
	index     int
	enclosing int // index in the slice sorted by initial index; -1 if none
	area      float64
	topLevel  bool
	cw        bool
}

func curveIsClosed(g *Geometry) bool {
	v := curveVertices(g)
	if len(v) == 0 {
		return false
	}
	return v[0].X == v[len(v)-1].X && v[0].Y == v[len(v)-1].Y
}

// ringArea is the area of a polygon exterior ring as OGR computes it.
func ringArea(poly *Geometry, ring *Geometry) float64 {
	if poly.Type == GeomPolygon {
		return linearArea(ring.Points, false)
	}
	switch ring.Type {
	case GeomLineString:
		return linearArea(ring.Points, true)
	default:
		if !curveIsClosed(ring) {
			return 0
		}
		if ring.Type == GeomCircularString && len(ring.Points) == 3 {
			p := ring.Points
			if p[0].X == p[2].X && p[0].Y == p[2].Y {
				r := math.Hypot(p[1].X-p[0].X, p[1].Y-p[0].Y) / 2
				return math.Pi * r * r
			}
		}
		return linearArea(strokeCurve(ring, 0), false)
	}
}

// organizePolygons assembles single ring polygons into a Polygon,
// CurvePolygon, MultiPolygon or MultiSurface.
func organizePolygons(polys []*Geometry, method organizeMethod) *Geometry {
	if len(polys) == 0 {
		return &Geometry{Type: GeomPolygon}
	}
	if len(polys) == 1 {
		return polys[0]
	}
	hasCurves := false
	for _, p := range polys {
		if p.Type == GeomCurvePolygon {
			hasCurves = true
		}
	}
	mixedUp := false
	nCW := 0
	idxCW := -1
	var ex []*polyEx
	for i, p := range polys {
		pe := &polyEx{poly: p, index: i, enclosing: -1}
		pe.env, _ = p.Envelope()
		var ring *Geometry
		if len(p.Parts) > 0 {
			ring = p.Parts[0]
		}
		if p.Type == GeomCurvePolygon {
			if ring == nil || !curveIsClosed(ring) {
				// CurvePolyToPoly() fails on non closed rings: OGR drops
				// the polygon.
				continue
			}
			pe.test = strokeCurve(ring, 0)
		} else if ring != nil {
			pe.test = ring.Points
		}
		if hasCurves && p.Type == GeomPolygon {
			cp := &Geometry{Type: GeomCurvePolygon, HasZ: p.HasZ, HasM: p.HasM, Parts: p.Parts}
			pe.poly = cp
		}
		var verts []Point
		if ring != nil {
			verts = curveVertices(ring)
		}
		if ring != nil && len(p.Parts) == 1 && len(verts) >= 4 {
			pe.area = ringArea(p, ring)
			minPts := 2
			if ring.Type != GeomLineString {
				minPts = 3
			}
			pe.cw = isClockwise(verts, minPts)
			pe.start = verts[0]
			pe.hasStart = true
			if pe.cw {
				idxCW = len(ex)
				nCW++
			}
		} else {
			mixedUp = true
		}
		ex = append(ex, pe)
	}
	if len(ex) == 0 {
		return &Geometry{Type: GeomPolygon}
	}
	addRing := func(dst *Geometry, src *Geometry) {
		if len(src.Parts) > 0 {
			dst.Parts = append(dst.Parts, src.Parts[0])
		}
	}
	if method == methodOnlyCCW && nCW == 1 {
		out := ex[idxCW].poly
		out = &Geometry{Type: out.Type, HasZ: out.HasZ, HasM: out.HasM, Parts: append([]*Geometry(nil), out.Parts...)}
		for i, pe := range ex {
			if i != idxCW {
				addRing(out, pe.poly)
			}
		}
		return out
	}

	if !mixedUp {
		sort.SliceStable(ex, func(a, b int) bool { return ex[a].area > ex[b].area })
	}
	ex[0].topLevel = true
	countTop := 1
	byArea := make([]*polyEx, len(ex))
	copy(byArea, ex)
	sort.SliceStable(byArea, func(a, b int) bool { return byArea[a].area < byArea[b].area })
	encl := make(map[*polyEx]*polyEx)
	for i := 1; !mixedUp && i < len(ex); i++ {
		this := ex[i]
		if method == methodOnlyCCW && this.cw {
			countTop++
			this.topLevel = true
			continue
		}
		found := false
		for _, other := range byArea {
			if method == methodOnlyCCW && !other.cw {
				continue
			}
			if other.area < this.area || other == this {
				continue
			}
			if !other.env.Intersects(this.env) {
				continue
			}
			inside := false
			if other.env.Contains(this.env) {
				if method == methodOnlyCCW && other == ex[0] {
					inside = true
				} else if isPointOnRingBoundary(other.test, this.start.X, this.start.Y) {
					inside = insideFromBoundary(this.test, other.test, this.start)
				} else if isPointInRing(other.test, this.start.X, this.start.Y) {
					inside = true
				}
			}
			if inside {
				if other.topLevel {
					this.topLevel = false
					encl[this] = other
				} else {
					countTop++
					this.topLevel = true
				}
				found = true
				break
			}
		}
		if !found {
			countTop++
			this.topLevel = true
		}
	}
	if mixedUp {
		for _, pe := range ex {
			pe.topLevel = true
		}
		countTop = len(ex)
	}
	sort.SliceStable(ex, func(a, b int) bool { return ex[a].index < ex[b].index })

	// Copy the top level polygons so that holes are appended to fresh
	// part slices.
	out := make(map[*polyEx]*Geometry)
	for _, pe := range ex {
		if pe.topLevel {
			p := pe.poly
			out[pe] = &Geometry{Type: p.Type, HasZ: p.HasZ, HasM: p.HasM, Parts: append([]*Geometry(nil), p.Parts...)}
		}
	}
	var single *Geometry
	for _, pe := range ex {
		if !pe.topLevel {
			addRing(out[encl[pe]], pe.poly)
		} else if countTop == 1 {
			single = out[pe]
		}
	}
	if countTop == 1 {
		return single
	}
	ms := &Geometry{Type: GeomMultiPolygon}
	if hasCurves {
		ms.Type = GeomMultiSurface
	}
	for _, pe := range ex {
		if pe.topLevel {
			g := out[pe]
			ms.HasZ, ms.HasM = g.HasZ, g.HasM
			ms.Parts = append(ms.Parts, g)
		}
	}
	return ms
}

// insideFromBoundary decides whether ring this is inside ring other when
// its start point lies on the boundary of other.
func insideFromBoundary(this, other []Point, start Point) bool {
	n := len(this)
	k := 1
	prev := start
	for ; k < n; k++ {
		pt := this[k]
		if pt.X == prev.X && pt.Y == prev.Y {
			continue
		}
		if isPointOnRingBoundary(other, pt.X, pt.Y) {
		} else if isPointInRing(other, pt.X, pt.Y) {
			return true
		} else {
			break
		}
		prev = pt
	}
	if k == n && n > 2 {
		prev = this[0]
		for k = 1; k < n; k++ {
			pt := this[k]
			if pt.X == prev.X && pt.Y == prev.Y {
				continue
			}
			mx := (pt.X + prev.X) / 2
			my := (pt.Y + prev.Y) / 2
			if isPointOnRingBoundary(other, mx, my) {
			} else if isPointInRing(other, mx, my) {
				return true
			} else {
				break
			}
			prev = pt
		}
	}
	return false
}
