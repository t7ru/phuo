package patch

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

type filePatch struct {
	from, to     string // "" for /dev/null
	newMode      os.FileMode
	isNew, isDel bool
	renamed      bool
	oldHash      string
	hunks        []hunk
	binary       []byte
	delta        bool
	hasBinary    bool
	body         bool // a later ---/+++ starts the next file
	git          bool
}

type hunk struct {
	oldStart, oldLines int
	lines              []hunkLine
}

// line keeps its newline unless the patch marks it missing
type hunkLine struct {
	kind byte
	line []byte
}

type planned struct {
	data     []byte
	mode     os.FileMode
	origMode os.FileMode
	exists   bool
	onDisk   bool
	dirty    bool
}

// a symlink in the tree can't redirect writes outside it
type planner struct {
	root  *os.Root
	files map[string]*planned
}

func (p *planner) get(rel string) (*planned, error) {
	if f, ok := p.files[rel]; ok {
		return f, nil
	}
	f := &planned{}
	name := filepath.FromSlash(rel)
	info, err := p.root.Stat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	case info.IsDir():
		return nil, fmt.Errorf("%s: is a directory", rel)
	default:
		if f.data, err = p.root.ReadFile(name); err != nil {
			return nil, err
		}
		f.mode = modePerm(info.Mode())
		f.origMode, f.exists, f.onDisk = f.mode, true, true
	}
	p.files[rel] = f
	return f, nil
}

func (p *planner) commit() error {
	for rel, f := range p.files {
		if f.dirty && !f.exists && f.onDisk {
			if err := p.root.Remove(filepath.FromSlash(rel)); err != nil {
				return err
			}
		}
	}
	for rel, f := range p.files {
		if !f.dirty || !f.exists {
			continue
		}
		name := filepath.FromSlash(rel)
		if err := p.root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			return err
		}
		if err := p.root.WriteFile(name, f.data, f.mode); err != nil {
			return err
		}
		// WriteFile only sets the mode on create
		if f.onDisk && f.mode != f.origMode && runtime.GOOS != "windows" {
			if err := p.root.Chmod(name, f.mode); err != nil {
				return err
			}
		}
	}
	return nil
}

func (p *planner) apply(fp *filePatch) error {
	if !fp.body && !fp.isNew && !fp.isDel && !fp.renamed && fp.newMode == 0 {
		return fmt.Errorf("%s: patch section has no changes", cmpOr(fp.from, fp.to))
	}
	var src *planned
	var old []byte
	mode := os.FileMode(0o644)
	if fp.from != "" {
		f, err := p.get(fp.from)
		if err != nil {
			return err
		}
		if !f.exists {
			return fmt.Errorf("%s: file does not exist", fp.from)
		}
		src, old, mode = f, f.data, f.mode
	}
	if fp.to != "" && fp.to != fp.from {
		f, err := p.get(fp.to)
		if err != nil {
			return err
		}
		if f.exists {
			return fmt.Errorf("%s: file already exists", fp.to)
		}
	}
	if fp.newMode != 0 {
		mode = fp.newMode
	}
	out := old
	var err error
	switch {
	case fp.hasBinary:
		if fp.oldHash != "" && strings.Trim(fp.oldHash, "0") != "" && !strings.HasPrefix(blobHash(side{exists: true, data: old}), strings.ToLower(fp.oldHash)) {
			return fmt.Errorf("%s: file contents do not match the patch", fp.from)
		}
		out = fp.binary
		if fp.delta {
			out, err = applyDelta(old, fp.binary)
		}
	case len(fp.hunks) > 0:
		if fp.from != "" && bytes.IndexByte(old, '\r') < 0 {
			stripCR(fp.hunks)
		}
		out, err = applyHunks(old, fp.hunks)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", cmpOr(fp.from, fp.to), err)
	}
	if fp.to == "" {
		if len(out) != 0 {
			return fmt.Errorf("%s: deletion patch leaves %d bytes", fp.from, len(out))
		}
		src.exists, src.dirty, src.data = false, true, nil
		return nil
	}
	if src != nil && fp.from != fp.to {
		src.exists, src.dirty, src.data = false, true, nil
	}
	dst := p.files[fp.to]
	dst.data, dst.mode, dst.exists, dst.dirty = out, mode, true, true
	return nil
}

// autocrlf checkouts turn committed patches CRLF
// a CR can't be content when the target has none
func stripCR(hunks []hunk) {
	for _, h := range hunks {
		for _, l := range h.lines {
			if !bytes.HasSuffix(bytes.TrimSuffix(l.line, []byte{'\n'}), []byte{'\r'}) {
				return
			}
		}
	}
	for _, h := range hunks {
		for i := range h.lines {
			l := h.lines[i].line
			if l[len(l)-1] == '\n' {
				l[len(l)-2] = '\n'
			}
			h.lines[i].line = l[:len(l)-1]
		}
	}
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func modePerm(m os.FileMode) os.FileMode {
	if m&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

func collectLines(data []byte) [][]byte {
	if len(data) == 0 {
		return nil
	}
	lines := make([][]byte, 0, bytes.Count(data, []byte{'\n'})+1)
	for l := range bytes.Lines(data) {
		lines = append(lines, l)
	}
	return lines
}

func parsePatch(data []byte) ([]*filePatch, error) {
	lines := collectLines(data)
	var fps []*filePatch
	var cur *filePatch
	header := func(l []byte) string { return string(bytes.TrimRight(l, "\r\n")) }
	for i := 0; i < len(lines); i++ {
		l := header(lines[i])
		switch {
		case strings.HasPrefix(l, "diff --git "):
			a, b, err := splitDiffGit(l[len("diff --git "):])
			if err != nil {
				return nil, err
			}
			cur = &filePatch{git: true}
			if cur.from, err = patchPath(a, "a"); err != nil {
				return nil, err
			}
			if cur.to, err = patchPath(b, "b"); err != nil {
				return nil, err
			}
			fps = append(fps, cur)
		case strings.HasPrefix(l, "--- ") && i+1 < len(lines) && bytes.HasPrefix(lines[i+1], []byte("+++ ")):
			if cur == nil || cur.body {
				cur = &filePatch{}
				fps = append(fps, cur)
			}
			from, err := patchPath(headerName(l[4:]), "a")
			if err != nil {
				return nil, err
			}
			to, err := patchPath(headerName(header(lines[i+1])[4:]), "b")
			if err != nil {
				return nil, err
			}
			if !cur.renamed {
				cur.from, cur.to = from, to
			}
			cur.body = true
			i++
		case strings.HasPrefix(l, "@@ "):
			if cur == nil {
				return nil, fmt.Errorf("hunk without a file header")
			}
			h, next, err := parseHunk(lines, i)
			if err != nil {
				return nil, err
			}
			cur.hunks = append(cur.hunks, h)
			cur.body = true
			i = next - 1
		case l == "GIT binary patch":
			if cur == nil || !cur.git {
				return nil, fmt.Errorf("binary patch without a diff --git header")
			}
			next, err := parseBinary(cur, lines, i+1)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", cmpOr(cur.from, cur.to), err)
			}
			i = next - 1
		case cur != nil && cur.git && !cur.body:
			if err := parseExtended(cur, l); err != nil {
				return nil, err
			}
		}
		// preamble and trailers are skipped like git apply does
	}
	if len(fps) == 0 {
		return nil, fmt.Errorf("patch contains no file changes")
	}
	for _, fp := range fps {
		if fp.isNew {
			fp.from = ""
		}
		if fp.isDel {
			fp.to = ""
		}
		if fp.from == "" && fp.to == "" {
			return nil, fmt.Errorf("patch section has no file name")
		}
	}
	return fps, nil
}

func parseExtended(fp *filePatch, h string) error {
	var err error
	switch {
	case h == "", strings.HasPrefix(h, "similarity index "), strings.HasPrefix(h, "dissimilarity index "):
	case strings.HasPrefix(h, "index "):
		fp.oldHash, _, _ = strings.Cut(h[len("index "):], "..")
	case strings.HasPrefix(h, "new file mode "):
		fp.newMode, err = parseGitMode(h[len("new file mode "):])
		fp.isNew = true
	case strings.HasPrefix(h, "deleted file mode "):
		_, err = parseGitMode(h[len("deleted file mode "):])
		fp.isDel = true
	case strings.HasPrefix(h, "old mode "):
		_, err = parseGitMode(h[len("old mode "):])
	case strings.HasPrefix(h, "new mode "):
		fp.newMode, err = parseGitMode(h[len("new mode "):])
	case strings.HasPrefix(h, "rename from "):
		fp.from, err = safeRel(unquotePath(h[len("rename from "):]))
		fp.renamed = true
	case strings.HasPrefix(h, "rename to "):
		fp.to, err = safeRel(unquotePath(h[len("rename to "):]))
		fp.renamed = true
	case strings.HasPrefix(h, "copy from "), strings.HasPrefix(h, "copy to "):
		return fmt.Errorf("copy patches are not supported")
	case strings.HasPrefix(h, "Binary files "):
		return fmt.Errorf("binary patch without content")
	default:
		return fmt.Errorf("unsupported patch header %q", h)
	}
	return err
}

func parseHunk(lines [][]byte, i int) (hunk, int, error) {
	hdr := string(bytes.TrimRight(lines[i], "\r\n"))
	oldR, rest, ok1 := strings.Cut(strings.TrimPrefix(hdr, "@@ -"), " +")
	newR, _, ok2 := strings.Cut(rest, " @@")
	oldStart, oldLines, err1 := parseRange(oldR)
	_, newLines, err2 := parseRange(newR)
	if !ok1 || !ok2 || err1 != nil || err2 != nil {
		return hunk{}, 0, fmt.Errorf("malformed hunk header %q", hdr)
	}
	h := hunk{oldStart: oldStart, oldLines: oldLines}
	o, n := 0, 0
	for i++; i < len(lines) && (o < oldLines || n < newLines); i++ {
		l := lines[i]
		if len(l) == 0 || !bytes.HasSuffix(l, []byte{'\n'}) {
			return hunk{}, 0, fmt.Errorf("truncated hunk %q", hdr)
		}
		switch l[0] {
		case ' ':
			o++
			n++
		case '-':
			o++
		case '+':
			n++
		case '\\':
			if !h.dropNewline() {
				return hunk{}, 0, fmt.Errorf("misplaced no-newline marker in %q", hdr)
			}
			continue
		default:
			return hunk{}, 0, fmt.Errorf("malformed hunk line %q", l)
		}
		h.lines = append(h.lines, hunkLine{kind: l[0], line: l[1:]})
	}
	if o != oldLines || n != newLines {
		return hunk{}, 0, fmt.Errorf("truncated hunk %q", hdr)
	}
	if i < len(lines) && len(lines[i]) > 0 && lines[i][0] == '\\' {
		if !h.dropNewline() {
			return hunk{}, 0, fmt.Errorf("misplaced no-newline marker in %q", hdr)
		}
		i++
	}
	return h, i, nil
}

func (h *hunk) dropNewline() bool {
	if len(h.lines) == 0 {
		return false
	}
	l := &h.lines[len(h.lines)-1].line
	if !bytes.HasSuffix(*l, []byte{'\n'}) {
		return false
	}
	*l = (*l)[:len(*l)-1]
	return true
}

func parseRange(s string) (int, int, error) {
	start, count, ok := strings.Cut(s, ",")
	a, err := strconv.Atoi(start)
	if err != nil || !ok {
		return a, 1, err
	}
	b, err := strconv.Atoi(count)
	if b < 0 {
		return 0, 0, fmt.Errorf("negative line count")
	}
	return a, b, err
}

// the reverse block is never needed
func parseBinary(fp *filePatch, lines [][]byte, i int) (int, error) {
	if i >= len(lines) {
		return i, fmt.Errorf("binary patch has no data")
	}
	l := string(bytes.TrimRight(lines[i], "\r\n"))
	kind, sizeText, _ := strings.Cut(l, " ")
	if kind != "literal" && kind != "delta" {
		return i, fmt.Errorf("unexpected binary patch line %q", l)
	}
	size, err := strconv.Atoi(sizeText)
	if err != nil || size < 0 {
		return i, fmt.Errorf("bad binary patch size %q", sizeText)
	}
	start := i + 1
	for i = start; i < len(lines); i++ {
		if lines[i] = bytes.TrimRight(lines[i], "\r\n"); len(lines[i]) == 0 {
			break
		}
	}
	fp.binary, err = decodeBinary(lines[start:i], size)
	fp.delta, fp.hasBinary, fp.body = kind == "delta", true, true
	return i, err
}

func headerName(s string) string {
	if strings.HasPrefix(s, `"`) {
		if v, _, ok := takeQuoted(s); ok {
			return v
		}
	}
	name, _, _ := strings.Cut(s, "\t")
	return name
}

func parseGitMode(s string) (os.FileMode, error) {
	v, err := strconv.ParseUint(strings.TrimSpace(s), 8, 32)
	if err != nil {
		return 0, fmt.Errorf("bad file mode %q: %w", s, err)
	}
	switch v & 0o170000 {
	case 0o120000:
		return 0, fmt.Errorf("symlink patches are not supported")
	case 0o160000:
		return 0, fmt.Errorf("submodule patches are not supported")
	}
	return modePerm(os.FileMode(v)), nil
}

func unquotePath(s string) string {
	if v, _, ok := takeQuoted(s); ok {
		return v
	}
	return s
}

func splitDiffGit(rest string) (string, string, error) {
	if a, rem, ok := takeQuoted(rest); ok && strings.HasPrefix(rem, " ") {
		if b, tail, ok := takeQuoted(rem[1:]); ok && tail == "" {
			return a, b, nil
		}
		if !strings.Contains(rem[1:], `"`) {
			return a, rem[1:], nil
		}
	}
	if i := strings.Index(rest, ` "`); i > 0 {
		if b, tail, ok := takeQuoted(rest[i+1:]); ok && tail == "" {
			return rest[:i], b, nil
		}
	}
	// unquoted paths with spaces only split where both sides match
	if len(rest)%2 == 1 {
		mid := len(rest) / 2
		a, b := rest[:mid], rest[mid+1:]
		if rest[mid] == ' ' && (a == b || len(a) > 2 && a[1] == '/' && b[1] == '/' && a[2:] == b[2:]) {
			return a, b, nil
		}
	}
	if i := strings.LastIndex(rest, " b/"); i > 0 {
		return rest[:i], rest[i+1:], nil
	}
	return "", "", fmt.Errorf("cannot parse diff --git paths %q", rest)
}

func takeQuoted(s string) (string, string, bool) {
	if !strings.HasPrefix(s, `"`) {
		return "", s, false
	}
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '"':
			v, err := strconv.Unquote(s[:i+1])
			return v, s[i+1:], err == nil
		}
	}
	return "", s, false
}

func patchPath(name, prefix string) (string, error) {
	if name == "/dev/null" {
		return "", nil
	}
	if rest, ok := strings.CutPrefix(name, prefix+"/"); ok {
		name = rest
	}
	return safeRel(name)
}

func safeRel(p string) (string, error) {
	if runtime.GOOS == "windows" {
		p = strings.ReplaceAll(p, "\\", "/")
	}
	if p == "" || p == "." {
		return "", fmt.Errorf("invalid empty path in patch")
	}
	if path.IsAbs(p) || filepath.IsAbs(p) || filepath.VolumeName(p) != "" {
		return "", fmt.Errorf("absolute path %q in patch", p)
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == ".." {
			return "", fmt.Errorf("path %q escapes the target directory", p)
		}
	}
	return path.Clean(p), nil
}

func applyHunks(content []byte, hunks []hunk) ([]byte, error) {
	src := collectLines(content)
	out := make([]byte, 0, len(content))
	// a line without a newline may only be the last one
	put := func(ls ...[]byte) bool {
		for _, l := range ls {
			if len(out) > 0 && out[len(out)-1] != '\n' {
				return false
			}
			out = append(out, l...)
		}
		return true
	}
	cursor := 0
	for _, h := range hunks {
		var block [][]byte
		for _, e := range h.lines {
			if e.kind != '+' {
				block = append(block, e.line)
			}
		}
		start := h.oldStart
		if h.oldLines > 0 {
			start--
		}
		lo, hi := cursor, len(src)-len(block)
		if hi < lo {
			return nil, fmt.Errorf("hunk at line %d does not apply", h.oldStart)
		}
		start = max(lo, min(start, hi))
		idx := -1
		for k := 0; idx < 0 && (start+k <= hi || start-k >= lo); k++ {
			if i := start + k; i <= hi && matchBlock(src[i:], block) {
				idx = i
			} else if i := start - k; k > 0 && i >= lo && matchBlock(src[i:], block) {
				idx = i
			}
		}
		if idx < 0 {
			return nil, fmt.Errorf("hunk at line %d does not apply", h.oldStart)
		}
		if !put(src[cursor:idx]...) {
			return nil, errNoNL(h)
		}
		s := idx
		for _, e := range h.lines {
			ok := true
			switch e.kind {
			case ' ':
				ok = put(src[s])
				s++
			case '-':
				s++
			case '+':
				ok = put(e.line)
			}
			if !ok {
				return nil, errNoNL(h)
			}
		}
		cursor = idx + len(block)
	}
	if !put(src[cursor:]...) {
		return nil, fmt.Errorf("last hunk has a no-newline marker before end of file")
	}
	return out, nil
}

func errNoNL(h hunk) error {
	return fmt.Errorf("hunk at line %d has a no-newline marker before end of file", h.oldStart)
}

func matchBlock(src, block [][]byte) bool {
	for i, want := range block {
		if !bytes.Equal(src[i], want) {
			return false
		}
	}
	return true
}
