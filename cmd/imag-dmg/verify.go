package main

// verify.go — structural verification of a UDIF image (and optional byte
// comparison of the APFS partition against a raw image).

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"hash/crc32"
	"io"
	"os"
)

func openPlainDmg(path string) (*dmgSource, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &dmgSource{ipswFile: f, ra: f, size: fi.Size(), entry: path}, nil
}

// chunkRaw returns the uncompressed bytes of one chunk descriptor.
func (s *dmgSource) chunkRaw(d []byte, c int) ([]byte, uint32, error) {
	off := 204 + c*40
	ct := be32(d[off:])
	comment := be32(d[off+4:])
	_ = comment
	sector := be64(d[off+8:])
	count := be64(d[off+16:])
	coff := be64(d[off+24:])
	clen := be64(d[off+32:])
	rawLen := int(count * 512)
	switch ct {
	case chunkTypeTerm, chunkTypeComment:
		return nil, ct, nil
	case chunkTypeZero:
		raw := make([]byte, rawLen)
		return raw, ct, nil
	case chunkTypeRaw:
		if uint64(rawLen) != clen {
			return nil, ct, fmt.Errorf("chunk %d: raw length %d != sector bytes %d", c, clen, rawLen)
		}
		raw, err := s.readAt(int64(coff), int64(clen))
		return raw, ct, err
	case chunkTypeZlib:
		comp, err := s.readAt(int64(coff), int64(clen))
		if err != nil {
			return nil, ct, err
		}
		zr, err := zlib.NewReader(bytes.NewReader(comp))
		if err != nil {
			return nil, ct, fmt.Errorf("chunk %d (sector %d): zlib: %w", c, sector, err)
		}
		raw, err := io.ReadAll(zr)
		zerr := zr.Close()
		if err != nil {
			return nil, ct, fmt.Errorf("chunk %d: inflate: %w", c, err)
		}
		if zerr != nil {
			return nil, ct, zerr
		}
		if len(raw) != rawLen {
			return nil, ct, fmt.Errorf("chunk %d: inflated %d bytes, want %d", c, len(raw), rawLen)
		}
		return raw, ct, nil
	default:
		return nil, ct, fmt.Errorf("chunk %d: unknown type %#x", c, ct)
	}
}

func cmdVerify(path, comparePath string) error {
	s, err := openPlainDmg(path)
	if err != nil {
		return err
	}
	defer s.Close()
	bl, koly, err := loadBlkx(s)
	if err != nil {
		return err
	}
	fails := 0
	report := func(ok bool, f string, a ...interface{}) {
		status := "OK  "
		if !ok {
			status = "FAIL"
			fails++
		}
		fmt.Printf("[%s] %s\n", status, fmt.Sprintf(f, a...))
	}

	dataForkLen := be64(koly[32:40])
	crcData := crc32.NewIEEE()
	if err := copyN(crcData, io.NewSectionReader(s.ra, 0, int64(dataForkLen)), int64(dataForkLen)); err != nil {
		return err
	}
	report(crcData.Sum32() == be32(koly[88:92]), "data fork crc32: computed %08x, koly %08x", crcData.Sum32(), be32(koly[88:92]))

	master := crc32.NewIEEE()
	for _, e := range bl.blkx.vals {
		d := e.dictGet("Data").data
		master.Write(d[72:76])
	}
	report(master.Sum32() == be32(koly[360:364]), "master checksum: computed %08x, koly %08x", master.Sum32(), be32(koly[360:364]))

	var cmpFile *os.File
	if comparePath != "" {
		cmpFile, err = os.Open(comparePath)
		if err != nil {
			return err
		}
		defer cmpFile.Close()
	}

	for i, e := range bl.blkx.vals {
		d := e.dictGet("Data").data
		n := int(be32(d[200:204]))
		crcPart := crc32.NewIEEE()
		cmpOK := true
		cmpOff := int64(0)
		zlibN, rawN, zeroN := 0, 0, 0
		for c := 0; c < n; c++ {
			ct := be32(d[204+c*40:])
			if ct == chunkTypeTerm {
				break
			}
			if ct == chunkTypeComment {
				continue
			}
			raw, _, cerr := s.chunkRaw(d, c)
			if cerr != nil {
				report(false, "blkx[%d] %q: %v", i, blkxName(e), cerr)
				break
			}
			switch ct {
			case chunkTypeZlib:
				zlibN++
			case chunkTypeRaw:
				rawN++
			case chunkTypeZero:
				zeroN++
			}
			if ct != chunkTypeZero {
				crcPart.Write(raw)
			}
			if cmpFile != nil && i == bl.apfsIx {
				want := make([]byte, len(raw))
				if _, rerr := cmpFile.ReadAt(want, cmpOff); rerr != nil {
					return fmt.Errorf("compare file read at %d: %w", cmpOff, rerr)
				}
				if !bytes.Equal(raw, want) {
					if cmpOK {
						report(false, "blkx[%d] chunk %d (offset %d) differs from %s", i, c, cmpOff, comparePath)
					}
					cmpOK = false
				}
				cmpOff += int64(len(raw))
			}
		}
		report(crcPart.Sum32() == be32(d[72:76]), "blkx[%d] %q: chunks=%d (zlib=%d raw=%d zero=%d) raw-crc32 %08x, header %08x",
			i, blkxName(e), n, zlibN, rawN, zeroN, crcPart.Sum32(), be32(d[72:76]))
		if cmpFile != nil && i == bl.apfsIx {
			report(cmpOK, "blkx[%d] APFS raw content matches %s (%d bytes compared)", i, comparePath, cmpOff)
		}
	}
	if fails > 0 {
		return fmt.Errorf("%d check(s) failed", fails)
	}
	fmt.Println("all checks passed")
	return nil
}
