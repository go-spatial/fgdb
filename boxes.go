package fgdb

import (
	"math"
)

// Bounding boxes in memory.
//
// A spatial query tests every candidate row's bounding box, which it reads
// from the row on disk. When the .spx index is coarse for the data (one grid
// level sized by a few long features: a country's gas network written by
// GDAL got 35 km cells for its lines), a tile-sized query reads tens of
// thousands of rows to keep a few hundred. CacheBoxes reads every row's box
// once and keeps it, 16 bytes a row, so a query reads only the rows whose box
// reaches the envelope. Results are the same with or without it: the cached
// box is rounded outward and the exact test on the row still runs.

// box states for a row: no geometry (never matches), a box, or one the
// filter lets through without a box (an unknown shape type or a blob too
// short to hold one, as intersects does).
const (
	boxNone = iota
	boxSome
	boxAll
)

// rawBox reads the bounding box of a stored geometry in the integer units
// of the geometry column: x, y, and for shapes other than points the width
// and height (zero for points).
func rawBox(b []byte) (v [4]uint64, state int) {
	p := 0
	gt, ok := readVarUint32(b, &p)
	if !ok {
		return v, boxNone
	}
	toSkip := 0
	switch gt & 0xff {
	case shptNull:
		return v, boxNone
	case shptPoint, shptPointM, shptPointZ, shptPointZM, shptGeneralPoint:
		x, ok := readVarUint64(b, &p)
		if !ok || x == 0 {
			return v, boxNone
		}
		y, ok := readVarUint64(b, &p)
		if !ok {
			return v, boxNone
		}
		// A y of 0 wraps, as it does in intersects.
		v[0], v[1] = x-1, y-1
		return v, boxSome
	case shptMultiPoint, shptMultiPointM, shptMultiPointZ, shptMultiPointZM, shptGeneralMultiPoint:
	case shptArc, shptArcM, shptArcZ, shptArcZM, shptPolygon, shptPolygonM, shptPolygonZ, shptPolygonZM:
		toSkip = 1
	case shptGeneralPolyline, shptGeneralPolygon:
		toSkip = 1
		if gt&extShapeCurveFlag != 0 {
			toSkip = 2
		}
	case shptGeneralMultiPatch, shptMultiPatch, shptMultiPatchM:
		toSkip = 2
	default:
		return v, boxAll
	}
	n, ok := readVarUint32(b, &p)
	if !ok || n == 0 {
		return v, boxNone
	}
	if !skipVarUint(b, &p, toSkip) {
		return v, boxAll
	}
	for i := range v {
		if v[i], ok = readVarUint64(b, &p); !ok {
			return v, boxAll
		}
	}
	return v, boxSome
}

// CacheBoxes reads every row's bounding box and keeps it for spatial
// queries. It reads the whole table once. Call it before querying from
// several goroutines; it is not safe to run beside a query.
func (t *Table) CacheBoxes() error {
	if t.GeomField < 0 {
		return nil
	}
	gi := t.Fields[t.GeomField].Geom
	n := t.t.totalCount
	boxes := make([]float32, 4*n)
	nan := float32(math.NaN())
	inf := float32(math.Inf(1))
	for i := range boxes {
		boxes[i] = nan
	}
	down := func(v float64) float32 {
		f := float32(v)
		if float64(f) > v {
			f = math.Nextafter32(f, -inf)
		}
		return f
	}
	up := func(v float64) float32 {
		f := float32(v)
		if float64(f) < v {
			f = math.Nextafter32(f, inf)
		}
		return f
	}
	// Integer units to coordinates, as newBBoxFilter maps the other way
	// (r = 0.5 + (c-origin)*scale, truncated): a row whose integer box
	// meets the filter's integer box has its coordinate box within one
	// unit of the envelope, so widen by a unit on each side.
	unit := 1 / gi.XYScale
	for iRow := int64(0); iRow < n; iRow++ {
		iRow = t.t.nextBlockRow(iRow)
		if iRow >= n {
			break
		}
		blob, err := t.t.readRowBlob(iRow)
		if err != nil {
			return err
		}
		if blob == nil {
			continue
		}
		g, ok, err := t.rawGeometry(blob)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		v, state := rawBox(g)
		b := boxes[4*iRow : 4*iRow+4]
		switch state {
		case boxAll:
			b[0], b[1], b[2], b[3] = -inf, -inf, inf, inf
		case boxSome:
			x0 := gi.XOrigin + float64(v[0])*unit
			y0 := gi.YOrigin + float64(v[1])*unit
			x1 := gi.XOrigin + float64(v[0]+v[2])*unit
			y1 := gi.YOrigin + float64(v[1]+v[3])*unit
			b[0], b[1], b[2], b[3] = down(x0-unit), down(y0-unit), up(x1+unit), up(y1+unit)
		}
	}
	t.boxes = boxes
	return nil
}

// boxMisses reports whether row iRow's cached box lies wholly outside env.
// Without a cache it reports false, and the row is read.
func (t *Table) boxMisses(iRow int64, env *Envelope) bool {
	if t.boxes == nil {
		return false
	}
	b := t.boxes[4*iRow : 4*iRow+4]
	if b[0] != b[0] { // NaN: no geometry
		return true
	}
	return float64(b[0]) > env.MaxX || float64(b[2]) < env.MinX || float64(b[1]) > env.MaxY || float64(b[3]) < env.MinY
}
