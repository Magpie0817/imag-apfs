// imag-ipsw — tiny IPSW (zip) utility for custom firmware builds
// (imagxhci project).
//
//	imag-ipsw list <in.ipsw>
//	imag-ipsw extract <in.ipsw> <entry> <out-file>
//	imag-ipsw replace <in.ipsw> <entry> <new-file> <out.ipsw>
//
// replace rebuilds the archive entry by entry (all other entries keep
// their compression method and contents). The replacement entry is stored
// uncompressed, matching Apple's own OS dmg entry layout.
package main

import (
	"archive/zip"
	"fmt"
	"io"
	"os"
	"strings"
)

func usage() {
	fmt.Fprintf(os.Stderr, "usage:\n  imag-ipsw list <in.ipsw>\n  imag-ipsw extract <in.ipsw> <entry> <out-file>\n  imag-ipsw replace <in.ipsw> <entry> <new-file> <out.ipsw>\n")
}

func findEntry(files []*zip.File, name string) *zip.File {
	for _, f := range files {
		if f.Name == name || strings.EqualFold(f.Name, name) {
			return f
		}
	}
	for _, f := range files {
		if strings.HasSuffix(f.Name, name) {
			return f
		}
	}
	return nil
}

func cmdList(path string) error {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer zr.Close()
	for _, f := range zr.File {
		m := "store"
		if f.Method != zip.Store {
			m = "deflate"
		}
		fmt.Printf("%12d  %-9s %s\n", f.UncompressedSize64, m, f.Name)
	}
	return nil
}

func cmdExtract(ipsw, entry, outPath string) error {
	zr, err := zip.OpenReader(ipsw)
	if err != nil {
		return err
	}
	defer zr.Close()
	zf := findEntry(zr.File, entry)
	if zf == nil {
		return fmt.Errorf("entry %q not found", entry)
	}
	rc, err := zf.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.Create(outPath)
	if err != nil {
		return err
	}
	defer out.Close()
	n, err := io.Copy(out, rc)
	if err != nil {
		return err
	}
	fmt.Printf("extracted %s -> %s (%d bytes)\n", zf.Name, outPath, n)
	return out.Close()
}

func cmdReplace(ipsw, entry, newFile, outPath string) error {
	zr, err := zip.OpenReader(ipsw)
	if err != nil {
		return err
	}
	defer zr.Close()
	target := findEntry(zr.File, entry)
	if target == nil {
		return fmt.Errorf("entry %q not found", entry)
	}
	fi, err := os.Stat(newFile)
	if err != nil {
		return err
	}
	nf, err := os.Open(newFile)
	if err != nil {
		return err
	}
	defer nf.Close()

	out, err := os.Create(outPath)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(out)
	replaced := false
	for _, f := range zr.File {
		if f == target {
			hdr := &zip.FileHeader{
				Name:     f.Name,
				Method:   zip.Store,
				Modified: f.Modified,
			}
			hdr.UncompressedSize64 = uint64(fi.Size())
			w, err := zw.CreateHeader(hdr)
			if err != nil {
				out.Close()
				return err
			}
			if _, err := io.Copy(w, nf); err != nil {
				out.Close()
				return fmt.Errorf("write replacement entry: %w", err)
			}
			replaced = true
			continue
		}
		hdr := &zip.FileHeader{
			Name:     f.Name,
			Method:   f.Method,
			Modified: f.Modified,
		}
		if f.Method == zip.Store {
			hdr.UncompressedSize64 = f.UncompressedSize64
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			out.Close()
			return err
		}
		rc, err := f.Open()
		if err != nil {
			out.Close()
			return err
		}
		if _, err := io.Copy(w, rc); err != nil {
			rc.Close()
			out.Close()
			return fmt.Errorf("copy %s: %w", f.Name, err)
		}
		rc.Close()
	}
	if !replaced {
		out.Close()
		return fmt.Errorf("replacement did not happen")
	}
	if err := zw.Close(); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	st, _ := os.Stat(outPath)
	fmt.Printf("wrote %s (%d bytes), replaced entry %s (%d bytes)\n", outPath, st.Size(), target.Name, fi.Size())
	return nil
}

func main() {
	if len(os.Args) < 3 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "list":
		err = cmdList(os.Args[2])
	case "extract":
		if len(os.Args) != 5 {
			usage()
			os.Exit(2)
		}
		err = cmdExtract(os.Args[2], os.Args[3], os.Args[4])
	case "replace":
		if len(os.Args) != 6 {
			usage()
			os.Exit(2)
		}
		err = cmdReplace(os.Args[2], os.Args[3], os.Args[4], os.Args[5])
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "imag-ipsw:", err)
		os.Exit(1)
	}
}
