package patch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	gdiff "github.com/sourcegraph/go-diff/diff"
)

type plannedFile struct {
	data []byte
	mode os.FileMode
}

type fileOp struct {
	path   string
	data   []byte
	mode   os.FileMode
	chmod  bool
	remove bool
}

type planner struct {
	dir   string
	files map[string]plannedFile
	ops   []fileOp
}

func (p *planner) read(rel string) ([]byte, bool, error) {
	if f, ok := p.files[rel]; ok {
		return f.data, true, nil
	}
	data, err := os.ReadFile(filepath.Join(p.dir, filepath.FromSlash(rel)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

func (p *planner) mode(rel string) (os.FileMode, bool, error) {
	if f, ok := p.files[rel]; ok {
		return f.mode, true, nil
	}
	info, err := os.Stat(filepath.Join(p.dir, filepath.FromSlash(rel)))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if info.IsDir() {
		return 0, false, fmt.Errorf("%s: is a directory", rel)
	}
	return modePerm(info.Mode()), true, nil
}

func (p *planner) write(rel string, data []byte, mode os.FileMode, applyMode bool) error {
	if mode == 0 {
		applyMode = false
		if f, ok := p.files[rel]; ok {
			mode = f.mode
		} else if m, ok, err := p.mode(rel); err != nil {
			return err
		} else if ok {
			mode = m
		} else {
			mode = 0o644
		}
	}
	p.files[rel] = plannedFile{data: data, mode: mode}
	p.ops = append(p.ops, fileOp{
		path:  filepath.Join(p.dir, filepath.FromSlash(rel)),
		data:  data,
		mode:  mode,
		chmod: applyMode,
	})
	return nil
}

func (p *planner) chmod(rel string, mode os.FileMode) {
	if f, ok := p.files[rel]; ok {
		f.mode = mode
		p.files[rel] = f
	}
	p.ops = append(p.ops, fileOp{
		path:  filepath.Join(p.dir, filepath.FromSlash(rel)),
		mode:  mode,
		chmod: true,
	})
}

func (p *planner) remove(rel string) {
	delete(p.files, rel)
	p.ops = append(p.ops, fileOp{
		path:   filepath.Join(p.dir, filepath.FromSlash(rel)),
		remove: true,
	})
}

func (p *planner) commit() error {
	for _, op := range p.ops {
		if op.remove {
			if err := os.Remove(op.path); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(op.path), 0o755); err != nil {
			return err
		}
		perm := op.mode
		if perm == 0 {
			perm = 0o644
		}
		if err := os.WriteFile(op.path, op.data, perm); err != nil {
			return err
		}
		if op.chmod && runtime.GOOS != "windows" {
			if err := os.Chmod(op.path, op.mode); err != nil {
				return err
			}
		}
	}
	return nil
}

func modePerm(m os.FileMode) os.FileMode {
	if m&0o111 != 0 {
		return 0o755
	}
	return 0o644
}

func planPatch(ctx context.Context, p *planner, data []byte) error {
	for _, sec := range splitSections(data) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if len(bytes.TrimSpace(sec)) == 0 {
			continue
		}
		if hasBinaryPatch(sec) {
			if err := planBinarySection(p, sec); err != nil {
				return err
			}
			continue
		}
		if !hasHunks(sec) {
			if err := planNoHunkSection(p, sec); err != nil {
				return err
			}
			continue
		}
		files, err := gdiff.ParseMultiFileDiffOptions(sec, gdiff.ParseOptions{KeepCR: true})
		if err != nil {
			return fmt.Errorf("parse patch: %w", err)
		}
		if len(files) == 0 {
			return fmt.Errorf("parse patch: no file diff")
		}
		for _, f := range files {
			if err := planFileDiff(p, f); err != nil {
				return err
			}
		}
	}
	return nil
}

func splitSections(data []byte) [][]byte {
	var secs [][]byte
	start := 0
	for i := 0; i < len(data); {
		j := bytes.IndexByte(data[i:], '\n')
		if j < 0 {
			break
		}
		end := i + j
		if end > start && bytes.HasPrefix(data[i:end], []byte("diff --git ")) {
			secs = append(secs, data[start:i])
			start = i
		}
		i = end + 1
	}
	if start < len(data) {
		secs = append(secs, data[start:])
	}
	return secs
}

func hasBinaryPatch(sec []byte) bool {
	for len(sec) > 0 {
		var line []byte
		if i := bytes.IndexByte(sec, '\n'); i >= 0 {
			line, sec = sec[:i], sec[i+1:]
		} else {
			line, sec = sec, nil
		}
		line = bytes.TrimSuffix(line, []byte{'\r'})
		switch {
		case bytes.Equal(line, []byte("GIT binary patch")), bytes.HasPrefix(line, []byte("Binary files ")):
			return true
		case bytes.HasPrefix(line, []byte("--- ")), bytes.HasPrefix(line, []byte("@@ ")):
			return false
		}
	}
	return false
}

func hasHunks(sec []byte) bool {
	for len(sec) > 0 {
		var line []byte
		if i := bytes.IndexByte(sec, '\n'); i >= 0 {
			line, sec = sec[:i], sec[i+1:]
		} else {
			line, sec = sec, nil
		}
		if bytes.HasPrefix(line, []byte("@@ ")) {
			return true
		}
	}
	return false
}

type fileMeta struct {
	diffA, diffB     string
	oldMode, newMode os.FileMode
	hasOld, hasNew   bool
	isNew, isDeleted bool
	renameFrom       string
	renameTo         string
	hasRename        bool
	oldHash          string
}

func parseExtendedHeaders(headers []string) (fileMeta, error) {
	var m fileMeta
	for _, h := range headers {
		h = strings.TrimSuffix(h, "\r")
		switch {
		case h == "":
		case strings.HasPrefix(h, "diff --git "):
			a, b, err := splitDiffGit(h[len("diff --git "):])
			if err != nil {
				return m, err
			}
			m.diffA, m.diffB = a, b
		case strings.HasPrefix(h, "index "):
			spec := strings.Fields(h[len("index "):])
			if len(spec) == 0 {
				return m, fmt.Errorf("malformed index header %q", h)
			}
			if old, _, ok := strings.Cut(spec[0], ".."); ok {
				m.oldHash = old
			}
		case strings.HasPrefix(h, "new file mode "):
			mode, err := parseGitMode(h[len("new file mode "):])
			if err != nil {
				return m, err
			}
			m.newMode, m.hasNew, m.isNew = mode, true, true
		case strings.HasPrefix(h, "deleted file mode "):
			mode, err := parseGitMode(h[len("deleted file mode "):])
			if err != nil {
				return m, err
			}
			m.oldMode, m.hasOld, m.isDeleted = mode, true, true
		case strings.HasPrefix(h, "old mode "):
			mode, err := parseGitMode(h[len("old mode "):])
			if err != nil {
				return m, err
			}
			m.oldMode, m.hasOld = mode, true
		case strings.HasPrefix(h, "new mode "):
			mode, err := parseGitMode(h[len("new mode "):])
			if err != nil {
				return m, err
			}
			m.newMode, m.hasNew = mode, true
		case strings.HasPrefix(h, "rename from "):
			m.renameFrom, m.hasRename = unquotePath(h[len("rename from "):]), true
		case strings.HasPrefix(h, "rename to "):
			m.renameTo, m.hasRename = unquotePath(h[len("rename to "):]), true
		case strings.HasPrefix(h, "similarity index "), strings.HasPrefix(h, "dissimilarity index "):
		case strings.HasPrefix(h, "copy from "), strings.HasPrefix(h, "copy to "):
			return m, fmt.Errorf("copy patches are not supported")
		default:
			return m, fmt.Errorf("unsupported patch header %q", h)
		}
	}
	if m.hasRename && (m.renameFrom == "" || m.renameTo == "") {
		return m, fmt.Errorf("incomplete rename headers")
	}
	return m, nil
}

func parseGitMode(s string) (os.FileMode, error) {
	v, err := strconv.ParseUint(strings.TrimSpace(s), 8, 32)
	if err != nil {
		return 0, fmt.Errorf("bad file mode %q: %w", s, err)
	}
	switch {
	case v&0o170000 == 0o120000:
		return 0, fmt.Errorf("symlink patches are not supported")
	case v&0o170000 == 0o160000:
		return 0, fmt.Errorf("submodule patches are not supported")
	}
	return modePerm(os.FileMode(v)), nil
}

func unquotePath(s string) string {
	if strings.HasPrefix(s, `"`) {
		if v, err := strconv.Unquote(s); err == nil {
			return v
		}
	}
	return s
}

func splitDiffGit(rest string) (string, string, error) {
	rest = strings.TrimSuffix(rest, "\r")
	if strings.HasPrefix(rest, `"`) {
		a, rem, ok := takeQuoted(rest)
		if ok && strings.HasPrefix(rem, " ") {
			b := rem[1:]
			if strings.HasPrefix(b, `"`) {
				if bb, tail, ok := takeQuoted(b); ok && tail == "" {
					return a, bb, nil
				}
			}
			if !strings.Contains(b, `"`) {
				return a, b, nil
			}
		}
	}
	if i := strings.Index(rest, ` "`); i > 0 {
		if b, tail, ok := takeQuoted(rest[i+1:]); ok && tail == "" {
			return rest[:i], b, nil
		}
	}
	if len(rest)%2 == 1 {
		mid := len(rest) / 2
		if rest[mid] == ' ' {
			a, b := rest[:mid], rest[mid+1:]
			if len(a) > 2 && len(b) > 2 && a[1] == '/' && b[1] == '/' && a[2:] == b[2:] {
				return a, b, nil
			}
			if a == b {
				return a, b, nil
			}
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
	escaped := false
	for i := 1; i < len(s); i++ {
		switch {
		case escaped:
			escaped = false
		case s[i] == '\\':
			escaped = true
		case s[i] == '"':
			v, err := strconv.Unquote(s[:i+1])
			if err != nil {
				return "", s, false
			}
			return v, s[i+1:], true
		}
	}
	return "", s, false
}

func patchPath(name, side string) (string, error) {
	if name == "" || name == "/dev/null" {
		return "", nil
	}
	if rest, ok := strings.CutPrefix(name, side+"/"); ok {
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
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return "", fmt.Errorf("path %q escapes the target directory", p)
		}
	}
	p = path.Clean(p)
	return p, nil
}

func planFileDiff(p *planner, f *gdiff.FileDiff) error {
	meta, err := parseExtendedHeaders(f.Extended)
	if err != nil {
		return err
	}
	from, err := patchPath(f.OrigName, "a")
	if err != nil {
		return err
	}
	to, err := patchPath(f.NewName, "b")
	if err != nil {
		return err
	}
	if meta.hasRename {
		if from, err = safeRel(meta.renameFrom); err != nil {
			return err
		}
		if to, err = safeRel(meta.renameTo); err != nil {
			return err
		}
	}
	if meta.isNew && from != "" {
		return fmt.Errorf("%s: new file patch names an old file", from)
	}
	if meta.isDeleted && to != "" {
		return fmt.Errorf("%s: deleted file patch names a new file", to)
	}
	if from == "" && to == "" {
		return fmt.Errorf("patch section has no file name")
	}
	if len(f.Hunks) == 0 {
		return fmt.Errorf("%s: patch section has no hunks", to)
	}
	name := from
	if name == "" {
		name = to
	}

	var newContent []byte
	var oldContent []byte
	if from != "" {
		data, ok, err := p.read(from)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%s: file does not exist", from)
		}
		oldContent = data
	}
	newContent, err = applyHunks(oldContent, f.Hunks)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}

	if to == "" {
		if len(newContent) != 0 {
			return fmt.Errorf("%s: deletion patch leaves %d bytes", from, len(newContent))
		}
		p.remove(from)
		return nil
	}
	if from == "" {
		if _, ok, err := p.read(to); err != nil {
			return err
		} else if ok {
			return fmt.Errorf("%s: file already exists", to)
		}
		return p.write(to, newContent, meta.newMode, meta.hasNew)
	}
	if err := p.write(to, newContent, meta.newMode, meta.hasNew); err != nil {
		return err
	}
	if from != to {
		p.remove(from)
	}
	return nil
}

func planNoHunkSection(p *planner, sec []byte) error {
	if !bytes.HasPrefix(bytes.TrimLeft(sec, "\r\n"), []byte("diff --git ")) {
		return fmt.Errorf("patch section has no hunks")
	}
	var headers []string
	for _, line := range bytes.Split(sec, []byte{'\n'}) {
		s := strings.TrimSuffix(string(line), "\r")
		if s != "" {
			headers = append(headers, s)
		}
	}
	meta, err := parseExtendedHeaders(headers)
	if err != nil {
		return err
	}
	if meta.hasRename {
		from, err := safeRel(meta.renameFrom)
		if err != nil {
			return err
		}
		to, err := safeRel(meta.renameTo)
		if err != nil {
			return err
		}
		data, ok, err := p.read(from)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%s: file does not exist", from)
		}
		mode := meta.newMode
		if mode == 0 {
			if m, ok, err := p.mode(from); err != nil {
				return err
			} else if ok {
				mode = m
			}
		}
		if err := p.write(to, data, mode, mode != 0); err != nil {
			return err
		}
		if from != to {
			p.remove(from)
		}
		return nil
	}
	from, err := patchPath(meta.diffA, "a")
	if err != nil {
		return err
	}
	to, err := patchPath(meta.diffB, "b")
	if err != nil {
		return err
	}
	switch {
	case meta.isNew:
		if to == "" {
			return fmt.Errorf("new file patch has no file name")
		}
		if _, ok, err := p.read(to); err != nil {
			return err
		} else if ok {
			return fmt.Errorf("%s: file already exists", to)
		}
		return p.write(to, nil, meta.newMode, meta.hasNew)
	case meta.isDeleted:
		if from == "" {
			return fmt.Errorf("deleted file patch has no file name")
		}
		data, ok, err := p.read(from)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%s: file does not exist", from)
		}
		if len(data) != 0 {
			return fmt.Errorf("%s: deletion patch for non-empty file has no hunks", from)
		}
		p.remove(from)
		return nil
	case meta.hasOld || meta.hasNew:
		if from == "" || from != to {
			return fmt.Errorf("mode change patch has no file name")
		}
		if !meta.hasNew {
			return fmt.Errorf("%s: mode change patch has no new mode", from)
		}
		if _, ok, err := p.mode(from); err != nil {
			return err
		} else if !ok {
			return fmt.Errorf("%s: file does not exist", from)
		}
		p.chmod(from, meta.newMode)
		return nil
	}
	return fmt.Errorf("patch section has no changes")
}

func applyHunks(content []byte, hunks []*gdiff.Hunk) ([]byte, error) {
	src := splitLines(content)
	out := make([][]byte, 0, len(src))
	cursor := 0
	for hi, h := range hunks {
		entries, err := hunkEntries(h)
		if err != nil {
			return nil, err
		}
		origLines, newLines := int(h.OrigLines), int(h.NewLines)
		if origLines < 0 || newLines < 0 {
			return nil, fmt.Errorf("hunk has negative line count")
		}
		var block [][]byte
		var noNL []bool
		countOrig, countNew := 0, 0
		lastNoNL := len(entries) > 0 && !entries[len(entries)-1].hasNL
		for i, e := range entries {
			switch e.kind {
			case ' ':
				countOrig++
				countNew++
				block = append(block, e.text)
				noNL = append(noNL, e.origNoNL || (lastNoNL && i == len(entries)-1))
			case '-':
				countOrig++
				block = append(block, e.text)
				noNL = append(noNL, e.origNoNL)
			case '+':
				countNew++
			}
		}
		if countOrig != origLines || countNew != newLines {
			return nil, fmt.Errorf("hunk at line %d has %d/%d lines, header says %d/%d", h.OrigStartLine, countOrig, countNew, origLines, newLines)
		}
		start := int(h.OrigStartLine) - 1
		if origLines == 0 {
			start = int(h.OrigStartLine)
		}
		if start < 0 {
			return nil, fmt.Errorf("hunk at line %d has a negative start", h.OrigStartLine)
		}
		if start < cursor {
			start = cursor
		}
		anyNoNL := false
		for _, v := range noNL {
			anyNoNL = anyNoNL || v
		}
		loIdx, hiIdx := cursor, len(src)-len(block)
		if origLines == 0 && start > len(src) {
			return nil, fmt.Errorf("hunk at line %d is beyond end of file", h.OrigStartLine)
		}
		idx := -1
		if loIdx <= hiIdx {
			switch {
			case start < loIdx:
				for i := loIdx; i <= hiIdx; i++ {
					if matchBlock(src, block, noNL, i) {
						idx = i
						break
					}
				}
			case start > hiIdx:
				for i := hiIdx; i >= loIdx; i-- {
					if matchBlock(src, block, noNL, i) {
						idx = i
						break
					}
				}
			default:
				for k := 0; start+k <= hiIdx || start-k >= loIdx; k++ {
					if i := start + k; i <= hiIdx && matchBlock(src, block, noNL, i) {
						idx = i
						break
					}
					if k > 0 {
						if i := start - k; i >= loIdx && matchBlock(src, block, noNL, i) {
							idx = i
							break
						}
					}
				}
			}
		}
		if idx < 0 {
			return nil, fmt.Errorf("hunk at line %d does not apply", h.OrigStartLine)
		}
		if (lastNoNL || anyNoNL) && (hi != len(hunks)-1 || idx+len(block) != len(src)) {
			return nil, fmt.Errorf("hunk at line %d has a no-newline marker before end of file", h.OrigStartLine)
		}
		out = append(out, src[cursor:idx]...)
		srcIdx := 0
		for _, e := range entries {
			switch e.kind {
			case ' ':
				out = append(out, src[idx+srcIdx])
				srcIdx++
			case '-':
				srcIdx++
			case '+':
				line := make([]byte, len(e.text)+1)
				copy(line, e.text)
				if e.hasNL {
					line[len(e.text)] = '\n'
				} else {
					line = line[:len(e.text)]
				}
				out = append(out, line)
			}
		}
		cursor = idx + len(block)
	}
	out = append(out, src[cursor:]...)
	var buf bytes.Buffer
	for _, line := range out {
		buf.Write(line)
	}
	return buf.Bytes(), nil
}

type hunkLine struct {
	kind     byte
	text     []byte
	hasNL    bool
	origNoNL bool
}

func hunkEntries(h *gdiff.Hunk) ([]hunkLine, error) {
	body := h.Body
	marker := int(h.OrigNoNewlineAt)
	if marker < 0 || marker > len(body) {
		return nil, fmt.Errorf("hunk has an invalid no-newline offset")
	}
	var entries []hunkLine
	off := 0
	markerSeen := marker == 0
	for off < len(body) {
		var line []byte
		next := len(body)
		hasNL := false
		if i := bytes.IndexByte(body[off:], '\n'); i >= 0 {
			line = body[off : off+i]
			next = off + i + 1
			hasNL = true
		} else {
			line = body[off:]
		}
		if len(line) == 0 || (line[0] != ' ' && line[0] != '-' && line[0] != '+') {
			return nil, fmt.Errorf("malformed hunk line %q", line)
		}
		e := hunkLine{kind: line[0], text: line[1:], hasNL: hasNL}
		if marker != 0 && next == marker {
			e.origNoNL = true
			markerSeen = true
		}
		entries = append(entries, e)
		off = next
	}
	if !markerSeen {
		return nil, fmt.Errorf("hunk has an invalid no-newline offset")
	}
	return entries, nil
}

func matchBlock(src, block [][]byte, noNL []bool, idx int) bool {
	for i, want := range block {
		line := src[idx+i]
		if !bytes.Equal(bytes.TrimSuffix(line, []byte{'\n'}), want) {
			return false
		}
		if noNL[i] == bytes.HasSuffix(line, []byte{'\n'}) {
			return false
		}
	}
	return true
}

func splitLines(b []byte) [][]byte {
	if len(b) == 0 {
		return nil
	}
	lines := bytes.SplitAfter(b, []byte{'\n'})
	if len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	return lines
}
