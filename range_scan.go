package filesystem_apfs

// range_scan.go — bounded FS-tree range iteration (imag-apfs fork).
//
// FS-tree keys are ordered by (object id, record type, type-specific tail),
// so all records of one (oid, type) form one contiguous key range.  Upstream
// answered "give me every J_XATTR / J_FILE_EXTENT / J_DIR_REC of object X"
// by calling traverseFSTree and filtering — a full walk of all 677,484
// records / 35,478 nodes on an iOS 12 rootfs for every ListXAttrs, every
// ReadXAttrStream, every FileReaderAt, every directory listing and every
// delete.  This file descends the B-tree once to the leaf where the range
// starts and then walks leaf to leaf using the parent path as a cursor.

import (
	"encoding/binary"
	"fmt"
)

type fsRangeCursor struct {
	v         *Volume
	leafPaddr uint64
	leafOID   uint64
	path      []internalNodeRef // root-first chain of parents of leafPaddr
}

// newFSRangeCursor positions a cursor on the leaf that can contain the
// first key >= startKey (the leaf may also contain a few keys < startKey;
// callers filter by (oid, type)).
func (v *Volume) newFSRangeCursor(startKey []byte) (*fsRangeCursor, error) {
	if v.rootNode.IsLeaf() {
		rp, err := paddrOfRoot(v)
		if err != nil {
			return nil, err
		}
		return &fsRangeCursor{v: v, leafPaddr: rp, leafOID: v.apsb.rootTreeOID}, nil
	}
	leafPaddr, leafOID, path, err := v.descendToLeafPath(startKey)
	if err != nil {
		return nil, err
	}
	return &fsRangeCursor{v: v, leafPaddr: leafPaddr, leafOID: leafOID, path: path}, nil
}

// advanceLeaf moves the cursor to the next leaf in key order. Returns
// (false, nil) when the cursor is on the last leaf of the tree.
func (c *fsRangeCursor) advanceLeaf() (bool, error) {
	for len(c.path) > 0 {
		top := c.path[len(c.path)-1]
		raw, err := c.v.c.readBlock(top.paddr)
		if err != nil {
			return false, err
		}
		node, err := readBTreeNode(raw)
		if err != nil {
			return false, err
		}
		r, err := newNodeReader(node, nil)
		if err != nil {
			return false, err
		}
		if top.idx+1 < r.EntryCount() {
			newIdx := top.idx + 1
			childOID, err := r.childOIDAt(newIdx)
			if err != nil {
				return false, err
			}
			paddr, err := c.v.c.omapLookup(c.v.volOmap, childOID, c.v.xidLimit)
			if err != nil {
				return false, err
			}
			c.path[len(c.path)-1].idx = newIdx
			oid := childOID
			guard := 0
			for {
				guard++
				if guard > maxBTreeDepth {
					return false, fmt.Errorf("apfs: range cursor: descent exceeded max depth")
				}
				raw2, err := c.v.c.readBlock(paddr)
				if err != nil {
					return false, err
				}
				n2, err := readBTreeNode(raw2)
				if err != nil {
					return false, err
				}
				if n2.IsLeaf() {
					c.leafPaddr, c.leafOID = paddr, oid
					return true, nil
				}
				r2, err := newNodeReader(n2, c.v.rootInfo)
				if err != nil {
					return false, err
				}
				co, err := r2.childOIDAt(0)
				if err != nil {
					return false, err
				}
				c.path = append(c.path, internalNodeRef{paddr: paddr, oid: oid, idx: 0})
				oid = co
				paddr, err = c.v.c.omapLookup(c.v.volOmap, co, c.v.xidLimit)
				if err != nil {
					return false, err
				}
			}
		}
		c.path = c.path[:len(c.path)-1]
	}
	return false, nil
}

// visitFSTreeTypeRange calls visit for every record with (oid, type) in key
// order. visit returns (false, nil) to stop early. Records whose key is too
// malformed to carry a j_key_t are skipped (matching traverseFSTree's
// callbacks, which ignore jKeyHeader errors).
func (v *Volume) visitFSTreeTypeRange(oid uint64, typ uint8, visit func(k, val []byte) (bool, error)) error {
	if v.rootNode == nil {
		return fmt.Errorf("apfs: fs-tree not loaded")
	}
	startKey := make([]byte, 8)
	binary.LittleEndian.PutUint64(startKey, objKeyHeader(oid, typ))
	cur, err := v.newFSRangeCursor(startKey)
	if err != nil {
		return err
	}
	for {
		raw, err := v.c.readBlock(cur.leafPaddr)
		if err != nil {
			return err
		}
		node, err := readBTreeNode(raw)
		if err != nil {
			return err
		}
		if !node.IsLeaf() {
			return fmt.Errorf("apfs: range scan: block %d is not a leaf (level %d)", cur.leafPaddr, node.level)
		}
		r, err := newNodeReader(node, v.rootInfo)
		if err != nil {
			return err
		}
		for i := 0; i < r.EntryCount(); i++ {
			k, err := r.keyAt(i)
			if err != nil {
				return err
			}
			koid, ktyp, kerr := jKeyHeader(k)
			if kerr != nil {
				continue
			}
			if koid < oid || (koid == oid && ktyp < typ) {
				continue
			}
			if koid != oid || ktyp != typ {
				return nil // range ended: keys are sorted
			}
			val, err := r.valueAt(i)
			if err != nil {
				return err
			}
			cont, err := visit(k, val)
			if err != nil {
				return err
			}
			if !cont {
				return nil
			}
		}
		more, err := cur.advanceLeaf()
		if err != nil {
			return err
		}
		if !more {
			return nil
		}
	}
}
