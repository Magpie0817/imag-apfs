package filesystem_apfs

// api_extra.go — small exported diagnostics used by cmd/imag-apfs
// (imag-apfs fork).  Kept in one file so the C-port reference can skip it.

import (
	"errors"
	"fmt"
)

// ContainerInfo is a snapshot of the container's NX superblock basics.
type ContainerInfo struct {
	BlockSize  uint32
	BlockCount uint64
	XID        uint64
	NextXID    uint64
	NextOID    uint64
}

// Info returns the container's block size, block count and current XIDs.
func (c *Container) Info() ContainerInfo {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.sb == nil {
		return ContainerInfo{}
	}
	return ContainerInfo{
		BlockSize:  c.sb.blockSize,
		BlockCount: c.sb.blockCount,
		XID:        c.sb.xid,
		NextXID:    c.sb.nextXID,
		NextOID:    c.sb.nextOID,
	}
}

// SpaceChunk describes one spaceman chunk: address, size in blocks and the
// free-block count recorded in its chunk_info entry.
type SpaceChunk struct {
	Index  int
	Addr   uint64
	Blocks uint64
	Free   uint64
}

// SpaceChunks returns the live spaceman's chunk list (from the checkpoint
// map -> spaceman -> CIB).  Returns (nil, nil) when the container has no
// spaceman (freshly formatted before first commit).
func (c *Container) SpaceChunks() ([]SpaceChunk, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	sc, err := c.loadSpaceChunks()
	if err != nil {
		return nil, err
	}
	if sc == nil {
		return nil, nil
	}
	out := make([]SpaceChunk, 0, len(sc.infos))
	for i, ci := range sc.infos {
		out = append(out, SpaceChunk{
			Index:  i,
			Addr:   ci.addr,
			Blocks: ci.blocks,
			Free:   uint64(ci.freeCount),
		})
	}
	return out, nil
}

// FreeBlocks totals the spaceman free counts across all chunks.
func (c *Container) FreeBlocks() (uint64, error) {
	chs, err := c.SpaceChunks()
	if err != nil {
		return 0, err
	}
	var total uint64
	for _, ch := range chs {
		total += ch.Free
	}
	return total, nil
}

// IncompatFeatures reports the volume's apfs_incompatible_features word
// (bit 0 = case-insensitive, bit 3 = normalization-insensitive; 0 means a
// case-sensitive, normalization-sensitive volume like every iOS rootfs).
func (v *Volume) IncompatFeatures() uint64 {
	v.c.mu.RLock()
	defer v.c.mu.RUnlock()
	if v.apsb == nil {
		return 0
	}
	return v.apsb.incompatFeatures
}

// FSTreeLevel reports the level of the FS-tree root node (0 = single leaf).
func (v *Volume) FSTreeLevel() uint16 {
	v.c.mu.RLock()
	defer v.c.mu.RUnlock()
	if v.rootNode == nil {
		return 0
	}
	return v.rootNode.level
}

// FSTreeStats returns key/node counts and longest key/value sizes from the
// root btree_info trailer.
func (v *Volume) FSTreeStats() (keys, nodes uint64, longestKey, longestVal uint32, err error) {
	v.c.mu.RLock()
	defer v.c.mu.RUnlock()
	if v.rootInfo == nil {
		return 0, 0, 0, 0, fmt.Errorf("apfs: volume has no FS-tree info")
	}
	return v.rootInfo.keyCount, v.rootInfo.nodeCount, v.rootInfo.longKey, v.rootInfo.longVal, nil
}

// VolumeTx is an all-or-nothing edit session on a writable volume, built on
// the package's existing undo journal (undolog.go).  The journal records the
// original contents of every block written during the session; Rollback
// restores them.  This matters because in-place leaf/internal-node rewrites
// touch blocks the live checkpoint already references, so merely skipping
// Commit() does NOT leave the image untouched.
//
// The caller must not use the volume concurrently with the session.  CLI
// tools should: BeginTx -> operations -> Container.Commit -> tx.Commit, or
// tx.Rollback on any error before closing.
type VolumeTx struct {
	v    *Volume
	undo *volumeUndo
	done bool
}

// BeginTx starts a rollback-capable edit session.
func (v *Volume) BeginTx() *VolumeTx {
	v.c.mu.Lock()
	defer v.c.mu.Unlock()
	return &VolumeTx{v: v, undo: v.beginUndo()}
}

// Commit keeps all writes made in the session (the journal is dropped).
func (t *VolumeTx) Commit() error {
	if t.done {
		return nil
	}
	t.done = true
	t.v.c.mu.Lock()
	defer t.v.c.mu.Unlock()
	var err error
	t.undo.finish(&err)
	return err
}

// Rollback restores every block written since BeginTx.  Call before
// Container.Close (and do not Container.Commit after Rollback).
func (t *VolumeTx) Rollback() error {
	if t.done {
		return nil
	}
	t.done = true
	t.v.c.mu.Lock()
	defer t.v.c.mu.Unlock()
	opErr := errors.New("imag-apfs: transaction rolled back")
	t.undo.finish(&opErr)
	return nil
}
