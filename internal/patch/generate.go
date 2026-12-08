package patch

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	ndiff "znkr.io/diff"
	"znkr.io/diff/textdiff"
)

type FileStat struct {
	Path    string
	Added   int
	Deleted int
	Binary  bool
}

type treeEntry struct {
	exists bool
	mode   uint32
	data   []byte
	link   string
	isLink bool
}

type change struct {
	path string
	old  treeEntry
	new  treeEntry
}

var diffExclude = map[string]bool{
	"vendor": true, ".git": true, ".phuo.json": true, "gitinfo.json": true, "version": true, "i18n": true,
}

func Generate(a, b string) ([]byte, error) {
	cs, err := collectChanges(a, b)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	for _, c := range cs {
		sec, err := buildSection(c)
		if err != nil {
			return nil, err
		}
		out.Write(sec)
	}
	return out.Bytes(), nil
}

func Stat(a, b string) ([]FileStat, error) {
	cs, err := collectChanges(a, b)
	if err != nil {
		return nil, err
	}
	stats := make([]FileStat, 0, len(cs))
	for _, c := range cs {
		s := FileStat{Path: c.path, Binary: binaryChange(c)}
		if !s.Binary {
			if contentChanged(c) {
				if err := checkTextSize(c); err != nil {
					return nil, err
				}
			}
			for _, h := range textdiff.Hunks(c.old.data, c.new.data) {
				for _, e := range h.Edits {
					switch e.Op {
					case ndiff.Delete:
						s.Deleted++
					case ndiff.Insert:
						s.Added++
					}
				}
			}
		}
		stats = append(stats, s)
	}
	return stats, nil
}

func collectChanges(a, b string) ([]change, error) {
	am, err := collectTree(a)
	if err != nil {
		return nil, err
	}
	bm, err := collectTree(b)
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(am)+len(bm))
	for k := range am {
		keys = append(keys, k)
	}
	for k := range bm {
		if _, ok := am[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	changes := make([]change, 0, len(keys))
	for _, k := range keys {
		ae, aok := am[k]
		be, bok := bm[k]
		if aok && bok && ae.isLink && be.isLink {
			if ae.link == be.link {
				continue
			}
			return nil, fmt.Errorf("%s: symlink target changed", k)
		}
		if (aok && ae.isLink) || (bok && be.isLink) {
			return nil, fmt.Errorf("%s: symlink type changed", k)
		}
		if aok && bok && ae.mode == be.mode && bytes.Equal(ae.data, be.data) {
			continue
		}
		changes = append(changes, change{path: k, old: ae, new: be})
	}
	return changes, nil
}

func collectTree(root string) (map[string]treeEntry, error) {
	tree := make(map[string]treeEntry)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		base := path.Base(rel)
		top, _, _ := strings.Cut(rel, "/")
		if diffExclude[base] || diffExclude[top] {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := info.Mode()
		if mode&fs.ModeSymlink != 0 {
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			tree[rel] = treeEntry{exists: true, isLink: true, link: target}
			return nil
		}
		if !mode.IsRegular() {
			return fmt.Errorf("%s: unsupported file type", rel)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		entry := treeEntry{exists: true, data: data, mode: 0o100644}
		if mode.Perm()&0o111 != 0 {
			entry.mode = 0o100755
		}
		tree[rel] = entry
		return nil
	})
	return tree, err
}

func contentChanged(c change) bool {
	return !c.old.exists || !c.new.exists || !bytes.Equal(c.old.data, c.new.data)
}

func binaryChange(c change) bool {
	return (c.old.exists && isBinary(c.old.data)) || (c.new.exists && isBinary(c.new.data))
}

func isBinary(data []byte) bool {
	head := data
	if len(head) > 8000 {
		head = head[:8000]
	}
	return bytes.IndexByte(head, 0) >= 0
}

func buildSection(c change) ([]byte, error) {
	if contentChanged(c) && binaryChange(c) {
		return buildBinaryChange(c)
	}
	return buildTextChange(c)
}

func buildTextChange(c change) ([]byte, error) {
	var out bytes.Buffer
	fmt.Fprintf(&out, "diff --git %s %s\n", gitPath("a/"+c.path), gitPath("b/"+c.path))
	newFile := !c.old.exists
	deleted := !c.new.exists
	modeChanged := c.old.exists && c.new.exists && c.old.mode != c.new.mode
	switch {
	case newFile:
		fmt.Fprintf(&out, "new file mode %06o\n", c.new.mode)
	case deleted:
		fmt.Fprintf(&out, "deleted file mode %06o\n", c.old.mode)
	case modeChanged:
		fmt.Fprintf(&out, "old mode %06o\nnew mode %06o\n", c.old.mode, c.new.mode)
	}
	if !contentChanged(c) {
		return out.Bytes(), nil
	}
	if err := checkTextSize(c); err != nil {
		return nil, err
	}
	fmt.Fprintf(&out, "index %s..%s", hashOf(c.old), hashOf(c.new))
	if !newFile && !deleted && !modeChanged {
		fmt.Fprintf(&out, " %06o", c.new.mode)
	}
	out.WriteByte('\n')
	var from, to string
	switch {
	case newFile:
		from, to = "/dev/null", "b/"+c.path
	case deleted:
		from, to = "a/"+c.path, "/dev/null"
	default:
		from, to = "a/"+c.path, "b/"+c.path
	}
	out.Write(textdiff.Unified(c.old.data, c.new.data, textdiff.UnifiedHeader(from, to)))
	return out.Bytes(), nil
}

func buildBinaryChange(c change) ([]byte, error) {
	var out bytes.Buffer
	fmt.Fprintf(&out, "diff --git %s %s\n", gitPath("a/"+c.path), gitPath("b/"+c.path))
	newFile := !c.old.exists
	deleted := !c.new.exists
	modeChanged := c.old.exists && c.new.exists && c.old.mode != c.new.mode
	switch {
	case newFile:
		fmt.Fprintf(&out, "new file mode %06o\n", c.new.mode)
	case deleted:
		fmt.Fprintf(&out, "deleted file mode %06o\n", c.old.mode)
	case modeChanged:
		fmt.Fprintf(&out, "old mode %06o\nnew mode %06o\n", c.old.mode, c.new.mode)
	}
	fmt.Fprintf(&out, "index %s..%s", hashOf(c.old), hashOf(c.new))
	if !newFile && !deleted && !modeChanged {
		fmt.Fprintf(&out, " %06o", c.new.mode)
	}
	out.WriteByte('\n')
	out.WriteString("GIT binary patch\n")
	var data []byte
	if !deleted {
		data = c.new.data
	}
	fmt.Fprintf(&out, "literal %d\n", len(data))
	enc, err := encodeBinary(data)
	if err != nil {
		return nil, err
	}
	out.Write(enc)
	out.WriteByte('\n')
	return out.Bytes(), nil
}

func checkTextSize(c change) error {
	for _, e := range [...]treeEntry{c.old, c.new} {
		if !e.exists {
			continue
		}
		if len(e.data) > 32<<20 {
			return fmt.Errorf("%s: file is too large to diff", c.path)
		}
		if lineCount(e.data) > 200_000 {
			return fmt.Errorf("%s: file has too many lines to diff", c.path)
		}
	}
	return nil
}

func lineCount(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	n := bytes.Count(data, []byte{'\n'})
	if data[len(data)-1] != '\n' {
		n++
	}
	return n
}

func hashOf(e treeEntry) string {
	if !e.exists {
		return strings.Repeat("0", 40)
	}
	return blobHash(e.data)
}

func blobHash(data []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

func gitPath(p string) string {
	for i := 0; i < len(p); i++ {
		if c := p[i]; c < 0x20 || c == '"' || c == '\\' || c == 0x7f {
			return quoteGitPath(p)
		}
	}
	return p
}

func quoteGitPath(p string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(p); i++ {
		switch c := p[i]; {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c >= '\a' && c <= '\r':
			b.WriteByte('\\')
			b.WriteByte("abtnvfr"[c-'\a'])
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, "\\%03o", c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}
