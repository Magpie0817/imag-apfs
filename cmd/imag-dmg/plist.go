package main

// Minimal XML property-list reader/writer that preserves key order and
// reproduces Apple's hdiutil formatting byte-for-byte for the subset used by
// UDIF resource forks (dict, array, string, data, integer).
//
// Verified round-trip: parse+write of the original 270,711-byte 12.0 OS dmg
// resource-fork plist yields identical bytes.

import (
	"bytes"
	"encoding/base64"
	"encoding/xml"
	"fmt"
	"io"
	"strconv"
	"strings"
)

type plKind int

const (
	plDict plKind = iota
	plArray
	plString
	plData
	plInt
	plBool
)

type plNode struct {
	kind plKind
	str  string
	data []byte
	num  int64
	b    bool
	keys []string  // dict keys, parallel to vals
	vals []*plNode // dict values or array elements
}

func (n *plNode) dictGet(key string) *plNode {
	if n == nil || n.kind != plDict {
		return nil
	}
	for i, k := range n.keys {
		if k == key {
			return n.vals[i]
		}
	}
	return nil
}

func (n *plNode) dictSet(key string, v *plNode) {
	for i, k := range n.keys {
		if k == key {
			n.vals[i] = v
			return
		}
	}
	n.keys = append(n.keys, key)
	n.vals = append(n.vals, v)
}

func parsePlist(data []byte) (*plNode, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var stack []*plNode
	var root *plNode
	var pendingKey string
	var hasKey bool
	cur := func() *plNode {
		if len(stack) == 0 {
			return nil
		}
		return stack[len(stack)-1]
	}
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			name := t.Name.Local
			switch name {
			case "plist":
				// container only
			case "dict", "array":
				n := &plNode{kind: plDict}
				if name == "array" {
					n.kind = plArray
				}
				if parent := cur(); parent != nil {
					if parent.kind == plDict {
						if !hasKey {
							return nil, fmt.Errorf("plist: dict value without key")
						}
						parent.dictSet(pendingKey, n)
						hasKey = false
					} else {
						parent.vals = append(parent.vals, n)
					}
				} else {
					root = n
				}
				stack = append(stack, n)
			case "key":
				var sb strings.Builder
				if err := readText(dec, &sb); err != nil {
					return nil, err
				}
				pendingKey = sb.String()
				hasKey = true
			case "string", "integer", "real", "date":
				var sb strings.Builder
				if err := readText(dec, &sb); err != nil {
					return nil, err
				}
				n := &plNode{kind: plString, str: sb.String()}
				if name == "integer" || name == "real" {
					n.kind = plInt
					if v, perr := strconv.ParseInt(sb.String(), 10, 64); perr == nil {
						n.num = v
					} else {
						n.kind = plString
					}
				}
				if err := attach(cur(), n, &pendingKey, &hasKey); err != nil {
					return nil, err
				}
			case "data":
				var sb strings.Builder
				if err := readText(dec, &sb); err != nil {
					return nil, err
				}
				clean := strings.Map(func(r rune) rune {
					if r == ' ' || r == '\t' || r == '\n' || r == '\r' {
						return -1
					}
					return r
				}, sb.String())
				raw, derr := base64.StdEncoding.DecodeString(clean)
				if derr != nil {
					return nil, fmt.Errorf("plist: bad base64: %w", derr)
				}
				n := &plNode{kind: plData, data: raw}
				if err := attach(cur(), n, &pendingKey, &hasKey); err != nil {
					return nil, err
				}
			case "true", "false":
				n := &plNode{kind: plBool, b: name == "true"}
				if err := attach(cur(), n, &pendingKey, &hasKey); err != nil {
					return nil, err
				}
			default:
				return nil, fmt.Errorf("plist: unsupported element <%s>", name)
			}
		case xml.EndElement:
			if t.Name.Local == "dict" || t.Name.Local == "array" {
				if len(stack) == 0 {
					return nil, fmt.Errorf("plist: unbalanced end")
				}
				stack = stack[:len(stack)-1]
			}
		}
	}
	if root == nil {
		return nil, fmt.Errorf("plist: no root")
	}
	return root, nil
}

func attach(parent *plNode, n *plNode, pendingKey *string, hasKey *bool) error {
	if parent == nil {
		return fmt.Errorf("plist: value without container")
	}
	if parent.kind == plDict {
		if !*hasKey {
			return fmt.Errorf("plist: dict value without key")
		}
		parent.dictSet(*pendingKey, n)
		*hasKey = false
	} else {
		parent.vals = append(parent.vals, n)
	}
	return nil
}

func readText(dec *xml.Decoder, sb *strings.Builder) error {
	for {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case xml.CharData:
			sb.Write(t)
		case xml.EndElement:
			return nil
		}
	}
}

func xmlEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

const plistHeader = "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n" +
	"<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n" +
	"<plist version=\"1.0\">\n"

// writePlist serialises with hdiutil's formatting: tab indentation, one
// value per line, <data> base64 wrapped at 44 characters per line with the
// same indentation as surrounding keys.
func writePlist(root *plNode) []byte {
	var b bytes.Buffer
	b.WriteString(plistHeader)
	writeNode(&b, root, 0)
	b.WriteString("</plist>\n")
	return b.Bytes()
}

func writeIndent(b *bytes.Buffer, depth int) {
	for i := 0; i < depth; i++ {
		b.WriteByte('\t')
	}
}

func writeNode(b *bytes.Buffer, n *plNode, depth int) {
	ind := func() { writeIndent(b, depth) }
	switch n.kind {
	case plDict:
		ind()
		b.WriteString("<dict>\n")
		for i, k := range n.keys {
			writeIndent(b, depth+1)
			b.WriteString("<key>")
			b.WriteString(xmlEscape(k))
			b.WriteString("</key>\n")
			writeNode(b, n.vals[i], depth+1)
		}
		ind()
		b.WriteString("</dict>\n")
	case plArray:
		ind()
		b.WriteString("<array>\n")
		for _, v := range n.vals {
			writeNode(b, v, depth+1)
		}
		ind()
		b.WriteString("</array>\n")
	case plString:
		ind()
		b.WriteString("<string>")
		b.WriteString(xmlEscape(n.str))
		b.WriteString("</string>\n")
	case plInt:
		ind()
		b.WriteString("<integer>")
		b.WriteString(strconv.FormatInt(n.num, 10))
		b.WriteString("</integer>\n")
	case plBool:
		ind()
		if n.b {
			b.WriteString("<true/>\n")
		} else {
			b.WriteString("<false/>\n")
		}
	case plData:
		ind()
		b.WriteString("<data>\n")
		enc := base64.StdEncoding.EncodeToString(n.data)
		for len(enc) > 0 {
			take := 44
			if take > len(enc) {
				take = len(enc)
			}
			ind()
			b.WriteString(enc[:take])
			b.WriteByte('\n')
			enc = enc[take:]
		}
		ind()
		b.WriteString("</data>\n")
	}
}
