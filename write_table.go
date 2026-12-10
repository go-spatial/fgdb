// Writing of .gdbtable and .gdbtablx files: header, field descriptions,
// rows, row offsets.
//
// Ported from GDAL ogr/ogrsf_frmts/openfilegdb/filegdbtable_write.cpp
// (FileGDBTable::Create, WriteHeader, WriteHeaderX, Sync, EncodeFeature,
// CreateFeature, UpdateFeature, DeleteFeature) and
// filegdbtable_write_fields.cpp (WriteFieldDescriptor,
// WriteFieldDescriptors).
// Original author: Even Rouault.
// Copyright (c) 2022, Even Rouault <even dot rouault at spatialys.com>
// Licensed under the MIT licence; see LICENSE.

package fgdb

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// writerCreator is written in the unused area after the header, where GDAL
// writes its own name ("ghost" bytes no reader looks at).
const writerCreator = "go-spatial/fgdb"

const (
	tablxHeaderSize = 16
	tablxPageRows   = 1024
)

// noOffset is OFFSET_MINUS_ONE: no free area found.
const noOffset = ^uint64(0)

// tableWriter is one table opened for writing. Rows are written to the
// .gdbtable as they come; the row offsets are kept in memory and the
// .gdbtablx, the header counts and the indexes are written by sync.
type tableWriter struct {
	dir, base string
	f         *os.File

	offsetSize  int // bytes per .gdbtablx entry: 4, 5 or 6
	geomType    byte
	hasZ, hasM  bool
	stringsUTF8 bool

	fields        []*Field
	oidField      int
	geomField     int
	nullableCount int
	areaField     int // column computed from the geometry, -1 if none
	lengthField   int

	validCount          int64
	totalCount          int64
	headerBufferMaxSize uint32
	rowBufferMaxSize    uint32
	fileSize            uint64
	offsetFieldDesc     uint64
	fieldDescLength     uint32
	bboxSubOffset       uint32
	gridSubOffset       uint32

	offsets []uint64 // .gdbtablx entries by ObjectID-1 (0: no row)

	hasFreeList          bool
	freelistCanBeDeleted bool

	indexes []*Index

	dirtyHeader     bool
	dirtyFieldDesc  bool
	dirtyBBox       bool
	dirtyGrid       bool
	dirtyTablx      bool
	dirtyIndexes    bool
	dirtyGdbIndexes bool

	// created is set for a table made by this writer, whose indexes are
	// all written here.
	created bool
}

func (w *tableWriter) path(ext string) string { return filepath.Join(w.dir, w.base+ext) }

// createTableWriter is FileGDBTable::Create followed by WriteHeader: an
// empty version 3 table without fields.
func createTableWriter(dir, base string, offsetSize int, geomType byte, hasZ, hasM bool) (*tableWriter, error) {
	w := &tableWriter{
		dir: dir, base: base, offsetSize: offsetSize, geomType: geomType, hasZ: hasZ, hasM: hasM,
		stringsUTF8: true, oidField: -1, geomField: -1, areaField: -1, lengthField: -1, created: true,
	}
	f, err := os.OpenFile(w.path(".gdbtable"), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return nil, err
	}
	w.f = f
	hdr := make([]byte, 0, 64)
	hdr = appendU32(hdr, 3) // version
	hdr = appendU32(hdr, 0) // valid rows
	hdr = appendU32(hdr, 0) // largest row or field description
	hdr = appendU32(hdr, 5)
	hdr = appendU32(hdr, 0)
	hdr = appendU32(hdr, 0)
	hdr = appendU64(hdr, 0) // file size
	hdr = appendU64(hdr, 0) // offset of the field descriptions
	hdr = appendU32(hdr, uint32(len(writerCreator)))
	hdr = append(hdr, writerCreator...)
	if _, err := f.WriteAt(hdr, 0); err != nil {
		f.Close()
		return nil, err
	}
	w.fileSize = uint64(len(hdr))
	w.dirtyHeader, w.dirtyFieldDesc, w.dirtyTablx = true, true, true
	return w, nil
}

// openTableWriter opens an existing table for update, as
// FileGDBTable::Open with bUpdate set.
func openTableWriter(dir, base string) (*tableWriter, error) {
	src := &source{fsys: os.DirFS(dir), dir: "."}
	defer src.close()
	tf, err := openTableFile(src, base)
	if err != nil {
		return nil, err
	}
	if tf.version != 3 {
		return nil, fmt.Errorf("%w: %s: version %d tables (64 bit ObjectIDs) cannot be updated", ErrUnsupported, base, tf.version)
	}
	if tf.isV9 {
		return nil, fmt.Errorf("%w: %s: ArcGIS 9 tables cannot be updated", ErrUnsupported, base)
	}
	if tf.fx == nil {
		// The reader skips the .gdbtablx of a table without valid rows;
		// its header still counts deleted rows.
		if !src.exists(base + ".gdbtablx") {
			return nil, fmt.Errorf("fgdb: %s.gdbtablx is missing", base)
		}
		if tf.fx, err = src.open(base + ".gdbtablx"); err != nil {
			return nil, err
		}
		if err := tf.readTablxV3(); err != nil {
			return nil, fmt.Errorf("%s.gdbtablx: %w", base, err)
		}
	}
	w := &tableWriter{
		dir: dir, base: base, offsetSize: int(tf.tablxOffsetSize), geomType: tf.geomType,
		hasZ: tf.hasZ, hasM: tf.hasM, stringsUTF8: tf.stringsUTF8,
		fields: tf.fields, oidField: tf.oidField, geomField: tf.geomField, nullableCount: tf.nullableCount,
		areaField: -1, lengthField: -1,
		validCount: tf.validCount, totalCount: tf.totalCount, headerBufferMaxSize: tf.headerBufferMaxSize,
		offsetFieldDesc: tf.offsetFieldDesc, fieldDescLength: tf.fieldDescLength,
		bboxSubOffset: tf.bboxSubOffset, gridSubOffset: tf.gridSubOffset,
	}
	w.offsets = make([]uint64, tf.totalCount)
	for i := range w.offsets {
		if w.offsets[i], _, err = tf.rowOffset(int64(i)); err != nil {
			return nil, err
		}
	}
	if b, err := os.ReadFile(w.path(".gdbindexes")); err == nil {
		w.indexes = parseGdbIndexes(b)
	}
	_, err = os.Stat(w.path(".freelist"))
	w.hasFreeList = err == nil
	if w.f, err = os.OpenFile(w.path(".gdbtable"), os.O_RDWR, 0); err != nil {
		return nil, err
	}
	st, err := w.f.Stat()
	if err != nil {
		w.f.Close()
		return nil, err
	}
	w.fileSize = uint64(st.Size())
	return w, nil
}

// parseGdbIndexes reads the name and expression of the entries of a
// .gdbindexes file, skipping the odd ones as the reader does.
func parseGdbIndexes(b []byte) []*Index {
	if len(b) < 4 {
		return nil
	}
	n := u32(b)
	p := 4
	var out []*Index
	for i := uint32(0); i < n && n < 10000; i++ {
		if len(b)-p < 4 {
			break
		}
		nc := int(u32(b[p:]))
		p += 4
		if nc > 1024 || len(b)-p < 2*nc+12 {
			break
		}
		name := readUTF16(b[p:], nc)
		p += 2 * nc
		magic2 := u32(b[p+2:])
		magic3 := u16(b[p+6:])
		if !(magic2 == 2 && magic3 == 0 || magic2 == 4 && magic3 == 0 || magic2 == 16 && magic3 == 65535) {
			p += 6
			if int(magic2) > 1024 || len(b)-p < 2*int(magic2)+2 {
				break
			}
			p += 2*int(magic2) + 2
			continue
		}
		p += 12
		if len(b)-p < 4 {
			break
		}
		nc = int(u32(b[p:]))
		p += 4
		if nc > 1024 || len(b)-p < 2*nc+2 {
			break
		}
		expr := readUTF16(b[p:], nc)
		p += 2*nc + 2
		out = append(out, &Index{Name: name, Expression: expr, Field: fieldNameFromExpression(expr)})
	}
	return out
}

func (w *tableWriter) close() error {
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}

// fieldIndex returns the index of the named field (case insensitive), or -1.
func (w *tableWriter) fieldIndex(name string) int {
	for i, f := range w.fields {
		if f.Name == name {
			return i
		}
	}
	for i, f := range w.fields {
		if strings.EqualFold(f.Name, name) {
			return i
		}
	}
	return -1
}

// addField is FileGDBTable::CreateField for a table without rows.
func (w *tableWriter) addField(f *Field) error {
	if w.totalCount > 0 || !w.created {
		return errors.New("fgdb: fields can only be added to a new table before its first row")
	}
	if w.fieldIndex(f.Name) >= 0 {
		return fmt.Errorf("fgdb: field %s already exists", f.Name)
	}
	switch f.Type {
	case FieldObjectID:
		if w.oidField >= 0 {
			return errors.New("fgdb: more than one ObjectID field")
		}
		w.oidField = len(w.fields)
	case FieldGeometry:
		if w.geomField >= 0 {
			return errors.New("fgdb: more than one geometry field")
		}
		if f.Geom == nil {
			return errors.New("fgdb: geometry field without spatial reference")
		}
		w.geomField = len(w.fields)
	case FieldRaster:
		return fmt.Errorf("%w: raster fields", ErrUnsupported)
	}
	if f.Nullable {
		w.nullableCount++
	}
	w.fields = append(w.fields, f)
	w.dirtyFieldDesc = true
	return nil
}

// writeFieldDescriptors is WriteFieldDescriptors.
func (w *tableWriter) writeFieldDescriptors() error {
	w.dirtyFieldDesc = false
	b := make([]byte, 0, 256)
	b = appendU32(b, 0) // size of the section, patched below
	b = appendU32(b, 4) // version
	flags := uint32(w.geomType)
	if w.stringsUTF8 {
		flags |= 1 << 8
	}
	if w.geomType != tableGeomNone {
		flags |= 1 << 9 // "high precision storage"
	}
	if w.hasM {
		flags |= 1 << 30
	}
	if w.hasZ {
		flags |= 1 << 31
	}
	b = appendU32(b, flags)
	b = appendU16(b, uint16(len(w.fields)))
	w.bboxSubOffset = 0
	for _, f := range w.fields {
		b = w.appendFieldDescriptor(b, f)
	}
	b = append(b, 0xDE, 0xAD, 0xBE, 0xEF) // as the FileGDB SDK does
	size := uint32(len(b) - 4)
	putU32(b, size)

	oldLen := w.fieldDescLength
	var at uint64
	updateFileSize := false
	switch {
	case w.offsetFieldDesc != 0 && w.offsetFieldDesc+4+uint64(w.fieldDescLength) == w.fileSize:
		// At the end of the file: rewrite in place, whatever the new size.
		at = w.offsetFieldDesc
		updateFileSize = true
	case uint32(len(b)) > w.fieldDescLength:
		if w.offsetFieldDesc != 0 {
			if _, err := w.f.WriteAt(make([]byte, w.fieldDescLength+4), int64(w.offsetFieldDesc)); err != nil {
				return err
			}
		}
		w.offsetFieldDesc = w.fileSize
		at = w.fileSize
		w.fileSize += uint64(len(b))
		w.dirtyHeader = true
	default:
		at = w.offsetFieldDesc
	}
	w.fieldDescLength = size
	if _, err := w.f.WriteAt(b, int64(at)); err != nil {
		return err
	}
	if updateFileSize {
		w.fileSize = at + uint64(len(b))
		if err := w.f.Truncate(int64(w.fileSize)); err != nil {
			return err
		}
		w.dirtyHeader = true
	} else if oldLen != 0 && size < oldLen {
		if _, err := w.f.WriteAt(make([]byte, oldLen-size), int64(at)+int64(len(b))); err != nil {
			return err
		}
	}
	return nil
}

// appendFieldDescriptor is WriteFieldDescriptor.
func (w *tableWriter) appendFieldDescriptor(b []byte, f *Field) []byte {
	b = appendUTF16(b, f.Name, utf16CharsOnU8)
	b = appendUTF16(b, f.Alias, utf16CharsOnU8)
	b = append(b, byte(f.Type))
	flag := byte(0)
	if f.Nullable {
		flag |= maskNullable
	}
	if f.Required {
		flag |= maskRequired
	}
	if f.Editable {
		flag |= maskEditable
	}
	def := f.Default
	switch f.Type {
	case FieldInt16, FieldInt32, FieldFloat32, FieldFloat64, FieldInt64, FieldDateTime, FieldDate, FieldTime:
		size := byte(fixedSize(f.Type))
		b = append(b, size, flag)
		if def == nil {
			return append(b, 0)
		}
		v, err := w.encodeFixed(f, def)
		if err != nil {
			return append(b, 0)
		}
		b = append(b, size)
		return append(b, v...)
	case FieldDateTimeWithOffset:
		b = append(b, 10, flag)
		if def == nil {
			return append(b, 0)
		}
		v, err := w.encodeFixed(f, def)
		if err != nil {
			return append(b, 0)
		}
		b = append(b, 10)
		return append(b, v...)
	case FieldString:
		b = appendU32(b, uint32(f.Width))
		b = append(b, flag)
		s, ok := def.(string)
		if def == nil || !ok {
			return append(b, 0)
		}
		if w.stringsUTF8 {
			b = appendVarUint(b, uint64(len(s)))
			return append(b, s...)
		}
		return appendUTF16(b, s, utf16BytesOnVarUint)
	case FieldObjectID:
		return append(b, 4, 2)
	case FieldGeometry:
		gi := f.Geom
		b = append(b, 0, flag)
		b = appendUTF16(b, gi.WKT, utf16BytesOnU16)
		gflags := byte(1)
		if gi.HasMOriginScale {
			gflags |= 2
		}
		if gi.HasZOriginScale {
			gflags |= 4
		}
		b = append(b, gflags)
		b = appendF64(b, gi.XOrigin)
		b = appendF64(b, gi.YOrigin)
		b = appendF64(b, gi.XYScale)
		if gi.HasMOriginScale {
			b = appendF64(b, gi.MOrigin)
			b = appendF64(b, gi.MScale)
		}
		if gi.HasZOriginScale {
			b = appendF64(b, gi.ZOrigin)
			b = appendF64(b, gi.ZScale)
		}
		b = appendF64(b, gi.XYTolerance)
		if gi.HasMOriginScale {
			b = appendF64(b, gi.MTolerance)
		}
		if gi.HasZOriginScale {
			b = appendF64(b, gi.ZTolerance)
		}
		w.bboxSubOffset = uint32(len(b))
		b = appendF64(b, gi.XMin)
		b = appendF64(b, gi.YMin)
		b = appendF64(b, gi.XMax)
		b = appendF64(b, gi.YMax)
		if w.hasZ {
			b = appendF64(b, gi.ZMin)
			b = appendF64(b, gi.ZMax)
		}
		if w.hasM {
			b = appendF64(b, gi.MMin)
			b = appendF64(b, gi.MMax)
		}
		b = append(b, 0)
		b = appendU32(b, uint32(len(gi.GridResolution)))
		w.gridSubOffset = uint32(len(b))
		for _, g := range gi.GridResolution {
			b = appendF64(b, g)
		}
		return b
	case FieldBinary, FieldXML:
		return append(b, 0, flag)
	case FieldGUID, FieldGlobalID:
		return append(b, 38, flag)
	}
	return b
}

// ---------------------------------------------------------------------
// Values

// dateToDouble is FileGDBOGRDateToDoubleDate: days since 1899-12-30 of a
// time, converted to UTC when toUTC is set, seconds rounded unless
// highPrecision.
func dateToDouble(v time.Time, toUTC, highPrecision bool) float64 {
	if toUTC {
		v = v.UTC()
	}
	secs := float64(time.Date(v.Year(), v.Month(), v.Day(), v.Hour(), v.Minute(), v.Second(), 0, time.UTC).Unix())
	if highPrecision {
		secs += float64(v.Nanosecond()) / 1e9
	} else if v.Nanosecond() >= 5e8 {
		secs++
	}
	return secs/86400.0 + 25569.0
}

// dateOnlyToDouble is the same for a Date column: the calendar day of the
// value, at midnight.
func dateOnlyToDouble(v time.Time) float64 {
	return float64(time.Date(v.Year(), v.Month(), v.Day(), 0, 0, 0, 0, time.UTC).Unix())/86400.0 + 25569.0
}

// timeOfDay is FileGDBOGRTimeToDoubleTime.
func timeOfDay(v time.Time) float64 {
	return (float64(v.Hour()*3600+v.Minute()*60+v.Second()) + float64(v.Nanosecond())/1e9) / 86400.0
}

// toTime accepts a time.Time (or a pointer to one).
func toTime(v any) (time.Time, bool) {
	switch x := v.(type) {
	case time.Time:
		return x, true
	case *time.Time:
		if x != nil {
			return *x, true
		}
	}
	return time.Time{}, false
}

func badValue(f *Field, v any) error {
	return fmt.Errorf("fgdb: field %s (%v): cannot write a %T value", f.Name, f.Type, v)
}

// encodeFixed encodes a value of a fixed size column.
func (w *tableWriter) encodeFixed(f *Field, v any) ([]byte, error) {
	b := make([]byte, 0, 10)
	switch f.Type {
	case FieldInt16:
		i, ok := intValue(v)
		if !ok || i < math.MinInt16 || i > math.MaxInt16 {
			return nil, badValue(f, v)
		}
		return appendU16(b, uint16(int16(i))), nil
	case FieldInt32:
		i, ok := intValue(v)
		if !ok || i < math.MinInt32 || i > math.MaxInt32 {
			return nil, badValue(f, v)
		}
		return appendU32(b, uint32(int32(i))), nil
	case FieldInt64:
		i, ok := intValue(v)
		if !ok {
			return nil, badValue(f, v)
		}
		return appendU64(b, uint64(i)), nil
	case FieldFloat32:
		x, ok := toFloat64(v)
		if !ok {
			return nil, badValue(f, v)
		}
		return appendF32(b, float32(x)), nil
	case FieldFloat64:
		x, ok := toFloat64(v)
		if !ok {
			return nil, badValue(f, v)
		}
		return appendF64(b, x), nil
	case FieldDateTime:
		t, ok := toTime(v)
		if !ok {
			return nil, badValue(f, v)
		}
		return appendF64(b, dateToDouble(t, true, f.HighPrecision)), nil
	case FieldDate:
		t, ok := toTime(v)
		if !ok {
			return nil, badValue(f, v)
		}
		return appendF64(b, dateOnlyToDouble(t)), nil
	case FieldTime:
		t, ok := toTime(v)
		if !ok {
			return nil, badValue(f, v)
		}
		return appendF64(b, timeOfDay(t)), nil
	case FieldDateTimeWithOffset:
		t, ok := toTime(v)
		if !ok {
			return nil, badValue(f, v)
		}
		_, off := t.Zone()
		b = appendF64(b, dateToDouble(t, false, true))
		return appendU16(b, uint16(int16(off/60))), nil
	}
	return nil, badValue(f, v)
}

// parseGUID reads "{XXXXXXXX-XXXX-XXXX-XXXX-XXXXXXXXXXXX}" (any case) into
// the 16 stored bytes, in the order EncodeFeature writes them.
func parseGUID(s string) ([]byte, bool) {
	if len(s) != 38 || s[0] != '{' || s[37] != '}' || s[9] != '-' || s[14] != '-' || s[19] != '-' || s[24] != '-' {
		return nil, false
	}
	order := [16]int{3, 2, 1, 0, 5, 4, 7, 6, 8, 9, 10, 11, 12, 13, 14, 15}
	out := make([]byte, 16)
	p := 1
	for i := 0; i < 16; i++ {
		if s[p] == '-' {
			p++
		}
		hi, ok1 := hexVal(s[p])
		lo, ok2 := hexVal(s[p+1])
		if !ok1 || !ok2 {
			return nil, false
		}
		out[order[i]] = hi<<4 | lo
		p += 2
	}
	return out, true
}

func hexVal(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// encodeRow is EncodeFeature: vals has one entry per field (the ObjectID
// entry is ignored), nil for NULL; the geometry entry is a *Geometry. It
// returns the row and the geometry written (nil when none).
func (w *tableWriter) encodeRow(vals []any) ([]byte, *Geometry, error) {
	if len(vals) != len(w.fields) {
		return nil, nil, fmt.Errorf("fgdb: %d values for %d fields", len(vals), len(w.fields))
	}
	nb := (w.nullableCount + 7) / 8
	b := make([]byte, nb, nb+64)
	for i := range b {
		b[i] = 0xFF
	}
	iNullable := 0
	var geom *Geometry
	for i, f := range w.fields {
		if f.Type == FieldObjectID {
			continue
		}
		v := vals[i]
		if i == w.geomField {
			g, _ := v.(*Geometry)
			if v != nil && g == nil {
				return nil, nil, badValue(f, v)
			}
			if g.IsEmpty() {
				// Empty geometries are written as NULL, as the OGR layer does.
				g = nil
			}
			if g == nil {
				if !f.Nullable {
					return nil, nil, fmt.Errorf("fgdb: NULL geometry in non-nullable field %s", f.Name)
				}
				iNullable++
				continue
			}
			gb, err := w.encodeGeometry(f.Geom, g)
			if err != nil {
				return nil, nil, fmt.Errorf("fgdb: field %s: %w", f.Name, err)
			}
			geom = g
			b = appendVarUint(b, uint64(len(gb)))
			b = append(b, gb...)
			if f.Nullable {
				b[iNullable/8] &^= 1 << (iNullable % 8)
				iNullable++
			}
			continue
		}
		if v == nil {
			if !f.Nullable {
				return nil, nil, fmt.Errorf("fgdb: NULL value in non-nullable field %s", f.Name)
			}
			iNullable++
			continue
		}
		switch f.Type {
		case FieldString, FieldXML:
			s, ok := v.(string)
			if !ok {
				return nil, nil, badValue(f, v)
			}
			if w.stringsUTF8 || f.Type == FieldXML {
				b = appendVarUint(b, uint64(len(s)))
				b = append(b, s...)
			} else {
				b = appendUTF16(b, s, utf16BytesOnVarUint)
			}
		case FieldBinary:
			bb, ok := v.([]byte)
			if !ok {
				return nil, nil, badValue(f, v)
			}
			b = appendVarUint(b, uint64(len(bb)))
			b = append(b, bb...)
		case FieldGUID, FieldGlobalID:
			s, _ := v.(string)
			g, ok := parseGUID(s)
			if !ok {
				return nil, nil, fmt.Errorf("fgdb: field %s: %q is not a {XXXXXXXX-XXXX-XXXX-XXXX-XXXXXXXXXXXX} UUID", f.Name, v)
			}
			b = append(b, g...)
		case FieldRaster, FieldGeometry:
			return nil, nil, fmt.Errorf("%w: writing field %s of type %v", ErrUnsupported, f.Name, f.Type)
		default:
			fb, err := w.encodeFixed(f, v)
			if err != nil {
				return nil, nil, err
			}
			b = append(b, fb...)
		}
		if f.Nullable {
			b[iNullable/8] &^= 1 << (iNullable % 8)
			iNullable++
		}
	}
	if len(b) > math.MaxInt32 {
		return nil, nil, errors.New("fgdb: row too large")
	}
	return b, geom, nil
}

// extendExtent grows the extent stored in the geometry column (X, Y and
// Z; GDAL leaves M as it is).
func (w *tableWriter) extendExtent(g *Geometry) {
	gi := w.fields[w.geomField].Geom
	env, ok := g.Envelope()
	if !ok {
		return
	}
	zmin, zmax := math.Inf(1), math.Inf(-1)
	if g.HasZ {
		g.walkPoints(func(p Point) {
			if !math.IsNaN(p.Z) {
				zmin = math.Min(zmin, p.Z)
				zmax = math.Max(zmax, p.Z)
			}
		})
	}
	w.dirtyBBox = true
	if math.IsNaN(gi.XMin) {
		gi.XMin, gi.YMin, gi.XMax, gi.YMax = env.MinX, env.MinY, env.MaxX, env.MaxY
	} else {
		gi.XMin = math.Min(gi.XMin, env.MinX)
		gi.YMin = math.Min(gi.YMin, env.MinY)
		gi.XMax = math.Max(gi.XMax, env.MaxX)
		gi.YMax = math.Max(gi.YMax, env.MaxY)
	}
	if zmin <= zmax {
		if math.IsNaN(gi.ZMin) {
			gi.ZMin, gi.ZMax = zmin, zmax
		} else {
			gi.ZMin = math.Min(gi.ZMin, zmin)
			gi.ZMax = math.Max(gi.ZMax, zmax)
		}
	}
}

func (g *Geometry) walkPoints(fn func(Point)) {
	if g == nil {
		return
	}
	for _, p := range g.Points {
		fn(p)
	}
	for _, p := range g.Parts {
		p.walkPoints(fn)
	}
}

// ---------------------------------------------------------------------
// Rows

func (w *tableWriter) readU32(off uint64) (uint32, error) {
	var b [4]byte
	if _, err := w.f.ReadAt(b[:], int64(off)); err != nil {
		if errors.Is(err, io.EOF) {
			return 0, corruptf("%s: row offset %d beyond end of file", w.base, off)
		}
		return 0, err
	}
	return u32(b[:]), nil
}

// writeBlob writes a row (length and bytes) at off.
func (w *tableWriter) writeBlob(off uint64, row []byte) error {
	buf := make([]byte, 4, 4+len(row))
	putU32(buf, uint32(len(row)))
	buf = append(buf, row...)
	_, err := w.f.WriteAt(buf, int64(off))
	return err
}

// insert is CreateFeature: it writes a row with the given ObjectID, or the
// next one when fid is 0, and returns the ObjectID.
func (w *tableWriter) insert(vals []any, fid int64) (int64, error) {
	if w.dirtyFieldDesc {
		if err := w.writeFieldDescriptors(); err != nil {
			return 0, err
		}
	}
	if fid > 0 {
		if fid > math.MaxInt32 {
			return 0, errors.New("fgdb: only 32 bit ObjectIDs can be written")
		}
		if fid <= w.totalCount && w.offsets[fid-1] != 0 {
			return 0, fmt.Errorf("fgdb: cannot create a row of ObjectID %d because one already exists", fid)
		}
	} else {
		if w.totalCount >= math.MaxInt32 {
			return 0, errors.New("fgdb: maximum number of rows per table reached")
		}
		fid = w.totalCount + 1
	}
	row, g, err := w.encodeRow(vals)
	if err != nil {
		return 0, err
	}
	off, err := w.freeArea(uint32(4 + len(row)))
	if err != nil {
		return 0, err
	}
	if off == noOffset {
		if (w.fileSize+uint64(len(row)))>>(8*w.offsetSize) != 0 {
			return 0, fmt.Errorf("fgdb: maximum file size for %d byte offsets reached", w.offsetSize)
		}
		off = w.fileSize
	}
	if err := w.writeBlob(off, row); err != nil {
		return 0, err
	}
	if off == w.fileSize {
		w.fileSize += 4 + uint64(len(row))
	}
	if fid > int64(len(w.offsets)) {
		w.offsets = append(w.offsets, make([]uint64, fid-int64(len(w.offsets)))...)
	}
	w.offsets[fid-1] = off
	if n := uint32(len(row)); n > w.headerBufferMaxSize {
		w.headerBufferMaxSize = n
	}
	w.rowBufferMaxSize = max(w.rowBufferMaxSize, uint32(len(row)))
	w.totalCount = max(w.totalCount, fid)
	w.validCount++
	if g != nil {
		w.extendExtent(g)
	}
	w.dirtyHeader, w.dirtyTablx, w.dirtyIndexes = true, true, true
	return fid, nil
}

// rowOffset returns the offset of a live row, or an error.
func (w *tableWriter) rowOffset(fid int64) (uint64, error) {
	if fid < 1 || fid > w.totalCount || w.offsets[fid-1] == 0 {
		return 0, fmt.Errorf("%w: ObjectID %d", ErrNoRow, fid)
	}
	return w.offsets[fid-1], nil
}

// update is UpdateFeature.
func (w *tableWriter) update(fid int64, vals []any) error {
	if w.dirtyFieldDesc {
		if err := w.writeFieldDescriptors(); err != nil {
			return err
		}
	}
	off, err := w.rowOffset(fid)
	if err != nil {
		return err
	}
	row, g, err := w.encodeRow(vals)
	if err != nil {
		return err
	}
	old, err := w.readU32(off)
	if err != nil {
		return err
	}
	if uint32(len(row)) <= old {
		// Rewrite in place, blanking what the old row used beyond.
		if err := w.writeBlob(off, row); err != nil {
			return err
		}
		if n := old - uint32(len(row)); n > 0 {
			if _, err := w.f.WriteAt(make([]byte, n), int64(off)+4+int64(len(row))); err != nil {
				return err
			}
		}
	} else {
		newOff, err := w.freeArea(uint32(4 + len(row)))
		if err != nil {
			return err
		}
		if newOff == noOffset {
			if (w.fileSize+uint64(len(row)))>>(8*w.offsetSize) != 0 {
				return fmt.Errorf("fgdb: maximum file size for %d byte offsets reached", w.offsetSize)
			}
			newOff = w.fileSize
		}
		if err := w.writeBlob(newOff, row); err != nil {
			return err
		}
		w.offsets[fid-1] = newOff
		if n := uint32(len(row)); n > w.headerBufferMaxSize {
			w.headerBufferMaxSize = n
		}
		w.rowBufferMaxSize = max(w.rowBufferMaxSize, uint32(len(row)))
		if newOff == w.fileSize {
			w.fileSize += 4 + uint64(len(row))
		}
		w.dirtyHeader, w.dirtyTablx = true, true
		if err := w.addFreeEntry(off, 4+old); err != nil {
			return err
		}
		// Blank the old row: negated size, zeroed contents.
		blank := make([]byte, 4+old)
		putU32(blank, uint32(-int32(old)))
		if _, err := w.f.WriteAt(blank, int64(off)); err != nil {
			return err
		}
	}
	if g != nil {
		w.extendExtent(g)
	}
	w.dirtyIndexes = true
	return nil
}

// remove is DeleteFeature.
func (w *tableWriter) remove(fid int64) error {
	if w.dirtyFieldDesc {
		if err := w.writeFieldDescriptors(); err != nil {
			return err
		}
	}
	off, err := w.rowOffset(fid)
	if err != nil {
		return err
	}
	size, err := w.readU32(off)
	if err != nil {
		return err
	}
	if size > math.MaxInt32 {
		return corruptf("%s: row %d has an invalid size", w.base, fid)
	}
	w.offsets[fid-1] = 0
	blank := make([]byte, 4+size)
	putU32(blank, uint32(-int32(size)))
	if _, err := w.f.WriteAt(blank, int64(off)); err != nil {
		return err
	}
	if err := w.addFreeEntry(off, 4+size); err != nil {
		return err
	}
	w.validCount--
	w.dirtyHeader, w.dirtyTablx, w.dirtyIndexes = true, true, true
	return nil
}

// ---------------------------------------------------------------------
// Sync

// sync is FileGDBTable::Sync: field descriptions, extent, header,
// .gdbtablx, then the indexes, rebuilt from the rows written.
func (w *tableWriter) sync() error {
	if w.f == nil {
		return nil
	}
	if w.dirtyFieldDesc {
		if err := w.writeFieldDescriptors(); err != nil {
			return err
		}
	}
	if w.dirtyBBox && w.geomField >= 0 && w.bboxSubOffset != 0 {
		gi := w.fields[w.geomField].Geom
		b := make([]byte, 0, 48)
		b = appendF64(b, gi.XMin)
		b = appendF64(b, gi.YMin)
		b = appendF64(b, gi.XMax)
		b = appendF64(b, gi.YMax)
		if w.hasZ {
			b = appendF64(b, gi.ZMin)
			b = appendF64(b, gi.ZMax)
		}
		if _, err := w.f.WriteAt(b, int64(w.offsetFieldDesc)+int64(w.bboxSubOffset)); err != nil {
			return err
		}
		w.dirtyBBox = false
	}
	if err := w.writeHeader(); err != nil {
		return err
	}
	if w.dirtyTablx {
		if err := w.writeTablx(); err != nil {
			return err
		}
		w.dirtyTablx = false
	}
	if w.dirtyIndexes || w.dirtyGdbIndexes {
		if err := w.refreshIndexes(); err != nil {
			return err
		}
		w.dirtyIndexes = false
	}
	if w.dirtyGrid && w.geomField >= 0 && w.gridSubOffset != 0 {
		b := make([]byte, 0, 24)
		for _, g := range w.fields[w.geomField].Geom.GridResolution {
			b = appendF64(b, g)
		}
		if _, err := w.f.WriteAt(b, int64(w.offsetFieldDesc)+int64(w.gridSubOffset)); err != nil {
			return err
		}
		w.dirtyGrid = false
	}
	if w.dirtyGdbIndexes {
		if err := w.writeGdbIndexes(); err != nil {
			return err
		}
		w.dirtyGdbIndexes = false
	}
	if w.freelistCanBeDeleted {
		w.deleteFreeList()
	}
	return w.f.Sync()
}

func (w *tableWriter) writeHeader() error {
	if !w.dirtyHeader {
		return nil
	}
	w.headerBufferMaxSize = max(w.headerBufferMaxSize, w.rowBufferMaxSize, w.fieldDescLength)
	var b [8]byte
	putU32(b[:], uint32(w.validCount))
	putU32(b[4:], w.headerBufferMaxSize)
	if _, err := w.f.WriteAt(b[:], 4); err != nil {
		return err
	}
	var c [16]byte
	le.PutUint64(c[:], w.fileSize)
	le.PutUint64(c[8:], w.offsetFieldDesc)
	if _, err := w.f.WriteAt(c[:], 24); err != nil {
		return err
	}
	w.dirtyHeader = false
	return nil
}

// writeTablx writes the whole .gdbtablx: header, the 1024 row pages that
// hold a row, and the trailer with the block map of a sparse table
// (WriteHeaderX, SeekIntoTableXForNewFeature and the trailer of Sync).
func (w *tableWriter) writeTablx() error {
	nBlocks := int((w.totalCount + tablxPageRows - 1) / tablxPageRows)
	present := make([]bool, nBlocks)
	sparse := false
	for blk := 0; blk < nBlocks; blk++ {
		end := min((blk+1)*tablxPageRows, int(w.totalCount))
		for i := blk * tablxPageRows; i < end; i++ {
			if w.offsets[i] != 0 {
				present[blk] = true
				break
			}
		}
		if !present[blk] {
			sparse = true
		}
	}
	var bitmap []byte
	nPresent := 0
	if sparse {
		bitmap = make([]byte, (nBlocks+7)/8)
	}
	for blk, p := range present {
		if p || !sparse {
			nPresent++
			if sparse {
				bitmap[blk/8] |= 1 << (blk % 8)
			}
		}
	}
	page := tablxPageRows * w.offsetSize
	out := make([]byte, 0, tablxHeaderSize+nPresent*page+16+len(bitmap)+128)
	out = appendU32(out, 3)
	out = appendU32(out, uint32(nPresent))
	out = appendU32(out, uint32(w.totalCount))
	out = appendU32(out, uint32(w.offsetSize))
	var ob [8]byte
	for blk := 0; blk < nBlocks; blk++ {
		if sparse && !present[blk] {
			continue
		}
		for i := blk * tablxPageRows; i < (blk+1)*tablxPageRows; i++ {
			v := uint64(0)
			if i < len(w.offsets) {
				v = w.offsets[i]
			}
			le.PutUint64(ob[:], v)
			out = append(out, ob[:w.offsetSize]...)
		}
	}
	words := ((len(bitmap)+3)/4 + 31) / 32 * 32
	if len(bitmap) == 0 {
		words = 0
	}
	bm := make([]byte, words*4)
	copy(bm, bitmap)
	trailingZero := 0
	for i := words - 1; i >= 0; i-- {
		if u32(bm[4*i:]) != 0 {
			break
		}
		trailingZero++
	}
	out = appendU32(out, uint32(words))
	out = appendU32(out, uint32(nBlocks))
	out = appendU32(out, uint32(nPresent))
	out = appendU32(out, uint32(words-trailingZero))
	out = append(out, bm...)
	return os.WriteFile(w.path(".gdbtablx"), out, 0o644)
}

// intValue accepts the integer types, and floats holding an integer.
func intValue(v any) (int64, bool) {
	if i, ok := toInt64(v); ok {
		return i, true
	}
	var x float64
	switch f := v.(type) {
	case float64:
		x = f
	case float32:
		x = float64(f)
	default:
		return 0, false
	}
	if x != math.Trunc(x) || x < -9223372036854775808.0 || x >= 9223372036854775808.0 {
		return 0, false
	}
	return int64(x), true
}
