package filesystem_apfs

// alloc_chunks.go — chunk-aware spaceman allocator for real Apple APFS
// containers (imag-apfs fork, 2026-12-30).
//
// Upstream's allocator (create.go nextFreeBlockN / firstFreeBlockAtOrAfter /
// markBlocksAllocated) only understands chunk 0: it scans the chunk-0 bitmap
// and refuses anything beyond it.  Real iPhone rootfs containers have up to
// dozens of 128 MiB chunks (the iOS 12.0 rootfs has 35) and their free space
// lives in whichever chunks Apple left room in (chunk 0 9.4 MiB, chunk 1
// 62.7 MiB, chunk 27 98.8 MiB, ...), so writes into those containers need
// the whole spaceman:
//
//   NXSB.xp_desc_base + xp_desc_index -> checkpoint map (cpm)
//     -> entry with oid == NXSB.spaceman_oid gives the live spaceman paddr
//   spaceman_phys: sm_dev[0] @0x30 (block_count@0x30, chunk_count@0x38,
//     cib_count@0x40, free_count@0x48, addr_offset@0x50)
//   cib addr list @addr_offset: cib_count * u64 paddr
//   each chunk_info_block: chunk_info entries start at byte 40, 32 bytes each:
//     +0  ci_xid            u64
//     +8  ci_addr           u64  (first block of the chunk)
//     +16 ci_block_count    u32
//     +20 ci_free_count     u32
//     +24 ci_bitmap_addr    u64  (paddr of a raw bitmap block, bit=1 used)
//
// These offsets were verified against the real iOS 12.0 rootfs (35 chunks, one
// CIB at paddr 46221, bitmaps at 46223..).  The layout notes double as the C
// porting reference.

import (
	"encoding/binary"
	"fmt"
)

type spaceChunkInfo struct {
	addr        uint64 // first block of this chunk
	blocks      uint64 // blocks in this chunk
	freeCount   uint32 // ci_free_count (authoritative when consistent)
	bitmapPaddr uint64 // paddr of raw allocation bitmap block
	cibPaddr    uint64 // CIB block holding this chunk_info
	cibOffset   int    // byte offset of the chunk_info entry inside the CIB block
}

type spaceChunks struct {
	smPaddr   uint64
	smBlock   []byte
	blockSize uint64
	infos     []spaceChunkInfo
}

// loadSpaceChunks resolves the live spaceman, CIB list and chunk_info array.
// Returns (nil, nil) when the container has no spaceman/CIB (e.g. a freshly
// formatted container before its spaceman is populated, or damaged metadata),
// in which case callers keep the legacy bump allocator behaviour.
func (c *Container) loadSpaceChunks() (*spaceChunks, error) {
	if c.sb == nil || c.sb.spacemanOID == 0 || c.sb.blockSize == 0 {
		return nil, nil
	}
	bs := uint64(c.sb.blockSize)
	cpmBlock, err := c.readBlock(c.sb.xpDescBase + uint64(c.sb.xpDescIndex))
	if err != nil {
		return nil, err
	}
	if len(cpmBlock) < 48 {
		return nil, nil
	}
	count := binary.LittleEndian.Uint32(cpmBlock[36:40])
	var smPaddr uint64
	for i := uint32(0); i < count; i++ {
		off := 40 + int(i)*40
		if off+40 > len(cpmBlock) {
			break
		}
		oid := binary.LittleEndian.Uint64(cpmBlock[off+24 : off+32])
		paddr := binary.LittleEndian.Uint64(cpmBlock[off+32 : off+40])
		if oid == c.sb.spacemanOID {
			smPaddr = paddr
			break
		}
	}
	if smPaddr == 0 {
		return nil, nil
	}
	smBlock, err := c.readBlock(smPaddr)
	if err != nil {
		return nil, err
	}
	if len(smBlock) < 0x60 {
		return nil, nil
	}
	// Only containers with more than one chunk need the chunk-aware
	// allocator; a single-chunk container is fully served by the upstream
	// legacy path (chunk 0 bitmap), and skipping it here keeps every
	// synthetic/format container on the code path upstream tests exercise
	// (including undo/high-water rollback expectations).
	if chunkCount := binary.LittleEndian.Uint32(smBlock[0x38:0x3C]); chunkCount <= 1 {
		return nil, nil
	}
	cibCount := binary.LittleEndian.Uint32(smBlock[0x40:0x44])
	addrOffset := int(binary.LittleEndian.Uint32(smBlock[0x50:0x54]))
	if addrOffset < 0x60 || addrOffset+int(cibCount)*8 > len(smBlock) {
		return nil, nil
	}
	sc := &spaceChunks{smPaddr: smPaddr, smBlock: smBlock, blockSize: bs}
	for i := uint32(0); i < cibCount; i++ {
		o := addrOffset + int(i)*8
		cibPaddr := binary.LittleEndian.Uint64(smBlock[o : o+8])
		if cibPaddr == 0 {
			continue
		}
		cibBlock, err := c.readBlock(cibPaddr)
		if err != nil {
			return nil, err
		}
		for off := 40; off+32 <= len(cibBlock); off += 32 {
			ca := binary.LittleEndian.Uint64(cibBlock[off+8 : off+16])
			cb := binary.LittleEndian.Uint32(cibBlock[off+16 : off+20])
			if cb == 0 {
				break
			}
			sc.infos = append(sc.infos, spaceChunkInfo{
				addr:        ca,
				blocks:      uint64(cb),
				freeCount:   binary.LittleEndian.Uint32(cibBlock[off+20 : off+24]),
				bitmapPaddr: binary.LittleEndian.Uint64(cibBlock[off+24 : off+32]),
				cibPaddr:    cibPaddr,
				cibOffset:   off,
			})
		}
	}
	if len(sc.infos) == 0 {
		return nil, nil
	}
	return sc, nil
}

// allocFromSpaceman allocates n contiguous blocks from the first chunk that
// can hold them, marking the chunk bitmap and updating ci_free_count +
// sm_dev[0].sm_free_count on disk (through c.w, so undo journaling sees it).
// The third result is true when a spaceman was available (even if it had no
// space); false means "no spaceman info, caller should use the legacy path".
func (c *Container) allocFromSpaceman(n uint64) (uint64, bool, error) {
	if n == 0 {
		n = 1
	}
	sc, err := c.loadSpaceChunks()
	if err != nil || sc == nil {
		return 0, false, err
	}
	bs := sc.blockSize
	for idx := range sc.infos {
		ci := &sc.infos[idx]
		if uint64(ci.freeCount) < n || ci.blocks < n {
			continue
		}
		bm, err := c.readBlockRaw(ci.bitmapPaddr)
		if err != nil {
			return 0, true, fmt.Errorf("apfs: alloc: read chunk bitmap at %d: %w", ci.bitmapPaddr, err)
		}
		total := uint64(len(bm)) * 8
		if total > ci.blocks {
			total = ci.blocks
		}
		var run, runStart uint64
		found := false
		for bit := uint64(0); bit < total; bit++ {
			if bm[bit/8]&(1<<(bit%8)) == 0 {
				if run == 0 {
					runStart = bit
				}
				run++
				if run == n {
					found = true
					break
				}
			} else {
				run = 0
			}
		}
		if !found {
			continue
		}
		for i := uint64(0); i < n; i++ {
			bit := runStart + i
			bm[bit/8] |= 1 << (bit % 8)
		}
		if _, err := c.w.WriteAt(bm, int64(ci.bitmapPaddr*bs)); err != nil {
			return 0, true, fmt.Errorf("apfs: alloc: write chunk bitmap: %w", err)
		}
		// Update ci_free_count in the CIB block.
		cibBlock, err := c.readBlock(ci.cibPaddr)
		if err != nil {
			return 0, true, err
		}
		if ci.cibOffset+24 <= len(cibBlock) {
			fc := binary.LittleEndian.Uint32(cibBlock[ci.cibOffset+20 : ci.cibOffset+24])
			if uint64(fc) >= n {
				fc -= uint32(n)
			} else {
				fc = 0
			}
			binary.LittleEndian.PutUint32(cibBlock[ci.cibOffset+20:ci.cibOffset+24], fc)
			sealBlock(cibBlock)
			if _, err := c.w.WriteAt(cibBlock, int64(ci.cibPaddr*bs)); err != nil {
				return 0, true, fmt.Errorf("apfs: alloc: write CIB: %w", err)
			}
		}
		// Update sm_dev[0].sm_free_count in the spaceman block.
		smBlock := append([]byte(nil), sc.smBlock...)
		fc64 := binary.LittleEndian.Uint64(smBlock[0x48:0x50])
		if fc64 >= n {
			fc64 -= n
		} else {
			fc64 = 0
		}
		binary.LittleEndian.PutUint64(smBlock[0x48:0x50], fc64)
		sealBlock(smBlock)
		if _, err := c.w.WriteAt(smBlock, int64(sc.smPaddr*bs)); err != nil {
			return 0, true, fmt.Errorf("apfs: alloc: write spaceman: %w", err)
		}
		return ci.addr + runStart, true, nil
	}
	return 0, true, ErrNoSpace
}

// markChunkBlocksFreed clears block/count in the spaceman chunk that
// contains it and increments the chunk's ci_free_count and the spaceman's
// total free count. Returns handled=false when the container has no
// multi-chunk spaceman (caller falls back to the legacy chunk-0 path).
func (c *Container) markChunkBlocksFreed(block, count uint64) (handled bool, err error) {
	if count == 0 {
		return true, nil
	}
	sc, err := c.loadSpaceChunks()
	if err != nil || sc == nil {
		return false, err
	}
	bs := sc.blockSize
	for idx := range sc.infos {
		ci := &sc.infos[idx]
		if block < ci.addr || block+count > ci.addr+ci.blocks {
			continue
		}
		bm, err := c.readBlockRaw(ci.bitmapPaddr)
		if err != nil {
			return true, err
		}
		var cleared uint64
		for i := uint64(0); i < count; i++ {
			bit := block - ci.addr + i
			if bit/8 >= uint64(len(bm)) {
				return true, fmt.Errorf("apfs: free: block %d outside chunk bitmap", block)
			}
			if bm[bit/8]&(1<<(bit%8)) != 0 {
				bm[bit/8] &^= 1 << (bit % 8)
				cleared++
			}
		}
		if cleared == 0 {
			return true, nil
		}
		if _, err := c.w.WriteAt(bm, int64(ci.bitmapPaddr*bs)); err != nil {
			return true, fmt.Errorf("apfs: free: write chunk bitmap: %w", err)
		}
		cibBlock, err := c.readBlock(ci.cibPaddr)
		if err != nil {
			return true, err
		}
		if ci.cibOffset+24 <= len(cibBlock) {
			fc := binary.LittleEndian.Uint32(cibBlock[ci.cibOffset+20 : ci.cibOffset+24])
			if uint64(fc)+cleared > ci.blocks {
				fc = uint32(ci.blocks)
			} else {
				fc += uint32(cleared)
			}
			binary.LittleEndian.PutUint32(cibBlock[ci.cibOffset+20:ci.cibOffset+24], fc)
			sealBlock(cibBlock)
			if _, err := c.w.WriteAt(cibBlock, int64(ci.cibPaddr*bs)); err != nil {
				return true, fmt.Errorf("apfs: free: write CIB: %w", err)
			}
		}
		smBlock := append([]byte(nil), sc.smBlock...)
		fc64 := binary.LittleEndian.Uint64(smBlock[0x48:0x50])
		fc64 += cleared
		binary.LittleEndian.PutUint64(smBlock[0x48:0x50], fc64)
		sealBlock(smBlock)
		if _, err := c.w.WriteAt(smBlock, int64(sc.smPaddr*bs)); err != nil {
			return true, fmt.Errorf("apfs: free: write spaceman: %w", err)
		}
		return true, nil
	}
	return false, nil
}

// markChunkBlocks records block/count in the spaceman chunk that contains it.
// It sets only bits that were clear before (so calling it after
// allocFromSpaceman is a harmless no-op) and decrements the counters by the
// number of newly-set bits. Returns handled=false when block is not inside
// any known chunk (the caller then runs the legacy chunk-0 code).
func (c *Container) markChunkBlocks(block, count uint64) (handled bool, err error) {
	if count == 0 {
		return true, nil
	}
	sc, err := c.loadSpaceChunks()
	if err != nil || sc == nil {
		return false, err
	}
	bs := sc.blockSize
	for idx := range sc.infos {
		ci := &sc.infos[idx]
		if block < ci.addr || block+count > ci.addr+ci.blocks {
			continue
		}
		bm, err := c.readBlockRaw(ci.bitmapPaddr)
		if err != nil {
			return true, err
		}
		var newly []uint64
		for i := uint64(0); i < count; i++ {
			bit := block - ci.addr + i
			if bit/8 >= uint64(len(bm)) {
				return true, fmt.Errorf("apfs: alloc: block %d outside chunk bitmap", block)
			}
			if bm[bit/8]&(1<<(bit%8)) == 0 {
				newly = append(newly, bit)
			}
		}
		if len(newly) == 0 {
			return true, nil // already recorded
		}
		for _, bit := range newly {
			bm[bit/8] |= 1 << (bit % 8)
		}
		if _, err := c.w.WriteAt(bm, int64(ci.bitmapPaddr*bs)); err != nil {
			return true, err
		}
		dn := uint64(len(newly))
		cibBlock, err := c.readBlock(ci.cibPaddr)
		if err != nil {
			return true, err
		}
		if ci.cibOffset+24 <= len(cibBlock) {
			fc := binary.LittleEndian.Uint32(cibBlock[ci.cibOffset+20 : ci.cibOffset+24])
			if uint64(fc) >= dn {
				fc -= uint32(dn)
			} else {
				fc = 0
			}
			binary.LittleEndian.PutUint32(cibBlock[ci.cibOffset+20:ci.cibOffset+24], fc)
			sealBlock(cibBlock)
			if _, err := c.w.WriteAt(cibBlock, int64(ci.cibPaddr*bs)); err != nil {
				return true, err
			}
		}
		smBlock := append([]byte(nil), sc.smBlock...)
		fc64 := binary.LittleEndian.Uint64(smBlock[0x48:0x50])
		if fc64 >= dn {
			fc64 -= dn
		} else {
			fc64 = 0
		}
		binary.LittleEndian.PutUint64(smBlock[0x48:0x50], fc64)
		sealBlock(smBlock)
		if _, err := c.w.WriteAt(smBlock, int64(sc.smPaddr*bs)); err != nil {
			return true, err
		}
		return true, nil
	}
	return false, nil
}
