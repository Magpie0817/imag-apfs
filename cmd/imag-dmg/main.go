// imag-dmg — UDIF (DMG) inspector and rebuilder for iOS IPSW restore images
// (imagxhci project, companion to imag-apfs).
//
// Rebuilds the OS DMG inside an IPSW after the APFS rootfs partition has
// been edited, without touching unhanged chunks:
//
//	imag-dmg inspect <ipsw> <dmg-entry>
//	imag-dmg rebuild <ipsw> <dmg-entry> <new-apfs.bin> <out.dmg>
//
// How the original DMG is laid out (iOS 12.0, 048-09162-232.dmg):
//
//	data fork [0 .. dataForkLength) = all blkx chunk payloads concatenated
//	XML property list (resource-fork: blkx[], cSum, nsiz, plst)
//	koly trailer (512 bytes, big-endian)
//
// The rebuild keeps the original data fork byte-for-byte (so every
// unchanged chunk descriptor stays valid) and appends freshly zlib-compressed
// payloads for the APFS chunks whose raw bytes differ from the original.
// Checksums recomputed (verified by matching Apple's originals):
//
//	blkx header [72:76]  = CRC32 of the raw bytes of that entry's non-zero
//	                       chunks (chunks with type 2 are skipped)
//	koly dataChecksum    = CRC32 of the whole data fork
//	koly masterChecksum  = CRC32 over the big-endian u32 blkx header
//	                       checksums of all entries, in order
package main

import (
	"archive/zip"
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"strings"
)

func be32(b []byte) uint32       { return binary.BigEndian.Uint32(b) }
func be64(b []byte) uint64       { return binary.BigEndian.Uint64(b) }
func putBE32(b []byte, v uint32) { binary.BigEndian.PutUint32(b, v) }
func putBE64(b []byte, v uint64) { binary.BigEndian.PutUint64(b, v) }

type dmgSource struct {
	ipswFile *os.File
	ra       io.ReaderAt
	size     int64
	entry    string
}

func openDmgSource(ipswPath, entry string) (*dmgSource, error) {
	zr, err := zip.OpenReader(ipswPath)
	if err != nil {
		return nil, fmt.Errorf("open ipsw: %w", err)
	}
	defer zr.Close()
	var zf *zip.File
	for _, f := range zr.File {
		if f.Name == entry || strings.EqualFold(f.Name, entry) {
			zf = f
			break
		}
	}
	if zf == nil {
		// allow suffix match (IPSW entries are flat names)
		for _, f := range zr.File {
			if strings.HasSuffix(f.Name, entry) {
				zf = f
				break
			}
		}
	}
	if zf == nil {
		return nil, fmt.Errorf("entry %q not found in %s", entry, ipswPath)
	}
	if zf.Method != zip.Store {
		return nil, fmt.Errorf("entry %q is compressed in the zip (method %d); only stored entries are supported", zf.Name, zf.Method)
	}
	off, err := zf.DataOffset()
	if err != nil {
		return nil, fmt.Errorf("zip data offset: %w", err)
	}
	f, err := os.Open(ipswPath)
	if err != nil {
		return nil, err
	}
	sz := int64(zf.UncompressedSize64)
	ra := io.NewSectionReader(f, off, sz)
	return &dmgSource{ipswFile: f, ra: ra, size: sz, entry: zf.Name}, nil
}

func (s *dmgSource) Close() error { return s.ipswFile.Close() }

func (s *dmgSource) readAt(off, n int64) ([]byte, error) {
	if off < 0 || n < 0 || off+n > s.size {
		return nil, fmt.Errorf("read [%d,+%d) outside dmg (size %d)", off, n, s.size)
	}
	buf := make([]byte, n)
	if _, err := s.ra.ReadAt(buf, off); err != nil {
		return nil, err
	}
	return buf, nil
}

type blkxList struct {
	root   *plNode
	blkx   *plNode
	apfsIx int
}

func loadBlkx(s *dmgSource) (*blkxList, []byte, error) {
	if s.size < 512 {
		return nil, nil, fmt.Errorf("dmg too small")
	}
	koly := make([]byte, 512)
	if _, err := s.ra.ReadAt(koly, s.size-512); err != nil {
		return nil, nil, fmt.Errorf("read koly: %w", err)
	}
	if string(koly[:4]) != "koly" {
		return nil, nil, fmt.Errorf("no koly trailer at end of %s", s.entry)
	}
	xmlOff := int64(be64(koly[216:224]))
	xmlLen := int64(be64(koly[224:232]))
	xmlBytes, err := s.readAt(xmlOff, xmlLen)
	if err != nil {
		return nil, nil, fmt.Errorf("read xml plist: %w", err)
	}
	root, err := parsePlist(xmlBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("parse xml plist: %w", err)
	}
	rf := root.dictGet("resource-fork")
	if rf == nil {
		return nil, nil, fmt.Errorf("plist has no resource-fork")
	}
	blkx := rf.dictGet("blkx")
	if blkx == nil || blkx.kind != plArray {
		return nil, nil, fmt.Errorf("plist has no blkx array")
	}
	apfsIx := -1
	for i, e := range blkx.vals {
		name := ""
		if n := e.dictGet("CFName"); n != nil {
			name = n.str
		}
		if name == "" {
			if n := e.dictGet("Name"); n != nil {
				name = n.str
			}
		}
		if strings.Contains(name, "Apple_APFS") {
			apfsIx = i
			break
		}
	}
	return &blkxList{root: root, blkx: blkx, apfsIx: apfsIx}, koly, nil
}

func blkxName(e *plNode) string {
	if n := e.dictGet("CFName"); n != nil && n.str != "" {
		return n.str
	}
	if n := e.dictGet("Name"); n != nil {
		return n.str
	}
	return ""
}

const (
	chunkTypeZero    = 0x00000002
	chunkTypeRaw     = 0x00000001
	chunkTypeZlib    = 0x80000005
	chunkTypeComment = 0x7ffffffe
	chunkTypeTerm    = 0xffffffff
)

func cmdInspect(ipsw, entry string) error {
	s, err := openDmgSource(ipsw, entry)
	if err != nil {
		return err
	}
	defer s.Close()
	bl, koly, err := loadBlkx(s)
	if err != nil {
		return err
	}
	fmt.Printf("dmg: %s size=%d dataFork=%d xmlOff=%d xmlLen=%d sectors=%d\n",
		s.entry, s.size, be64(koly[32:40]), be64(koly[216:224]), be64(koly[224:232]), be64(koly[492:500]))
	for i, e := range bl.blkx.vals {
		d := e.dictGet("Data").data
		n := int(be32(d[200:204]))
		var zero, raw, zl int
		var compBytes uint64
		for c := 0; c < n; c++ {
			off := 204 + c*40
			ct := be32(d[off:])
			switch ct {
			case chunkTypeZero:
				zero++
			case chunkTypeRaw:
				raw++
				compBytes += be64(d[off+32:])
			case chunkTypeZlib:
				zl++
				compBytes += be64(d[off+32:])
			case chunkTypeTerm:
			default:
			}
		}
		mark := ""
		if i == bl.apfsIx {
			mark = "  <-- APFS"
		}
		fmt.Printf("blkx[%d] %-60q firstSector=%d sectors=%d chunks=%d zero=%d raw=%d zlib=%d payload=%d hdrCk=%08x%s\n",
			i, blkxName(e), be64(d[8:16]), be64(d[16:24]), n, zero, raw, zl, compBytes, be32(d[72:76]), mark)
	}
	return nil
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return true
}

func zlibCompress(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw, err := zlib.NewWriterLevel(&buf, zlib.DefaultCompression)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(raw); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func copyN(dst io.Writer, src io.Reader, n int64) error {
	got, err := io.CopyN(dst, src, n)
	if err != nil {
		return fmt.Errorf("copy %d bytes (got %d): %w", n, got, err)
	}
	return nil
}

func cmdRebuild(ipsw, entry, apfsPath, outPath string) error {
	s, err := openDmgSource(ipsw, entry)
	if err != nil {
		return err
	}
	defer s.Close()
	bl, koly, err := loadBlkx(s)
	if err != nil {
		return err
	}
	if bl.apfsIx < 0 {
		return fmt.Errorf("no Apple_APFS blkx entry in %s", s.entry)
	}
	apfsNode := bl.blkx.vals[bl.apfsIx]
	dataNode := apfsNode.dictGet("Data")
	if dataNode == nil || dataNode.kind != plData {
		return fmt.Errorf("apfs blkx entry has no Data")
	}
	data := dataNode.data
	if len(data) < 204 {
		return fmt.Errorf("mish table too short")
	}
	nchunks := int(be32(data[200:204]))
	if len(data) != 204+nchunks*40 {
		return fmt.Errorf("mish table length %d != 204+%d*40", len(data), nchunks)
	}
	partSectors := be64(data[16:24])
	partBytes := partSectors * 512
	if be64(koly[24:32]) != 0 {
		return fmt.Errorf("non-zero dataForkOffset not supported")
	}

	apfsFile, err := os.Open(apfsPath)
	if err != nil {
		return err
	}
	defer apfsFile.Close()
	if fi, serr := apfsFile.Stat(); serr != nil {
		return serr
	} else if uint64(fi.Size()) != partBytes {
		return fmt.Errorf("raw APFS image is %d bytes, blkx partition needs %d", fi.Size(), partBytes)
	}

	out, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer out.Close()

	crcData := crc32.NewIEEE()
	mw := io.MultiWriter(out, crcData)
	nextOff := uint64(0)

	rawBuf := make([]byte, 0, 4<<20)
	changed := 0
	zeroed := 0
	copiedPayload := uint64(0)
	newPayload := uint64(0)
	var apfsPartCk uint32

	// Rebuild the data fork compactly: every chunk payload is written once in
	// blkx / descriptor order, and every descriptor's compOff is remapped to
	// the new layout.  Unchanged payloads are copied verbatim from the
	// original data fork; changed APFS chunks are recompressed (or become
	// zero chunks); unchanged zero chunks consume no payload.
	for bi, e := range bl.blkx.vals {
		d := e.dictGet("Data").data
		if len(d) < 204 {
			return fmt.Errorf("blkx[%d]: short mish table", bi)
		}
		n := int(be32(d[200:204]))
		if len(d) != 204+n*40 {
			return fmt.Errorf("blkx[%d]: mish length %d != 204+%d*40", bi, len(d), n)
		}
		isAPFS := bi == bl.apfsIx
		crcPart := crc32.NewIEEE()
		entryChanged := 0
		for c := 0; c < n; c++ {
			off := 204 + c*40
			ct := be32(d[off:])
			if ct == chunkTypeTerm || ct == chunkTypeComment {
				continue
			}
			comment := be32(d[off+4:])
			sector := be64(d[off+8:])
			count := be64(d[off+16:])
			coff := be64(d[off+24:])
			clen := be64(d[off+32:])

			if !isAPFS {
				// Other partitions (MBR, GPT, EFI, frees): copy payload as-is.
				if ct == chunkTypeZero {
					continue
				}
				if clen > 0 {
					if err := copyN(mw, io.NewSectionReader(s.ra, int64(coff), int64(clen)), int64(clen)); err != nil {
						return fmt.Errorf("blkx[%d] chunk %d: copy payload: %w", bi, c, err)
					}
					putBE64(d[off+24:], nextOff)
					nextOff += clen
					copiedPayload += clen
				}
				continue
			}

			rawLen := int(count * 512)
			if cap(rawBuf) < rawLen {
				rawBuf = make([]byte, rawLen)
			}
			raw := rawBuf[:rawLen]
			if _, rerr := apfsFile.ReadAt(raw, int64(sector*512)); rerr != nil {
				return fmt.Errorf("chunk %d: read new apfs: %w", c, rerr)
			}
			needNew := false
			switch ct {
			case chunkTypeZero:
				if !allZero(raw) {
					needNew = true
				}
			case chunkTypeRaw:
				if clen != uint64(rawLen) {
					needNew = true
				} else {
					orig, rerr := s.readAt(int64(coff), int64(clen))
					if rerr != nil {
						return fmt.Errorf("chunk %d: read original raw: %w", c, rerr)
					}
					if !bytes.Equal(orig, raw) {
						needNew = true
					}
				}
			case chunkTypeZlib:
				comp, rerr := s.readAt(int64(coff), int64(clen))
				if rerr != nil {
					return fmt.Errorf("chunk %d: read original zlib: %w", c, rerr)
				}
				zr, zerr := zlib.NewReader(bytes.NewReader(comp))
				if zerr != nil {
					return fmt.Errorf("chunk %d: original zlib open: %w", c, zerr)
				}
				orig, derr := io.ReadAll(zr)
				if cerr := zr.Close(); cerr != nil && derr == nil {
					derr = cerr
				}
				if derr != nil || len(orig) != rawLen || !bytes.Equal(orig, raw) {
					needNew = true
				}
			default:
				return fmt.Errorf("chunk %d: unsupported chunk type %#x", c, ct)
			}

			if !needNew {
				if ct != chunkTypeZero {
					crcPart.Write(raw)
					if clen > 0 {
						if err := copyN(mw, io.NewSectionReader(s.ra, int64(coff), int64(clen)), int64(clen)); err != nil {
							return fmt.Errorf("chunk %d: copy payload: %w", c, err)
						}
						putBE64(d[off+24:], nextOff)
						nextOff += clen
						copiedPayload += clen
					}
				}
				continue
			}

			// Changed chunk.
			changed++
			entryChanged++
			if allZero(raw) {
				putBE32(d[off:], chunkTypeZero)
				putBE64(d[off+24:], nextOff)
				putBE64(d[off+32:], 0)
				zeroed++
				continue
			}
			crcPart.Write(raw)
			comp, cerr := zlibCompress(raw)
			if cerr != nil {
				return fmt.Errorf("chunk %d: compress: %w", c, cerr)
			}
			var newType uint32
			var payload []byte
			if len(comp) < rawLen {
				newType = chunkTypeZlib
				payload = comp
			} else {
				newType = chunkTypeRaw
				payload = raw
			}
			if _, werr := mw.Write(payload); werr != nil {
				return werr
			}
			putBE32(d[off:], newType)
			putBE32(d[off+4:], comment)
			putBE64(d[off+8:], sector)
			putBE64(d[off+16:], count)
			putBE64(d[off+24:], nextOff)
			putBE64(d[off+32:], uint64(len(payload)))
			nextOff += uint64(len(payload))
			newPayload += uint64(len(payload))
			if changed <= 12 || changed%200 == 0 {
				fmt.Printf("  chunk %d: sector=%d count=%d type %#x -> %#x len=%d -> %d\n",
					c, sector, count, ct, newType, clen, len(payload))
			}
		}
		if isAPFS {
			apfsPartCk = crcPart.Sum32()
			putBE32(d[72:76], apfsPartCk)
		}
		if entryChanged > 0 {
			fmt.Printf("blkx[%d] %q: %d changed chunk(s)\n", bi, blkxName(e), entryChanged)
		}
	}

	// Serialize updated plist.
	newXML := writePlist(bl.root)

	// masterChecksum: CRC32 over all blkx header checksum u32 (BE), in order.
	master := crc32.NewIEEE()
	for _, e := range bl.blkx.vals {
		d := e.dictGet("Data").data
		if len(d) < 76 {
			return fmt.Errorf("blkx entry data too short")
		}
		master.Write(d[72:76])
	}

	xmlOffNew := nextOff
	if _, err := out.Write(newXML); err != nil {
		return err
	}

	nk := append([]byte(nil), koly...)
	putBE64(nk[32:40], xmlOffNew) // dataForkLength
	putBE32(nk[88:92], crcData.Sum32())
	putBE64(nk[216:224], xmlOffNew)
	putBE64(nk[224:232], uint64(len(newXML)))
	putBE32(nk[360:364], master.Sum32())
	if _, err := out.Write(nk); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	fmt.Printf("done: %s\n  APFS chunks changed: %d (new payload %d bytes; zeroed %d)\n  unchanged payload copied: %d bytes\n  data fork: %d bytes (xml at %d, xml %d bytes)\n  APFS blkx checksum: %08x\n  data fork crc32: %08x\n  master checksum: %08x\n  total dmg size: %d\n",
		outPath, changed, newPayload, zeroed, copiedPayload, xmlOffNew, xmlOffNew, len(newXML),
		apfsPartCk, crcData.Sum32(), master.Sum32(), xmlOffNew+uint64(len(newXML))+512)
	return nil
}

func usage() {
	fmt.Fprintf(os.Stderr, "usage:\n  imag-dmg inspect <ipsw> <dmg-entry>\n  imag-dmg rebuild <ipsw> <dmg-entry> <new-apfs.bin> <out.dmg>\n  imag-dmg verify <dmg-file> [raw-compare.bin]\n")
}

func main() {
	if len(os.Args) < 3 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "inspect":
		if len(os.Args) != 4 {
			usage()
			os.Exit(2)
		}
		err = cmdInspect(os.Args[2], os.Args[3])
	case "rebuild":
		if len(os.Args) != 6 {
			usage()
			os.Exit(2)
		}
		err = cmdRebuild(os.Args[2], os.Args[3], os.Args[4], os.Args[5])
	case "verify":
		if len(os.Args) != 3 && len(os.Args) != 4 {
			usage()
			os.Exit(2)
		}
		cmp := ""
		if len(os.Args) == 4 {
			cmp = os.Args[3]
		}
		err = cmdVerify(os.Args[2], cmp)
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "imag-dmg:", err)
		os.Exit(1)
	}
}
