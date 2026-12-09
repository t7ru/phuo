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
	Path           string
	Added, Deleted int
	Binary         bool
}

type side struct {
	exists bool
	mode   uint32
	data   []byte
}

type change struct {
	path     string
	old, new side
}

type walked struct {
	abs  string
	size int64
	mode uint32
	link string
}

var Exclude = map[string]bool{
	"vendor": true, ".git": true, ".phuo.json": true, "gitinfo.json": true, "version": true, "i18n": true,
}

func Generate(a, b string, all bool) ([]byte, error) {
	cs, err := changes(a, b, all)
	if err != nil {
		return nil, err
	}
	var out []byte
	for _, c := range cs {
		if out, err = appendSection(out, c); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func Changed(a, b string, all bool) ([]string, error) {
	cs, err := changes(a, b, all)
	if err != nil {
		return nil, err
	}
	names := make([]string, len(cs))
	for i, c := range cs {
		names[i] = c.path
	}
	return names, nil
}

func Stat(a, b string, all bool) ([]FileStat, error) {
	cs, err := changes(a, b, all)
	if err != nil {
		return nil, err
	}
	stats := make([]FileStat, len(cs))
	for i, c := range cs {
		stats[i] = FileStat{Path: c.path, Binary: c.binary()}
		if stats[i].Binary || !c.contentChanged() {
			continue
		}
		if err := c.checkTextSize(); err != nil {
			return nil, err
		}
		for _, e := range textdiff.Edits(c.old.data, c.new.data) {
			switch e.Op {
			case ndiff.Delete:
				stats[i].Deleted++
			case ndiff.Insert:
				stats[i].Added++
			}
		}
	}
	return stats, nil
}

func changes(a, b string, all bool) ([]change, error) {
	am, err := walkTree(a, all)
	if err != nil {
		return nil, err
	}
	bm, err := walkTree(b, all)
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
	var cs []change
	for _, k := range keys {
		ae, aok := am[k]
		be, bok := bm[k]
		if aok && bok && ae.link != "" && be.link != "" {
			if ae.link == be.link {
				continue
			}
			return nil, fmt.Errorf("%s: symlink target changed", k)
		}
		if ae.link != "" || be.link != "" {
			return nil, fmt.Errorf("%s: symlink type changed", k)
		}
		c := change{path: k}
		if aok {
			if c.old, err = load(ae); err != nil {
				return nil, err
			}
		}
		if bok {
			if aok && ae.size == be.size && ae.mode == be.mode {
				same, err := sameContent(be.abs, c.old.data)
				if err != nil {
					return nil, err
				}
				if same {
					continue
				}
			}
			if c.new, err = load(be); err != nil {
				return nil, err
			}
		}
		cs = append(cs, c)
	}
	return cs, nil
}

func sameContent(abs string, want []byte) (bool, error) {
	data, err := os.ReadFile(abs)
	return bytes.Equal(data, want), err
}

func load(w walked) (side, error) {
	data, err := os.ReadFile(w.abs)
	return side{exists: true, mode: w.mode, data: data}, err
}

func walkTree(root string, all bool) (map[string]walked, error) {
	tree := map[string]walked{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil || rel == "." {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !all {
			top, _, _ := strings.Cut(rel, "/")
			if Exclude[path.Base(rel)] || Exclude[top] {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			target, err := os.Readlink(p)
			tree[rel] = walked{link: target}
			return err
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s: unsupported file type", rel)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		w := walked{abs: p, size: info.Size(), mode: 0o100644}
		if info.Mode().Perm()&0o111 != 0 {
			w.mode = 0o100755
		}
		tree[rel] = w
		return nil
	})
	return tree, err
}

func (c change) contentChanged() bool {
	return !c.old.exists || !c.new.exists || !bytes.Equal(c.old.data, c.new.data)
}

func (c change) binary() bool {
	return isBinary(c.old.data) || isBinary(c.new.data)
}

// git's binary heuristic
func isBinary(data []byte) bool {
	return bytes.IndexByte(data[:min(len(data), 8000)], 0) >= 0
}

func appendSection(out []byte, c change) ([]byte, error) {
	a, b := "a/"+c.path, "b/"+c.path
	out = fmt.Appendf(out, "diff --git %s %s\n", gitPath(a), gitPath(b))
	newFile, deleted := !c.old.exists, !c.new.exists
	modeChanged := !newFile && !deleted && c.old.mode != c.new.mode
	switch {
	case newFile:
		out = fmt.Appendf(out, "new file mode %06o\n", c.new.mode)
		a = "/dev/null"
	case deleted:
		out = fmt.Appendf(out, "deleted file mode %06o\n", c.old.mode)
		b = "/dev/null"
	case modeChanged:
		out = fmt.Appendf(out, "old mode %06o\nnew mode %06o\n", c.old.mode, c.new.mode)
	}
	if !c.contentChanged() {
		return out, nil
	}
	out = fmt.Appendf(out, "index %s..%s", blobHash(c.old), blobHash(c.new))
	if !newFile && !deleted && !modeChanged {
		out = fmt.Appendf(out, " %06o", c.new.mode)
	}
	out = append(out, '\n')
	if c.binary() {
		out = fmt.Appendf(out, "GIT binary patch\nliteral %d\n", len(c.new.data))
		return append(appendBinary(out, c.new.data), '\n'), nil
	}
	if err := c.checkTextSize(); err != nil {
		return nil, err
	}
	return textdiff.AppendUnified(out, c.old.data, c.new.data, textdiff.UnifiedHeader(a, b)), nil
}

func (c change) checkTextSize() error {
	for _, s := range [...]side{c.old, c.new} {
		if len(s.data) > 32<<20 {
			return fmt.Errorf("%s: file is too large to diff", c.path)
		}
		if bytes.Count(s.data, []byte{'\n'}) > 200_000 {
			return fmt.Errorf("%s: file has too many lines to diff", c.path)
		}
	}
	return nil
}

func blobHash(s side) string {
	if !s.exists {
		return "0000000000000000000000000000000000000000"
	}
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(s.data))
	h.Write(s.data)
	return hex.EncodeToString(h.Sum(nil))
}

func gitPath(p string) string {
	for i := range len(p) {
		if c := p[i]; c < 0x20 || c == '"' || c == '\\' || c == 0x7f {
			return quoteGitPath(p)
		}
	}
	return p
}

func quoteGitPath(p string) string {
	b := []byte{'"'}
	for i := range len(p) {
		switch c := p[i]; {
		case c == '"' || c == '\\':
			b = append(b, '\\', c)
		case c >= '\a' && c <= '\r':
			b = append(b, '\\', "abtnvfr"[c-'\a'])
		case c < 0x20 || c == 0x7f:
			b = fmt.Appendf(b, "\\%03o", c)
		default:
			b = append(b, c)
		}
	}
	return string(append(b, '"'))
}
