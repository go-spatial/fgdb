// Creating a geodatabase, adding domains and tables to it, and opening an
// existing one to add rows.
//
// Ported from GDAL ogr/ogrsf_frmts/openfilegdb/
// ogropenfilegdbdatasource_write.cpp (Create, CreateGDBSystemCatalog,
// CreateGDBDBTune, CreateGDBSpatialRefs, CreateGDBItems,
// CreateGDBItemTypes, CreateGDBItemRelationships,
// CreateGDBItemRelationshipTypes, AddNewSpatialRef,
// RegisterLayerInSystemCatalog, RegisterInItemRelationships,
// RegisterFeatureDatasetInItems, RegisterFeatureClassInItems,
// RegisterASpatialTableInItems, LinkDomainToTable, AddFieldDomain),
// ogropenfilegdblayer_write.cpp (Create, CreateFeatureDataset,
// CreateXMLFieldDefinition, RefreshXMLDefinitionInMemory, RegisterTable,
// PrepareFileGDBFeature) and filegdb_fielddomain.h
// (BuildXMLFieldDomainDef), filegdb_coordprec_write.h
// (GDBGridSettingsFromOGR).
// Original author: Even Rouault.
// Copyright (c) 2022, 2024, Even Rouault <even dot rouault at spatialys.com>
// Licensed under the MIT licence; see LICENSE.

package fgdb

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// Item type and relationship type UUIDs of GDB_ItemTypes and
// GDB_ItemRelationshipTypes.
const (
	uuidFolderType             = "{f3783e6f-65ca-4514-8315-ce3985dad3b1}"
	uuidWorkspaceType          = "{c673fe0f-7280-404f-8532-20755dd8fc06}"
	uuidFeatureDatasetType     = "{74737149-DCB5-4257-8904-B9724E32A530}"
	uuidFeatureClassType       = "{70737809-852c-4a03-9e22-2cecea5b9bfa}"
	uuidTableType              = "{cd06bc3b-789d-4c51-aafa-a467912b8965}"
	uuidRangeDomainType        = "{c29da988-8c3e-45f7-8b5c-18e51ee7beb4}"
	uuidCodedDomainType        = "{8c368b12-a12e-4c7e-9638-c9c64e69e98f}"
	uuidDatasetInFeatureDS     = "{a1633a59-46ba-4448-8706-d8abe2b2b02e}"
	uuidDatasetInFolder        = "{dc78f1ab-34e4-43ac-ba47-1c4eabd0e7c7}"
	uuidDomainInDataset        = "{17e08adb-2b31-4dcd-8fdd-df529e88f843}"
	unknownCoordinateSystemWKT = "{B286C06B-0879-11D2-AACA-00C04FA33C20}"
)

// uuidSource feeds newUUID (tests replace it to write reproducible files).
var uuidSource io.Reader = rand.Reader

// newUUID is OFGDBGenerateUUID: a random (version 4) UUID, in braces and
// upper case.
func newUUID() string {
	var b [16]byte
	if _, err := io.ReadFull(uuidSource, b[:]); err != nil {
		panic(err)
	}
	b[6] = b[6]&0x0F | 0x40
	b[8] = b[8]&0x3F | 0x80
	return fmt.Sprintf("{%02X%02X%02X%02X-%02X%02X-%02X%02X-%02X%02X-%02X%02X%02X%02X%02X%02X}",
		b[0], b[1], b[2], b[3], b[4], b[5], b[6], b[7], b[8], b[9], b[10], b[11], b[12], b[13], b[14], b[15])
}

// TableDef describes a table or feature class to create.
type TableDef struct {
	Name  string
	Alias string
	// FeatureDataset puts the feature class in this feature dataset,
	// created when it does not exist.
	FeatureDataset string

	// GeometryType is GeomNone (or GeomUnknown) for a table without
	// geometry, otherwise GeomPoint, GeomMultiPoint, GeomLineString or
	// GeomMultiLineString (a polyline feature class), GeomPolygon or
	// GeomMultiPolygon (a polygon feature class).
	GeometryType GeomType
	HasZ, HasM   bool
	// SpatialRef is the coordinate system; nil for an unknown one.
	SpatialRef *SpatialRef
	// ShapeNotNull makes the geometry column non nullable.
	ShapeNotNull bool
	// ShapeAreaLength adds the Shape_Length column to polyline and
	// polygon feature classes and Shape_Area to polygon ones, filled from
	// the geometry of each row.
	ShapeAreaLength bool

	// OIDName and ShapeName name the ObjectID and geometry columns
	// (OBJECTID and SHAPE by default).
	OIDName, ShapeName string

	// Fields lists the other columns, in order.
	Fields []FieldDef

	// SubtypeField is the Int16 or Int32 column whose value selects the
	// subtype, DefaultSubtype the code used when a row sets none.
	SubtypeField   string
	DefaultSubtype int
	Subtypes       []Subtype

	// Indexes lists the attribute indexes. FDO_OBJECTID and, for a feature
	// class, FDO_SHAPE are always created.
	Indexes []IndexDef
}

// SpatialRef is the coordinate system of a feature class.
type SpatialRef struct {
	// WKT is the Esri flavour of WKT 1 ("PROJCS[...]" or "GEOGCS[...]"),
	// optionally followed by a VERTCS for Z.
	WKT string
	// WKID and VCSWKID are the EPSG or Esri codes written in the XML
	// definition (0 to leave them out).
	WKID, VCSWKID int
	// Grid overrides the default coordinate grid (GDAL's: a tolerance of
	// 1 mm in the units of the coordinate system and a resolution ten
	// times finer).
	Grid *Grid
}

// Grid is the coordinate grid of a feature class: coordinates are stored
// as integers, (value - origin) * scale.
type Grid struct {
	XOrigin, YOrigin, XYScale, XYTolerance float64
	ZOrigin, ZScale, ZTolerance            float64
	MOrigin, MScale, MTolerance            float64
}

// FieldDef describes a column.
type FieldDef struct {
	Name  string
	Alias string
	// Type is the column type. ObjectID, Geometry and Raster columns
	// cannot be added this way.
	Type FieldType
	// Width is the maximum length of a String column (0: unlimited, as
	// GDAL writes it).
	Width   int
	NotNull bool
	// Default is the value written when a row does not set the column:
	// an integer for Int16, Int32 and Int64, a float for Float32 and
	// Float64, a string, or a time.Time for the date and time types.
	Default any
	// Domain is the name of an attribute domain added with AddDomain.
	Domain        string
	HighPrecision bool // DateTime with milliseconds
}

// IndexDef describes an attribute index. Expression is a column name, or
// LOWER(name) for a case insensitive string index.
type IndexDef struct {
	Name       string
	Expression string
}

// Writer is a geodatabase opened for writing. It is not safe for
// concurrent use.
type Writer struct {
	dir      string
	rootUUID string

	system map[string]*tableWriter // system tables by file base name
	tables map[string]*WriteTable  // by lower case name
	names  map[string]string       // catalog: lower case name -> file base

	closed bool
}

// Create creates a new, empty geodatabase. The directory must not exist
// and its name should end in .gdb.
func Create(path string) (*Writer, error) {
	if !strings.EqualFold(filepath.Ext(path), ".gdb") {
		return nil, errors.New("fgdb: the name of a geodatabase directory must end in .gdb")
	}
	if _, err := os.Stat(path); err == nil {
		return nil, fmt.Errorf("fgdb: %s already exists", path)
	}
	if err := os.Mkdir(path, 0o755); err != nil {
		return nil, err
	}
	w := &Writer{dir: path, system: map[string]*tableWriter{}, tables: map[string]*WriteTable{}, names: map[string]string{}}
	if err := w.create(); err != nil {
		w.closeAll()
		return nil, err
	}
	return w, nil
}

func (w *Writer) create() error {
	if err := os.WriteFile(filepath.Join(w.dir, "gdb"), []byte{5, 0, 0, 0, 0xDE, 0xAD, 0xBE, 0xEF}, 0o644); err != nil {
		return err
	}
	ts := make([]byte, 400)
	for i := range ts {
		ts[i] = 0xFF
	}
	if err := os.WriteFile(filepath.Join(w.dir, "timestamps"), ts, 0o644); err != nil {
		return err
	}
	str := func(name string, width int, nullable bool) *Field {
		return &Field{Name: name, Type: FieldString, Width: width, Nullable: nullable, Editable: true}
	}
	typed := func(name string, t FieldType, nullable bool) *Field {
		return &Field{Name: name, Type: t, Nullable: nullable, Editable: true}
	}
	oid := func(name string) *Field {
		return &Field{Name: name, Type: FieldObjectID, Required: true}
	}
	globalID := &Field{Name: "UUID", Type: FieldGlobalID, Required: true}

	make1 := func(base string, geomType byte, fields ...*Field) (*tableWriter, error) {
		tw, err := createTableWriter(w.dir, base, 4, geomType, false, false)
		if err != nil {
			return nil, err
		}
		w.system[base] = tw
		for _, f := range fields {
			if err := tw.addField(f); err != nil {
				return nil, err
			}
		}
		return tw, nil
	}

	// GDB_SystemCatalog
	cat, err := make1("a00000001", tableGeomNone, oid("ID"), str("Name", 160, false), typed("FileFormat", FieldInt32, false))
	if err != nil {
		return err
	}
	for i, name := range []string{"GDB_SystemCatalog", "GDB_DBTune", "GDB_SpatialRefs", "GDB_Items",
		"GDB_ItemTypes", "GDB_ItemRelationships", "GDB_ItemRelationshipTypes", "GDB_ReplicaLog"} {
		format := 0
		if name == "GDB_ReplicaLog" {
			format = 2
		}
		if _, err := w.insertMap(cat, map[string]any{"Name": name, "FileFormat": format}); err != nil {
			return err
		}
		w.names[strings.ToLower(name)] = baseName(i + 1)
	}

	// GDB_DBTune
	tune, err := make1("a00000002", tableGeomNone, str("Keyword", 32, false), str("ParameterName", 32, false), str("ConfigString", 2048, true))
	if err != nil {
		return err
	}
	for _, r := range dbTune {
		if _, err := w.insertMap(tune, map[string]any{"Keyword": r[0], "ParameterName": r[1], "ConfigString": r[2]}); err != nil {
			return err
		}
	}

	// GDB_SpatialRefs
	srFields := []*Field{oid("ID"), str("SRTEXT", 2048, false)}
	for _, n := range []string{"FalseX", "FalseY", "XYUnits", "FalseZ", "ZUnits", "FalseM", "MUnits", "XYTolerance", "ZTolerance", "MTolerance"} {
		srFields = append(srFields, typed(n, FieldFloat64, true))
	}
	if _, err := make1("a00000003", tableGeomNone, srFields...); err != nil {
		return err
	}

	// GDB_Items
	const wgs84 = `GEOGCS["GCS_WGS_1984",DATUM["D_WGS_1984",SPHEROID["WGS_1984",6378137.0,298.257223563]],PRIMEM["Greenwich",0.0],UNIT["Degree",0.0174532925199433]]`
	itemsGeom := &GeomInfo{
		WKT: wgs84, XOrigin: -180, YOrigin: -90, XYScale: 1000000, XYTolerance: 0.000002,
		ZOrigin: -100000, ZScale: 10000, ZTolerance: 0.001, MOrigin: -100000, MScale: 10000, MTolerance: 0.001,
		HasZOriginScale: true, HasMOriginScale: true,
		XMin: math.NaN(), YMin: math.NaN(), XMax: math.NaN(), YMax: math.NaN(),
		ZMin: math.NaN(), ZMax: math.NaN(), MMin: math.NaN(), MMax: math.NaN(),
		GridResolution: []float64{0.012, 0.4, 12.0},
	}
	if err := w.addSpatialRef(itemsGeom); err != nil {
		return err
	}
	items, err := make1("a00000004", tableGeomPolygon,
		oid("ObjectID"), globalID, typed("Type", FieldGUID, false),
		str("Name", 160, true), str("PhysicalName", 160, true), str("Path", 260, true),
		typed("DatasetSubtype1", FieldInt32, true), typed("DatasetSubtype2", FieldInt32, true),
		str("DatasetInfo1", 255, true), str("DatasetInfo2", 255, true), str("URL", 255, true),
		typed("Definition", FieldXML, true), typed("Documentation", FieldXML, true), typed("ItemInfo", FieldXML, true),
		typed("Properties", FieldInt32, true), typed("Defaults", FieldBinary, true),
		&Field{Name: "Shape", Type: FieldGeometry, Nullable: true, Editable: true, Geom: itemsGeom})
	if err != nil {
		return err
	}
	w.rootUUID = newUUID()
	if _, err := w.insertMap(items, map[string]any{
		"UUID": w.rootUUID, "Type": uuidFolderType, "Name": "", "PhysicalName": "", "Path": `\`, "URL": "", "Properties": 1,
	}); err != nil {
		return err
	}
	if _, err := w.insertMap(items, map[string]any{
		"Type": uuidWorkspaceType, "Name": "Workspace", "PhysicalName": "WORKSPACE", "Path": "", "URL": "",
		"Definition": workspaceXML, "Properties": 0,
	}); err != nil {
		return err
	}

	// GDB_ItemTypes
	types, err := make1("a00000005", tableGeomNone, oid("ObjectID"), typed("UUID", FieldGUID, false),
		typed("ParentTypeID", FieldGUID, false), str("Name", 160, false))
	if err != nil {
		return err
	}
	for _, r := range itemTypes {
		if _, err := w.insertMap(types, map[string]any{"UUID": r[0], "ParentTypeID": r[1], "Name": r[2]}); err != nil {
			return err
		}
	}

	// GDB_ItemRelationships
	if _, err := make1("a00000006", tableGeomNone, oid("ObjectID"), globalID,
		typed("OriginID", FieldGUID, false), typed("DestID", FieldGUID, false), typed("Type", FieldGUID, false),
		typed("Attributes", FieldXML, true), typed("Properties", FieldInt32, true)); err != nil {
		return err
	}

	// GDB_ItemRelationshipTypes
	relTypes, err := make1("a00000007", tableGeomNone, oid("ObjectID"), typed("UUID", FieldGUID, false),
		typed("OrigItemTypeID", FieldGUID, false), typed("DestItemTypeID", FieldGUID, false),
		str("Name", 160, true), str("ForwardLabel", 255, true), str("BackwardLabel", 255, true),
		typed("IsContainment", FieldInt16, true))
	if err != nil {
		return err
	}
	for _, r := range itemRelationshipTypes {
		if _, err := w.insertMap(relTypes, map[string]any{
			"UUID": r.uuid, "OrigItemTypeID": r.orig, "DestItemTypeID": r.dest, "Name": r.name,
			"ForwardLabel": r.fwd, "BackwardLabel": r.back, "IsContainment": r.containment,
		}); err != nil {
			return err
		}
	}
	return w.syncSystem()
}

// OpenForUpdate opens an existing geodatabase to add domains, tables and
// rows. Only version 10 geodatabases (ArcGIS 10 and later) with 32 bit
// ObjectIDs can be updated.
func OpenForUpdate(path string) (*Writer, error) {
	db, err := Open(path)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if db.IsV9() {
		return nil, fmt.Errorf("%w: updating ArcGIS 9 geodatabases", ErrUnsupported)
	}
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, errors.New("fgdb: only a .gdb directory can be opened for update")
	}
	w := &Writer{dir: path, system: map[string]*tableWriter{}, tables: map[string]*WriteTable{}, names: map[string]string{}}
	for i, name := range db.catalog {
		if name != "" {
			w.names[strings.ToLower(name)] = baseName(i + 1)
		}
	}
	items, err := db.Table("GDB_Items")
	if err != nil {
		return nil, err
	}
	iUUID, iPath := items.FieldIndex("UUID"), items.FieldIndex("Path")
	for row, err := range items.Rows() {
		if err != nil {
			return nil, err
		}
		if p, _ := row.Values[iPath].(string); p == `\` {
			w.rootUUID, _ = row.Values[iUUID].(string)
			break
		}
	}
	if w.rootUUID == "" {
		return nil, corruptf("no root folder in GDB_Items")
	}
	return w, nil
}

// systemTable opens a system table for writing.
func (w *Writer) systemTable(base string) (*tableWriter, error) {
	if tw := w.system[base]; tw != nil {
		return tw, nil
	}
	tw, err := openTableWriter(w.dir, base)
	if err != nil {
		return nil, err
	}
	w.system[base] = tw
	return tw, nil
}

func (w *Writer) syncSystem() error {
	for _, tw := range w.system {
		if err := tw.sync(); err != nil {
			return err
		}
	}
	return nil
}

// rowValues builds the values of a row from a map of column names (case
// insensitive). Columns missing from the map keep the value in base,
// or, when base is nil, take their default value; a GlobalID column left
// unset gets a new UUID.
func rowValues(tw *tableWriter, m map[string]any, base []any) ([]any, error) {
	vals := make([]any, len(tw.fields))
	set := make([]bool, len(tw.fields))
	if base != nil {
		copy(vals, base)
		for i := range set {
			set[i] = true
		}
	}
	for k, v := range m {
		i := tw.fieldIndex(k)
		if i < 0 {
			return nil, fmt.Errorf("fgdb: %s has no column %s", tw.base, k)
		}
		if i == tw.oidField {
			continue
		}
		vals[i], set[i] = v, true
	}
	for i, f := range tw.fields {
		if !set[i] {
			vals[i] = f.Default
		}
		if f.Type == FieldGlobalID && vals[i] == nil {
			vals[i] = newUUID()
		}
		if s, ok := vals[i].(string); ok && (f.Type == FieldGUID || f.Type == FieldGlobalID) {
			vals[i] = strings.ToUpper(s)
		}
	}
	if tw.geomField >= 0 {
		g, _ := vals[tw.geomField].(*Geometry)
		if tw.areaField >= 0 {
			vals[tw.areaField] = nil
			if g != nil && !g.IsEmpty() && (g.Type == GeomPolygon || g.Type == GeomCurvePolygon ||
				g.Type == GeomMultiPolygon || g.Type == GeomMultiSurface) {
				vals[tw.areaField] = geomArea(g)
			}
		}
		if tw.lengthField >= 0 {
			vals[tw.lengthField] = nil
			if g != nil && !g.IsEmpty() {
				vals[tw.lengthField] = geomLength(g)
			}
		}
	}
	return vals, nil
}

func (w *Writer) insertMap(tw *tableWriter, m map[string]any) (int64, error) {
	vals, err := rowValues(tw, m, nil)
	if err != nil {
		return 0, err
	}
	return tw.insert(vals, 0)
}

// addSpatialRef is GetExistingSpatialRef followed by AddNewSpatialRef.
func (w *Writer) addSpatialRef(gi *GeomInfo) error {
	tw, err := w.systemTable("a00000003")
	if err != nil {
		return err
	}
	row := map[string]any{
		"SRTEXT": gi.WKT, "FalseX": gi.XOrigin, "FalseY": gi.YOrigin, "XYUnits": gi.XYScale,
		"FalseZ": gi.ZOrigin, "ZUnits": gi.ZScale, "FalseM": gi.MOrigin, "MUnits": gi.MScale,
		"XYTolerance": gi.XYTolerance, "ZTolerance": gi.ZTolerance, "MTolerance": gi.MTolerance,
	}
	if tw.totalCount > 0 {
		if err := tw.sync(); err != nil {
			return err
		}
		t, closeFn, err := w.readTable("a00000003")
		if err != nil {
			return err
		}
		defer closeFn()
		for r, err := range t.Rows() {
			if err != nil {
				return err
			}
			same := true
			for k, v := range row {
				i := t.FieldIndex(k)
				if i < 0 || r.Values[i] != v {
					same = false
					break
				}
			}
			if same {
				return nil
			}
		}
	}
	_, err = w.insertMap(tw, row)
	return err
}

// readTable opens one table of the geodatabase with the reader.
func (w *Writer) readTable(base string) (*Table, func(), error) {
	src := &source{fsys: os.DirFS(w.dir), dir: "."}
	tf, err := openTableFile(src, base)
	if err != nil {
		src.close()
		return nil, nil, err
	}
	t, err := newTable(tf)
	if err != nil {
		src.close()
		return nil, nil, err
	}
	return t, func() { src.close() }, nil
}

// findItem returns the UUID of the GDB_Items row of that name and type
// (FindUUIDFromName), or "".
func (w *Writer) findItem(name, typeUUID string) (string, error) {
	tw, err := w.systemTable("a00000004")
	if err != nil {
		return "", err
	}
	if err := tw.sync(); err != nil {
		return "", err
	}
	t, closeFn, err := w.readTable("a00000004")
	if err != nil {
		return "", err
	}
	defer closeFn()
	iName, iType, iUUID := t.FieldIndex("Name"), t.FieldIndex("Type"), t.FieldIndex("UUID")
	if iName < 0 || iType < 0 || iUUID < 0 {
		return "", corruptf("GDB_Items lacks the Name, Type or UUID column")
	}
	for r, err := range t.Rows() {
		if err != nil {
			return "", err
		}
		n, _ := r.Values[iName].(string)
		ty, _ := r.Values[iType].(string)
		if strings.EqualFold(n, name) && (typeUUID == "" || strings.EqualFold(ty, typeUUID)) {
			u, _ := r.Values[iUUID].(string)
			return u, nil
		}
	}
	return "", nil
}

// relate is RegisterInItemRelationships.
func (w *Writer) relate(origin, dest, typ string) error {
	tw, err := w.systemTable("a00000006")
	if err != nil {
		return err
	}
	_, err = w.insertMap(tw, map[string]any{"OriginID": origin, "DestID": dest, "Type": typ, "Properties": 1})
	return err
}

// domainUUID returns the UUID of a domain, or an error when there is none.
func (w *Writer) domainUUID(name string) (string, error) {
	u, err := w.findItem(name, uuidCodedDomainType)
	if err == nil && u == "" {
		u, err = w.findItem(name, uuidRangeDomainType)
	}
	if err == nil && u == "" {
		err = fmt.Errorf("fgdb: no domain named %s", name)
	}
	return u, err
}

// ---------------------------------------------------------------------
// Domains

var domainXSIType = map[string]string{
	"esriFieldTypeSmallInteger": "xs:short",
	"esriFieldTypeInteger":      "xs:int",
	"esriFieldTypeBigInteger":   "xs:long",
	"esriFieldTypeSingle":       "xs:float",
	"esriFieldTypeDouble":       "xs:double",
	"esriFieldTypeString":       "xs:string",
	"esriFieldTypeDate":         "xs:dateTime",
}

// domainValueText formats a range bound.
func domainValueText(fieldType string, v any) (string, error) {
	switch fieldType {
	case "esriFieldTypeSmallInteger", "esriFieldTypeInteger", "esriFieldTypeBigInteger":
		i, ok := toInt64(v)
		if !ok {
			return "", fmt.Errorf("fgdb: %T is not an integer", v)
		}
		return strconv.FormatInt(i, 10), nil
	case "esriFieldTypeSingle", "esriFieldTypeDouble":
		x, ok := toFloat64(v)
		if !ok {
			return "", fmt.Errorf("fgdb: %T is not a number", v)
		}
		return strconv.FormatFloat(x, 'g', -1, 64), nil
	case "esriFieldTypeDate":
		t, ok := toTime(v)
		if !ok {
			return "", fmt.Errorf("fgdb: %T is not a time.Time", v)
		}
		return t.Format("2006-01-02T15:04:05"), nil
	}
	return fmt.Sprint(v), nil
}

// domainXML is BuildXMLFieldDomainDef.
func domainXML(d *Domain) (string, error) {
	xt, ok := domainXSIType[d.FieldType]
	if !ok {
		return "", fmt.Errorf("fgdb: domain %s: unsupported field type %q", d.Name, d.FieldType)
	}
	root := "typens:GPCodedValueDomain2"
	if d.Type == DomainRange {
		root = "typens:GPRangeDomain2"
	} else if d.Type != DomainCoded {
		return "", fmt.Errorf("fgdb: domain %s: only coded value and range domains can be written", d.Name)
	}
	merge, split := d.MergePolicy, d.SplitPolicy
	if merge == "" {
		merge = "esriMPTDefaultValue"
	}
	if split == "" {
		split = "esriSPTDefaultValue"
	}
	x := &xmlWriter{}
	x.open(root, "xsi:type", root, "xmlns:xsi", "http://www.w3.org/2001/XMLSchema-instance",
		"xmlns:xs", "http://www.w3.org/2001/XMLSchema", "xmlns:typens", "http://www.esri.com/schemas/ArcGIS/10.1")
	x.elem("DomainName", d.Name)
	x.elem("FieldType", d.FieldType)
	x.elem("MergePolicy", merge)
	x.elem("SplitPolicy", split)
	x.elem("Description", d.Description)
	x.elem("Owner", "")
	if d.Type == DomainCoded {
		x.open("CodedValues", "xsi:type", "typens:ArrayOfCodedValue")
		for _, c := range d.Coded {
			x.open("CodedValue", "xsi:type", "typens:CodedValue")
			x.elem("Name", c.Name)
			x.elemAttr("Code", c.Code, "xsi:type", xt)
			x.close()
		}
		x.close()
	} else {
		if d.Min == nil || d.Max == nil {
			return "", fmt.Errorf("fgdb: range domain %s needs both bounds", d.Name)
		}
		hi, err := domainValueText(d.FieldType, d.Max)
		if err != nil {
			return "", err
		}
		lo, err := domainValueText(d.FieldType, d.Min)
		if err != nil {
			return "", err
		}
		x.elemAttr("MaxValue", hi, "xsi:type", xt)
		x.elemAttr("MinValue", lo, "xsi:type", xt)
	}
	x.close()
	return x.String(), nil
}

// AddDomain adds a coded value or range domain (AddFieldDomain). Name,
// Type, FieldType (esriFieldTypeSmallInteger, esriFieldTypeInteger,
// esriFieldTypeSingle, esriFieldTypeDouble, esriFieldTypeString or
// esriFieldTypeDate) and the codes or bounds are required.
func (w *Writer) AddDomain(d *Domain) error {
	if w.closed {
		return errors.New("fgdb: writer closed")
	}
	if d.Name == "" {
		return errors.New("fgdb: domain without name")
	}
	def, err := domainXML(d)
	if err != nil {
		return err
	}
	if u, err := w.domainUUID(d.Name); err == nil && u != "" {
		return fmt.Errorf("fgdb: a domain named %s already exists", d.Name)
	}
	typ := uuidCodedDomainType
	if d.Type == DomainRange {
		typ = uuidRangeDomainType
	}
	items, err := w.systemTable("a00000004")
	if err != nil {
		return err
	}
	_, err = w.insertMap(items, map[string]any{
		"Type": typ, "Name": d.Name, "PhysicalName": strings.ToUpper(d.Name), "Path": "", "URL": "",
		"Definition": def, "Properties": 1,
	})
	return err
}

// ---------------------------------------------------------------------
// Tables

// defaultGrid is GDBGridSettingsFromOGR without a source precision.
func defaultGrid(sr *SpatialRef) Grid {
	g := Grid{ZOrigin: -100000, MOrigin: -100000, MScale: 10000, MTolerance: 0.001}
	unit, vunit := 1.0, 1.0
	geographic := false
	if sr != nil && sr.WKT != "" && sr.WKT[0] != '{' {
		root := parseWKT1(sr.WKT)
		switch strings.ToUpper(root.name) {
		case "GEOGCS":
			geographic = true
		case "PROJCS":
			if u := root.kid("UNIT"); u != nil && u.num(1) > 0 {
				unit = u.num(1)
			}
		}
		if i := strings.Index(strings.ToUpper(sr.WKT), "VERTCS["); i > 0 {
			v := parseWKT1(sr.WKT[i:])
			if u := v.kid("UNIT"); u != nil && u.num(1) > 0 {
				vunit = u.num(1)
			}
		}
	}
	g.ZTolerance = 0.001 * vunit
	g.ZScale = 1 / g.ZTolerance * 10
	if geographic {
		g.XOrigin, g.YOrigin, g.XYScale, g.XYTolerance = -400, -400, 1000000000, 0.000000008983153
	} else {
		g.XYTolerance = 0.001 * unit
		g.XYScale = 1 / g.XYTolerance * 10
		g.XOrigin, g.YOrigin = -2147483647, -2147483647
	}
	// GDAL passes the values through "%.15g".
	for _, p := range []*float64{&g.XOrigin, &g.YOrigin, &g.XYScale, &g.XYTolerance, &g.ZOrigin, &g.ZScale,
		&g.ZTolerance, &g.MOrigin, &g.MScale, &g.MTolerance} {
		*p, _ = strconv.ParseFloat(strconv.FormatFloat(*p, 'g', 15, 64), 64)
	}
	return g
}

func tableGeomFor(t GeomType) (byte, error) {
	switch t {
	case GeomNone, GeomUnknown:
		return tableGeomNone, nil
	case GeomPoint:
		return tableGeomPoint, nil
	case GeomMultiPoint:
		return tableGeomMultiPoint, nil
	case GeomLineString, GeomMultiLineString, GeomCircularString, GeomCompoundCurve, GeomMultiCurve:
		return tableGeomLine, nil
	case GeomPolygon, GeomMultiPolygon, GeomCurvePolygon, GeomMultiSurface:
		return tableGeomPolygon, nil
	}
	return 0, fmt.Errorf("%w: feature classes of %v geometries", ErrUnsupported, t)
}

// fieldFromDef checks a column definition.
func fieldFromDef(fd FieldDef) (*Field, error) {
	if fd.Name == "" {
		return nil, errors.New("fgdb: field without name")
	}
	f := &Field{Name: fd.Name, Alias: fd.Alias, Type: fd.Type, Width: fd.Width, Nullable: !fd.NotNull,
		Editable: true, Domain: fd.Domain, HighPrecision: fd.HighPrecision}
	switch fd.Type {
	case FieldObjectID, FieldGeometry, FieldRaster:
		return nil, fmt.Errorf("fgdb: field %s: %v columns are added by CreateTable", fd.Name, fd.Type)
	case FieldGlobalID:
		f.Nullable, f.Required, f.Editable = false, true, false
	case FieldString:
		if f.Width < 0 {
			return nil, fmt.Errorf("fgdb: field %s: negative width", fd.Name)
		}
	}
	if fd.Type > FieldDateTimeWithOffset {
		return nil, fmt.Errorf("fgdb: field %s: unknown type %d", fd.Name, fd.Type)
	}
	if fd.Default != nil {
		switch fd.Type {
		case FieldBinary, FieldXML, FieldGUID, FieldGlobalID:
			return nil, fmt.Errorf("fgdb: field %s: %v columns take no default", fd.Name, fd.Type)
		case FieldString:
			if _, ok := fd.Default.(string); !ok {
				return nil, fmt.Errorf("fgdb: field %s: default %T for a string column", fd.Name, fd.Default)
			}
		default:
			tw := &tableWriter{}
			if _, err := tw.encodeFixed(f, fd.Default); err != nil {
				return nil, err
			}
		}
		f.Default = fd.Default
	}
	return f, nil
}

// CreateTable creates a table or feature class (ICreateLayer, Create and
// RegisterTable).
func (w *Writer) CreateTable(def *TableDef) (*WriteTable, error) {
	if w.closed {
		return nil, errors.New("fgdb: writer closed")
	}
	if def.Name == "" {
		return nil, errors.New("fgdb: table without name")
	}
	if _, ok := w.names[strings.ToLower(def.Name)]; ok {
		return nil, fmt.Errorf("fgdb: a table named %s already exists", def.Name)
	}
	geomType, err := tableGeomFor(def.GeometryType)
	if err != nil {
		return nil, err
	}
	if geomType == tableGeomNone && def.FeatureDataset != "" {
		return nil, errors.New("fgdb: only feature classes can go in a feature dataset")
	}
	oidName := cmpOr(def.OIDName, "OBJECTID")
	shapeName := cmpOr(def.ShapeName, "SHAPE")

	fields := []*Field{{Name: oidName, Type: FieldObjectID, Required: true}}
	var gi *GeomInfo
	if geomType != tableGeomNone {
		grid := defaultGrid(def.SpatialRef)
		wkt := unknownCoordinateSystemWKT
		if def.SpatialRef != nil {
			if def.SpatialRef.Grid != nil {
				grid = *def.SpatialRef.Grid
			}
			if def.SpatialRef.WKT != "" {
				wkt = def.SpatialRef.WKT
			}
		}
		if !(grid.XYScale > 0 && grid.ZScale > 0 && grid.MScale > 0) {
			return nil, errors.New("fgdb: grid scales must be positive")
		}
		gi = &GeomInfo{
			WKT: wkt, XOrigin: grid.XOrigin, YOrigin: grid.YOrigin, XYScale: grid.XYScale, XYTolerance: grid.XYTolerance,
			ZOrigin: grid.ZOrigin, ZScale: grid.ZScale, ZTolerance: grid.ZTolerance,
			MOrigin: grid.MOrigin, MScale: grid.MScale, MTolerance: grid.MTolerance,
			HasZOriginScale: true, HasMOriginScale: true,
			XMin: math.NaN(), YMin: math.NaN(), XMax: math.NaN(), YMax: math.NaN(),
			ZMin: math.NaN(), ZMax: math.NaN(), MMin: math.NaN(), MMax: math.NaN(),
			GridResolution: []float64{0},
		}
		fields = append(fields, &Field{Name: shapeName, Type: FieldGeometry, Nullable: !def.ShapeNotNull,
			Required: true, Editable: true, Geom: gi})
	}
	for _, fd := range def.Fields {
		f, err := fieldFromDef(fd)
		if err != nil {
			return nil, err
		}
		fields = append(fields, f)
	}
	areaField, lengthField := -1, -1
	if def.ShapeAreaLength && (geomType == tableGeomLine || geomType == tableGeomPolygon) {
		if geomType == tableGeomPolygon {
			areaField = len(fields)
			fields = append(fields, &Field{Name: "Shape_Area", Type: FieldFloat64, Nullable: true, Required: true})
		}
		lengthField = len(fields)
		fields = append(fields, &Field{Name: "Shape_Length", Type: FieldFloat64, Nullable: true, Required: true})
	}
	seen := map[string]bool{}
	for _, f := range fields {
		k := strings.ToLower(f.Name)
		if seen[k] {
			return nil, fmt.Errorf("fgdb: column %s appears twice", f.Name)
		}
		seen[k] = true
	}
	// Domains and subtypes must refer to what exists.
	domainNames := map[string]bool{}
	for _, f := range fields {
		if f.Domain != "" {
			domainNames[f.Domain] = true
		}
	}
	subtypeField := -1
	if def.SubtypeField != "" {
		for i, f := range fields {
			if strings.EqualFold(f.Name, def.SubtypeField) {
				subtypeField = i
			}
		}
		if subtypeField < 0 || (fields[subtypeField].Type != FieldInt16 && fields[subtypeField].Type != FieldInt32) {
			return nil, fmt.Errorf("fgdb: subtype field %s must be an Int16 or Int32 column", def.SubtypeField)
		}
	} else if len(def.Subtypes) > 0 {
		return nil, errors.New("fgdb: subtypes without a subtype field")
	}
	for _, s := range def.Subtypes {
		for _, sf := range s.Fields {
			if !seen[strings.ToLower(sf.FieldName)] {
				return nil, fmt.Errorf("fgdb: subtype %d names no column %s", s.Code, sf.FieldName)
			}
			if sf.DomainName != "" {
				domainNames[sf.DomainName] = true
			}
		}
	}
	domainUUIDs := map[string]string{}
	for n := range domainNames {
		u, err := w.domainUUID(n)
		if err != nil {
			return nil, err
		}
		domainUUIDs[n] = u
	}

	// RegisterLayerInSystemCatalog: the file number is the next catalog row.
	cat, err := w.systemTable("a00000001")
	if err != nil {
		return nil, err
	}
	base := baseName(int(cat.totalCount) + 1)
	if _, err := os.Stat(filepath.Join(w.dir, base+".gdbtable")); err == nil {
		return nil, fmt.Errorf("fgdb: %s.gdbtable already exists", base)
	}
	tw, err := createTableWriter(w.dir, base, 5, geomType, def.HasZ, def.HasM)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			tw.close()
		}
	}()
	for _, f := range fields {
		if err := tw.addField(f); err != nil {
			return nil, err
		}
	}
	tw.areaField, tw.lengthField = areaField, lengthField
	tw.indexes = append(tw.indexes, &Index{Name: "FDO_OBJECTID", Expression: oidName, Field: oidName})
	if gi != nil {
		tw.indexes = append(tw.indexes, &Index{Name: "FDO_SHAPE", Expression: shapeName, Field: shapeName})
	}
	for _, ix := range def.Indexes {
		fn := fieldNameFromExpression(ix.Expression)
		fi := tw.fieldIndex(fn)
		if ix.Name == "" || fi < 0 {
			return nil, fmt.Errorf("fgdb: index %q on %q: no such column", ix.Name, ix.Expression)
		}
		if !indexable(tw.fields[fi].Type) {
			return nil, fmt.Errorf("fgdb: index %s: %v columns cannot be indexed", ix.Name, tw.fields[fi].Type)
		}
		tw.indexes = append(tw.indexes, &Index{Name: ix.Name, Expression: ix.Expression, Field: tw.fields[fi].Name})
	}
	tw.dirtyGdbIndexes, tw.dirtyIndexes = true, true
	if err := tw.writeFieldDescriptors(); err != nil {
		return nil, err
	}
	if gi != nil {
		if err := w.addSpatialRef(gi); err != nil {
			return nil, err
		}
	}
	if _, err := w.insertMap(cat, map[string]any{"Name": def.Name, "FileFormat": 0}); err != nil {
		return nil, err
	}
	w.names[strings.ToLower(def.Name)] = base

	// The feature dataset.
	path := `\` + def.Name
	parentUUID, relType := w.rootUUID, uuidDatasetInFolder
	if def.FeatureDataset != "" {
		path = `\` + def.FeatureDataset + path
		fdUUID, err := w.findItem(def.FeatureDataset, uuidFeatureDatasetType)
		if err != nil {
			return nil, err
		}
		if fdUUID == "" {
			if fdUUID, err = w.createFeatureDataset(def.FeatureDataset, gi, def); err != nil {
				return nil, err
			}
		}
		parentUUID, relType = fdUUID, uuidDatasetInFeatureDS
	}

	// RegisterTable.
	items, err := w.systemTable("a00000004")
	if err != nil {
		return nil, err
	}
	tableUUID := newUUID()
	defXML := tableXML(def, tw, path, items.totalCount+1)
	if err := w.relate(parentUUID, tableUUID, relType); err != nil {
		return nil, err
	}
	row := map[string]any{
		"UUID": tableUUID, "Type": uuidTableType, "Name": def.Name, "PhysicalName": strings.ToUpper(def.Name),
		"Path": path, "URL": "", "Definition": defXML, "Properties": 1,
	}
	if gi != nil {
		row["Type"] = uuidFeatureClassType
		row["DatasetSubtype1"] = 1
		row["DatasetSubtype2"] = int(geomType)
		row["DatasetInfo1"] = shapeName
	}
	if _, err := w.insertMap(items, row); err != nil {
		return nil, err
	}
	// LinkDomainToTable, in column order.
	linked := map[string]bool{}
	link := func(name string) error {
		if name == "" || linked[name] {
			return nil
		}
		linked[name] = true
		return w.relate(tableUUID, domainUUIDs[name], uuidDomainInDataset)
	}
	for _, f := range fields {
		if err := link(f.Domain); err != nil {
			return nil, err
		}
	}
	for _, s := range def.Subtypes {
		for _, sf := range s.Fields {
			if err := link(sf.DomainName); err != nil {
				return nil, err
			}
		}
	}
	if err := tw.sync(); err != nil {
		return nil, err
	}
	if err := w.syncSystem(); err != nil {
		return nil, err
	}
	ok = true
	wt := &WriteTable{w: w, tw: tw, name: def.Name}
	w.tables[strings.ToLower(def.Name)] = wt
	return wt, nil
}

func cmpOr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// createFeatureDataset is CreateFeatureDataset.
func (w *Writer) createFeatureDataset(name string, gi *GeomInfo, def *TableDef) (string, error) {
	items, err := w.systemTable("a00000004")
	if err != nil {
		return "", err
	}
	x := &xmlWriter{}
	x.open("typens:DEFeatureDataset", "xmlns:xsi", "http://www.w3.org/2001/XMLSchema-instance",
		"xmlns:xs", "http://www.w3.org/2001/XMLSchema", "xmlns:typens", "http://www.esri.com/schemas/ArcGIS/10.1",
		"xsi:type", "typens:DEFeatureDataset")
	x.elem("CatalogPath", `\`+name)
	x.elem("Name", name)
	x.elem("ChildrenExpanded", "false")
	x.elem("DatasetType", "esriDTFeatureDataset")
	x.elem("DSID", strconv.FormatInt(items.totalCount+1, 10))
	x.elem("Versioned", "false")
	x.elem("CanVersion", "false")
	geomFieldXML(x, gi, def.SpatialRef)
	x.close()
	u := newUUID()
	if err := w.relate(w.rootUUID, u, uuidDatasetInFolder); err != nil {
		return "", err
	}
	_, err = w.insertMap(items, map[string]any{
		"UUID": u, "Type": uuidFeatureDatasetType, "Name": name, "PhysicalName": strings.ToUpper(name),
		"Path": `\` + name, "URL": "", "Definition": x.String(), "Properties": 1,
	})
	return u, err
}

// geomFieldXML is XMLSerializeGeomFieldBase.
func geomFieldXML(x *xmlWriter, gi *GeomInfo, sr *SpatialRef) {
	x.elemAttr("Extent", "", "xsi:nil", "true")
	unknown := gi.WKT == "" || gi.WKT[0] == '{'
	switch {
	case unknown:
		x.open("SpatialReference", "xsi:type", "typens:UnknownCoordinateSystem")
	case strings.HasPrefix(strings.ToUpper(gi.WKT), "GEOGCS"):
		x.open("SpatialReference", "xsi:type", "typens:GeographicCoordinateSystem")
		x.elem("WKT", gi.WKT)
	default:
		x.open("SpatialReference", "xsi:type", "typens:ProjectedCoordinateSystem")
		x.elem("WKT", gi.WKT)
	}
	g17 := func(v float64) string { return strconv.FormatFloat(v, 'g', 17, 64) }
	x.elem("XOrigin", g17(gi.XOrigin))
	x.elem("YOrigin", g17(gi.YOrigin))
	x.elem("XYScale", g17(gi.XYScale))
	x.elem("ZOrigin", g17(gi.ZOrigin))
	x.elem("ZScale", g17(gi.ZScale))
	x.elem("MOrigin", g17(gi.MOrigin))
	x.elem("MScale", g17(gi.MScale))
	x.elem("XYTolerance", g17(gi.XYTolerance))
	x.elem("ZTolerance", g17(gi.ZTolerance))
	x.elem("MTolerance", g17(gi.MTolerance))
	x.elem("HighPrecision", "true")
	if !unknown && sr != nil {
		if sr.WKID > 0 {
			x.elem("WKID", strconv.Itoa(sr.WKID))
			x.elem("LatestWKID", strconv.Itoa(sr.WKID))
		}
		if sr.VCSWKID > 0 {
			x.elem("VCSWKID", strconv.Itoa(sr.VCSWKID))
			x.elem("LatestVCSWKID", strconv.Itoa(sr.VCSWKID))
		}
	}
	x.close()
}

var esriFieldTypes = [...]string{
	"esriFieldTypeSmallInteger", "esriFieldTypeInteger", "esriFieldTypeSingle", "esriFieldTypeDouble",
	"esriFieldTypeString", "esriFieldTypeDate", "esriFieldTypeOID", "esriFieldTypeGeometry",
	"esriFieldTypeBlob", "esriFieldTypeRaster", "esriFieldTypeGUID", "esriFieldTypeGlobalID",
	"esriFieldTypeXML", "esriFieldTypeBigInteger", "esriFieldTypeDateOnly", "esriFieldTypeTimeOnly",
	"esriFieldTypeTimestampOffset",
}

// fieldXML is CreateXMLFieldDefinition.
func fieldXML(x *xmlWriter, f *Field, pro32 bool) {
	x.open("GPFieldInfoEx", "xsi:type", "typens:GPFieldInfoEx")
	x.elem("Name", f.Name)
	if f.Alias != "" {
		x.elem("AliasName", f.Alias)
	}
	ns := []string{"xmlns:typens", "http://www.esri.com/schemas/ArcGIS/10.3"}
	if pro32 {
		ns = nil
	}
	if f.Default != nil {
		switch f.Type {
		case FieldString:
			x.elemAttr("DefaultValueString", f.Default.(string), ns...)
		case FieldInt16:
			i, _ := toInt64(f.Default)
			x.elemAttr("DefaultValueNumeric", strconv.FormatInt(i, 10), ns...)
		case FieldInt32:
			i, _ := toInt64(f.Default)
			x.elemAttr("DefaultValue", strconv.FormatInt(i, 10), "xsi:type", "xs:int")
		case FieldFloat32, FieldFloat64:
			v, _ := toFloat64(f.Default)
			x.elemAttr("DefaultValueNumeric", strconv.FormatFloat(v, 'g', 17, 64), ns...)
		case FieldInt64:
			i, _ := toInt64(f.Default)
			x.elem("DefaultValueInteger", strconv.FormatInt(i, 10))
		case FieldDateTime, FieldDate:
			t, _ := toTime(f.Default)
			v := dateToDouble(t, true, f.HighPrecision)
			if f.Type == FieldDate {
				v = dateOnlyToDouble(t)
			}
			x.elem("DefaultValueNumeric", strconv.FormatFloat(v, 'g', 17, 64))
		case FieldTime:
			t, _ := toTime(f.Default)
			x.elem("DefaultValueNumeric", strconv.FormatFloat(math.Round(timeOfDay(t)), 'f', 0, 64))
		case FieldDateTimeWithOffset:
			t, _ := toTime(f.Default)
			_, off := t.Zone()
			x.open("DefaultValueTimestampOffset", "xsi:type", "typens:TimestampOffset")
			x.elem("Timestamp", t.Format("2006-01-02T15:04:05"))
			x.elem("HoursOffset", strconv.Itoa(off/3600))
			x.elem("MinutesOffset", strconv.Itoa(abs(off/60)%60))
			x.close()
		}
	}
	length := 0
	switch f.Type {
	case FieldString:
		length = f.Width
	case FieldDateTimeWithOffset:
		length = 10
	default:
		length = fixedSize(f.Type)
		if f.Type == FieldGUID || f.Type == FieldGlobalID {
			length = 0
		}
	}
	x.elemAttr("FieldType", esriFieldTypes[f.Type], ns...)
	if f.Nullable {
		x.elem("IsNullable", "true")
	}
	if f.Required {
		x.elem("Required", "true")
	}
	if !f.Editable {
		x.elem("Editable", "false")
	}
	if f.HighPrecision {
		x.elem("HighPrecision", "true")
	}
	x.elem("Length", strconv.Itoa(length))
	x.elem("Precision", "0")
	x.elem("Scale", "0")
	if f.Domain != "" {
		x.elem("DomainName", f.Domain)
	}
	x.close()
}

func abs(i int) int {
	if i < 0 {
		return -i
	}
	return i
}

// subtypeValueType is the xsi:type of a subtype default value.
func subtypeValueType(t FieldType) string {
	switch t {
	case FieldInt16:
		return "xs:short"
	case FieldInt32:
		return "xs:int"
	case FieldInt64:
		return "xs:long"
	case FieldFloat32:
		return "xs:float"
	case FieldFloat64:
		return "xs:double"
	case FieldDateTime, FieldDate, FieldTime, FieldDateTimeWithOffset:
		return "xs:dateTime"
	}
	return "xs:string"
}

// tableXML is RefreshXMLDefinitionInMemory, with the GlobalID and subtype
// elements ArcGIS writes.
func tableXML(def *TableDef, tw *tableWriter, path string, dsid int64) string {
	pro32 := false
	globalID := ""
	for _, f := range tw.fields {
		switch f.Type {
		case FieldInt64, FieldDate, FieldTime, FieldDateTimeWithOffset:
			pro32 = true
		case FieldGlobalID:
			if globalID == "" {
				globalID = f.Name
			}
		}
	}
	spatial := tw.geomField >= 0
	root := "typens:DETableInfo"
	if spatial {
		root = "typens:DEFeatureClassInfo"
	}
	ns := "http://www.esri.com/schemas/ArcGIS/10.3"
	if pro32 {
		ns = "http://www.esri.com/schemas/ArcGIS/10.8"
	}
	x := &xmlWriter{}
	x.open(root, "xmlns:typens", ns, "xmlns:xsi", "http://www.w3.org/2001/XMLSchema-instance",
		"xmlns:xs", "http://www.w3.org/2001/XMLSchema", "xsi:type", root)
	x.elem("CatalogPath", path)
	x.elem("Name", def.Name)
	x.elem("ChildrenExpanded", "false")
	if spatial {
		x.elem("DatasetType", "esriDTFeatureClass")
	} else {
		x.elem("DatasetType", "esriDTTable")
	}
	x.elem("DSID", strconv.FormatInt(dsid, 10))
	x.elem("Versioned", "false")
	x.elem("CanVersion", "false")
	if pro32 {
		x.elem("RequiredGeodatabaseClientVersion", "13.2")
	}
	x.elem("HasOID", "true")
	x.elem("OIDFieldName", tw.fields[tw.oidField].Name)
	x.open("GPFieldInfoExs", "xsi:type", "typens:ArrayOfGPFieldInfoEx")
	for _, f := range tw.fields {
		switch f.Type {
		case FieldObjectID:
			x.open("GPFieldInfoEx", "xsi:type", "typens:GPFieldInfoEx")
			x.elem("Name", f.Name)
			x.elem("FieldType", "esriFieldTypeOID")
			x.elem("IsNullable", "false")
			x.elem("Length", "4")
			x.elem("Precision", "0")
			x.elem("Scale", "0")
			x.elem("Required", "true")
			x.close()
		case FieldGeometry:
			x.open("GPFieldInfoEx", "xsi:type", "typens:GPFieldInfoEx")
			x.elem("Name", f.Name)
			x.elem("FieldType", "esriFieldTypeGeometry")
			x.elem("IsNullable", strconv.FormatBool(f.Nullable))
			x.elem("Length", "0")
			x.elem("Precision", "0")
			x.elem("Scale", "0")
			x.elem("Required", "true")
			x.close()
		default:
			fieldXML(x, f, pro32)
		}
	}
	x.close()
	if spatial {
		x.elem("CLSID", "{52353152-891A-11D0-BEC6-00805F7C4268}")
	} else {
		x.elem("CLSID", "{7A566981-C114-11D2-8A28-006097AFF44E}")
	}
	x.elem("EXTCLSID", "")
	x.elemAttr("RelationshipClassNames", "", "xsi:type", "typens:Names")
	x.elem("AliasName", cmpOr(def.Alias, def.Name))
	x.elem("ModelName", "")
	x.elem("HasGlobalID", strconv.FormatBool(globalID != ""))
	x.elem("GlobalIDFieldName", globalID)
	x.elem("RasterFieldName", "")
	x.open("ExtensionProperties", "xsi:type", "typens:PropertySet")
	x.elemAttr("PropertyArray", "", "xsi:type", "typens:ArrayOfPropertySetProperty")
	x.close()
	if def.SubtypeField != "" {
		x.elem("SubtypeFieldName", tw.fields[tw.fieldIndex(def.SubtypeField)].Name)
		x.elem("DefaultSubtypeCode", strconv.Itoa(def.DefaultSubtype))
		x.open("Subtypes", "xsi:type", "typens:ArrayOfSubtype")
		for _, s := range def.Subtypes {
			x.open("Subtype", "xsi:type", "typens:Subtype")
			x.elem("SubtypeName", s.Name)
			x.elem("SubtypeCode", strconv.Itoa(s.Code))
			x.open("FieldInfos", "xsi:type", "typens:ArrayOfSubtypeFieldInfo")
			for _, sf := range s.Fields {
				f := tw.fields[tw.fieldIndex(sf.FieldName)]
				x.open("SubtypeFieldInfo", "xsi:type", "typens:SubtypeFieldInfo")
				x.elem("FieldName", f.Name)
				x.elem("DomainName", sf.DomainName)
				if sf.DefaultValue != "" {
					x.elemAttr("DefaultValue", sf.DefaultValue, "xsi:type", subtypeValueType(f.Type))
				}
				x.close()
			}
			x.close()
			x.close()
		}
		x.close()
	}
	x.elem("IsTimeInUTC", "true")
	if spatial {
		x.elem("FeatureType", "esriFTSimple")
		shape := map[byte]string{
			tableGeomPoint: "esriGeometryPoint", tableGeomMultiPoint: "esriGeometryMultipoint",
			tableGeomLine: "esriGeometryPolyline", tableGeomPolygon: "esriGeometryPolygon",
		}[tw.geomType]
		x.elem("ShapeType", shape)
		x.elem("ShapeFieldName", tw.fields[tw.geomField].Name)
		x.elem("HasM", strconv.FormatBool(tw.hasM))
		x.elem("HasZ", strconv.FormatBool(tw.hasZ))
		x.elem("HasSpatialIndex", "false")
		area, length := "", ""
		if tw.areaField >= 0 {
			area = tw.fields[tw.areaField].Name
		}
		if tw.lengthField >= 0 {
			length = tw.fields[tw.lengthField].Name
		}
		x.elem("AreaFieldName", area)
		x.elem("LengthFieldName", length)
		geomFieldXML(x, tw.fields[tw.geomField].Geom, def.SpatialRef)
	}
	x.close()
	return x.String()
}

// ---------------------------------------------------------------------
// Opened tables

// WriteTable is a table opened for writing.
type WriteTable struct {
	w    *Writer
	tw   *tableWriter
	name string
	mu   sync.Mutex
}

// Table opens an existing table for writing.
func (w *Writer) Table(name string) (*WriteTable, error) {
	if w.closed {
		return nil, errors.New("fgdb: writer closed")
	}
	if t := w.tables[strings.ToLower(name)]; t != nil {
		return t, nil
	}
	base, ok := w.names[strings.ToLower(name)]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoTable, name)
	}
	if isPrivateName(name) {
		return nil, fmt.Errorf("%w: writing to system table %s", ErrUnsupported, name)
	}
	tw, err := openTableWriter(w.dir, base)
	if err != nil {
		return nil, err
	}
	// The area and length columns, from the XML definition.
	db, err := Open(w.dir)
	if err != nil {
		tw.close()
		return nil, err
	}
	rt, err := db.Table(name)
	if err != nil {
		db.Close()
		tw.close()
		return nil, err
	}
	if len(rt.Fields) == len(tw.fields) {
		tw.areaField, tw.lengthField = rt.AreaField, rt.LengthField
		for i, f := range rt.Fields {
			tw.fields[i].Domain = f.Domain
		}
	}
	db.Close()
	t := &WriteTable{w: w, tw: tw, name: name}
	w.tables[strings.ToLower(name)] = t
	return t, nil
}

// Name returns the table name.
func (t *WriteTable) Name() string { return t.name }

// Fields returns the columns, in storage order.
func (t *WriteTable) Fields() []*Field { return t.tw.fields }

// RowCount returns the number of rows.
func (t *WriteTable) RowCount() int64 { return t.tw.validCount }

// Append adds a row and returns its ObjectID. Values are given by column
// name: integers for integer columns, floats for float columns (integers
// are accepted), strings for String, XML, GUID and GlobalID columns
// ("{XXXXXXXX-XXXX-XXXX-XXXX-XXXXXXXXXXXX}"), []byte for Binary,
// time.Time for the date and time types, *Geometry for the geometry
// column, nil for NULL. Columns left out take their default value; a
// GlobalID left out or NULL gets a new UUID.
func (t *WriteTable) Append(values map[string]any) (int64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	vals, err := rowValues(t.tw, values, nil)
	if err != nil {
		return 0, err
	}
	return t.tw.insert(vals, 0)
}

// Insert adds a row with the given ObjectID, which must be free.
func (t *WriteTable) Insert(fid int64, values map[string]any) error {
	if fid < 1 {
		return errors.New("fgdb: ObjectIDs start at 1")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	vals, err := rowValues(t.tw, values, nil)
	if err != nil {
		return err
	}
	_, err = t.tw.insert(vals, fid)
	return err
}

// Update changes the given columns of a row; the others keep their
// values.
func (t *WriteTable) Update(fid int64, values map[string]any) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, err := t.tw.rowOffset(fid); err != nil {
		return err
	}
	if err := t.tw.sync(); err != nil {
		return err
	}
	rt, closeFn, err := t.w.readTable(t.tw.base)
	if err != nil {
		return err
	}
	row, err := rt.Row(fid)
	closeFn()
	if err != nil {
		return err
	}
	if row.GeomErr != nil {
		return row.GeomErr
	}
	vals, err := rowValues(t.tw, values, row.Values)
	if err != nil {
		return err
	}
	return t.tw.update(fid, vals)
}

// Delete removes a row.
func (t *WriteTable) Delete(fid int64) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.tw.remove(fid)
}

// Sync writes the row offsets, header and indexes of the table.
func (t *WriteTable) Sync() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.tw.sync()
}

// Sync writes every table to disk.
func (w *Writer) Sync() error {
	if w.closed {
		return errors.New("fgdb: writer closed")
	}
	for _, t := range w.tables {
		if err := t.Sync(); err != nil {
			return err
		}
	}
	return w.syncSystem()
}

// Close writes every table and closes the files.
func (w *Writer) Close() error {
	if w.closed {
		return nil
	}
	err := w.Sync()
	if cerr := w.closeAll(); err == nil {
		err = cerr
	}
	w.closed = true
	return err
}

func (w *Writer) closeAll() error {
	var err error
	for _, t := range w.tables {
		if cerr := t.tw.close(); err == nil {
			err = cerr
		}
	}
	for _, tw := range w.system {
		if cerr := tw.close(); err == nil {
			err = cerr
		}
	}
	return err
}

// ---------------------------------------------------------------------
// Measures

// curveArea2 is twice the signed area enclosed by a ring (LineString,
// CircularString or CompoundCurve), by Green's theorem, exact for arcs.
func curveArea2(g *Geometry) float64 {
	s := 0.0
	switch g.Type {
	case GeomLineString:
		p := g.Points
		for i := 0; i+1 < len(p); i++ {
			s += p[i].X*p[i+1].Y - p[i+1].X*p[i].Y
		}
	case GeomCircularString:
		p := g.Points
		for i := 0; i+2 < len(p); i += 2 {
			r, cx, cy, a0, _, a2, ok := getCurveParameters(p[i].X, p[i].Y, p[i+1].X, p[i+1].Y, p[i+2].X, p[i+2].Y)
			if !ok {
				s += p[i].X*p[i+2].Y - p[i+2].X*p[i].Y
				continue
			}
			s += r*r*(a2-a0) + cx*r*(math.Sin(a2)-math.Sin(a0)) - cy*r*(math.Cos(a2)-math.Cos(a0))
		}
	case GeomCompoundCurve:
		for _, c := range g.Parts {
			s += curveArea2(c)
		}
	}
	return s
}

// geomArea is get_Area: exterior rings less holes.
func geomArea(g *Geometry) float64 {
	switch g.Type {
	case GeomPolygon, GeomCurvePolygon:
		a := 0.0
		for i, r := range g.Parts {
			if i == 0 {
				a += math.Abs(curveArea2(r)) / 2
			} else {
				a -= math.Abs(curveArea2(r)) / 2
			}
		}
		return a
	case GeomMultiPolygon, GeomMultiSurface:
		a := 0.0
		for _, p := range g.Parts {
			a += geomArea(p)
		}
		return a
	}
	return 0
}

// geomLength is get_Length, with exact arc lengths.
func geomLength(g *Geometry) float64 {
	switch g.Type {
	case GeomLineString:
		l := 0.0
		for i := 0; i+1 < len(g.Points); i++ {
			dx, dy := g.Points[i+1].X-g.Points[i].X, g.Points[i+1].Y-g.Points[i].Y
			l += math.Sqrt(dx*dx + dy*dy) // as OGRSimpleCurve::get_Length
		}
		return l
	case GeomCircularString:
		l := 0.0
		p := g.Points
		for i := 0; i+2 < len(p); i += 2 {
			r, _, _, a0, _, a2, ok := getCurveParameters(p[i].X, p[i].Y, p[i+1].X, p[i+1].Y, p[i+2].X, p[i+2].Y)
			if ok {
				l += r * math.Abs(a2-a0)
			} else {
				l += math.Hypot(p[i+1].X-p[i].X, p[i+1].Y-p[i].Y) + math.Hypot(p[i+2].X-p[i+1].X, p[i+2].Y-p[i+1].Y)
			}
		}
		return l
	}
	l := 0.0
	for _, p := range g.Parts {
		l += geomLength(p)
	}
	return l
}

// ---------------------------------------------------------------------
// XML

// xmlWriter writes XML indented as CPLSerializeXMLTree does.
type xmlWriter struct {
	b     strings.Builder
	stack []string
}

func (x *xmlWriter) String() string {
	return `<?xml version="1.0" encoding="UTF-8"?>` + "\n" + x.b.String()
}

func (x *xmlWriter) indent() {
	for range x.stack {
		x.b.WriteString("  ")
	}
}

func (x *xmlWriter) start(name string, attrs []string) {
	x.indent()
	x.b.WriteString("<" + name)
	for i := 0; i+1 < len(attrs); i += 2 {
		x.b.WriteString(" " + attrs[i] + `="` + xmlEscape(attrs[i+1], true) + `"`)
	}
}

func (x *xmlWriter) open(name string, attrs ...string) {
	x.start(name, attrs)
	x.b.WriteString(">\n")
	x.stack = append(x.stack, name)
}

func (x *xmlWriter) close() {
	name := x.stack[len(x.stack)-1]
	x.stack = x.stack[:len(x.stack)-1]
	x.indent()
	x.b.WriteString("</" + name + ">\n")
}

func (x *xmlWriter) elem(name, value string) { x.elemAttr(name, value) }

func (x *xmlWriter) elemAttr(name, value string, attrs ...string) {
	x.start(name, attrs)
	if value == "" {
		x.b.WriteString(" />\n")
		return
	}
	x.b.WriteString(">" + xmlEscape(value, false) + "</" + name + ">\n")
}

func xmlEscape(s string, attr bool) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			if attr {
				b.WriteString("&quot;")
			} else {
				b.WriteRune(r)
			}
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// ---------------------------------------------------------------------
// Fixed content of the system tables (CreateGDBDBTune, CreateGDBItemTypes,
// CreateGDBItemRelationshipTypes, CreateGDBItems).

var dbTune = [][3]string{
	{"DEFAULTS", "UI_TEXT", "The default datafile configuration."},
	{"DEFAULTS", "CHARACTER_FORMAT", "UTF8"},
	{"DEFAULTS", "GEOMETRY_FORMAT", "Compressed"},
	{"DEFAULTS", "GEOMETRY_STORAGE", "InLine"},
	{"DEFAULTS", "BLOB_STORAGE", "InLine"},
	{"DEFAULTS", "MAX_FILE_SIZE", "1TB"},
	{"DEFAULTS", "RASTER_STORAGE", "InLine"},
	{"TEXT_UTF16", "UI_TEXT", "The UTF16 text format configuration."},
	{"TEXT_UTF16", "CHARACTER_FORMAT", "UTF16"},
	{"MAX_FILE_SIZE_4GB", "UI_TEXT", "The 4GB maximum datafile size configuration."},
	{"MAX_FILE_SIZE_4GB", "MAX_FILE_SIZE", "4GB"},
	{"MAX_FILE_SIZE_256TB", "UI_TEXT", "The 256TB maximum datafile size configuration."},
	{"MAX_FILE_SIZE_256TB", "MAX_FILE_SIZE", "256TB"},
	{"GEOMETRY_UNCOMPRESSED", "UI_TEXT", "The Uncompressed Geometry configuration."},
	{"GEOMETRY_UNCOMPRESSED", "GEOMETRY_FORMAT", "Uncompressed"},
	{"GEOMETRY_OUTOFLINE", "UI_TEXT", "The Outofline Geometry configuration."},
	{"GEOMETRY_OUTOFLINE", "GEOMETRY_STORAGE", "OutOfLine"},
	{"BLOB_OUTOFLINE", "UI_TEXT", "The Outofline Blob configuration."},
	{"BLOB_OUTOFLINE", "BLOB_STORAGE", "OutOfLine"},
	{"GEOMETRY_AND_BLOB_OUTOFLINE", "UI_TEXT", "The Outofline Geometry and Blob configuration."},
	{"GEOMETRY_AND_BLOB_OUTOFLINE", "GEOMETRY_STORAGE", "OutOfLine"},
	{"GEOMETRY_AND_BLOB_OUTOFLINE", "BLOB_STORAGE", "OutOfLine"},
	{"TERRAIN_DEFAULTS", "UI_TERRAIN_TEXT", "The terrains default configuration."},
	{"TERRAIN_DEFAULTS", "GEOMETRY_STORAGE", "OutOfLine"},
	{"TERRAIN_DEFAULTS", "BLOB_STORAGE", "OutOfLine"},
	{"MOSAICDATASET_DEFAULTS", "UI_MOSAIC_TEXT", "The Outofline Raster and Blob configuration."},
	{"MOSAICDATASET_DEFAULTS", "RASTER_STORAGE", "OutOfLine"},
	{"MOSAICDATASET_DEFAULTS", "BLOB_STORAGE", "OutOfLine"},
	{"MOSAICDATASET_INLINE", "UI_MOSAIC_TEXT", "The mosaic dataset inline configuration."},
	{"MOSAICDATASET_INLINE", "CHARACTER_FORMAT", "UTF8"},
	{"MOSAICDATASET_INLINE", "GEOMETRY_FORMAT", "Compressed"},
	{"MOSAICDATASET_INLINE", "GEOMETRY_STORAGE", "InLine"},
	{"MOSAICDATASET_INLINE", "BLOB_STORAGE", "InLine"},
	{"MOSAICDATASET_INLINE", "MAX_FILE_SIZE", "1TB"},
	{"MOSAICDATASET_INLINE", "RASTER_STORAGE", "InLine"},
}

const (
	typeItem     = "{8405add5-8df8-4227-8fac-3fcade073386}"
	typeResource = "{ffd09c28-fe70-4e25-907c-af8e8a5ec5f3}"
	typeDataset  = "{28da9e89-ff80-4d6d-8926-4ee2b161677d}"
	typeAbstract = "{d4912162-3413-476e-9da4-2aefbbc16939}"
	typeExtDS    = "{77292603-930f-475d-ae4f-b8970f42f394}"
	typeDomain   = "{8637f1ed-8c04-4866-a44a-1cb8288b3c63}"
)

var itemTypes = [][3]string{
	{typeItem, "{00000000-0000-0000-0000-000000000000}", "Item"},
	{uuidFolderType, typeItem, "Folder"},
	{typeResource, typeItem, "Resource"},
	{typeDataset, typeResource, "Dataset"},
	{"{fbdd7dd6-4a25-40b7-9a1a-ecc3d1172447}", typeDataset, "Tin"},
	{typeAbstract, typeDataset, "AbstractTable"},
	{"{b606a7e1-fa5b-439c-849c-6e9c2481537b}", typeDataset, "Relationship Class"},
	{uuidFeatureDatasetType, typeDataset, "Feature Dataset"},
	{"{73718a66-afb9-4b88-a551-cffa0ae12620}", typeDataset, "Geometric Network"},
	{"{767152d3-ed66-4325-8774-420d46674e07}", typeDataset, "Topology"},
	{"{e6302665-416b-44fa-be33-4e15916ba101}", typeDataset, "Survey Dataset"},
	{"{d5a40288-029e-4766-8c81-de3f61129371}", typeDataset, "Schematic Dataset"},
	{"{db1b697a-3bb6-426a-98a2-6ee7a4c6aed3}", typeDataset, "Toolbox"},
	{uuidWorkspaceType, typeDataset, "Workspace"},
	{"{dc9ef677-1aa3-45a7-8acd-303a5202d0dc}", typeDataset, "Workspace Extension"},
	{typeExtDS, typeDataset, "Extension Dataset"},
	{typeDomain, typeDataset, "Domain"},
	{"{4ed4a58e-621f-4043-95ed-850fba45fcbc}", typeDataset, "Replica"},
	{"{d98421eb-d582-4713-9484-43304d0810f6}", typeDataset, "Replica Dataset"},
	{"{dc64b6e4-dc0f-43bd-b4f5-f22385dcf055}", typeDataset, "Historical Marker"},
	{uuidTableType, typeAbstract, "Table"},
	{uuidFeatureClassType, typeAbstract, "Feature Class"},
	{"{5ed667a3-9ca9-44a2-8029-d95bf23704b9}", typeAbstract, "Raster Dataset"},
	{"{35b601f7-45ce-4aff-adb7-7702d3839b12}", typeAbstract, "Raster Catalog"},
	{"{7771fc7d-a38b-4fd3-8225-639d17e9a131}", typeExtDS, "Network Dataset"},
	{"{76357537-3364-48af-a4be-783c7c28b5cb}", typeExtDS, "Terrain"},
	{"{a3803369-5fc2-4963-bae0-13effc09dd73}", typeExtDS, "Parcel Fabric"},
	{"{a300008d-0cea-4f6a-9dfa-46af829a3df2}", typeExtDS, "Representation Class"},
	{"{787bea35-4a86-494f-bb48-500b96145b58}", typeExtDS, "Catalog Dataset"},
	{"{f8413dcb-2248-4935-bfe9-315f397e5110}", typeExtDS, "Mosaic Dataset"},
	{uuidRangeDomainType, typeDomain, "Range Domain"},
	{uuidCodedDomainType, typeDomain, "Coded Value Domain"},
}

var itemRelationshipTypes = []struct {
	uuid, orig, dest, name, fwd, back string
	containment                       int
}{
	{"{0d10b3a7-2f64-45e6-b7ac-2fc27bf2133c}", uuidFolderType, uuidFolderType, "FolderInFolder", "Parent Folder Of", "Child Folder Of", 1},
	{"{5dd0c1af-cb3d-4fea-8c51-cb3ba8d77cdb}", uuidFolderType, typeItem, "ItemInFolder", "Contains Item", "Contained In Folder", 1},
	{uuidDatasetInFeatureDS, uuidFeatureDatasetType, typeDataset, "DatasetInFeatureDataset", "Contains Dataset", "Contained In FeatureDataset", 1},
	{uuidDatasetInFolder, uuidFolderType, typeDataset, "DatasetInFolder", "Contains Dataset", "Contained in Dataset", 1},
	{uuidDomainInDataset, typeDataset, typeDomain, "DomainInDataset", "Contains Domain", "Contained in Dataset", 0},
	{"{725badab-3452-491b-a795-55f32d67229c}", typeDataset, typeDataset, "DatasetsRelatedThrough", "Origin Of", "Destination Of", 0},
	{"{d088b110-190b-4229-bdf7-89fddd14d1ea}", "{767152d3-ed66-4325-8774-420d46674e07}", uuidFeatureClassType, "FeatureClassInTopology", "Spatially Manages Feature Class", "Participates In Topology", 0},
	{"{dc739a70-9b71-41e8-868c-008cf46f16d7}", "{73718a66-afb9-4b88-a551-cffa0ae12620}", uuidFeatureClassType, "FeatureClassInGeometricNetwork", "Spatially Manages Feature Class", "Participates In Geometric Network", 0},
	{"{b32b8563-0b96-4d32-92c4-086423ae9962}", "{7771fc7d-a38b-4fd3-8225-639d17e9a131}", uuidFeatureClassType, "FeatureClassInNetworkDataset", "Spatially Manages Feature Class", "Participates In Network Dataset", 0},
	{"{908a4670-1111-48c6-8269-134fdd3fe617}", "{7771fc7d-a38b-4fd3-8225-639d17e9a131}", uuidTableType, "TableInNetworkDataset", "Manages Table", "Participates In Network Dataset", 0},
	{"{55d2f4dc-cb17-4e32-a8c7-47591e8c71de}", "{76357537-3364-48af-a4be-783c7c28b5cb}", uuidFeatureClassType, "FeatureClassInTerrain", "Spatially Manages Feature Class", "Participates In Terrain", 0},
	{"{583a5baa-3551-41ae-8aa8-1185719f3889}", "{a3803369-5fc2-4963-bae0-13effc09dd73}", uuidFeatureClassType, "FeatureClassInParcelFabric", "Spatially Manages Feature Class", "Participates In Parcel Fabric", 0},
	{"{5f9085e0-788f-4354-ae3c-34c83a7ea784}", "{a3803369-5fc2-4963-bae0-13effc09dd73}", uuidTableType, "TableInParcelFabric", "Manages Table", "Participates In Parcel Fabric", 0},
	{"{e79b44e3-f833-4b12-90a1-364ec4ddc43e}", uuidFeatureClassType, "{a300008d-0cea-4f6a-9dfa-46af829a3df2}", "RepresentationOfFeatureClass", "Feature Class Representation", "Represented Feature Class", 0},
	{"{8db31af1-df7c-4632-aa10-3cc44b0c6914}", "{4ed4a58e-621f-4043-95ed-850fba45fcbc}", "{d98421eb-d582-4713-9484-43304d0810f6}", "ReplicaDatasetInReplica", "Replicated Dataset", "Participates In Replica", 1},
	{"{d022de33-45bd-424c-88bf-5b1b6b957bd3}", "{d98421eb-d582-4713-9484-43304d0810f6}", typeDataset, "DatasetOfReplicaDataset", "Replicated Dataset", "Dataset of Replicated Dataset", 0},
}

const workspaceXML = "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n" +
	"<DEWorkspace xmlns:typens=\"http://www.esri.com/schemas/ArcGIS/10.3\" " +
	"xmlns:xsi=\"http://www.w3.org/2001/XMLSchema-instance\" " +
	"xmlns:xs=\"http://www.w3.org/2001/XMLSchema\" " +
	"xsi:type=\"typens:DEWorkspace\">\n" +
	"  <CatalogPath>\\</CatalogPath>\n" +
	"  <Name/>\n" +
	"  <ChildrenExpanded>false</ChildrenExpanded>\n" +
	"  <WorkspaceType>esriLocalDatabaseWorkspace</WorkspaceType>\n" +
	"  <WorkspaceFactoryProgID/>\n" +
	"  <ConnectionString/>\n" +
	"  <ConnectionInfo xsi:nil=\"true\"/>\n" +
	"  <Domains xsi:type=\"typens:ArrayOfDomain\"/>\n" +
	"  <MajorVersion>3</MajorVersion>\n" +
	"  <MinorVersion>0</MinorVersion>\n" +
	"  <BugfixVersion>0</BugfixVersion>\n" +
	"</DEWorkspace>"
