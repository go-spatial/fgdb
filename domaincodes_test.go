package fgdb

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// codedDomainXML writes a coded value domain definition as ArcGIS stores it
// in GDB_Items, with every code and name escaped as XML text.
func codedDomainXML(name, fieldType string, codes []CodedValue) string {
	var b strings.Builder
	b.WriteString(`<GPCodedValueDomain2 xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xmlns:xs="http://www.w3.org/2001/XMLSchema" xmlns:typens="http://www.esri.com/schemas/ArcGIS/10.1" xsi:type="typens:GPCodedValueDomain2">`)
	b.WriteString("<DomainName>" + escapeXMLText(name) + "</DomainName>")
	b.WriteString("<FieldType>" + fieldType + "</FieldType>")
	b.WriteString("<MergePolicy>esriMPTDefaultValue</MergePolicy><SplitPolicy>esriSPTDefaultValue</SplitPolicy>")
	b.WriteString("<Description>codes</Description><Owner></Owner>")
	b.WriteString(`<CodedValues xsi:type="typens:ArrayOfCodedValue">`)
	for _, c := range codes {
		b.WriteString(`<CodedValue xsi:type="typens:CodedValue"><Name>` + escapeXMLText(c.Name) + `</Name><Code xsi:type="xs:string">` + escapeXMLText(c.Code) + `</Code></CodedValue>`)
	}
	b.WriteString("</CodedValues></GPCodedValueDomain2>")
	return b.String()
}

func escapeXMLText(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

func cv(pairs ...string) []CodedValue {
	var out []CodedValue
	for i := 0; i+1 < len(pairs); i += 2 {
		out = append(out, CodedValue{Code: pairs[i], Name: pairs[i+1]})
	}
	return out
}

// TestCodedDomainCodesExact holds that a coded value domain's codes and
// names come back exactly as written, in file order, as flat code and name
// pairs, whatever characters a code holds. GDAL's ogrinfo -json (3.13 and
// earlier) writes the codes as JSON object keys through CPLJSONObject::Set,
// which treats "/" as a path separator: a domain with the code "1" and then
// "1/0" makes it delete a key inside a string value and fault, on every
// table of the geodatabase. A reader that keeps the pairs as a list cannot
// fail that way; this test keeps it a list.
func TestCodedDomainCodesExact(t *testing.T) {
	tests := []struct {
		name      string
		fieldType string
		codes     []CodedValue
	}{
		{"slash after its prefix", "esriFieldTypeInteger", cv("1", "one", "1/0", "one aught")},
		{"slash before its prefix", "esriFieldTypeInteger", cv("1/0", "one aught", "1", "one")},
		{"slash chain", "esriFieldTypeString", cv("a", "A", "a/b", "AB", "a/b/c", "ABC", "/", "slash", "a/", "trailing", "/a", "leading", "a//b", "double")},
		{"dots and brackets", "esriFieldTypeString", cv("a.b", "dot", "a", "plain", "a[0]", "index", "[", "open", "]", "close", "a.b[1].c", "path", ".", "dot alone")},
		{"spaces", "esriFieldTypeString", cv("a b", "inner", " a", "leading", "a ", "trailing", "a  b", "two")},
		{"non-ASCII", "esriFieldTypeString", cv("é", "e acute", "Ω/1", "omega slash", "日本", "japan", "ß", "sharp s", " x", "nbsp", "😀", "emoji")},
		{"duplicate-looking", "esriFieldTypeString", cv("1", "one", "01", "zero one", "1.0", "one point oh", "+1", "plus one", "1e0", "exp", "1 ", "one space", "１", "fullwidth one")},
		{"same code twice", "esriFieldTypeString", cv("1", "first", "1", "second")},
		{"markup characters", "esriFieldTypeString", cv("<a>", "tag", "a&b", "amp", `"q"`, "quote", "'", "apos", "a/b&c<d>", "all")},
		{"names with separators", "esriFieldTypeSmallInteger", cv("1", "a/b", "2", "a.b", "3", "a[0]", "4", "x/y/z")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := parseDomain(codedDomainXML("D", tc.fieldType, tc.codes))
			if d == nil {
				t.Fatal("domain not parsed")
			}
			if d.Type != DomainCoded || d.Name != "D" || d.FieldType != tc.fieldType {
				t.Fatalf("domain %q type %v field type %q", d.Name, d.Type, d.FieldType)
			}
			if !reflect.DeepEqual(d.Coded, tc.codes) {
				t.Fatalf("codes\n got %q\nwant %q", d.Coded, tc.codes)
			}
		})
	}
}

// TestCodedDomainCodeEncodings holds that a code written with a character
// reference or in a CDATA section reads as the text it stands for.
func TestCodedDomainCodeEncodings(t *testing.T) {
	def := `<GPCodedValueDomain2><DomainName>D</DomainName><FieldType>esriFieldTypeString</FieldType><CodedValues>` +
		`<CodedValue><Name>one</Name><Code>1</Code></CodedValue>` +
		`<CodedValue><Name>slash by reference</Name><Code>1&#47;0</Code></CodedValue>` +
		`<CodedValue><Name>hex reference</Name><Code>1&#x2F;1</Code></CodedValue>` +
		`<CodedValue><Name>cdata</Name><Code><![CDATA[1/2 <&>]]></Code></CodedValue>` +
		`<CodedValue><Name>e acute by reference</Name><Code>&#233;</Code></CodedValue>` +
		`</CodedValues></GPCodedValueDomain2>`
	want := cv("1", "one", "1/0", "slash by reference", "1/1", "hex reference", "1/2 <&>", "cdata", "é", "e acute by reference")
	d := parseDomain(def)
	if d == nil {
		t.Fatal("domain not parsed")
	}
	if !reflect.DeepEqual(d.Coded, want) {
		t.Fatalf("codes\n got %q\nwant %q", d.Coded, want)
	}
}

// TestCodedDomainCodesFromGDAL reads back, through Open and Domains, a
// geodatabase GDAL writes with such domains: an integer field whose domain
// has "1" then "1/0", and a text field whose domain has codes with "/",
// ".", "[", spaces and non-ASCII characters. GDAL writes these
// geodatabases without trouble; it is its ogrinfo -json that faults
// reading the first one back. It needs sqlite3 and GDAL's ogr2ogr on PATH,
// and is skipped without them.
func TestCodedDomainCodesFromGDAL(t *testing.T) {
	for _, p := range []string{"sqlite3", "ogr2ogr"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skipf("%s not on PATH", p)
		}
	}
	slash := cv("1", "one", "1/0", "one aught")
	text := cv("a/b", "slash", "a", "plain", "a.b", "dot", "a[0]", "bracket", "a b", "space", "é/1", "e acute slash", "日本", "japan")
	dir := t.TempDir()
	csvPath := filepath.Join(dir, "t.csv")
	if err := os.WriteFile(csvPath, []byte("size,kind\n1,a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gpkg := filepath.Join(dir, "t.gpkg")
	run := func(name string, stdin string, args ...string) {
		t.Helper()
		cmd := exec.Command(name, args...)
		if stdin != "" {
			cmd.Stdin = strings.NewReader(stdin)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", name, err, out)
		}
	}
	run("ogr2ogr", "", "-f", "GPKG", gpkg, csvPath, "-nln", "wire", "-oo", "AUTODETECT_TYPE=YES")
	var sql strings.Builder
	sql.WriteString(`CREATE TABLE IF NOT EXISTS gpkg_data_columns (table_name TEXT NOT NULL, column_name TEXT NOT NULL,
  name TEXT, title TEXT, description TEXT, mime_type TEXT, constraint_name TEXT, CONSTRAINT pk_gdc PRIMARY KEY (table_name, column_name));
CREATE TABLE IF NOT EXISTS gpkg_data_column_constraints (constraint_name TEXT NOT NULL, constraint_type TEXT NOT NULL,
  value TEXT, min NUMERIC, min_is_inclusive BOOLEAN, max NUMERIC, max_is_inclusive BOOLEAN, description TEXT,
  CONSTRAINT gdcc_ntv UNIQUE (constraint_name, constraint_type, value));
INSERT INTO gpkg_data_columns (table_name, column_name, constraint_name) VALUES ('wire', 'size', 'SlashCodes'), ('wire', 'kind', 'TextCodes');
`)
	for _, d := range []struct {
		name  string
		codes []CodedValue
	}{{"SlashCodes", slash}, {"TextCodes", text}} {
		for _, c := range d.codes {
			sql.WriteString("INSERT INTO gpkg_data_column_constraints (constraint_name, constraint_type, value, description) VALUES ('" +
				d.name + "', 'enum', '" + c.Code + "', '" + c.Name + "');\n")
		}
	}
	run("sqlite3", sql.String(), gpkg)
	gdb := filepath.Join(dir, "t.gdb")
	run("ogr2ogr", "", "-f", "OpenFileGDB", gdb, gpkg, "wire")

	db, err := Open(gdb)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tbl, err := db.Table("wire")
	if err != nil {
		t.Fatal(err)
	}
	for field, want := range map[string]struct {
		domain string
		codes  []CodedValue
	}{"size": {"SlashCodes", slash}, "kind": {"TextCodes", text}} {
		i := tbl.FieldIndex(field)
		if i < 0 {
			t.Fatalf("no field %s", field)
		}
		if got := tbl.Fields[i].Domain; got != want.domain {
			t.Fatalf("%s: domain %q, want %q", field, got, want.domain)
		}
		d := db.Domain(want.domain)
		if d == nil || d.Type != DomainCoded {
			t.Fatalf("domain %s not read as coded: %+v", want.domain, d)
		}
		// GDAL writes the codes in its own order; compare as a set of pairs, then the count.
		got := map[CodedValue]int{}
		for _, c := range d.Coded {
			got[c]++
		}
		for _, c := range want.codes {
			if got[c] != 1 {
				t.Errorf("%s: code %q name %q read %d times; read %q", want.domain, c.Code, c.Name, got[c], d.Coded)
			}
		}
		if len(d.Coded) != len(want.codes) {
			t.Errorf("%s: %d codes, want %d", want.domain, len(d.Coded), len(want.codes))
		}
	}
}
