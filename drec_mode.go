package filesystem_apfs

// drec_mode.go — case-sensitive directory-entry (J_DIR_REC) key support.
//
// APFS uses two on-disk shapes for directory-entry keys:
//
//   - hashed   (j_drec_hashed_key_t), used when the volume is case-insensitive
//              or normalization-insensitive (APSB incompat & (0x1|0x8) != 0):
//              j_key(8) + u32 (name_len | hash<<10) + name + NUL
//   - unhashed (j_drec_key_t), used otherwise (case-sensitive volumes, e.g.
//              every iOS rootfs: APSB incompat == 0):
//              j_key(8) + u16 name_len + name + NUL
//
// Modified by the imag-apfs fork (2026-12-30): upstream only emitted the
// hashed shape, which corrupts case-sensitive trees (rustyAPFS reports e.g.
// "field out of bounds: 10+40979 > 31" on a hashed drec inserted into an
// iOS rootfs directory).

import "encoding/binary"

const (
	apfsIncompatCaseInsensitive          uint64 = 0x1
	apfsIncompatNormalizationInsensitive uint64 = 0x8
)

// hashedDrecKeys reports whether this volume uses the hashed drec key shape.
func (v *Volume) hashedDrecKeys() bool {
	if v.apsb == nil {
		return true
	}
	return v.apsb.incompatFeatures&(apfsIncompatCaseInsensitive|apfsIncompatNormalizationInsensitive) != 0
}

// encodeDrecKeyMode serialises a J_DIR_REC key in the requested shape.
func encodeDrecKeyMode(parentOID uint64, name string, hashed bool) []byte {
	tail := append([]byte(name), 0)
	if hashed {
		k := make([]byte, 12+len(tail))
		binary.LittleEndian.PutUint64(k[0:8], objKeyHeader(parentOID, jTypeDirRec))
		hash := drecNameHash(name)
		binary.LittleEndian.PutUint32(k[8:12], uint32(len(tail))|(hash<<10))
		copy(k[12:], tail)
		return k
	}
	k := make([]byte, 10+len(tail))
	binary.LittleEndian.PutUint64(k[0:8], objKeyHeader(parentOID, jTypeDirRec))
	binary.LittleEndian.PutUint16(k[8:10], uint16(len(tail)))
	copy(k[10:], tail)
	return k
}

// drecKey builds a J_DIR_REC key for this volume's case/normalization mode.
func (v *Volume) drecKey(parentOID uint64, name string) []byte {
	return encodeDrecKeyMode(parentOID, name, v.hashedDrecKeys())
}

// isHashedDrecKey classifies a J_DIR_REC key by its own length. The two
// shapes cannot both describe the same slice: hashed implies
// len == 12+(u32&0x3FF) and unhashed implies len == 10+u16; if both held, the
// difference of the two length fields would have to equal 2 while it is
// always a multiple of 1024. So the classification is unambiguous for
// well-formed keys.
func isHashedDrecKey(k []byte) bool {
	if len(k) < 12 {
		return false
	}
	if int(binary.LittleEndian.Uint32(k[8:12])&0x3FF)+12 == len(k) {
		return true
	}
	if len(k) >= 10 && int(binary.LittleEndian.Uint16(k[8:10]))+10 == len(k) {
		return false
	}
	return true // malformed: keep legacy hashed interpretation
}
