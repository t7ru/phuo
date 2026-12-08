package patch

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"io"
	"strconv"
	"strings"
)

const based85AlphaMale = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz!#$%&()*+-;<=>?@^_`{|}~"

var base85Index = func() [256]int16 {
	var t [256]int16
	for i := range t {
		t[i] = -1
	}
	for i := 0; i < len(based85AlphaMale); i++ {
		t[based85AlphaMale[i]] = int16(i)
	}
	return t
}()

type binaryBlock struct {
	kind  string
	size  uint64
	lines [][]byte
}

func planBinarySection(p *planner, sec []byte) error {
	lines := bytes.Split(sec, []byte{'\n'})
	headers := make([]string, 0, 8)
	i := 0
	found := false
	for ; i < len(lines); i++ {
		s := strings.TrimSuffix(string(lines[i]), "\r")
		if s == "GIT binary patch" {
			found = true
			i++
			break
		}
		if strings.HasPrefix(s, "Binary files ") {
			return fmt.Errorf("binary patch without content")
		}
		if s != "" {
			headers = append(headers, s)
		}
	}
	if !found {
		return fmt.Errorf("binary patch without GIT binary patch header")
	}
	meta, err := parseExtendedHeaders(headers)
	if err != nil {
		return err
	}
	var from, to string
	if meta.hasRename {
		if from, err = safeRel(meta.renameFrom); err != nil {
			return err
		}
		if to, err = safeRel(meta.renameTo); err != nil {
			return err
		}
	} else {
		if from, err = patchPath(meta.diffA, "a"); err != nil {
			return err
		}
		if to, err = patchPath(meta.diffB, "b"); err != nil {
			return err
		}
	}
	if meta.isNew {
		from = ""
	}
	if meta.isDeleted {
		to = ""
	}
	if from == "" && to == "" {
		return fmt.Errorf("binary patch has no file name")
	}
	name := from
	if name == "" {
		name = to
	}
	blocks, err := parseBinaryBlocks(lines, i)
	if err != nil {
		return err
	}
	if len(blocks) == 0 {
		return fmt.Errorf("%s: binary patch has no data", name)
	}
	var base []byte
	if from != "" {
		data, ok, err := p.read(from)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%s: file does not exist", from)
		}
		base = data
		if meta.oldHash != "" && strings.Trim(meta.oldHash, "0") != "" {
			if !strings.HasPrefix(blobHash(base), strings.ToLower(meta.oldHash)) {
				return fmt.Errorf("%s: file contents do not match the patch", from)
			}
		}
	}
	result, err := decodeBinaryBlocks(base, blocks)
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if to == "" {
		if len(result) != 0 {
			return fmt.Errorf("%s: binary deletion patch leaves %d bytes", from, len(result))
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
		return p.write(to, result, meta.newMode, meta.hasNew)
	}
	if err := p.write(to, result, meta.newMode, meta.hasNew); err != nil {
		return err
	}
	if from != to {
		p.remove(from)
	}
	return nil
}

func parseBinaryBlocks(lines [][]byte, i int) ([]binaryBlock, error) {
	var blocks []binaryBlock
	for i < len(lines) {
		s := strings.TrimSuffix(string(lines[i]), "\r")
		i++
		if s == "" {
			continue
		}
		var kind, sizeText string
		switch {
		case strings.HasPrefix(s, "literal "):
			kind, sizeText = "literal", s[len("literal "):]
		case strings.HasPrefix(s, "delta "):
			kind, sizeText = "delta", s[len("delta "):]
		default:
			return nil, fmt.Errorf("unexpected binary patch line %q", s)
		}
		size, err := strconv.ParseUint(strings.TrimSpace(sizeText), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("bad binary patch size %q", sizeText)
		}
		var enc [][]byte
		for i < len(lines) && len(lines[i]) > 0 {
			enc = append(enc, lines[i])
			i++
		}
		if i < len(lines) {
			i++
		}
		blocks = append(blocks, binaryBlock{kind: kind, size: size, lines: enc})
	}
	return blocks, nil
}

func decodeBinaryBlocks(base []byte, blocks []binaryBlock) ([]byte, error) {
	return decodeBinaryBlock(base, blocks[0])
}

func decodeBinaryBlock(base []byte, blk binaryBlock) ([]byte, error) {
	var enc []byte
	for _, line := range blk.lines {
		chunk, err := decodeBase85Line(line)
		if err != nil {
			return nil, err
		}
		enc = append(enc, chunk...)
	}
	zr, err := zlib.NewReader(bytes.NewReader(enc))
	if err != nil {
		return nil, fmt.Errorf("bad binary patch data: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(zr, int64(blk.size)+1))
	if err != nil {
		return nil, fmt.Errorf("bad binary patch data: %w", err)
	}
	if err := zr.Close(); err != nil {
		return nil, fmt.Errorf("bad binary patch data: %w", err)
	}
	if uint64(len(data)) != blk.size {
		return nil, fmt.Errorf("binary patch size mismatch: got %d want %d", len(data), blk.size)
	}
	if blk.kind == "literal" {
		return data, nil
	}
	return applyDelta(base, data)
}

func decodeBase85Line(line []byte) ([]byte, error) {
	if len(line) == 0 {
		return nil, fmt.Errorf("empty binary patch line")
	}
	var n int
	switch c := line[0]; {
	case c >= 'A' && c <= 'Z':
		n = int(c-'A') + 1
	case c >= 'a' && c <= 'z':
		n = int(c-'a') + 27
	default:
		return nil, fmt.Errorf("bad binary patch line prefix %q", c)
	}
	data := line[1:]
	groups := (n + 3) / 4
	if len(data) != groups*5 {
		return nil, fmt.Errorf("bad binary patch line length")
	}
	out := make([]byte, groups*4)
	for g := 0; g < groups; g++ {
		var acc uint64
		for k := 0; k < 5; k++ {
			v := base85Index[data[g*5+k]]
			if v < 0 {
				return nil, fmt.Errorf("bad base85 character %q", data[g*5+k])
			}
			acc = acc*85 + uint64(v)
		}
		if acc > 0xffffffff {
			return nil, fmt.Errorf("bad base85 group")
		}
		out[g*4] = byte(acc >> 24)
		out[g*4+1] = byte(acc >> 16)
		out[g*4+2] = byte(acc >> 8)
		out[g*4+3] = byte(acc)
	}
	return out[:n], nil
}

func applyDelta(base, delta []byte) ([]byte, error) {
	srcSize, rest, err := deltaVarint(delta)
	if err != nil {
		return nil, err
	}
	dstSize, rest, err := deltaVarint(rest)
	if err != nil {
		return nil, err
	}
	if srcSize != uint64(len(base)) {
		return nil, fmt.Errorf("delta source size %d does not match %d", srcSize, len(base))
	}
	if dstSize > uint64(^uint(0)>>1) {
		return nil, fmt.Errorf("delta destination size %d is too large", dstSize)
	}
	hint := min(int(dstSize), 1<<20)
	out := make([]byte, 0, hint)
	for len(rest) > 0 {
		cmd := rest[0]
		rest = rest[1:]
		switch {
		case cmd&0x80 != 0:
			var off, size uint64
			for i := range 4 {
				if cmd&(1<<i) != 0 {
					if len(rest) == 0 {
						return nil, io.ErrUnexpectedEOF
					}
					off |= uint64(rest[0]) << (8 * i)
					rest = rest[1:]
				}
			}
			for i := range 3 {
				if cmd&(0x10<<i) != 0 {
					if len(rest) == 0 {
						return nil, io.ErrUnexpectedEOF
					}
					size |= uint64(rest[0]) << (8 * i)
					rest = rest[1:]
				}
			}
			if size == 0 {
				size = 0x10000
			}
			if off+size > uint64(len(base)) {
				return nil, fmt.Errorf("delta copy out of range")
			}
			out = append(out, base[off:off+size]...)
		case cmd != 0:
			if int(cmd) > len(rest) {
				return nil, io.ErrUnexpectedEOF
			}
			out = append(out, rest[:cmd]...)
			rest = rest[cmd:]
		default:
			return nil, fmt.Errorf("invalid delta opcode 0")
		}
		if uint64(len(out)) > dstSize {
			return nil, fmt.Errorf("delta output exceeds %d bytes", dstSize)
		}
	}
	if uint64(len(out)) != dstSize {
		return nil, fmt.Errorf("delta size mismatch: got %d want %d", len(out), dstSize)
	}
	return out, nil
}

func deltaVarint(data []byte) (uint64, []byte, error) {
	var v uint64
	var shift uint
	for i := 0; ; i++ {
		if i >= len(data) {
			return 0, nil, io.ErrUnexpectedEOF
		}
		b := data[i]
		v |= uint64(b&0x7f) << shift
		if b&0x80 == 0 {
			return v, data[i+1:], nil
		}
		shift += 7
		if shift > 63 {
			return 0, nil, fmt.Errorf("delta varint overflow")
		}
	}
}

func encodeBinary(data []byte) ([]byte, error) {
	var compressed bytes.Buffer
	zw, err := zlib.NewWriterLevel(&compressed, zlib.BestSpeed)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(data); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	enc := compressed.Bytes()
	var out bytes.Buffer
	for len(enc) > 0 {
		n := min(len(enc), 52)
		var c byte
		if n <= 26 {
			c = 'A' + byte(n-1)
		} else {
			c = 'a' + byte(n-27)
		}
		out.WriteByte(c)
		for i := 0; i < n; i += 4 {
			var acc uint32
			for j := range 4 {
				acc <<= 8
				if i+j < n {
					acc |= uint32(enc[i+j])
				}
			}
			var group [5]byte
			for j := 4; j >= 0; j-- {
				group[j] = based85AlphaMale[acc%85]
				acc /= 85
			}
			out.Write(group[:])
		}
		out.WriteByte('\n')
		enc = enc[n:]
	}
	return out.Bytes(), nil
}
