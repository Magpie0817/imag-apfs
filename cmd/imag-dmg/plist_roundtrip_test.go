package main

import (
	"bytes"
	"os"
	"testing"
)

// TestPlistRoundTrip checks that parsing the resource-fork plist of the
// iOS 12.0 OS dmg and writing it back reproduces every byte (formatting
// included). Skipped when the local IPSW / sample is not present.
func TestPlistRoundTrip(t *testing.T) {
	ipsw := os.Getenv("IMAG_IPSW")
	if ipsw == "" {
		ipsw = `D:/Dev/ipsw/iPhone_7_12.0_16A366_Restore.ipsw`
	}
	entry := "048-09162-232.dmg"
	if _, err := os.Stat(ipsw); err != nil {
		t.Skip("IPSW not present")
	}
	s, err := openDmgSource(ipsw, entry)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	koly := make([]byte, 512)
	if _, err := s.ra.ReadAt(koly, s.size-512); err != nil {
		t.Fatal(err)
	}
	xmlOff := int64(be64(koly[216:224]))
	xmlLen := int64(be64(koly[224:232]))
	xmlBytes, err := s.readAt(xmlOff, xmlLen)
	if err != nil {
		t.Fatal(err)
	}
	root, err := parsePlist(xmlBytes)
	if err != nil {
		t.Fatal(err)
	}
	out := writePlist(root)
	if !bytes.Equal(out, xmlBytes) {
		// report first difference
		n := len(out)
		if len(xmlBytes) < n {
			n = len(xmlBytes)
		}
		diff := -1
		for i := 0; i < n; i++ {
			if out[i] != xmlBytes[i] {
				diff = i
				break
			}
		}
		if diff < 0 {
			diff = n
		}
		lo := diff - 40
		if lo < 0 {
			lo = 0
		}
		hi := diff + 60
		if hi > n {
			hi = n
		}
		t.Fatalf("round-trip mismatch: orig %d bytes, written %d bytes, first diff at %d\norig: %q\nwrite: %q",
			len(xmlBytes), len(out), diff, xmlBytes[lo:hi], out[lo:hi])
	}
}
