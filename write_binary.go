// Low level encoding helpers for the writer.
//
// Ported from GDAL ogr/ogrsf_frmts/openfilegdb/filegdbtable_priv.h
// (WriteUInt8 to WriteUInt64, WriteVarUInt, WriteVarInt, WriteUTF16String).
// Original author: Even Rouault.
// Copyright (c) 2022, Even Rouault <even dot rouault at spatialys.com>
// Licensed under the MIT licence; see LICENSE.

package fgdb

import (
	"math"
	"unicode/utf16"
)

func appendU16(b []byte, v uint16) []byte  { return le.AppendUint16(b, v) }
func appendU32(b []byte, v uint32) []byte  { return le.AppendUint32(b, v) }
func appendU64(b []byte, v uint64) []byte  { return le.AppendUint64(b, v) }
func appendF32(b []byte, v float32) []byte { return le.AppendUint32(b, math.Float32bits(v)) }
func appendF64(b []byte, v float64) []byte { return le.AppendUint64(b, math.Float64bits(v)) }

func putU32(b []byte, v uint32)  { le.PutUint32(b, v) }
func putF64(b []byte, v float64) { le.PutUint64(b, math.Float64bits(v)) }

// appendVarUint is WriteVarUInt: 7 bits per byte, low groups first.
func appendVarUint(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(0x80|v&0x7f))
		v >>= 7
	}
	return append(b, byte(v))
}

// appendVarInt is WriteVarInt: the first byte holds the sign in bit 6 and
// six bits of the magnitude, the next ones seven bits each.
func appendVarInt(b []byte, v int64) []byte {
	var u uint64
	sign := byte(0)
	if v < 0 {
		sign = 0x40
		if v == math.MinInt64 {
			u = 1 << 63
		} else {
			u = uint64(-v)
		}
	} else {
		u = uint64(v)
	}
	if u < 0x40 {
		return append(b, sign|byte(u))
	}
	b = append(b, 0x80|sign|byte(u&0x3f))
	return appendVarUint(b, u>>6)
}

// Length prefixes of UTF-16 strings (UTF16StringFormat).
const (
	utf16BytesOnU16     = iota // NUMBER_OF_BYTES_ON_UINT16
	utf16BytesOnVarUint        // NUMBER_OF_BYTES_ON_VARUINT
	utf16CharsOnU8             // NUMBER_OF_CHARS_ON_UINT8
	utf16CharsOnU32            // NUMBER_OF_CHARS_ON_UINT32
)

// appendUTF16 is WriteUTF16String: a length in the given format, then the
// UTF-16LE code units. Strings too long for a one or two byte length are
// truncated, as GDAL does.
func appendUTF16(b []byte, s string, format int) []byte {
	u := utf16.Encode([]rune(s))
	switch format {
	case utf16BytesOnU16:
		if len(u) > 65534/2 {
			u = u[:65534/2]
		}
		b = appendU16(b, uint16(2*len(u)))
	case utf16BytesOnVarUint:
		b = appendVarUint(b, uint64(2*len(u)))
	case utf16CharsOnU8:
		if len(u) > 255 {
			u = u[:255]
		}
		b = append(b, byte(len(u)))
	case utf16CharsOnU32:
		b = appendU32(b, uint32(len(u)))
	}
	for _, c := range u {
		b = appendU16(b, c)
	}
	return b
}
