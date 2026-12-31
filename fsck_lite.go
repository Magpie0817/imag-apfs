package filesystem_apfs

// fsck_lite.go — lightweight in-process consistency checker for edited
// volumes (imag-apfs fork).  Windows has no fsck_apfs; this approximates the
// cross-checks that matter after our writers touch a real image:
//
//   * FS-tree structure: levels, node count, key ordering, root btree_info
//     counters (key_count / node_count / longest_key / longest_val)
//   * directory records <-> inode consistency (drec targets exist and have
//     the right type; directory nchildren matches its drec count; regular
//     files' nlink matches their drec count; primary parent matches)
//   * file extents: inside the container, block aligned, logical extents
//     non-overlapping per owner, physical blocks allocated in the spaceman
//     chunk bitmaps, no physical block shared by two extents at refcnt 1,
//     and a matching record in the extent-ref tree (phys block, block count,
//     owning oid, refcnt equals the number of referring extents)
//   * spaceman: per-chunk bitmap popcount == blocks - ci_free_count, and
//     sm_dev[0].free_count == sum of chunk free counts
//   * volume counters: apfs_fs_alloc_count, apfs_num_files /
//     apfs_num_directories / apfs_num_symlinks / apfs_num_other_fsobjects,
//     apfs_next_obj_id > highest object id in use
//
// Calibrated against the pristine iOS 12.0 rootfs (valid Apple image) so
// that it reports zero errors there; the CLI's `check` command prints the
// report.

import (
	"encoding/binary"
	"fmt"
	"sort"
)

type CheckReport struct {
	VolumeName string
	Keys       uint64
	Nodes      uint64
	Levels     int
	LongestKey uint32
	LongestVal uint32
	Inodes     uint64
	Dirs       uint64
	Files      uint64
	Symlinks   uint64
	Other      uint64
	Drecs      uint64
	Extents    uint64
	ExtBlocks  uint64
	AllocCount uint64
	FreeBlocks uint64
	Errors     []string
	Warnings   []string
}

func (r *CheckReport) errf(format string, a ...interface{}) {
	if len(r.Errors) < 200 {
		r.Errors = append(r.Errors, fmt.Sprintf(format, a...))
	}
}

func (r *CheckReport) warnf(format string, a ...interface{}) {
	if len(r.Warnings) < 200 {
		r.Warnings = append(r.Warnings, fmt.Sprintf(format, a...))
	}
}

type fsckInode struct {
	oid       uint64
	parent    uint64
	mode      uint16
	nlink     uint32
	nchildren uint32
}

type fsckDrec struct {
	parent uint64
	name   string
	child  uint64
	typ    uint16
}

type fsckExtent struct {
	ownerOID uint64
	logical  uint64
	length   uint64
	phys     uint64
	blocks   uint64
	sparse   bool
}

type fsckExtRef struct {
	phys   uint64
	blocks uint64
	owner  uint64
	refcnt int32
}

// CheckConsistency runs the lightweight consistency checks on v.
func (v *Volume) CheckConsistency() (*CheckReport, error) {
	v.c.mu.Lock()
	defer v.c.mu.Unlock()
	if v.rootNode == nil || v.apsb == nil || v.c.sb == nil {
		return nil, fmt.Errorf("apfs: check: volume not loaded")
	}
	bs := uint64(v.c.sb.blockSize)
	if bs == 0 {
		bs = 4096
	}
	rep := &CheckReport{VolumeName: v.apsb.volumeName}

	// --- 1. FS-tree structure walk (levels, ordering, counts) ---
	type nodeWalk func(n *btreeNode, info *btreeInfo, depth int, lowerKey, upperKey []byte) error
	var prevLeafLast []byte
	var walk nodeWalk
	walk = func(n *btreeNode, info *btreeInfo, depth int, lowerKey, upperKey []byte) error {
		r, err := newNodeReader(n, info)
		if err != nil {
			return err
		}
		rep.Nodes++
		if depth == 0 {
			rep.Levels = int(n.level) + 1
		}
		nk := r.EntryCount()
		if nk == 0 {
			rep.errf("empty FS-tree node at level %d", n.level)
			return nil
		}
		var prev []byte
		for i := 0; i < nk; i++ {
			k, err := r.keyAt(i)
			if err != nil {
				return err
			}
			if prev != nil && compareFSKey(prev, k) >= 0 {
				if compareFSKey(prev, k) == 0 {
					rep.errf("duplicate FS-tree key at level %d offset %d", n.level, i)
				} else {
					rep.errf("FS-tree key order violation at level %d index %d", n.level, i)
				}
			}
			prev = k
		}
		if n.IsLeaf() {
			rep.Keys += uint64(nk)
			for i := 0; i < nk; i++ {
				k, _ := r.keyAt(i)
				val, verr := r.valueAt(i)
				if verr != nil {
					return verr
				}
				if uint32(len(k)) > rep.LongestKey {
					rep.LongestKey = uint32(len(k))
				}
				if uint32(len(val)) > rep.LongestVal {
					rep.LongestVal = uint32(len(val))
				}
			}
			if prevLeafLast != nil && compareFSKey(prevLeafLast, r.mustKey0()) > 0 {
				rep.errf("FS-tree leaf boundary order violation at level %d", n.level)
			}
			prevLeafLast = append([]byte(nil), prev...)
			if lowerKey != nil && compareFSKey(r.mustKey0(), lowerKey) < 0 {
				rep.errf("FS-tree child first key below parent index key")
			}
			return nil
		}
		for i := 0; i < nk; i++ {
			block, paddr, err := v.readFSChildBlock(r, i)
			if err != nil {
				return err
			}
			child, err := readBTreeNode(block)
			if err != nil {
				return err
			}
			if child.level+1 != n.level {
				rep.errf("FS-tree level mismatch: node level %d child level %d at paddr %d", n.level, child.level, paddr)
			}
			ckey, _ := r.keyAt(i)
			if err := walk(child, info, depth+1, ckey, nil); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(v.rootNode, v.rootInfo, 0, nil, nil); err != nil {
		return nil, fmt.Errorf("apfs: check: tree walk: %w", err)
	}
	if v.rootInfo != nil {
		if v.rootInfo.keyCount != rep.Keys {
			rep.errf("root btree_info key_count=%d, actual %d", v.rootInfo.keyCount, rep.Keys)
		}
		if v.rootInfo.nodeCount != rep.Nodes {
			rep.errf("root btree_info node_count=%d, actual %d", v.rootInfo.nodeCount, rep.Nodes)
		}
		if v.rootInfo.longKey != rep.LongestKey {
			rep.errf("root btree_info longest_key=%d, actual %d", v.rootInfo.longKey, rep.LongestKey)
		}
		if v.rootInfo.longVal != rep.LongestVal {
			rep.errf("root btree_info longest_val=%d, actual %d", v.rootInfo.longVal, rep.LongestVal)
		}
	}

	// --- 2. Record scan ---
	inodes := make(map[uint64]*fsckInode)
	drecsByParent := make(map[uint64][]fsckDrec)
	linksByChild := make(map[uint64]int)
	type xattrStreamRef struct {
		owner uint64
		id    uint64
	}
	var xattrStreams []xattrStreamRef
	streamSet := make(map[uint64]uint64)
	var extents []fsckExtent
	extentsByOwner := make(map[uint64][]*fsckExtent)
	var maxOID uint64
	var drecCount uint64
	scanErr := v.traverseFSTree(func(k, val []byte) error {
		oid, typ, err := jKeyHeader(k)
		if err != nil {
			rep.errf("FS-tree record with unreadable j_key header")
			return nil
		}
		if oid > maxOID {
			maxOID = oid
		}
		switch typ {
		case jTypeInode:
			if len(val) < 92 {
				rep.errf("inode %d value too short (%d)", oid, len(val))
				return nil
			}
			in := &fsckInode{
				oid:       oid,
				parent:    binary.LittleEndian.Uint64(val[0:8]),
				nlink:     binary.LittleEndian.Uint32(val[56:60]),
				nchildren: binary.LittleEndian.Uint32(val[56:60]),
				mode:      binary.LittleEndian.Uint16(val[80:82]),
			}
			inodes[oid] = in
		case jTypeDirRec:
			if len(val) < 18 {
				rep.errf("drec under %d too short", oid)
				return nil
			}
			child := binary.LittleEndian.Uint64(val[0:8])
			dtype := binary.LittleEndian.Uint16(val[16:18])
			name := decodeDirRecName(k, val)
			drecCount++
			drecsByParent[oid] = append(drecsByParent[oid], fsckDrec{parent: oid, name: name, child: child, typ: dtype})
			linksByChild[child]++
		case jTypeXattr:
			if len(val) >= 12 {
				flags := binary.LittleEndian.Uint16(val[0:2])
				if flags&xattrFlagDataStream != 0 {
					sid := binary.LittleEndian.Uint64(val[4:12])
					xattrStreams = append(xattrStreams, xattrStreamRef{owner: oid, id: sid})
					streamSet[sid] = oid
					if sid > maxOID {
						maxOID = sid
					}
				}
			}
		case jTypeFileExt:
			if len(k) < 16 || len(val) < 24 {
				rep.errf("file extent under %d too short", oid)
				return nil
			}
			logical := binary.LittleEndian.Uint64(k[8:16])
			lenAndFlags := binary.LittleEndian.Uint64(val[0:8])
			length := lenAndFlags & ((uint64(1) << 56) - 1)
			phys := binary.LittleEndian.Uint64(val[8:16])
			ext := fsckExtent{ownerOID: oid, logical: logical, length: length, phys: phys}
			if phys == 0 {
				ext.sparse = true
			} else {
				ext.blocks = (length + bs - 1) / bs
			}
			extents = append(extents, ext)
		case jTypeSibLink:
			if len(k) >= 16 {
				if sib := binary.LittleEndian.Uint64(k[8:16]); sib > maxOID {
					maxOID = sib
				}
			}
		}
		return nil
	})
	if scanErr != nil {
		return nil, fmt.Errorf("apfs: check: record scan: %w", scanErr)
	}
	for i := range extents {
		e := &extents[i]
		extentsByOwner[e.ownerOID] = append(extentsByOwner[e.ownerOID], e)
		if !e.sparse {
			rep.Extents++
			rep.ExtBlocks += e.blocks
		}
	}
	rep.Drecs = drecCount

	// Inode class counters.
	for _, in := range inodes {
		rep.Inodes++
		switch in.mode & 0xF000 {
		case 0x8000:
			rep.Files++
		case 0x4000:
			if in.oid != apfsRootDirParent && in.oid != apfsRootDirInoNum && in.oid != apfsPrivDirInoNum {
				rep.Dirs++
			}
		case 0xA000:
			rep.Symlinks++
		default:
			rep.Other++
		}
	}

	// --- 3. drec <-> inode checks ---
	for parent, list := range drecsByParent {
		if _, ok := inodes[parent]; !ok && parent != apfsRootDirParent {
			rep.errf("directory %d has %d drecs but no inode", parent, len(list))
		}
		seen := make(map[string]bool, len(list))
		for _, d := range list {
			if seen[d.name] {
				rep.errf("duplicate directory entry %q under %d", d.name, parent)
			}
			seen[d.name] = true
			child, ok := inodes[d.child]
			if !ok {
				rep.errf("drec %q under %d points to missing inode %d", d.name, parent, d.child)
				continue
			}
			wantType := child.mode & 0xF000
			gotType := uint16(0)
			switch d.typ {
			case 8:
				gotType = 0x8000
			case 4:
				gotType = 0x4000
			case 10:
				gotType = 0xA000
			case 2:
				gotType = 0x2000
			case 6:
				gotType = 0x6000
			case 1:
				gotType = 0x1000
			}
			if gotType != 0 && wantType != gotType {
				rep.errf("drec %q (parent %d) type 0x%x != inode %d mode 0x%x", d.name, parent, d.typ, d.child, child.mode)
			}
		}
	}
	for oid, in := range inodes {
		if in.mode&0xF000 == 0x4000 {
			if got := len(drecsByParent[oid]); uint32(got) != in.nchildren {
				rep.errf("directory %d nchildren=%d, actual drecs=%d", oid, in.nchildren, got)
			}
		} else {
			// nlink counts directory entries; synthetic root/private dirs are
			// linked from the synthetic parent oid 1 (counted above too).
			if got := linksByChild[oid]; uint32(got) != in.nlink {
				rep.errf("inode %d nlink=%d, actual drecs=%d", oid, in.nlink, got)
			}
		}
		// Primary parent should be referenced by some drec (hardlink primary
		// entry points at inode.parent).
		if oid != apfsRootDirInoNum && oid != apfsPrivDirInoNum {
			found := false
			for _, d := range drecsByParent[in.parent] {
				if d.child == oid {
					found = true
					break
				}
			}
			if !found {
				rep.errf("inode %d parent %d has no drec pointing to it", oid, in.parent)
			}
		}
	}

	// --- 4. Logical extent checks per owner ---
	for owner, list := range extentsByOwner {
		sort.Slice(list, func(i, j int) bool { return list[i].logical < list[j].logical })
		var end uint64
		for i, e := range list {
			if e.length == 0 {
				rep.errf("owner %d extent %d has zero length", owner, i)
				continue
			}
			if i > 0 && e.logical < end {
				rep.errf("owner %d logical extents overlap at 0x%x", owner, e.logical)
			}
			if i == 0 && e.logical != 0 {
				rep.warnf("owner %d first extent starts at 0x%x", owner, e.logical)
			}
			end = e.logical + e.length
		}
	}

	// --- 5. Physical block checks + spaceman bitmaps ---
	sc, scErr := v.c.loadSpaceChunks()
	if scErr != nil {
		return nil, fmt.Errorf("apfs: check: load spaceman: %w", scErr)
	}
	type chunkBitmap struct {
		addr, blocks uint64
		free         uint32
		bm           []byte
	}
	var chunks []chunkBitmap
	allocated := make(map[uint64]int, 1<<20) // block -> refcount of FS extents
	if sc != nil {
		for _, ci := range sc.infos {
			bm, err := v.c.readBlockRaw(ci.bitmapPaddr)
			if err != nil {
				return nil, fmt.Errorf("apfs: check: read bitmap at %d: %w", ci.bitmapPaddr, err)
			}
			chunks = append(chunks, chunkBitmap{addr: ci.addr, blocks: ci.blocks, free: ci.freeCount, bm: bm})
			// popcount within chunk block range
			var used uint64
			for b := uint64(0); b < ci.blocks; b++ {
				if ci.bitmapPaddr == 0 {
					break
				}
				if bm[b/8]&(1<<(b%8)) != 0 {
					used++
				}
			}
			if used+uint64(ci.freeCount) != ci.blocks {
				rep.errf("spaceman chunk %d (addr %d blocks %d): bitmap used=%d + free=%d != blocks",
					len(chunks)-1, ci.addr, ci.blocks, used, ci.freeCount)
			}
		}
		var totalFree uint64
		for i, ch := range chunks {
			totalFree += uint64(ch.free)
			_ = i
		}
		rep.FreeBlocks = totalFree
		if len(sc.smBlock) >= 0x50 {
			smFree := binary.LittleEndian.Uint64(sc.smBlock[0x48:0x50])
			if smFree != totalFree {
				rep.errf("spaceman free_count=%d, sum of chunk free=%d", smFree, totalFree)
			}
		}
	}
	blockAllocated := func(bn uint64) bool {
		for _, ch := range chunks {
			if bn >= ch.addr && bn < ch.addr+ch.blocks {
				bit := bn - ch.addr
				return ch.bm[bit/8]&(1<<(bit%8)) != 0
			}
		}
		return false
	}
	totalBlocks := v.c.sb.blockCount
	for _, e := range extents {
		if e.sparse {
			continue
		}
		if e.phys == 0 || e.phys+e.blocks > totalBlocks {
			rep.errf("owner %d extent phys %d+%d outside container (%d)", e.ownerOID, e.phys, e.blocks, totalBlocks)
			continue
		}
		if e.length%bs != 0 {
			rep.warnf("owner %d extent length 0x%x not block aligned (bs=%d)", e.ownerOID, e.length, bs)
		}
		for b := e.phys; b < e.phys+e.blocks; b++ {
			allocated[b]++
			if len(chunks) > 0 && !blockAllocated(b) {
				rep.errf("owner %d extent block %d is not marked allocated in spaceman bitmap", e.ownerOID, b)
				break
			}
		}
	}

	// --- 6. Extent-ref tree cross-check ---
	extRefs := make(map[uint64]fsckExtRef)
	if v.apsb.extentRefOID != 0 {
		physical := v.apsb.extentRefTreeType&0xC0000000 == 0x40000000
		var refWalk func(paddr uint64, depth int) error
		refWalk = func(paddr uint64, depth int) error {
			if depth > maxBTreeDepth {
				return fmt.Errorf("extentref tree too deep")
			}
			raw, err := v.c.readBlock(paddr)
			if err != nil {
				return err
			}
			n, err := readBTreeNode(raw)
			if err != nil {
				return err
			}
			r, err := newNodeReader(n, nil)
			if err != nil {
				return err
			}
			if n.IsLeaf() {
				for i := 0; i < r.EntryCount(); i++ {
					k, err := r.keyAt(i)
					if err != nil {
						return err
					}
					val, err := r.valueAt(i)
					if err != nil {
						return err
					}
					if len(k) < 8 || len(val) < 20 {
						rep.errf("extentref record too short")
						continue
					}
					kv := binary.LittleEndian.Uint64(k[0:8])
					phys := kv & objIDMask
					lenk := binary.LittleEndian.Uint64(val[0:8])
					rec := fsckExtRef{
						phys:   phys,
						blocks: lenk & ((uint64(1) << 60) - 1),
						owner:  binary.LittleEndian.Uint64(val[8:16]),
						refcnt: int32(binary.LittleEndian.Uint32(val[16:20])),
					}
					extRefs[phys] = rec
				}
				return nil
			}
			for i := 0; i < r.EntryCount(); i++ {
				childOID, err := r.childOIDAt(i)
				if err != nil {
					return err
				}
				cp := childOID
				if !physical {
					cp, err = v.c.omapLookup(v.volOmap, childOID, v.xidLimit)
					if err != nil {
						return err
					}
				}
				if err := refWalk(cp, depth+1); err != nil {
					return err
				}
			}
			return nil
		}
		if err := refWalk(v.apsb.extentRefOID, 0); err != nil {
			rep.warnf("extentref tree walk failed: %v", err)
		}
		// Each FS extent needs a record covering exactly the same blocks.
		seenExt := make(map[uint64]bool)
		for _, e := range extents {
			if e.sparse {
				continue
			}
			seenExt[e.phys] = true
			rec, ok := extRefs[e.phys]
			if !ok {
				rep.errf("owner %d extent phys %d (%d blocks): missing extentref record", e.ownerOID, e.phys, e.blocks)
				continue
			}
			if rec.blocks != e.blocks {
				rep.errf("owner %d extent phys %d: extentref blocks=%d, extent blocks=%d", e.ownerOID, e.phys, rec.blocks, e.blocks)
			}
			if rec.owner != e.ownerOID {
				rep.warnf("owner %d extent phys %d: extentref owning_oid=%d", e.ownerOID, e.phys, rec.owner)
			}
			if want := int32(allocated[e.phys]); rec.refcnt != want {
				rep.errf("phys %d: extentref refcnt=%d, FS extents referencing it=%d", e.phys, rec.refcnt, want)
			}
		}
		for phys, rec := range extRefs {
			if !seenExt[phys] && allocated[phys] == 0 {
				rep.errf("extentref record phys %d (%d blocks) has no FS extent", phys, rec.blocks)
			}
		}
		// Shared physical blocks between different extents.
		for phys, n := range allocated {
			if n > 1 {
				rec := extRefs[phys]
				if rec.refcnt <= 1 {
					rep.errf("physical block %d referenced by %d extents but extentref refcnt=%d", phys, n, rec.refcnt)
				}
			}
		}
	}

	// --- 7. Volume counters from APSB ---
	apsbPaddr, err := v.c.omapLookup(v.c.containerOmap, v.apsbOID, ^uint64(0))
	if err != nil {
		return nil, fmt.Errorf("apfs: check: lookup APSB: %w", err)
	}
	apsbBlock, err := v.c.readBlock(apsbPaddr)
	if err != nil {
		return nil, fmt.Errorf("apfs: check: read APSB: %w", err)
	}
	allocCount := binary.LittleEndian.Uint64(apsbBlock[0x58:0x60])
	rep.AllocCount = allocCount
	nextObjID := binary.LittleEndian.Uint64(apsbBlock[0xB0:0xB8])
	numFiles := binary.LittleEndian.Uint64(apsbBlock[0xB8:0xC0])
	numDirs := binary.LittleEndian.Uint64(apsbBlock[0xC0:0xC8])
	numSymlinks := binary.LittleEndian.Uint64(apsbBlock[0xC8:0xD0])
	numOther := binary.LittleEndian.Uint64(apsbBlock[0xD0:0xD8])
	if nextObjID <= maxOID {
		rep.errf("apfs_next_obj_id=%d is not greater than highest object id %d", nextObjID, maxOID)
	}
	if numFiles != rep.Files {
		rep.errf("apfs_num_files=%d, actual %d", numFiles, rep.Files)
	}
	if numDirs != rep.Dirs {
		rep.errf("apfs_num_directories=%d, actual %d", numDirs, rep.Dirs)
	}
	if numSymlinks != rep.Symlinks {
		rep.errf("apfs_num_symlinks=%d, actual %d", numSymlinks, rep.Symlinks)
	}
	if numOther != rep.Other {
		rep.errf("apfs_num_other_fsobjects=%d, actual %d", numOther, rep.Other)
	}
	// apfs_fs_alloc_count semantics: calibrate against a pristine Apple
	// image.  We currently only warn if it is below the file extent total,
	// since metadata blocks are not attributed by this checker.
	if allocCount < rep.ExtBlocks {
		rep.errf("apfs_fs_alloc_count=%d is below file extent block total %d", allocCount, rep.ExtBlocks)
	}
	rep.warnf("info: fs_alloc_count=%d, fs extent blocks=%d, fs tree nodes=%d, drec-scan xattr streams=%d",
		allocCount, rep.ExtBlocks, rep.Nodes, len(xattrStreams))
	return rep, nil
}

// mustKey0 is a convenience for the tree walker: first key of a node.
func (r *nodeReader) mustKey0() []byte {
	k, err := r.keyAt(0)
	if err != nil {
		return nil
	}
	return k
}
