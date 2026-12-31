// imag-apfs — Windows-native APFS image editor for iPhone rootfs images
// (imagxhci project, fork of go-filesystems/apfs).
//
// Operates directly on a raw APFS container / partition image:
//
//	imag-apfs <image> info
//	imag-apfs <image> df [--chunks]
//	imag-apfs <image> ls <path>
//	imag-apfs <image> cat <path>
//	imag-apfs <image> extract <path> <host-out>
//	imag-apfs <image> put <host-file> <path> [--mode 0644] [--create-only]
//	imag-apfs <image> write <path> <text> [--mode 0644]
//	imag-apfs <image> mkdir <path>
//	imag-apfs <image> rm <path>
//	imag-apfs <image> mv <src> <dst>
//	imag-apfs <image> script <script-file> [--no-commit]
//
// Script lines (blank / '#' lines ignored):
//
//	mkdir /path
//	put <host-file> /path
//	write /path <text to end of line>
//	rm /path
//	mv /src /dst
//	cat /path <host-out>
//
// All mutations in one invocation are committed once at the end.
package main

import (
	"bufio"
	"fmt"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"

	apfs "github.com/go-filesystems/apfs"
)

type image struct {
	c        *apfs.Container
	v        *apfs.Volume
	rw       bool
	tx       *apfs.VolumeTx
	idx      *index
	written  map[uint64][]byte // file content written this session
	dirtyIdx bool
}

type index struct {
	v        *apfs.Volume
	byID     map[uint64]*apfs.Inode
	children map[uint64]map[string]*apfs.Inode
}

func buildIndex(v *apfs.Volume) (*index, error) {
	inodes, err := v.ListInodes()
	if err != nil {
		return nil, err
	}
	ix := &index{
		v:        v,
		byID:     make(map[uint64]*apfs.Inode, len(inodes)),
		children: make(map[uint64]map[string]*apfs.Inode),
	}
	for i := range inodes {
		in := &inodes[i]
		ix.byID[in.ID] = in
		m := ix.children[in.ParentID]
		if m == nil {
			m = make(map[string]*apfs.Inode)
			ix.children[in.ParentID] = m
		}
		m[in.Name] = in
	}
	return ix, nil
}

func (ix *index) add(in *apfs.Inode) {
	cp := *in
	ix.byID[cp.ID] = &cp
	m := ix.children[cp.ParentID]
	if m == nil {
		m = make(map[string]*apfs.Inode)
		ix.children[cp.ParentID] = m
	}
	m[cp.Name] = &cp
}

func (ix *index) remove(in *apfs.Inode) {
	delete(ix.byID, in.ID)
	if m := ix.children[in.ParentID]; m != nil {
		delete(m, in.Name)
	}
}

func cleanPath(p string) (string, []string) {
	p = strings.TrimSpace(p)
	if p == "" {
		p = "/"
	}
	cp := path.Clean("/" + strings.ReplaceAll(p, "\\", "/"))
	if cp == "/" {
		return "/", nil
	}
	return cp, strings.Split(strings.TrimPrefix(cp, "/"), "/")
}

func (im *image) resolve(p string) (*apfs.Inode, string, []string, error) {
	cp, parts := cleanPath(p)
	if len(parts) == 0 {
		root := im.idx.byID[2]
		if root == nil {
			root = &apfs.Inode{ID: 2, Name: "root", IsDir: true, Mode: 040755}
		}
		return root, cp, parts, nil
	}
	cur := uint64(2)
	for i, name := range parts {
		m := im.idx.children[cur]
		if m == nil {
			return nil, cp, parts, fmt.Errorf("not found: %s", cp)
		}
		ch := m[name]
		if ch == nil {
			return nil, cp, parts, fmt.Errorf("not found: %s", cp)
		}
		if i == len(parts)-1 {
			return ch, cp, parts, nil
		}
		if !ch.IsDir {
			return nil, cp, parts, fmt.Errorf("not a directory: %s", cp)
		}
		cur = ch.ID
	}
	return nil, cp, parts, fmt.Errorf("not found: %s", cp)
}

func (im *image) resolveParent(p string) (parent *apfs.Inode, name, cp string, err error) {
	cp, parts := cleanPath(p)
	if len(parts) == 0 {
		return nil, "", cp, fmt.Errorf("cannot operate on the volume root")
	}
	dir := "/" + strings.Join(parts[:len(parts)-1], "/")
	var di *apfs.Inode
	di, _, _, err = im.resolve(dir)
	if err != nil {
		return nil, "", cp, err
	}
	if !di.IsDir {
		return nil, "", cp, fmt.Errorf("not a directory: %s", dir)
	}
	return di, parts[len(parts)-1], cp, nil
}

func (im *image) ensureIndex() error {
	if im.idx != nil && !im.dirtyIdx {
		return nil
	}
	ix, err := buildIndex(im.v)
	if err != nil {
		return err
	}
	im.idx = ix
	im.dirtyIdx = false
	return nil
}

func openImage(p string, rw bool) (*image, error) {
	opts := apfs.Options{TrustPersistedNextObjID: true}
	var c *apfs.Container
	var err error
	if rw {
		c, err = apfs.OpenContainerRWOptions(p, opts)
	} else {
		c, err = apfs.OpenContainerOptions(p, opts)
	}
	if err != nil {
		return nil, err
	}
	v, err := c.OpenVolume(0)
	if err != nil {
		c.Close()
		return nil, err
	}
	im := &image{c: c, v: v, rw: rw, written: map[uint64][]byte{}}
	if err := im.ensureIndex(); err != nil {
		c.Close()
		return nil, err
	}
	if rw {
		im.tx = v.BeginTx()
	}
	return im, nil
}

func (im *image) close(commit bool) error {
	if im.rw && im.tx != nil {
		if commit {
			if err := im.c.Commit(); err != nil {
				_ = im.tx.Rollback()
				im.c.Close()
				return fmt.Errorf("commit: %w", err)
			}
			if err := im.tx.Commit(); err != nil {
				im.c.Close()
				return err
			}
		} else {
			// In-place tree rewrites already touched live blocks; restore
			// them so a failed script leaves the image unchanged.
			_ = im.tx.Rollback()
		}
	}
	return im.c.Close()
}

func typeChar(in *apfs.Inode) string {
	if in.IsDir {
		return "d"
	}
	switch in.Mode & 0xF000 {
	case 0xA000:
		return "l"
	case 0x1000:
		return "p"
	case 0x2000:
		return "c"
	case 0x6000:
		return "b"
	case 0x8000:
		return "-"
	}
	return "?"
}

func symlinkTarget(im *image, in *apfs.Inode) string {
	xs, err := im.v.ListXAttrs(*in)
	if err != nil {
		return ""
	}
	for _, x := range xs {
		if x.Name == "com.apple.fs.symlink" {
			return strings.TrimRight(string(x.EmbeddedValue), "\x00")
		}
	}
	return ""
}

func cmdInfo(im *image) error {
	ci := im.c.Info()
	fmt.Printf("image: %s\n", strings.Join(os.Args[1:2], ""))
	fmt.Printf("container: block_size=%d block_count=%d xid=%d next_xid=%d next_oid=%d\n",
		ci.BlockSize, ci.BlockCount, ci.XID, ci.NextXID, ci.NextOID)
	vols := im.c.Volumes()
	for _, vi := range vols {
		fmt.Printf("volume %d: %q\n", vi.Index, vi.Name)
	}
	fmt.Printf("volume 0: name=%q incompat=0x%x fs_tree_level=%d\n",
		im.v.Name(), im.v.IncompatFeatures(), im.v.FSTreeLevel())
	if k, n, lk, lv, err := im.v.FSTreeStats(); err == nil {
		fmt.Printf("fs_tree: keys=%d nodes=%d longest_key=%d longest_val=%d\n", k, n, lk, lv)
	}
	if free, err := im.c.FreeBlocks(); err == nil {
		ci := im.c.Info()
		fmt.Printf("blocks: total=%d free=%d free_bytes=%d\n", ci.BlockCount, free, free*uint64(ci.BlockSize))
	}
	return nil
}

func cmdDF(im *image, chunks bool) error {
	ci := im.c.Info()
	chs, err := im.c.SpaceChunks()
	if err != nil {
		return err
	}
	var free uint64
	usedChunks := 0
	for _, ch := range chs {
		free += ch.Free
		if ch.Free > 0 {
			usedChunks++
		}
	}
	fmt.Printf("block_size=%d total_blocks=%d free_blocks=%d free_bytes=%d (~%.1f MiB)\n",
		ci.BlockSize, ci.BlockCount, free, free*uint64(ci.BlockSize), float64(free)*float64(ci.BlockSize)/1048576.0)
	fmt.Printf("chunks=%d chunks_with_free=%d\n", len(chs), usedChunks)
	if chunks {
		for _, ch := range chs {
			if ch.Free == 0 {
				continue
			}
			fmt.Printf("chunk[%2d] addr=%d blocks=%d free=%d (%.1f MiB)\n",
				ch.Index, ch.Addr, ch.Blocks, ch.Free, float64(ch.Free)*float64(ci.BlockSize)/1048576.0)
		}
	}
	return nil
}

func cmdCheck(im *image) error {
	rep, err := im.v.CheckConsistency()
	if err != nil {
		return err
	}
	fmt.Printf("volume: %q\n", rep.VolumeName)
	fmt.Printf("fs_tree: keys=%d nodes=%d levels=%d longest_key=%d longest_val=%d\n",
		rep.Keys, rep.Nodes, rep.Levels, rep.LongestKey, rep.LongestVal)
	fmt.Printf("inodes=%d dirs=%d files=%d symlinks=%d other=%d drecs=%d\n",
		rep.Inodes, rep.Dirs, rep.Files, rep.Symlinks, rep.Other, rep.Drecs)
	fmt.Printf("extents=%d extent_blocks=%d fs_alloc_count=%d free_blocks=%d\n",
		rep.Extents, rep.ExtBlocks, rep.AllocCount, rep.FreeBlocks)
	for _, w := range rep.Warnings {
		fmt.Printf("warn: %s\n", w)
	}
	for _, e := range rep.Errors {
		fmt.Printf("ERROR: %s\n", e)
	}
	if len(rep.Errors) > 0 {
		return fmt.Errorf("consistency check found %d error(s)", len(rep.Errors))
	}
	fmt.Println("consistency: OK")
	return nil
}

func cmdLs(im *image, p string) error {
	in, cp, _, err := im.resolve(p)
	if err != nil {
		return err
	}
	if !in.IsDir {
		fmt.Println(formatEntry(im, in, ""))
		return nil
	}
	m := im.idx.children[in.ID]
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Println(formatEntry(im, m[n], cp))
	}
	return nil
}

func formatEntry(im *image, in *apfs.Inode, parent string) string {
	name := in.Name
	if parent == "" {
		name = path.Join("/", in.Name)
	}
	if in.IsDir && parent != "" {
		name += "/"
	}
	extra := ""
	if t := typeChar(in); t == "l" {
		if tgt := symlinkTarget(im, in); tgt != "" {
			extra = " -> " + tgt
		}
	}
	return fmt.Sprintf("%s %04o %10d %s%s", typeChar(in), in.Mode&07777, in.Size, name, extra)
}

func (im *image) readFileData(in *apfs.Inode) ([]byte, error) {
	if in.IsDir {
		return nil, fmt.Errorf("is a directory: %s", in.Name)
	}
	if t := typeChar(in); t == "l" {
		tgt := symlinkTarget(im, in)
		if tgt == "" {
			return []byte{}, nil
		}
		return []byte(tgt), nil
	}
	if data, ok := im.written[in.ID]; ok {
		return data, nil
	}
	return im.v.ReadFileTransparent(*in)
}

func cmdCat(im *image, p string) error {
	in, cp, _, err := im.resolve(p)
	if err != nil {
		return err
	}
	data, err := im.readFileData(in)
	if err != nil {
		return fmt.Errorf("read %s: %w", cp, err)
	}
	_, err = os.Stdout.Write(data)
	return err
}

func cmdExtract(im *image, p, out string) error {
	in, cp, _, err := im.resolve(p)
	if err != nil {
		return err
	}
	data, err := im.readFileData(in)
	if err != nil {
		return fmt.Errorf("read %s: %w", cp, err)
	}
	if err := os.WriteFile(out, data, 0644); err != nil {
		return err
	}
	fmt.Printf("extracted %s: %s (%d bytes)\n", cp, out, len(data))
	return nil
}

func (im *image) putFile(p string, data []byte, mode uint16, createOnly bool) error {
	parent, name, cp, err := im.resolveParent(p)
	if err != nil {
		return err
	}
	existing, _, _, _ := im.resolve(p)
	if existing != nil {
		if existing.IsDir {
			return fmt.Errorf("destination is a directory: %s", cp)
		}
		if createOnly {
			return fmt.Errorf("exists: %s", cp)
		}
		// Files with decmpfs compression or stream xattrs (com.apple.ResourceFork
		// etc.) carry their content in xattr streams, not in ordinary extents.
		// Replace those by deleting the record (which now also removes and
		// frees the xattr stream objects) and creating a fresh uncompressed
		// file with the same name and permission bits.
		xs, xerr := im.v.ListXAttrs(*existing)
		replaceWhole := false
		if xerr == nil {
			for _, x := range xs {
				if x.Name == "com.apple.decmpfs" || x.StreamID != 0 {
					replaceWhole = true
					break
				}
			}
		}
		if replaceWhole {
			oldMode := existing.Mode & 07777
			if oldMode == 0 {
				oldMode = 0644
			}
			if derr := im.v.DeleteFile(parent.ID, name); derr != nil {
				return fmt.Errorf("replace %s (delete old): %w", cp, derr)
			}
			im.idx.remove(existing)
			delete(im.written, existing.ID)
			oid, cerr := im.v.CreateFileMode(parent.ID, name, data, oldMode)
			if cerr != nil {
				return fmt.Errorf("replace %s (create new): %w", cp, cerr)
			}
			im.idx.add(&apfs.Inode{ID: oid, ParentID: parent.ID, Name: name, Mode: 0100000 | oldMode, Size: uint64(len(data))})
			im.written[oid] = data
			fmt.Printf("replaced compressed/stream %s oid=%d (%d bytes, mode %04o)\n", cp, oid, len(data), oldMode)
			return nil
		}
		oid := existing.ID
		if err := im.v.OverwriteFile(oid, data); err != nil {
			return fmt.Errorf("overwrite %s: %w", cp, err)
		}
		existing.Size = uint64(len(data))
		im.written[oid] = data
		fmt.Printf("overwrote %s (%d bytes)\n", cp, len(data))
		return nil
	}
	if mode == 0 {
		mode = 0644
	}
	oid, err := im.v.CreateFileMode(parent.ID, name, data, mode)
	if err != nil {
		return fmt.Errorf("create %s: %w", cp, err)
	}
	im.idx.add(&apfs.Inode{ID: oid, ParentID: parent.ID, Name: name, Mode: 0100000 | mode, Size: uint64(len(data))})
	im.written[oid] = data
	fmt.Printf("created %s oid=%d (%d bytes)\n", cp, oid, len(data))
	return nil
}

func (im *image) mkdir(p string, mode uint16) error {
	parent, name, cp, err := im.resolveParent(p)
	if err != nil {
		return err
	}
	if existing, _, _, _ := im.resolve(p); existing != nil {
		if existing.IsDir {
			return nil
		}
		return fmt.Errorf("exists and is not a directory: %s", cp)
	}
	if mode == 0 {
		mode = 0755
	}
	oid, err := im.v.CreateDirectory(parent.ID, name, mode)
	if err != nil {
		return fmt.Errorf("mkdir %s: %w", cp, err)
	}
	im.idx.add(&apfs.Inode{ID: oid, ParentID: parent.ID, Name: name, Mode: 040000 | mode, IsDir: true})
	fmt.Printf("mkdir %s oid=%d\n", cp, oid)
	return nil
}

func (im *image) rm(p string) error {
	in, cp, parts, err := im.resolve(p)
	if err != nil {
		return err
	}
	if len(parts) == 0 {
		return fmt.Errorf("refusing to remove the volume root")
	}
	parent := im.idx.byID[in.ParentID]
	if parent == nil {
		return fmt.Errorf("parent of %s not found", cp)
	}
	if in.IsDir {
		if len(im.idx.children[in.ID]) > 0 {
			return fmt.Errorf("directory not empty: %s", cp)
		}
		if err := im.v.DeleteDirectory(parent.ID, in.Name); err != nil {
			return fmt.Errorf("rm %s: %w", cp, err)
		}
	} else {
		if err := im.v.DeleteFile(parent.ID, in.Name); err != nil {
			return fmt.Errorf("rm %s: %w", cp, err)
		}
	}
	im.idx.remove(in)
	delete(im.written, in.ID)
	fmt.Printf("removed %s\n", cp)
	return nil
}

func (im *image) mv(src, dst string) error {
	si, scp, sparts, err := im.resolve(src)
	if err != nil {
		return err
	}
	if len(sparts) == 0 {
		return fmt.Errorf("refusing to move the volume root")
	}
	sparent := im.idx.byID[si.ParentID]
	if sparent == nil {
		return fmt.Errorf("parent of %s not found", scp)
	}
	var dparent *apfs.Inode
	var dname, dcp string
	if di, _, _, derr := im.resolve(dst); derr == nil && di.IsDir {
		dparent = di
		dname = si.Name
		dcp = path.Join(dst, si.Name)
	} else {
		dparent, dname, dcp, err = im.resolveParent(dst)
		if err != nil {
			return err
		}
	}
	if err := im.v.Rename(sparent.ID, si.Name, dparent.ID, dname); err != nil {
		return fmt.Errorf("mv %s -> %s: %w", scp, dcp, err)
	}
	si.ParentID = dparent.ID
	si.Name = dname
	im.dirtyIdx = true
	fmt.Printf("moved %s -> %s\n", scp, dcp)
	return nil
}

func parseMode(s string) (uint16, error) {
	if strings.HasPrefix(s, "0") {
		v, err := strconv.ParseUint(s, 8, 16)
		return uint16(v), err
	}
	v, err := strconv.ParseUint(s, 0, 16)
	return uint16(v), err
}

func usage() {
	fmt.Fprintf(os.Stderr, "usage: imag-apfs <image> <command> [args]\n")
	fmt.Fprintf(os.Stderr, "  info | df [--chunks] | ls <path> | cat <path> | extract <path> <out>\n")
	fmt.Fprintf(os.Stderr, "  put <host-file> <path> [--mode 0644] [--create-only]\n")
	fmt.Fprintf(os.Stderr, "  write <path> <text> [--mode 0644]\n")
	fmt.Fprintf(os.Stderr, "  mkdir <path> | rm <path> | mv <src> <dst>\n")
	fmt.Fprintf(os.Stderr, "  script <script-file> [--no-commit]\n")
}

func main() {
	if len(os.Args) < 3 {
		usage()
		os.Exit(2)
	}
	imgPath := os.Args[1]
	cmd := os.Args[2]
	args := os.Args[3:]

	switch cmd {
	case "info", "df", "ls", "cat", "extract", "check":
		im, err := openImage(imgPath, false)
		if err != nil {
			fatal(err)
		}
		defer im.close(false)
		var e error
		switch cmd {
		case "info":
			e = cmdInfo(im)
		case "check":
			e = cmdCheck(im)
		case "df":
			chunks := false
			for _, a := range args {
				if a == "--chunks" {
					chunks = true
				}
			}
			e = cmdDF(im, chunks)
		case "ls":
			if len(args) < 1 {
				args = []string{"/"}
			}
			e = cmdLs(im, args[0])
		case "cat":
			if len(args) < 1 {
				fatal(fmt.Errorf("cat: missing path"))
			}
			e = cmdCat(im, args[0])
		case "extract":
			if len(args) < 2 {
				fatal(fmt.Errorf("extract: need <path> <out>"))
			}
			e = cmdExtract(im, args[0], args[1])
		}
		if e != nil {
			fatal(e)
		}
	case "put", "write", "mkdir", "rm", "mv", "script":
		im, err := openImage(imgPath, true)
		if err != nil {
			fatal(err)
		}
		commit := true
		var e error
		switch cmd {
		case "put":
			if len(args) < 2 {
				fatal(fmt.Errorf("put: need <host-file> <path>"))
			}
			data, rerr := os.ReadFile(args[0])
			if rerr != nil {
				fatal(rerr)
			}
			mode := uint16(0)
			createOnly := false
			for i := 2; i < len(args); i++ {
				if args[i] == "--mode" && i+1 < len(args) {
					m, perr := parseMode(args[i+1])
					if perr != nil {
						fatal(perr)
					}
					mode = m
					i++
				} else if args[i] == "--create-only" {
					createOnly = true
				}
			}
			e = im.putFile(args[1], data, mode, createOnly)
		case "write":
			if len(args) < 2 {
				fatal(fmt.Errorf("write: need <path> <text>"))
			}
			mode := uint16(0)
			for i := 2; i < len(args); i++ {
				if args[i] == "--mode" && i+1 < len(args) {
					m, perr := parseMode(args[i+1])
					if perr != nil {
						fatal(perr)
					}
					mode = m
					i++
				}
			}
			text := args[1]
			if !strings.HasSuffix(text, "\n") {
				text += "\n"
			}
			e = im.putFile(args[0], []byte(text), mode, false)
		case "mkdir":
			if len(args) < 1 {
				fatal(fmt.Errorf("mkdir: need <path>"))
			}
			e = im.mkdir(args[0], 0)
		case "rm":
			if len(args) < 1 {
				fatal(fmt.Errorf("rm: need <path>"))
			}
			e = im.rm(args[0])
		case "mv":
			if len(args) < 2 {
				fatal(fmt.Errorf("mv: need <src> <dst>"))
			}
			e = im.mv(args[0], args[1])
		case "script":
			if len(args) < 1 {
				fatal(fmt.Errorf("script: need <script-file>"))
			}
			for _, a := range args[1:] {
				if a == "--no-commit" {
					commit = false
				}
			}
			e = runScript(im, args[0])
		}
		if e != nil {
			im.close(false)
			fatal(e)
		}
		if err := im.close(commit); err != nil {
			fatal(err)
		}
	default:
		usage()
		os.Exit(2)
	}
}

func runScript(im *image, scriptPath string) error {
	f, err := os.Open(scriptPath)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		var e error
		switch fields[0] {
		case "mkdir":
			if len(fields) != 2 {
				return fmt.Errorf("%s:%d: mkdir needs one path", scriptPath, lineNo)
			}
			e = im.mkdir(fields[1], 0)
		case "put":
			if len(fields) != 3 {
				return fmt.Errorf("%s:%d: put needs <host-file> <path>", scriptPath, lineNo)
			}
			data, rerr := os.ReadFile(fields[1])
			if rerr != nil {
				return fmt.Errorf("%s:%d: %w", scriptPath, lineNo, rerr)
			}
			e = im.putFile(fields[2], data, 0, false)
		case "write":
			if len(fields) < 3 {
				return fmt.Errorf("%s:%d: write needs <path> <text>", scriptPath, lineNo)
			}
			idx := strings.Index(line, fields[1])
			rest := strings.TrimSpace(line[idx+len(fields[1]):])
			// unquote "..." or '...' if present
			if len(rest) >= 2 && ((rest[0] == '"' && rest[len(rest)-1] == '"') || (rest[0] == '\'' && rest[len(rest)-1] == '\'')) {
				rest = rest[1 : len(rest)-1]
			}
			if !strings.HasSuffix(rest, "\n") {
				rest += "\n"
			}
			e = im.putFile(fields[1], []byte(rest), 0, false)
		case "rm":
			if len(fields) != 2 {
				return fmt.Errorf("%s:%d: rm needs one path", scriptPath, lineNo)
			}
			e = im.rm(fields[1])
		case "mv":
			if len(fields) != 3 {
				return fmt.Errorf("%s:%d: mv needs <src> <dst>", scriptPath, lineNo)
			}
			e = im.mv(fields[1], fields[2])
		case "cat":
			if len(fields) != 3 {
				return fmt.Errorf("%s:%d: cat needs <path> <host-out>", scriptPath, lineNo)
			}
			e = cmdExtract(im, fields[1], fields[2])
		default:
			return fmt.Errorf("%s:%d: unknown command %q", scriptPath, lineNo, fields[0])
		}
		if e != nil {
			return fmt.Errorf("%s:%d: %w", scriptPath, lineNo, e)
		}
	}
	return sc.Err()
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "imag-apfs:", err)
	os.Exit(1)
}
