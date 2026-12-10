// The .freelist file: free areas of a .gdbtable left by deleted and moved
// rows, reused by new rows.
//
// Ported from GDAL ogr/ogrsf_frmts/openfilegdb/filegdbtable_freelist.cpp
// (FindFreelistRangeSlot, AddEntryToFreelist,
// GetOffsetOfFreeAreaFromFreeList, DeleteFreeList).
// Original author: Even Rouault.
// Copyright (c) 2022, Even Rouault <even dot rouault at spatialys.com>
// Licensed under the MIT licence; see LICENSE.

package fgdb

import (
	"os"
)

const (
	freelistMinSize       = 8
	freelistTrailerSize   = 344
	freelistTrailerEntry  = 8
	freelistPageSize      = 4096
	freelistPageHeader    = 8
	freelistNone          = ^uint32(0)
	freelistTrailerSlots  = freelistTrailerSize / freelistTrailerEntry
	freelistMaxHoleSlotNo = 43
)

// freelistHoleSizes is the Fibonacci series of free area size classes.
var freelistHoleSizes = [freelistMaxHoleSlotNo]uint32{
	0, 8, 16, 24, 40, 64,
	104, 168, 272, 440, 712, 1152,
	1864, 3016, 4880, 7896, 12776, 20672,
	33448, 54120, 87568, 141688, 229256, 370944,
	600200, 971144, 1571344, 2542488, 4113832, 6656320,
	10770152, 17426472, 28196624, 45623096, 73819720, 119442816,
	193262536, 312705352, 505967888, 818673240, 1324641128, 2143314368,
	3467955496,
}

// freelistSlot is FindFreelistRangeSlot: the size class of a free area.
func freelistSlot(size uint32) (idx int, this, next uint32) {
	for i := 0; i < len(freelistHoleSizes)-1; i++ {
		if size < freelistHoleSizes[i+1] {
			return i, freelistHoleSizes[i], freelistHoleSizes[i+1]
		}
	}
	return -1, 0, 0
}

func (w *tableWriter) putOffset(b []byte, off uint64) {
	var t [8]byte
	le.PutUint64(t[:], off)
	copy(b, t[:w.offsetSize])
}

func (w *tableWriter) getOffset(b []byte) uint64 {
	var t [8]byte
	copy(t[:w.offsetSize], b)
	return le.Uint64(t[:])
}

// addFreeEntry is AddEntryToFreelist.
func (w *tableWriter) addFreeEntry(off uint64, size uint32) error {
	if size < freelistMinSize {
		return nil
	}
	name := w.path(".freelist")
	fp, err := os.OpenFile(name, os.O_RDWR, 0)
	if os.IsNotExist(err) {
		// An empty .freelist: the trailer alone.
		fp, err = os.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		tr := make([]byte, 0, freelistTrailerSize)
		tr = appendU32(tr, 1)
		tr = appendU32(tr, freelistNone)
		for i := 0; i < freelistTrailerSlots-1; i++ {
			tr = appendU32(tr, freelistNone)
			tr = appendU32(tr, 0)
		}
		if _, err := fp.WriteAt(tr, 0); err != nil {
			fp.Close()
			return err
		}
	} else if err != nil {
		return err
	}
	defer fp.Close()
	w.hasFreeList = true

	st, err := fp.Stat()
	if err != nil {
		return err
	}
	fileSize := st.Size()
	if fileSize%freelistPageSize != freelistTrailerSize {
		return nil
	}
	tr := make([]byte, freelistTrailerSize)
	if _, err := fp.ReadAt(tr, fileSize-freelistTrailerSize); err != nil {
		return err
	}
	slot, _, _ := freelistSlot(size)
	if slot < 0 {
		return nil
	}
	pageIdx := u32(tr[freelistTrailerEntry*slot:])
	var pageCount uint32
	page := make([]byte, freelistPageSize)
	entrySize := 4 + w.offsetSize
	maxEntries := (freelistPageSize - freelistPageHeader) / entrySize
	numEntries := 0
	rewriteTrailer := false
	if pageIdx == freelistNone {
		// No page yet for that size class: allocate one.
		putU32(page, 0)
		putU32(page[4:], freelistNone)
		rewriteTrailer = true
		pageIdx = uint32((fileSize - freelistTrailerSize) / freelistPageSize)
		pageCount = 1
		fileSize += freelistPageSize
	} else {
		pageCount = u32(tr[freelistTrailerEntry*slot+4:])
		if _, err := fp.ReadAt(page, int64(pageIdx)*freelistPageSize); err != nil {
			return err
		}
		numEntries = int(u32(page))
		if numEntries >= maxEntries {
			// Page full: allocate a new one linked to it.
			clear(page)
			putU32(page, 0)
			putU32(page[4:], pageIdx)
			rewriteTrailer = true
			pageIdx = uint32((fileSize - freelistTrailerSize) / freelistPageSize)
			pageCount++
			numEntries = 0
			fileSize += freelistPageSize
		}
	}
	e := freelistPageHeader + numEntries*entrySize
	putU32(page[e:], size)
	w.putOffset(page[e+4:], off)
	numEntries++
	putU32(page, uint32(numEntries))
	if _, err := fp.WriteAt(page, int64(pageIdx)*freelistPageSize); err != nil {
		return err
	}
	if rewriteTrailer {
		putU32(tr[freelistTrailerEntry*slot:], pageIdx)
		putU32(tr[freelistTrailerEntry*slot+4:], pageCount)
		if _, err := fp.WriteAt(tr, fileSize-freelistTrailerSize); err != nil {
			return err
		}
	}
	w.freelistCanBeDeleted = false
	return nil
}

// freeArea is GetOffsetOfFreeAreaFromFreeList: the offset of the smallest
// free area of the size class of size that can hold size bytes (removed
// from the free list), or noOffset.
func (w *tableWriter) freeArea(size uint32) (uint64, error) {
	if size < freelistMinSize || !w.hasFreeList || w.freelistCanBeDeleted {
		return noOffset, nil
	}
	name := w.path(".freelist")
	fp, err := os.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		w.hasFreeList = false
		return noOffset, nil
	}
	defer fp.Close()
	st, err := fp.Stat()
	if err != nil {
		return noOffset, err
	}
	fileSize := st.Size()
	if fileSize%freelistPageSize != freelistTrailerSize {
		return noOffset, nil
	}
	tr := make([]byte, freelistTrailerSize)
	if _, err := fp.ReadAt(tr, fileSize-freelistTrailerSize); err != nil {
		return noOffset, err
	}
	slot, thisSize, nextSize := freelistSlot(size)
	if slot < 0 {
		return noOffset, nil
	}
	pageIdx := u32(tr[freelistTrailerEntry*slot:])
	if pageIdx == freelistNone {
		return noOffset, nil
	}
	readPage := func(idx uint32) ([]byte, bool) {
		p := make([]byte, freelistPageSize)
		if _, err := fp.ReadAt(p, int64(idx)*freelistPageSize); err != nil {
			return nil, false
		}
		return p, true
	}
	page, ok := readPage(pageIdx)
	if !ok {
		return noOffset, nil
	}
	entrySize := 4 + w.offsetSize
	maxEntries := (freelistPageSize - freelistPageHeader) / entrySize

	refPage := freelistNone // page that links to the current one
	var refBytes []byte
	bestEntries := 0
	bestPage := freelistNone
	bestSize := ^uint32(0)
	bestEntry := -1
	bestRef := freelistNone
	var bestRefBytes, bestBytes []byte
	seen := map[uint32]bool{pageIdx: true}
	for {
		n := min(int(u32(page)), maxEntries)
		exact := false
		for i := n - 1; i >= 0; i-- {
			s := u32(page[freelistPageHeader+i*entrySize:])
			if s < thisSize || s >= nextSize {
				// A free area of unexpected size: GDAL warns and skips it.
				continue
			}
			if s == size || (s > size && s < bestSize) {
				if bestPage != pageIdx {
					bestBytes = page
					bestRefBytes = refBytes
				}
				bestPage, bestRef, bestEntry, bestSize, bestEntries = pageIdx, refPage, i, s, n
				if s == size {
					exact = true
					break
				}
			}
		}
		if exact {
			break
		}
		prev := u32(page[4:])
		if prev == freelistNone {
			break
		}
		if seen[prev] {
			// Cyclic page references.
			return noOffset, nil
		}
		seen[prev] = true
		refBytes, refPage, pageIdx = page, pageIdx, prev
		if page, ok = readPage(pageIdx); !ok {
			break
		}
	}
	if bestPage == freelistNone {
		return noOffset, nil
	}
	pageIdx, refPage, page, refBytes = bestPage, bestRef, bestBytes, bestRefBytes
	e := freelistPageHeader + bestEntry*entrySize
	candidate := w.getOffset(page[e+4:])

	// Remove the entry from the page.
	copy(page[e:], page[e+entrySize:freelistPageHeader+bestEntries*entrySize])
	clear(page[freelistPageHeader+(bestEntries-1)*entrySize : freelistPageHeader+bestEntries*entrySize])
	bestEntries--
	putU32(page, uint32(bestEntries))
	if bestEntries > 0 {
		if _, err := fp.WriteAt(page, int64(pageIdx)*freelistPageSize); err != nil {
			return noOffset, err
		}
	} else {
		prev := u32(page[4:])
		// Link the now empty page into the list of free pages.
		putU32(page[4:], u32(tr[4:]))
		if _, err := fp.WriteAt(page, int64(pageIdx)*freelistPageSize); err != nil {
			return noOffset, err
		}
		putU32(tr[4:], pageIdx)
		if refPage != freelistNone {
			putU32(refBytes[4:], prev)
			if _, err := fp.WriteAt(refBytes, int64(refPage)*freelistPageSize); err != nil {
				return noOffset, err
			}
		} else {
			putU32(tr[freelistTrailerEntry*slot:], prev)
		}
		if count := u32(tr[freelistTrailerEntry*slot+4:]); count > 0 {
			count--
			putU32(tr[freelistTrailerEntry*slot+4:], count)
			if count == 0 {
				w.freelistCanBeDeleted = true
				for i := 1; i < freelistTrailerSlots; i++ {
					if u32(tr[i*freelistTrailerEntry+4:]) != 0 {
						w.freelistCanBeDeleted = false
						break
					}
				}
			}
		}
		if _, err := fp.WriteAt(tr, fileSize-freelistTrailerSize); err != nil {
			return noOffset, err
		}
	}

	// Check that the area holds a deleted row large enough.
	old, err := w.readU32(candidate)
	if err != nil || old>>31 == 0 {
		return noOffset, nil
	}
	if uint32(-int32(old)) < size-4 {
		return noOffset, nil
	}
	return candidate, nil
}

// deleteFreeList is DeleteFreeList.
func (w *tableWriter) deleteFreeList() {
	w.freelistCanBeDeleted = false
	w.hasFreeList = false
	os.Remove(w.path(".freelist"))
}
