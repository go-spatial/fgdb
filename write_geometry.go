// Encoding of geometries in the extended shape buffer format.
//
// Ported from GDAL ogr/ogrsf_frmts/openfilegdb/filegdbtable_write.cpp
// (EncodeEnvelope, EncodeGeometry) and the geometry checks of
// ogropenfilegdblayer_write.cpp (PrepareFileGDBFeature).
// Original author: Even Rouault.
// Copyright (c) 2022, Even Rouault <even dot rouault at spatialys.com>
// Licensed under the MIT licence; see LICENSE.

package fgdb

import (
	"errors"
	"fmt"
	"math"
)

// fitsVarUint and fitsVarInt are CHECK_CAN_BE_ENCODED_ON_VARUINT and
// CHECK_CAN_BE_ENCODED_ON_VARINT.
func fitsVarUint(v float64) bool { return v >= 0 && v < 18446744073709551616.0 }

func fitsVarInt(v float64, last int64) bool {
	if !(v >= -9223372036854775808.0 && v < 9223372036854775808.0) {
		return false
	}
	d := v - float64(last)
	return d >= -9223372036854775808.0 && d < 9223372036854775808.0
}

// shapeBuilder accumulates the vertices, part sizes and curve
// descriptions of a multi part shape.
type shapeBuilder struct {
	gi         *GeomInfo
	hasZ, hasM bool
	pts        []Point
	parts      []uint32
	curves     []byte
	nCurves    int
}

func (s *shapeBuilder) addArc(mid Point) {
	s.nCurves++
	s.curves = appendVarUint(s.curves, uint64(len(s.pts)-1))
	s.curves = append(s.curves, segArc)
	s.curves = appendF64(s.curves, mid.X)
	s.curves = appendF64(s.curves, mid.Y)
	s.curves = appendU32(s.curves, arcIP) // DefinedIP
}

// addCurve adds one part (LineString, CircularString or CompoundCurve),
// reversed when reverse is set (ProcessCurve and the ring loop of
// ProcessSurface).
func (s *shapeBuilder) addCurve(g *Geometry, reverse bool) error {
	before := len(s.pts)
	switch g.Type {
	case GeomLineString:
		n := len(g.Points)
		for i := 0; i < n; i++ {
			j := i
			if reverse {
				j = n - 1 - i
			}
			s.pts = append(s.pts, g.Points[j])
		}
	case GeomCircularString:
		s.addCircular(g.Points, true, reverse)
	case GeomCompoundCurve:
		n := len(g.Parts)
		for k := 0; k < n; k++ {
			c := g.Parts[k]
			if reverse {
				c = g.Parts[n-1-k]
			}
			first := k == 0
			switch c.Type {
			case GeomLineString:
				m := len(c.Points)
				start := 1
				if first {
					start = 0
				}
				for i := start; i < m; i++ {
					j := i
					if reverse {
						j = m - 1 - i
					}
					s.pts = append(s.pts, c.Points[j])
				}
			case GeomCircularString:
				s.addCircular(c.Points, first, reverse)
			default:
				return fmt.Errorf("%v in a compound curve", c.Type)
			}
		}
	default:
		return fmt.Errorf("%v is not a curve", g.Type)
	}
	s.parts = append(s.parts, uint32(len(s.pts)-before))
	return nil
}

func (s *shapeBuilder) addCircular(pts []Point, first, reverse bool) {
	n := len(pts)
	at := func(i int) Point {
		if reverse {
			return pts[n-1-i]
		}
		return pts[i]
	}
	for i := 0; i < n; i++ {
		if i > 0 || first {
			s.pts = append(s.pts, at(i))
		}
		if i+1 < n {
			i++
			s.addArc(at(i))
		}
	}
}

// ringClockwise is isClockwise on a ring: OGRLineString's for linear
// rings, OGRCurve's on the vertices for curves.
func ringClockwise(r *Geometry) bool {
	if r.Type == GeomLineString {
		return isClockwise(r.Points, 2)
	}
	return isClockwise(curveVertices(r), 3)
}

// addSurface adds the rings of a Polygon or CurvePolygon, the first one
// clockwise and the others counter clockwise (ProcessSurface).
func (s *shapeBuilder) addSurface(g *Geometry) error {
	if g.Type != GeomPolygon && g.Type != GeomCurvePolygon {
		return fmt.Errorf("%v is not a surface", g.Type)
	}
	for i, r := range g.Parts {
		if r.IsEmpty() {
			continue
		}
		reverse := (i == 0) != ringClockwise(r)
		if err := s.addCurve(r, reverse); err != nil {
			return err
		}
	}
	return nil
}

// appendCoords writes the envelope, part sizes, coordinates and curves
// of a multi part shape (WriteEndOfCurveOrSurface).
func (s *shapeBuilder) appendEnd(b []byte, g *Geometry) ([]byte, error) {
	b = appendVarUint(b, uint64(len(s.pts)))
	if len(s.pts) == 0 {
		return b, nil
	}
	b = appendVarUint(b, uint64(len(s.parts)))
	if s.nCurves > 0 {
		b = appendVarUint(b, uint64(s.nCurves))
	}
	var err error
	if b, err = appendEnvelope(b, s.gi, g); err != nil {
		return nil, err
	}
	for i := 0; i < len(s.parts)-1; i++ {
		b = appendVarUint(b, uint64(s.parts[i]))
	}
	if b, err = appendCoords(b, s.gi, s.pts, s.hasZ, s.hasM); err != nil {
		return nil, err
	}
	return append(b, s.curves...), nil
}

// appendCoords writes X/Y, then Z, then M as delta encoded integers on the
// column's grid.
func appendCoords(b []byte, gi *GeomInfo, pts []Point, hasZ, hasM bool) ([]byte, error) {
	var lastX, lastY int64
	for _, p := range pts {
		x := math.Round((p.X - gi.XOrigin) * gi.XYScale)
		if !fitsVarInt(x, lastX) {
			return nil, errors.New("cannot encode X value")
		}
		y := math.Round((p.Y - gi.YOrigin) * gi.XYScale)
		if !fitsVarInt(y, lastY) {
			return nil, errors.New("cannot encode Y value")
		}
		b = appendVarInt(b, int64(x)-lastX)
		b = appendVarInt(b, int64(y)-lastY)
		lastX, lastY = int64(x), int64(y)
	}
	if hasZ {
		var last int64
		for _, p := range pts {
			z := math.Round((p.Z - gi.ZOrigin) * gi.ZScale)
			if !fitsVarInt(z, last) {
				return nil, errors.New("cannot encode Z value")
			}
			b = appendVarInt(b, int64(z)-last)
			last = int64(z)
		}
	}
	if hasM {
		var last int64
		for _, p := range pts {
			m := math.Round((p.M - gi.MOrigin) * gi.MScale)
			if !fitsVarInt(m, last) {
				return nil, errors.New("cannot encode M value")
			}
			b = appendVarInt(b, int64(m)-last)
			last = int64(m)
		}
	}
	return b, nil
}

// appendEnvelope is EncodeEnvelope.
func appendEnvelope(b []byte, gi *GeomInfo, g *Geometry) ([]byte, error) {
	env, ok := g.Envelope()
	if !ok {
		return nil, errors.New("geometry without valid coordinates")
	}
	for _, v := range []float64{
		(env.MinX - gi.XOrigin) * gi.XYScale,
		(env.MinY - gi.YOrigin) * gi.XYScale,
		(env.MaxX - env.MinX) * gi.XYScale,
		(env.MaxY - env.MinY) * gi.XYScale,
	} {
		if !fitsVarUint(v) {
			return nil, errors.New("cannot encode envelope")
		}
		b = appendVarUint(b, uint64(v+0.5))
	}
	return b, nil
}

// pointValue encodes one point coordinate, with 0 for NaN (Esri's empty
// value, which GDAL refuses to write).
func pointValue(b []byte, v, origin, scale float64) ([]byte, error) {
	if math.IsNaN(v) {
		return append(b, 0), nil
	}
	d := (v-origin)*scale + 1
	if !fitsVarUint(d) {
		return nil, errors.New("cannot encode value")
	}
	return appendVarUint(b, uint64(d+0.5)), nil
}

func simpleShapeType(hasZ, hasM bool, plain, z, m, zm byte) byte {
	switch {
	case hasZ && hasM:
		return zm
	case hasZ:
		return z
	case hasM:
		return m
	}
	return plain
}

// checkGeomType is the geometry type check of PrepareFileGDBFeature.
func checkGeomType(tableGeom byte, t GeomType) error {
	ok := false
	switch tableGeom {
	case tableGeomPoint:
		ok = t == GeomPoint
	case tableGeomMultiPoint:
		ok = t == GeomMultiPoint
	case tableGeomLine:
		ok = t == GeomLineString || t == GeomMultiLineString || t == GeomCircularString ||
			t == GeomCompoundCurve || t == GeomMultiCurve
	case tableGeomPolygon:
		ok = t == GeomPolygon || t == GeomMultiPolygon || t == GeomCurvePolygon || t == GeomMultiSurface
	case tableGeomMultiPatch:
		return fmt.Errorf("%w: writing multipatch geometries", ErrUnsupported)
	}
	if !ok {
		return fmt.Errorf("a %v cannot be written in a %s layer", t, tableGeomName(tableGeom))
	}
	return nil
}

func tableGeomName(t byte) string {
	switch t {
	case tableGeomPoint:
		return "point"
	case tableGeomMultiPoint:
		return "multipoint"
	case tableGeomLine:
		return "polyline"
	case tableGeomPolygon:
		return "polygon"
	case tableGeomMultiPatch:
		return "multipatch"
	}
	return "non spatial"
}

// encodeGeometry is EncodeGeometry: Z and M are written when the geometry
// has them.
func (w *tableWriter) encodeGeometry(gi *GeomInfo, g *Geometry) ([]byte, error) {
	if err := checkGeomType(w.geomType, g.Type); err != nil {
		return nil, err
	}
	hasZ := g.HasZ && gi.HasZOriginScale
	hasM := g.HasM && gi.HasMOriginScale
	b := make([]byte, 0, 32)
	switch g.Type {
	case GeomPoint:
		b = append(b, simpleShapeType(hasZ, hasM, shptPoint, shptPointZ, shptPointM, shptPointZM))
		if len(g.Points) == 0 {
			b = append(b, 0, 0)
			if hasZ {
				b = append(b, 0)
			}
			if hasM {
				b = append(b, 0)
			}
			return b, nil
		}
		p := g.Points[0]
		var err error
		if b, err = pointValue(b, p.X, gi.XOrigin, gi.XYScale); err != nil {
			return nil, err
		}
		if b, err = pointValue(b, p.Y, gi.YOrigin, gi.XYScale); err != nil {
			return nil, err
		}
		if hasZ {
			if b, err = pointValue(b, p.Z, gi.ZOrigin, gi.ZScale); err != nil {
				return nil, err
			}
		}
		if hasM {
			if b, err = pointValue(b, p.M, gi.MOrigin, gi.MScale); err != nil {
				return nil, err
			}
		}
		return b, nil

	case GeomMultiPoint:
		b = append(b, simpleShapeType(hasZ, hasM, shptMultiPoint, shptMultiPointZ, shptMultiPointM, shptMultiPointZM))
		var pts []Point
		for _, p := range g.Parts {
			pts = append(pts, p.Points...)
		}
		pts = append(pts, g.Points...)
		b = appendVarUint(b, uint64(len(pts)))
		if len(pts) == 0 {
			return b, nil
		}
		var err error
		if b, err = appendEnvelope(b, gi, g); err != nil {
			return nil, err
		}
		return appendCoords(b, gi, pts, hasZ, hasM)

	case GeomLineString, GeomCircularString, GeomCompoundCurve, GeomMultiLineString, GeomMultiCurve:
		s := &shapeBuilder{gi: gi, hasZ: hasZ, hasM: hasM}
		if g.Type == GeomMultiLineString || g.Type == GeomMultiCurve {
			for _, c := range g.Parts {
				if err := s.addCurve(c, false); err != nil {
					return nil, err
				}
			}
		} else if err := s.addCurve(g, false); err != nil {
			return nil, err
		}
		if s.nCurves > 0 {
			b = appendVarUint(b, uint64(shptGeneralPolyline|extShapeCurveFlag|zmFlags(hasZ, hasM)))
		} else {
			b = append(b, simpleShapeType(hasZ, hasM, shptArc, shptArcZ, shptArcM, shptArcZM))
		}
		return s.appendEnd(b, g)

	case GeomPolygon, GeomCurvePolygon, GeomMultiPolygon, GeomMultiSurface:
		s := &shapeBuilder{gi: gi, hasZ: hasZ, hasM: hasM}
		if g.Type == GeomMultiPolygon || g.Type == GeomMultiSurface {
			for _, p := range g.Parts {
				if err := s.addSurface(p); err != nil {
					return nil, err
				}
			}
		} else if err := s.addSurface(g); err != nil {
			return nil, err
		}
		if s.nCurves > 0 {
			b = appendVarUint(b, uint64(shptGeneralPolygon|extShapeCurveFlag|zmFlags(hasZ, hasM)))
		} else {
			b = append(b, simpleShapeType(hasZ, hasM, shptPolygon, shptPolygonZ, shptPolygonM, shptPolygonZM))
		}
		return s.appendEnd(b, g)
	}
	return nil, fmt.Errorf("%w: geometry type %v", ErrUnsupported, g.Type)
}

func zmFlags(hasZ, hasM bool) uint32 {
	f := uint32(0)
	if hasM {
		f |= extShapeMFlag
	}
	if hasZ {
		f |= extShapeZFlag
	}
	return f
}
