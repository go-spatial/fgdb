# Test data

## Fixtures

`filegdb/` and `openfilegdb/` are copied unchanged from the GDAL autotest
suite, `autotest/ogr/data/filegdb/` and `autotest/ogr/data/openfilegdb/` of
the GDAL source tree (version 3.14.0dev). They are file geodatabases (as
directories or zip archives) and the reference CSV files GDAL's own tests
compare against. One file of `filegdb/` is left out:
`test_filegdb_field_types.xml`, used only by GDAL's writing tests.

GDAL, its autotest suite and its test data are distributed under the MIT
licence (see `LICENSE.TXT` of the GDAL source tree, "GDAL/OGR General"):

    Permission is hereby granted, free of charge, to any person obtaining a
    copy of this software and associated documentation files (the "Software"),
    to deal in the Software without restriction, including without limitation
    the rights to use, copy, modify, merge, publish, distribute, sublicense,
    and/or sell copies of the Software, and to permit persons to whom the
    Software is furnished to do so, subject to the following conditions:

    The above copyright notice and this permission notice shall be included
    in all copies or substantial portions of the Software.

    THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS
    OR IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
    FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL
    THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
    LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING
    FROM, OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER
    DEALINGS IN THE SOFTWARE.

Zip fixtures are read in the tests through `archive/zip` (by `Open`, or
unpacked into a `testing/fstest.MapFS` when a test alters files).

`writer/sample.gdb` is written by this package (`TestWriteGolden` in
`write_test.go`, with reproducible UUIDs) from synthetic data; the test
checks the writer still writes it byte for byte. Rewrite it with
`FGDB_WRITER_UPDATE_GOLDEN=1 go test -run TestWriteGolden`, then its golden
file with `go run ./internal/goldengen -fixture writer/sample.gdb`.

## Golden files

`golden/` holds what GDAL reports for every fixture: tables, fields,
domains, relationships, and every row with its geometry. They are written
by `go generate` (`internal/goldengen`), which runs GDAL's `ogrinfo` and
`ogr2ogr`; the tests read the JSON and do not need GDAL. Each file records
the GDAL version that produced it.

## Fuzzing

`FuzzTableOpen` and `FuzzRowDecode` (`fuzz_test.go`) are seeded in code
from the fixtures above. Inputs that fail under `go test -fuzz` are saved
by Go in `fuzz/<target>/` here and then run by every `go test`.
