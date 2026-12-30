# imag-apfs (fork of go-filesystems/apfs)

This repository is a fork of [go-filesystems/apfs](https://github.com/go-filesystems/apfs)
(upstream base: `46a92e3`, tag `v0.8.13`, 2026-12-23), maintained as part of the
iMag project's Windows-native iPhone tooling.

- Upstream: https://github.com/go-filesystems/apfs
- Fork:     https://github.com/Magpie0817/imag-apfs
- License:  BSD-3-Clause (see `LICENSE`; original copyright notices retained;
  modifications in this fork are provided under the same BSD-3-Clause terms)

The fork is not affiliated with or endorsed by the upstream authors.

## Why a fork

The upstream library can **read** real Apple APFS images, including the iOS 12
rootfs (multi-chunk container, case-sensitive volume, decmpfs-compressed
binaries), but its **write** path is scoped to small synthetic containers
(single 128 MiB chunk, hashed directory records, trees of a few hundred
entries).  The iMag project needs to edit real iPhone rootfs images on Windows
(`custom firmware` / Ping-Pong-style rootfs injection), which requires:

1. fixes for layouts that only show up on real Apple images;
2. a multi-chunk spaceman allocator (chunk 0..N bitmaps in CIBs);
3. case-sensitive directory records (unhashed `j_drec_key_t`) on write;
4. reliable B-tree/OMAP/checkpoint commits on real, large, multi-level trees
   (iOS 12 rootfs FS tree: 4 levels, 35,478 nodes, 677,484 entries, 35 chunks);
5. a CLI (`cmd/imag-apfs`) and, later, a C-portable core (plain byte layouts,
   no reflection, documented algorithms) to keep the door open for a C engine.

## Modifications so far

- **decmpfs type 4** (`compress.go`): accept Apple's real resource-fork layout
  (verified on iOS 12 `launchd` 310,992 B and `CommCenter` 26,111,456 B):
  num_blocks at `dataOffset+4`, descriptor pairs at `dataOffset+8`, offsets
  relative to `0x104`, raw chunks prefixed with `0xFF`.  The legacy 16-byte
  header layout is kept as a fallback.  `ReadFileTransparent` now decodes the
  real files above end-to-end.
- **Real-rootfs write support (first milestone, verified on iOS 12.0 rootfs)**:
  - `drec_mode.go` + `fs.go`/`obj.go`: case-sensitive volumes (`APSB incompat
    & 0x9 == 0`, every iOS rootfs) now get unhashed `j_drec_key_t`
    (`j_key + u16 name_len + name + NUL`) on create/rename/delete/lookup, and
    `compareFSKey` orders hashed and unhashed drec keys by their own shape.
    `readAPSB` records `apfs_incompatible_features`.
  - `alloc_chunks.go` + `create.go`: multi-chunk spaceman allocator. Resolves
    the live spaceman through the checkpoint-map, reads the CIB list, finds
    the first chunk with a contiguous run of `n` free bits in its raw chunk
    bitmap, sets the bits, decrements `ci_free_count` and
    `sm_dev[0].sm_free_count`, and seals the rewritten blocks.
    `markBlocksAllocated` is chunk-aware and idempotent (no double count).
  - `multilevel.go`: non-root internal FS-tree nodes are written with object
    type `BTREE_NODE` (0x3) instead of `BTREE` (0x2); only the tree root
    carries `BTREE`.
  - Verified: `CreateFile("/imagxhci_probe.txt", 37 B)` + `Commit()` on a copy
    of the 4.6 GB iOS 12.0 rootfs, then read back both by this library and by
    an independent Rust implementation (rustyAPFS v1.0.1 `ls` / `cat`):
    file present with mode 0644, parent 2, correct content, rest of the tree
    intact (`cat /imagxhci_probe.txt` matches).
  - Still slow on real images: CreateFile takes ~106 s (tree walk/rebuild is
    O(whole tree) with uncached block reads) — caching is the next step.
- (planned) `cmd/imag-apfs` CLI: `info`, `free`, `ls`, `cat`, `create`,
  `overwrite`, `extract`, plus UDIF (DMG) read/write on top.

## Build

```bash
export GOROOT=D:/Dev/tools/go GOPATH=D:/Dev/gopath GOFLAGS=-mod=mod GOPROXY=off
go build ./...
go test -run 'Decmpfs|Rsrc|Compress' -count=1 .
```

Test image used during development: iOS 12.0 (16A366) iPhone9,1 rootfs raw
APFS partition, 4,603,252,736 bytes (`D:/Dev/apfs_research/rootfs12_apfs.bin`,
rebuildable from the IPSW with `turduswin/tools/winutils/apfs_proto/udif`).
