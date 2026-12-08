package fgdb

import (
	"encoding/binary"
	"testing"
	"unicode/utf16"
)

// fieldDescName appends a length-prefixed UTF-16LE string.
func fieldDescName(b []byte, s string) []byte {
	u := utf16.Encode([]rune(s))
	b = append(b, byte(len(u)))
	for _, c := range u {
		b = binary.LittleEndian.AppendUint16(b, c)
	}
	return b
}

// TestParseFieldsDefaultOnNonEditableField covers a field description in
// which a field that is not editable carries a default value. Utility
// Network controlled feature classes write such fields (system-maintained
// integer fields with a default). GDAL up to 3.13 skipped the default
// bytes only for editable fields, lost its place in the field description,
// read the next byte as an out of range field type and failed the table
// ("Error occurred in filegdbtable.cpp at line 1073"), so these feature
// classes read as empty. The default must be skipped whatever the flags.
func TestParseFieldsDefaultOnNonEditableField(t *testing.T) {
	var b []byte
	// OBJECTID: object id, flags required.
	b = fieldDescName(b, "OBJECTID")
	b = fieldDescName(b, "")
	b = append(b, byte(FieldObjectID), 4, maskRequired)
	// STATUS: int16, nullable but not editable, with a 2 byte default of 7.
	b = fieldDescName(b, "STATUS")
	b = fieldDescName(b, "")
	b = append(b, byte(FieldInt16), 2, maskNullable, 2)
	b = binary.LittleEndian.AppendUint16(b, 7)
	// LABEL: string of width 32, editable and nullable, with a UTF-8 default.
	b = fieldDescName(b, "LABEL")
	b = fieldDescName(b, "")
	b = append(b, byte(FieldString))
	b = binary.LittleEndian.AppendUint32(b, 32)
	b = append(b, maskNullable|maskEditable, 2, 'a', 'b')
	// CODE: int32, required, not editable, with a 4 byte default of 3.
	b = fieldDescName(b, "CODE")
	b = fieldDescName(b, "")
	b = append(b, byte(FieldInt32), 4, maskRequired, 4)
	b = binary.LittleEndian.AppendUint32(b, 3)
	// TAIL: a plain field after the non-editable defaults.
	b = fieldDescName(b, "TAIL")
	b = fieldDescName(b, "")
	b = append(b, byte(FieldFloat64), 8, maskNullable|maskEditable, 0)

	tf := &tableFile{oidField: -1, geomField: -1, stringsUTF8: true}
	if err := tf.parseFields(b, 5); err != nil {
		t.Fatalf("parseFields: %v", err)
	}
	want := []struct {
		name     string
		typ      FieldType
		editable bool
		def      any
	}{
		{"OBJECTID", FieldObjectID, false, nil},
		{"STATUS", FieldInt16, false, int16(7)},
		{"LABEL", FieldString, true, "ab"},
		{"CODE", FieldInt32, false, int32(3)},
		{"TAIL", FieldFloat64, true, nil},
	}
	if len(tf.fields) != len(want) {
		t.Fatalf("got %d fields, want %d", len(tf.fields), len(want))
	}
	for i, w := range want {
		f := tf.fields[i]
		if f.Name != w.name || f.Type != w.typ || f.Editable != w.editable || f.Default != w.def {
			t.Errorf("field %d: got %s type %d editable %v default %v, want %s type %d editable %v default %v",
				i, f.Name, f.Type, f.Editable, f.Default, w.name, w.typ, w.editable, w.def)
		}
	}
	if tf.oidField != 0 {
		t.Errorf("oidField %d, want 0", tf.oidField)
	}
	if tf.nullableCount != 3 {
		t.Errorf("nullableCount %d, want 3", tf.nullableCount)
	}
}
