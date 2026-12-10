# Writing file geodatabases

Design note for the write side of this package. It is the mirror of the
reader, ported from the write support GDAL's OpenFileGDB driver has had
since GDAL 3.6 (Even Rouault, 2022):
`ogr/ogrsf_frmts/openfilegdb/filegdbtable_write.cpp`,
`filegdbtable_write_fields.cpp`, `filegdbtable_freelist.cpp`,
`filegdbindex_write.cpp`, `ogropenfilegdblayer_write.cpp` and
`ogropenfilegdbdatasource_write.cpp`, with `filegdb_fielddomain.h`
(`BuildXMLFieldDomainDef`) and `filegdb_coordprec_write.h`. Where GDAL is
silent (subtypes, GlobalID and GUID indexes) the format is taken from
geodatabases ArcGIS wrote, and the place is marked in the code.

## What the format needs written

A geodatabase is a directory. Every table is a set of files named after
its row number in the system catalog, `a%08x` (`a00000009` for row 9).

### `.gdbtable`: header, field descriptions, rows

- **Header**, 40 bytes: version (3 for 32 bit ObjectIDs, the only one
  written here), number of valid rows, largest row or field description
  size, then 5, 0, 0, the file size (u64) and the offset of the field
  descriptions (u64). GDAL writes its name after the header in a "ghost"
  area that no reader looks at; ours writes `go-spatial/fgdb` the same way.
- **Field descriptions**: length, version 4, layer flags (geometry type in
  the low byte, UTF-8 strings bit 8, high precision bit 9, M bit 30, Z bit
  31), field count, then per field: name and alias (UTF-16, length on one
  byte), type, a type specific block (width or size, the nullable,
  required and editable flags, the default value), and for the geometry
  column the spatial reference WKT, origins, scales and tolerances, the
  extent (X, Y, and Z and M when the layer has them) and the spatial index
  grid sizes. The section ends with `DE AD BE EF`, as the FileGDB SDK does.
  The writer keeps the offsets of the extent and the grid sizes, so they
  are updated in place without rewriting the section, which for a table
  ArcGIS wrote stays byte for byte as it was.
- **Rows**: a u32 length, then the null bitmap (one bit per nullable
  column, 1 = NULL), then the non-null values in column order: fixed size
  numbers and dates little endian, strings, XML, binaries and geometries
  as a varuint length and the bytes, GUIDs as 16 bytes in Microsoft order.
  The ObjectID is not stored: it is the row's position in the `.gdbtablx`.
- **Deleted rows**: the length is negated and the bytes zeroed; the
  `.gdbtablx` entry becomes 0 and the area goes to the free list.
- **Geometries** (the "extended shape buffer"): shape type as varuint
  (with the curve, M and Z flags for general shapes), point count, part
  count, curve count, the envelope as quantized varuints, part sizes, then
  X/Y, Z and M as delta encoded signed varints on the column's grid
  (`(x - origin) * scale`, rounded), and the curve descriptions. Polygons
  are written with the exterior ring clockwise and the holes counter
  clockwise, whatever the input orientation.

### `.gdbtablx`: row offsets

16 byte header (version 3, number of 1024 row blocks present, number of
rows, offset size: 4, 5 or 6 bytes), then one offset per row, in blocks of
1024. A table whose ObjectIDs leave whole blocks empty is sparse: the
trailer then holds a bitmap of the blocks present. The trailer (bitmap
word count, total and present block counts, leading non zero words) is
rewritten at every sync.

### Free space: `.freelist`

Holes left by deleted and moved rows, in 4096 byte pages grouped by size
class (a Fibonacci series of sizes), with a 344 byte trailer naming the
last page of each class. A new or grown row takes the smallest hole that
fits before the file is extended. The free list is removed once empty.
Tables ArcGIS wrote often have one (even empty ones); it is read and
updated, not rebuilt.

### Indexes: `.gdbindexes`, `.atx`, `.spx`

- `.gdbindexes` lists the indexes: name, expression (a field name, or
  `LOWER(field)`), and a kind marker (OBJECTID, geometry, attribute).
- `.atx` is a B-tree of 4096 byte pages (depth 1 to 4) of (value,
  ObjectID) pairs sorted by value then ObjectID, with a 22 byte trailer
  (value size, a type marker, depth, value count). Values are the stored
  numbers, dates as the stored double, strings as UTF-16 padded with
  spaces to the longest value (at most 80 code units), GUIDs and GlobalIDs
  as their 38 character `{...}` form in upper case ASCII.
- `.spx` is the same B-tree of (grid cell, ObjectID) pairs. A cell is
  `level << 62 | x << 31 | y` on the grid of the last grid size; lines are
  rasterized cell by cell, polygons filled. The grid size is chosen from
  the data when the table has one grid level (GDAL's
  `ComputeOptimalSpatialIndexGridResolution`) and written back to the
  field description.

Indexes are rebuilt from the rows at sync, as GDAL does
(`RefreshIndices`): one scan of the table collects the values of every
index. GDAL rebuilds Int16, Int32, Float32, Float64, String and DateTime
indexes only and deletes the others, so after GDAL appends to an asset
package the GlobalID indexes are gone. Here every type an index can hold
is rebuilt (GUID, GlobalID, Int64, Date, Time and DateTimeWithOffset
too). An index on a type no index can hold (Binary, XML, Geometry other
than the shape) is left as it was.

### The system catalog and its tables

A new geodatabase gets the files GDAL writes (`Create`): `gdb` and
`timestamps`, and the system tables

| file | table | what goes in |
|---|---|---|
| a00000001 | GDB_SystemCatalog | one row per table: name, file format |
| a00000002 | GDB_DBTune | configuration keywords (fixed rows) |
| a00000003 | GDB_SpatialRefs | one row per distinct spatial reference and grid |
| a00000004 | GDB_Items | root folder, workspace, then one row per table, feature class, feature dataset and domain, with its XML definition |
| a00000005 | GDB_ItemTypes | fixed rows |
| a00000006 | GDB_ItemRelationships | dataset in folder, dataset in feature dataset, domain in dataset |
| a00000007 | GDB_ItemRelationshipTypes | fixed rows |

A table's number is its row in `GDB_SystemCatalog`. Its `GDB_Items` row
carries the XML definition (`DETableInfo` or `DEFeatureClassInfo`: fields
as `GPFieldInfoEx` with domain names and defaults, the ObjectID and shape
field names, geometry type, Z and M, the spatial reference with its
grid, the area and length fields, subtypes) that ArcGIS and the reader use
over the `.gdbtable` header. A domain is a `GDB_Items` row
(`GPCodedValueDomain2` or `GPRangeDomain2`) linked to every table using it
by a `DomainInDataset` row of `GDB_ItemRelationships`.

`.horizon` files (the coordinate horizon of a spatial reference, which
ArcGIS writes beside feature classes) are not written, as GDAL does not
write them; appending never changes them.

### ObjectID and GlobalID rules

- ObjectIDs are assigned in sequence after the largest one in the table
  (`MaxFID() + 1`); a caller may ask for a given ObjectID that is free.
  32 bit ObjectIDs only (version 3 tables), as GDAL.
- A GlobalID column gets a new random (version 4) UUID when the value is
  NULL. A value given is kept (GDAL replaces it by default, see
  `OPENFILEGDB_REGENERATE_GLOBALID`): loading an asset package needs the
  GlobalIDs the associations and controllers refer to. Values are written
  in upper case `{XXXXXXXX-XXXX-XXXX-XXXX-XXXXXXXXXXXX}` form.
- Columns named by `AreaFieldName` and `LengthFieldName` are computed
  from the geometry, as GDAL does.
- A missing value takes the column's default; a NULL in a non-nullable
  column without default is an error.

### Timestamps and extent

The `timestamps` file is written once at creation (400 bytes of `FF`, as
the FileGDB SDK and GDAL do) and not touched on update, as GDAL. The
extent in the shape column's description grows with every row written
(X, Y and Z; M is left as it is, as GDAL), and is not shrunk by deletes
(ArcGIS recalculates it on demand).

## API

```go
// A new geodatabase.
w, err := fgdb.Create("out.gdb")

err = w.AddDomain(&fgdb.Domain{Name: "Status", Type: fgdb.DomainCoded,
	FieldType: "esriFieldTypeSmallInteger",
	Coded: []fgdb.CodedValue{{Code: "1", Name: "Open"}, {Code: "2", Name: "Closed"}}})

t, err := w.CreateTable(&fgdb.TableDef{
	Name:           "poles",
	FeatureDataset: "network", // optional, created on first use
	GeometryType:   fgdb.GeomPoint, HasZ: true, HasM: true,
	SpatialRef:     &fgdb.SpatialRef{WKT: esriWKT, WKID: 2227}, // grid defaults as GDAL's
	Fields: []fgdb.FieldDef{
		{Name: "GLOBALID", Type: fgdb.FieldGlobalID},
		{Name: "KIND", Type: fgdb.FieldInt32, NotNull: true, Default: 1},
		{Name: "STATUS", Type: fgdb.FieldInt16, Domain: "Status", Default: 1},
		{Name: "NAME", Type: fgdb.FieldString, Width: 64},
	},
	SubtypeField: "KIND", DefaultSubtype: 1, Subtypes: []fgdb.Subtype{...},
	Indexes: []fgdb.IndexDef{{Name: "IX_NAME", Expression: "LOWER(NAME)"}},
})

// Values by column name; the shape is a *Geometry, nil is NULL, a column
// left out takes its default, a GlobalID left out gets a new UUID.
fid, err := t.Append(map[string]any{"STATUS": 2, "SHAPE": g})
err = t.Insert(1000, values) // a given, free ObjectID
err = t.Update(fid, map[string]any{"NAME": "P-17"}) // other columns kept
err = t.Delete(fid)

err = w.Close() // syncs every table: header, extent, .gdbtablx, indexes

// An existing geodatabase, ArcGIS's or ours.
w, err = fgdb.OpenForUpdate("package.gdb")
t, err = w.Table("ElectricDevice")
```

The ObjectID column (OBJECTID unless `OIDName` says otherwise) comes first
and the geometry column (SHAPE unless `ShapeName`) second, as ArcGIS orders
them (GDAL puts the geometry first). `ShapeAreaLength` adds Shape_Length,
and Shape_Area for polygons, computed from each row's geometry.
`Domain` and `Subtype` are the reader's types. Read the result with `Open`
after `Sync` or `Close`.

A table opened from an existing geodatabase keeps its schema, XML
definition and field descriptions as they are: writing changes rows,
counts, extent, grid size (when the table had none yet), indexes and the
free list only. System tables (GDB_*) cannot be opened with `Table`;
`AddDomain` and `CreateTable` write to them.

The writer is not safe for concurrent use. A geodatabase must not be
opened for update by two writers, nor written while ArcGIS has it open.

## Out of scope at first

- Rasters and raster columns, mosaic datasets, terrains, topologies,
  geometric networks, parcel fabrics.
- Tables in the Compressed Data Format (`.cdf`): opening one for update
  is an error.
- 64 bit ObjectID tables (version 4), which ArcGIS Pro 3.2 can write:
  read only.
- Multipatch geometries (the reader reads them).
- Editing Utility Network system tables beyond appending rows (rules,
  controllers, associations): no network topology, dirty areas, or
  subnetwork maintenance, which only ArcGIS does.
- Schema changes on existing tables (adding, altering or deleting
  fields), relationship classes, and transactions. GDAL has them; they
  can follow.
- Repacking (compacting) a table.

## Tests

`go test ./...` (`write_test.go`):

- `TestWriteRoundTrip`: a geodatabase with a table of every field type
  (defaults, NULLs, deletes, an update in place and one that moves the row,
  a row reusing freed space), point, multipoint, polyline (with arcs) and
  polygon (holes, multipolygons, curve polygons, rings in the wrong
  orientation) feature classes with Z and M, a feature dataset, coded and
  range domains (integer, string, double, date) and subtypes, read back by
  the reader value by value.
- `TestWriteCopiesFixtures`: every table of the read fixtures (179
  tables, 31,939 rows, from GDAL's test suite, ArcGIS and GDAL written) is
  copied through the writer with its schema, grid and ObjectIDs and read
  back: every value equal, 30,384 of 30,398 geometries identical in WKB.
  The 14 others hold Bezier curves or elliptic arcs (which the reader
  strokes and the writer then snaps to the grid), full circles (written
  back as two arcs), or rings stored in an unusual winding order (written
  back in the standard one); their extents agree within the grid.
- `TestWriteIndexesMatchScan`: every attribute index lookup (all operators,
  every indexed type: Int16, Int32, Int64, Double, String with and without
  LOWER, DateTime, GUID, GlobalID) agrees with a scan, and spatial queries
  through every `.spx` find every row whose geometry meets the box.
- `TestWriteGDAL` (when `ogrinfo` is installed): GDAL lists every row
  without error or warning, uses our attribute indexes for `-where` and
  gives the same counts for `-where` and `-spat` with and without the
  indexes.
- `TestWriteGolden`: a smaller sample written with reproducible UUIDs is
  byte for byte `testdata/writer/sample.gdb`, and `TestGolden` compares
  the reader with what GDAL reported for that fixture
  (`testdata/golden/writer__sample.gdb.json`).
- `FuzzEncodeRow`: fuzzed values of every type, and point and line
  geometries with Z and M, encode and decode to the same.

Checked by hand against GDAL 3.13.3: `ogr2ogr -f OpenFileGDB` of our
sample (with `TARGET_ARCGIS_VERSION=ARCGIS_PRO_3_2_OR_LATER` and
`CREATE_SHAPE_AREA_AND_LENGTH_FIELDS=YES`) and our sample give the same
`ogrinfo -al` output except for GlobalIDs (new ones), extents and
Shape_Length (computed from the quantized geometry GDAL reads back), our
layer alias, and an Int16 default GDAL drops. `ogrinfo -json -so` reads
the domains.

Like GDAL's, the spatial index covers the cells a geometry touches, not
its bounding box: the reader's `Query`, which promises a bounding box
test, misses a multipoint or multipolygon whose box meets the query box
in a gap between its parts when it goes through such an index. That holds
for any GDAL written geodatabase and is a reader question;
`TestSpatialRandomBoxes` leaves the writer's fixture out for it.

## Acceptance in ArcGIS (Windows)

See the checklist at the end of this note, filled in once steps 2 and 3
hold.
