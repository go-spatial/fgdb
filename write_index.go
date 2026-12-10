// Writing of .gdbindexes, attribute indexes (.atx) and spatial indexes
// (.spx).
//
// Ported from GDAL ogr/ogrsf_frmts/openfilegdb/filegdbindex_write.cpp
// (RefreshIndices, CreateGdbIndexesFile,
// ComputeOptimalSpatialIndexGridResolution, WriteIndex,
// CreateSpatialIndex, CreateAttributeIndex).
// Original author: Even Rouault.
// Copyright (c) 2022, Even Rouault <even dot rouault at spatialys.com>
// Licensed under the MIT licence; see LICENSE.
//
// GDAL rebuilds Int16, Int32, Float32, Float64, String and DateTime
// indexes and deletes the others. Here GUID, GlobalID, Int64, Date, Time
// and DateTimeWithOffset indexes are rebuilt too, so that appending to a
// geodatabase ArcGIS wrote keeps its GlobalID indexes. Their layout (the
// 38 character "{...}" text in upper case ASCII, sorted bytewise, and a 0
// type byte in the trailer) is the one ArcGIS writes.

package fgdb

import (
	"bytes"
	"cmp"
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"unicode/utf16"
)

const (
	idxPageSize   = 4096
	idxLeafHeader = 12 // next page, count, unknown
	idxOIDSize    = 4
	// maxIndexedChars is MAX_CAR_COUNT_INDEXED_STR.
	maxIndexedChars = 80
)

// idxEntry is one (value, ObjectID) pair, the value as written.
type idxEntry struct {
	key []byte
	oid int64
}

// writeGdbIndexes is CreateGdbIndexesFile.
func (w *tableWriter) writeGdbIndexes() error {
	b := appendU32(nil, uint32(len(w.indexes)))
	for _, ix := range w.indexes {
		fi := w.fieldIndex(ix.Field)
		if fi < 0 {
			return fmt.Errorf("fgdb: no field for index %s", ix.Name)
		}
		b = appendUTF16(b, ix.Name, utf16CharsOnU32)
		b = appendU16(b, 0)
		switch w.fields[fi].Type {
		case FieldObjectID:
			b = appendU32(b, 16)
			b = appendU16(b, 0xFFFF)
		case FieldGeometry:
			b = appendU32(b, 4)
			b = appendU16(b, 0)
		default:
			b = appendU32(b, 2)
			b = appendU16(b, 0)
		}
		b = appendU32(b, 1)
		b = appendUTF16(b, ix.Expression, utf16CharsOnU32)
		b = appendU16(b, 0)
	}
	return os.WriteFile(w.path(".gdbindexes"), b, 0o644)
}

// indexable reports whether an attribute index on a column of this type
// is rebuilt.
func indexable(t FieldType) bool {
	switch t {
	case FieldInt16, FieldInt32, FieldInt64, FieldFloat32, FieldFloat64, FieldString,
		FieldDateTime, FieldDate, FieldTime, FieldDateTimeWithOffset, FieldGUID, FieldGlobalID:
		return true
	}
	return false
}

// attrIndex collects the values of one attribute index.
type attrIndex struct {
	ix      *Index
	field   int
	lower   bool
	entries []idxEntry
	maxLen  int // longest string, in UTF-16 code units
}

// refreshIndexes is RefreshIndices: every index but the ObjectID one is
// rebuilt from the rows on disk.
func (w *tableWriter) refreshIndexes() error {
	var attrs []*attrIndex
	var spatial *Index
	for _, ix := range w.indexes {
		fi := w.fieldIndex(ix.Field)
		if fi < 0 || fi == w.oidField {
			continue
		}
		if fi == w.geomField {
			if w.geomType != tableGeomMultiPatch {
				spatial = ix
			}
			continue
		}
		if !indexable(w.fields[fi].Type) {
			continue
		}
		lower := len(ix.Expression) >= 6 && strings.EqualFold(ix.Expression[:6], "LOWER(")
		attrs = append(attrs, &attrIndex{ix: ix, field: fi, lower: lower})
	}
	if len(attrs) == 0 && spatial == nil {
		return nil
	}

	src := &source{fsys: os.DirFS(w.dir), dir: "."}
	defer src.close()
	tf, err := openTableFile(src, w.base)
	if err != nil {
		return err
	}
	t, err := newTable(tf)
	if err != nil {
		return err
	}

	want := make([]bool, len(w.fields))
	for _, a := range attrs {
		want[a.field] = true
	}
	// Grid statistics for ComputeOptimalSpatialIndexGridResolution.
	nPoints := int64(0)
	maxSize := 0.0
	if spatial != nil {
		want[w.geomField] = true
	}
	err = w.scanRows(tf, want, func(oid int64, raw [][]byte) error {
		for _, a := range attrs {
			v := raw[a.field]
			if v == nil {
				continue
			}
			a.add(w, oid, v)
		}
		if spatial != nil && raw[w.geomField] != nil {
			g, err := t.dec.decode(raw[w.geomField])
			if err != nil || g == nil || g.IsEmpty() {
				return nil
			}
			switch w.geomType {
			case tableGeomPoint:
				nPoints++
			case tableGeomMultiPoint:
				if g.Type == GeomMultiPoint {
					nPoints += int64(len(g.Parts) + len(g.Points))
				}
			default:
				if env, ok := g.Envelope(); ok {
					maxSize = math.Max(maxSize, math.Max(env.MaxX-env.MinX, env.MaxY-env.MinY))
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, a := range attrs {
		if err := a.write(w); err != nil {
			return err
		}
	}
	if spatial != nil {
		return w.writeSpatialIndex(tf, t, nPoints, maxSize)
	}
	return nil
}

// scanRows calls fn for every live row with the raw bytes of the wanted
// fields (nil for NULL).
func (w *tableWriter) scanRows(tf *tableFile, want []bool, fn func(oid int64, raw [][]byte) error) error {
	raw := make([][]byte, len(tf.fields))
	for iRow := int64(0); iRow < tf.totalCount; iRow++ {
		iRow = tf.nextBlockRow(iRow)
		if iRow >= tf.totalCount {
			break
		}
		blob, err := tf.readRowBlob(iRow)
		if err != nil {
			return err
		}
		if blob == nil {
			continue
		}
		clear(raw)
		rr := tf.newRowReader(blob)
		for i, f := range tf.fields {
			if rr.isNull(f) {
				continue
			}
			if !want[i] {
				if err := rr.skip(f); err != nil {
					return err
				}
				continue
			}
			var v []byte
			switch f.Type {
			case FieldObjectID:
			case FieldString, FieldXML, FieldGeometry, FieldBinary:
				v, err = rr.bytesValue(f)
			case FieldGUID, FieldGlobalID:
				v, err = rr.fixed(f, uuidSize)
			default:
				v, err = rr.fixed(f, fixedSize(f.Type))
			}
			if err != nil {
				return err
			}
			raw[i] = v
		}
		if err := fn(iRow+1, raw); err != nil {
			return err
		}
	}
	return nil
}

func (a *attrIndex) add(w *tableWriter, oid int64, v []byte) {
	f := w.fields[a.field]
	var key []byte
	switch f.Type {
	case FieldString:
		var s string
		if w.stringsUTF8 {
			s = cstring(v)
		} else {
			s = readUTF16(v, len(v)/2)
		}
		u := utf16.Encode([]rune(s))
		if len(u) > maxIndexedChars {
			u = u[:maxIndexedChars]
		}
		a.maxLen = max(a.maxLen, len(u))
		key = make([]byte, 0, 2*len(u))
		for _, c := range u {
			if a.lower && c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			key = appendU16(key, c)
		}
	case FieldGUID, FieldGlobalID:
		key = []byte(formatGUID(v))
	case FieldDateTimeWithOffset:
		// ArcGIS indexes the UTC time: the stored local time less the offset.
		key = appendF64(nil, f64(v)-float64(i16(v[8:]))/1440)
	default:
		key = append([]byte(nil), v...)
	}
	a.entries = append(a.entries, idxEntry{key: key, oid: oid})
}

// compareKeys orders index values of a column type.
func compareKeys(t FieldType) func(a, b []byte) int {
	switch t {
	case FieldInt16:
		return func(a, b []byte) int { return cmp.Compare(i16(a), i16(b)) }
	case FieldInt32:
		return func(a, b []byte) int { return cmp.Compare(i32(a), i32(b)) }
	case FieldInt64:
		return func(a, b []byte) int { return cmp.Compare(i64(a), i64(b)) }
	case FieldFloat32:
		return func(a, b []byte) int { return cmp.Compare(f32(a), f32(b)) }
	case FieldFloat64, FieldDateTime, FieldDate, FieldTime, FieldDateTimeWithOffset:
		return func(a, b []byte) int { return cmp.Compare(f64(a), f64(b)) }
	case FieldString:
		// Values compare as written, padded with spaces, as the readers
		// compare them.
		return func(a, b []byte) int {
			for i := 0; i < len(a) || i < len(b); i += 2 {
				x, y := uint16(' '), uint16(' ')
				if i < len(a) {
					x = u16(a[i:])
				}
				if i < len(b) {
					y = u16(b[i:])
				}
				if x != y {
					return cmp.Compare(x, y)
				}
			}
			return 0
		}
	}
	return bytes.Compare
}

func sortEntries(e []idxEntry, c func(a, b []byte) int) {
	slices.SortFunc(e, func(x, y idxEntry) int {
		if r := c(x.key, y.key); r != 0 {
			return r
		}
		return cmp.Compare(x.oid, y.oid)
	})
}

// write is CreateAttributeIndex.
func (a *attrIndex) write(w *tableWriter) error {
	f := w.fields[a.field]
	sortEntries(a.entries, compareKeys(f.Type))
	valueSize := 0
	flag := byte(0x40)
	switch f.Type {
	case FieldString:
		n := a.maxLen
		if n < maxIndexedChars {
			n++
		}
		valueSize = 2 * n
		flag = 0x20
		for i, e := range a.entries {
			k := make([]byte, valueSize)
			copy(k, e.key)
			for j := len(e.key); j < valueSize; j += 2 {
				k[j] = ' '
			}
			a.entries[i].key = k
		}
	case FieldGUID, FieldGlobalID:
		valueSize = 38
		flag = 0
	case FieldDateTimeWithOffset:
		valueSize = 8
	default:
		valueSize = fixedSize(f.Type)
	}
	return writeBtree(w.path("."+a.ix.Name+".atx"), a.entries, valueSize, flag)
}

// writeBtree is WriteIndex: a B-tree of 4096 byte pages of depth 1 to 4
// over sorted entries, then a 22 byte trailer.
func writeBtree(path string, values []idxEntry, valueSize int, flag byte) error {
	maxPerPage := (idxPageSize - idxLeafHeader) / (idxOIDSize + valueSize)
	firstVal := idxLeafHeader + maxPerPage*idxOIDSize
	n := len(values)
	if uint64(n) > uint64(math.MaxInt32) ||
		uint64(n) > (((uint64(maxPerPage)+1)*uint64(maxPerPage)+1)*uint64(maxPerPage)+1)*uint64(maxPerPage) {
		return fmt.Errorf("fgdb: more values than an index can hold")
	}
	var out []byte
	page := make([]byte, 0, idxPageSize)
	flush := func() {
		page = page[:idxPageSize]
		out = append(out, page...)
		page = page[:0]
		clear(page[:idxPageSize])
	}
	pad := func(to int) {
		for len(page) < to {
			page = append(page, 0)
		}
	}
	writeValue := func(i int) { page = append(page, values[i].key...) }

	rootNonLeaf := func(nChildren, mult int) {
		page = appendU32(page, 0)
		if nChildren == 1 {
			page = appendU32(page, 1)
		} else {
			page = appendU32(page, uint32(nChildren-1))
		}
		for i := 0; i < nChildren; i++ {
			page = appendU32(page, uint32(2+i))
		}
		pad(firstVal)
		if nChildren == 1 {
			writeValue(n - 1)
		} else {
			for i := 0; i < nChildren-1; i++ {
				writeValue((i+1)*mult - 1)
			}
		}
		flush()
	}
	leaves := func(base, nPages int) {
		for i := 0; i < nPages; i++ {
			inPage := maxPerPage
			if i+1 < nPages {
				page = appendU32(page, uint32(base+i+1))
			} else {
				page = appendU32(page, 0)
				inPage = n - i*maxPerPage
			}
			page = appendU32(page, uint32(inPage))
			page = appendU32(page, 0)
			for j := 0; j < inPage; j++ {
				page = appendU32(page, uint32(values[i*maxPerPage+j].oid))
			}
			pad(firstVal)
			for j := 0; j < inPage; j++ {
				writeValue(i*maxPerPage + j)
			}
			flush()
		}
	}
	intermediate := func(base, nThis, nNext, mult int) {
		for i := 0; i < nThis; i++ {
			items := maxPerPage
			if i+1 < nThis {
				page = appendU32(page, uint32(base+i+1))
			} else {
				page = appendU32(page, 0)
				items = nNext - i*maxPerPage - 1
			}
			page = appendU32(page, uint32(items))
			for j := 0; j < 1+items; j++ {
				page = appendU32(page, uint32(base+nThis+i*maxPerPage+j))
			}
			pad(firstVal)
			for j := 0; j < items; j++ {
				writeValue((i*maxPerPage+j+1)*mult - 1)
			}
			flush()
		}
	}
	divUp := func(a, b int) int { return (a + b - 1) / b }

	depth := 0
	switch {
	case n <= maxPerPage:
		depth = 1
		page = appendU32(page, 0)
		page = appendU32(page, uint32(n))
		page = appendU32(page, 0)
		for _, v := range values {
			page = appendU32(page, uint32(v.oid))
		}
		pad(firstVal)
		for i := range values {
			writeValue(i)
		}
		flush()
	case n <= (maxPerPage+1)*maxPerPage:
		depth = 2
		nLeaves := divUp(n, maxPerPage)
		rootNonLeaf(nLeaves, maxPerPage)
		leaves(2, nLeaves)
	case n <= ((maxPerPage+1)*maxPerPage+1)*maxPerPage:
		depth = 3
		nLeaves := divUp(n, maxPerPage)
		n2 := 1
		if nLeaves > 1 {
			n2 = divUp(nLeaves-1, maxPerPage)
		}
		rootNonLeaf(n2, maxPerPage*maxPerPage)
		intermediate(2, n2, nLeaves, maxPerPage)
		leaves(2+n2, nLeaves)
	default:
		depth = 4
		nLeaves := divUp(n, maxPerPage)
		n3 := 1
		if nLeaves > 1 {
			n3 = divUp(nLeaves-1, maxPerPage)
		}
		n2 := 1
		if n3 > 1 {
			n2 = divUp(n3-1, maxPerPage)
		}
		rootNonLeaf(n2, maxPerPage*maxPerPage*maxPerPage)
		intermediate(2, n2, n3, maxPerPage*maxPerPage)
		intermediate(2+n2, n3, nLeaves, maxPerPage)
		leaves(2+n2+n3, nLeaves)
	}
	out = append(out, byte(valueSize), flag)
	out = appendU32(out, 1)
	out = appendU32(out, uint32(depth))
	out = appendU32(out, uint32(n))
	out = appendU32(out, 0)
	out = appendU32(out, 1)
	return os.WriteFile(path, out, 0o644)
}

// writeSpatialIndex is ComputeOptimalSpatialIndexGridResolution followed
// by CreateSpatialIndex.
func (w *tableWriter) writeSpatialIndex(tf *tableFile, t *Table, nPoints int64, maxSize float64) error {
	gi := w.fields[w.geomField].Geom
	if len(gi.GridResolution) == 0 || len(gi.GridResolution) > 3 {
		return nil
	}
	if len(gi.GridResolution) == 1 && w.validCount > 0 {
		res := 0.0
		switch w.geomType {
		case tableGeomPoint, tableGeomMultiPoint:
			if nPoints > 0 {
				dx, dy := gi.XMax-gi.XMin, gi.YMax-gi.YMin
				switch {
				case dx*dy != 0:
					res = math.Sqrt(dx * dy / float64(nPoints))
				case dx > 0:
					res = dx / float64(nPoints)
				case dy > 0:
					res = dy / float64(nPoints)
				}
			}
		default:
			res = maxSize
		}
		if res == 0 && nPoints+boolInt(maxSize > 0) > 0 {
			// A single point, or geometries without extent: GDAL writes
			// no index then; any grid size serves.
			res = 1
		}
		if res > 0 && !math.IsNaN(res) && res != gi.GridResolution[0] {
			gi.GridResolution[0] = res
			w.dirtyGrid = true
		}
	}
	path := w.path(".spx")
	if gi.GridResolution[0] == 0 {
		// No row with a geometry: an empty index, as ArcGIS writes for an
		// empty feature class.
		return writeBtree(path, nil, 8, 0x40)
	}
	grid := gi.GridResolution
	step := grid[len(grid)-1]
	shift := (1 << 29) / (step / grid[0])
	yMin, yMax := projYClamp(gi.WKT)
	level := uint64(len(grid)-1) << 62
	cell := func(x, y int) int64 {
		return int64(level | uint64(uint32(int32(x)))<<31 | uint64(uint32(int32(y))))
	}
	var values []idxEntry
	var cells []int64

	addPoint := func(x, y float64) {
		y = min(max(y, yMin), yMax)
		xs, ys := x/step+shift, y/step+shift
		if math.Abs(xs) < 1<<30 && math.Abs(ys) < 1<<30 {
			cells = append(cells, cell(int(math.Floor(xs)), int(math.Floor(ys))))
		}
	}
	addLine := func(pts []Point) {
		if len(pts) < 2 {
			return
		}
		env := emptyEnvelope()
		for _, p := range pts {
			env.addPoint(p.X, p.Y)
		}
		yShift := 0.0
		if env.MaxY > yMax {
			yShift = yMax - env.MaxY
		} else if env.MinY < yMin {
			yShift = yMin - env.MinY
		}
		for i := 0; i+1 < len(pts); i++ {
			x0 := pts[i].X/step + shift
			y0 := (pts[i].Y+yShift)/step + shift
			x1 := pts[i+1].X/step + shift
			y1 := (pts[i+1].Y+yShift)/step + shift
			if !(math.Abs(x0) < 1<<30 && math.Abs(y0) < 1<<30 && math.Abs(x1) < 1<<30 && math.Abs(y1) < 1<<30) {
				return
			}
			if x0 > x1 {
				x0, x1 = x1, x0
				y0, y1 = y1, y0
			}
			// Vertical segment.
			if math.Floor(x0) == math.Floor(x1) || math.Abs(x0-x1) < .01 {
				if y1 < y0 {
					y0, y1 = y1, y0
				}
				ix := int(math.Floor(x1))
				for iy := int(math.Floor(y0)); iy <= int(math.Floor(y1)); iy++ {
					cells = append(cells, cell(ix, iy))
				}
				continue
			}
			// Horizontal segment.
			if math.Floor(y0) == math.Floor(y1) || math.Abs(y0-y1) < .01 {
				if x1 < x0 {
					x0, x1 = x1, x0
				}
				iy := int(math.Floor(y0))
				for ix := int(math.Floor(x0)); ix <= int(math.Floor(x1)); ix++ {
					cells = append(cells, cell(ix, iy))
				}
				continue
			}
			// General case, left to right (GDALdllImageLineAllTouched).
			xShift, yShiftI := int(math.Floor(x0)), int(math.Floor(y0))
			x0 -= float64(xShift)
			y0 -= float64(yShiftI)
			x1 -= float64(xShift)
			y1 -= float64(yShiftI)
			slope := (y1 - y0) / (x1 - x0)
			for x0 < x1 {
				ix, iy := int(math.Floor(x0)), int(math.Floor(y0))
				cells = append(cells, cell(ix+xShift, iy+yShiftI))
				stepX := math.Floor(x0+1) - x0
				stepY := stepX * slope
				switch {
				case int(math.Floor(y0+stepY)) == iy:
					x0 += stepX
					y0 += stepY
				case slope < 0:
					stepY = float64(iy) - y0
					if stepY > -0.000000001 {
						stepY = -0.000000001
					}
					x0 += stepY / slope
					y0 += stepY
				default:
					stepY = float64(iy+1) - y0
					if stepY < 0.000000001 {
						stepY = 0.000000001
					}
					x0 += stepY / slope
					y0 += stepY
				}
			}
		}
	}
	// addPolygon is GDALdllImageFilledPolygon over the rings, after the
	// outline of the exterior ring.
	addPolygon := func(rings [][]Point) {
		if len(rings) == 0 || len(rings[0]) == 0 {
			return
		}
		addLine(rings[0])
		env := emptyEnvelope()
		for _, r := range rings {
			for _, p := range r {
				env.addPoint(p.X, p.Y)
			}
		}
		yShift := 0.0
		if env.MaxY > yMax {
			yShift = yMax - env.MaxY
		} else if env.MinY < yMin {
			yShift = yMin - env.MinY
		}
		minY := int(math.Floor((env.MinY+yShift)/step + shift))
		maxY := int(math.Floor((env.MaxY+yShift)/step + shift))
		var xs []float64
		for iy := minY; iy <= maxY; iy++ {
			dy := float64(iy) + 0.5
			xs = xs[:0]
			for _, r := range rings {
				for i := 0; i+1 < len(r); i++ {
					dy1 := (r[i].Y+yShift)/step + shift
					dy2 := (r[i+1].Y+yShift)/step + shift
					if (dy1 < dy && dy2 < dy) || (dy1 > dy && dy2 > dy) {
						continue
					}
					var dx1, dx2 float64
					switch {
					case dy1 < dy2:
						dx1 = r[i].X/step + shift
						dx2 = r[i+1].X/step + shift
					case dy1 > dy2:
						dy1, dy2 = dy2, dy1
						dx2 = r[i].X/step + shift
						dx1 = r[i+1].X/step + shift
					default:
						ix1 := int(math.Floor(math.Min(r[i].X, r[i+1].X)/step + shift))
						ix2 := int(math.Floor(math.Max(r[i].X, r[i+1].X)/step + shift))
						for ix := ix1; ix <= ix2; ix++ {
							cells = append(cells, cell(ix, iy))
						}
						continue
					}
					if dy < dy2 && dy >= dy1 {
						xs = append(xs, (dy-dy1)*(dx2-dx1)/(dy2-dy1)+dx1)
					}
				}
			}
			slices.Sort(xs)
			for i := 0; i+1 < len(xs); i += 2 {
				for ix := int(math.Floor(xs[i])); ix <= int(math.Floor(xs[i+1])); ix++ {
					cells = append(cells, cell(ix, iy))
				}
			}
		}
	}
	var addGeom func(g *Geometry)
	addGeom = func(g *Geometry) {
		switch g.Type {
		case GeomPoint:
			if len(g.Points) > 0 {
				addPoint(g.Points[0].X, g.Points[0].Y)
			}
		case GeomMultiPoint:
			for _, p := range g.Points {
				addPoint(p.X, p.Y)
			}
			for _, p := range g.Parts {
				addGeom(p)
			}
		case GeomLineString:
			addLine(g.Points)
		case GeomCircularString, GeomCompoundCurve:
			addLine(strokeCurve(g, 4))
		case GeomPolygon, GeomCurvePolygon:
			lin := g.Linearize(4)
			rings := make([][]Point, 0, len(lin.Parts))
			for _, r := range lin.Parts {
				rings = append(rings, r.Points)
			}
			addPolygon(rings)
		case GeomMultiLineString, GeomMultiCurve, GeomMultiPolygon, GeomMultiSurface:
			for _, p := range g.Parts {
				addGeom(p)
			}
		}
	}

	want := make([]bool, len(w.fields))
	want[w.geomField] = true
	err := w.scanRows(tf, want, func(oid int64, raw [][]byte) error {
		if raw[w.geomField] == nil {
			return nil
		}
		g, err := t.dec.decode(raw[w.geomField])
		if err != nil || g == nil || g.IsEmpty() {
			return nil
		}
		cells = cells[:0]
		addGeom(g)
		slices.Sort(cells)
		last := int64(math.MinInt64)
		for _, c := range cells {
			if c != last {
				values = append(values, idxEntry{key: appendU64(nil, uint64(c)), oid: oid})
				last = c
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	sortEntries(values, func(a, b []byte) int { return cmp.Compare(i64(a), i64(b)) })
	return writeBtree(path, values, 8, 0x40)
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
