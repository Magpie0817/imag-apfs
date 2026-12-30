package filesystem_apfs

// blockcache.go — LRU cache of raw container blocks (imag-apfs fork).
//
// Real iPhone rootfs images are ~4.6 GB with a 35,000-node, 4-level FS
// B-tree.  A single CreateFile makes several full-tree walks (root refresh,
// longest-key/count computation, prune check, node-id scan) plus one OMAP
// descent per node, and every call used to hit the backing file with a
// random 4 KiB read.  On Windows each os.File.ReadAt costs a
// SetFilePointer + Read pair, so the write path spent >100 s per file.
//
// Caching decoded/decrypted blocks (and OMAP lookups) turns those repeated
// walks into memory reads.  The cache is invalidated block-wise on every
// write (through boundedWriter), and the OMAP lookup cache is dropped
// entirely on any write because a write may install a new OMAP version.

import (
	"container/list"
	"sync"
)

type blockCacheEntry struct {
	bn   uint64
	data []byte
}

type blockCache struct {
	mu    sync.Mutex
	max   int
	lru   *list.List
	items map[uint64]*list.Element
	hits  uint64
	miss  uint64
}

func newBlockCache(maxBlocks int) *blockCache {
	if maxBlocks <= 0 {
		return nil
	}
	return &blockCache{
		max:   maxBlocks,
		lru:   list.New(),
		items: make(map[uint64]*list.Element, maxBlocks/4+1),
	}
}

// get returns the cached block slice.  The slice is owned by the cache and
// must be treated as read-only by callers (readBlockRaw copies it).
func (bc *blockCache) get(bn uint64) ([]byte, bool) {
	if bc == nil {
		return nil, false
	}
	bc.mu.Lock()
	defer bc.mu.Unlock()
	if el, ok := bc.items[bn]; ok {
		bc.lru.MoveToFront(el)
		bc.hits++
		return el.Value.(*blockCacheEntry).data, true
	}
	bc.miss++
	return nil, false
}

// put stores data (ownership transferred) under bn, evicting the least
// recently used entry when over capacity.
func (bc *blockCache) put(bn uint64, data []byte) {
	if bc == nil || len(data) == 0 {
		return
	}
	bc.mu.Lock()
	defer bc.mu.Unlock()
	if el, ok := bc.items[bn]; ok {
		el.Value.(*blockCacheEntry).data = data
		bc.lru.MoveToFront(el)
		return
	}
	el := bc.lru.PushFront(&blockCacheEntry{bn: bn, data: data})
	bc.items[bn] = el
	for bc.lru.Len() > bc.max {
		back := bc.lru.Back()
		if back == nil {
			break
		}
		ent := back.Value.(*blockCacheEntry)
		delete(bc.items, ent.bn)
		bc.lru.Remove(back)
	}
}

// invalidateRange drops every cached block in [first, last].
func (bc *blockCache) invalidateRange(first, last uint64) {
	if bc == nil || last < first {
		return
	}
	bc.mu.Lock()
	defer bc.mu.Unlock()
	if last-first > uint64(len(bc.items))*2 {
		// Replacing most of the container (e.g. formatting): wipe.
		bc.lru.Init()
		bc.items = make(map[uint64]*list.Element, bc.max/4+1)
		return
	}
	for bn := first; bn <= last; bn++ {
		if el, ok := bc.items[bn]; ok {
			delete(bc.items, bn)
			bc.lru.Remove(el)
		}
	}
}

// blockCacheStats exposes hit/miss counters for probes and tests.
func (c *Container) blockCacheStats() (hits, misses uint64) {
	if c.cache == nil {
		return 0, 0
	}
	c.cache.mu.Lock()
	defer c.cache.mu.Unlock()
	return c.cache.hits, c.cache.miss
}

type omapCacheKey struct {
	tree uint64
	oid  uint64
	xid  uint64
}

// invalidateForWrite drops cached blocks covered by a write at off/len and
// clears the OMAP lookup cache.  Called from boundedWriter after each write.
func (c *Container) invalidateForWrite(off int64, n int) {
	bs := uint64(4096)
	if c.sb != nil && c.sb.blockSize != 0 {
		bs = uint64(c.sb.blockSize)
	}
	if off < 0 || n <= 0 {
		return
	}
	first := uint64(off) / bs
	last := (uint64(off) + uint64(n) - 1) / bs
	c.cache.invalidateRange(first, last)
	c.omapMu.Lock()
	if c.omapCache != nil {
		c.omapCache = make(map[omapCacheKey]uint64, 1024)
	}
	c.omapMu.Unlock()
}
