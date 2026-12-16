package patch

import (
	"bytes"
	"compress/zlib"
	"fmt"
	"io"
)

const based85AlphaMale = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz!#$%&()*+-;<=>?@^_`{|}~"

var base85Index = func() (t [256]int8) {
	for i := range t {
		t[i] = -1
	}
	for i := range len(based85AlphaMale) {
		t[based85AlphaMale[i]] = int8(i)
	}
	return t
}()

func decodeBinary(lines [][]byte, size int) ([]byte, error) {
	var enc []byte
	for _, line := range lines {
		var err error
		if enc, err = appendBase85Line(enc, line); err != nil {
			return nil, err
		}
	}
	zr, err := zlib.NewReader(bytes.NewReader(enc))
	if err != nil {
		return nil, fmt.Errorf("bad binary patch data: %w", err)
	}
	data, err := io.ReadAll(io.LimitReader(zr, int64(size)+1))
	if err == nil {
		err = zr.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("bad binary patch data: %w", err)
	}
	if len(data) != size {
		return nil, fmt.Errorf("binary patch size mismatch: got %d want %d", len(data), size)
	}
	return data, nil
}

func appendBase85Line(dst, line []byte) ([]byte, error) {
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
	if len(data) != (n+3)/4*5 {
		return nil, fmt.Errorf("bad binary patch line length")
	}
	start := len(dst)
	for len(data) >= 5 {
		v0 := base85Index[data[0]]
		v1 := base85Index[data[1]]
		v2 := base85Index[data[2]]
		v3 := base85Index[data[3]]
		v4 := base85Index[data[4]]
		if v0|v1|v2|v3|v4 < 0 {
			for _, c := range data[:5] {
				if base85Index[c] < 0 {
					return nil, fmt.Errorf("bad base85 character %q", c)
				}
			}
		}
		acc := ((((uint64(v0)*85+uint64(v1))*85+uint64(v2))*85+uint64(v3))*85 + uint64(v4))
		if acc > 0xffffffff {
			return nil, fmt.Errorf("bad base85 group")
		}
		dst = append(dst, byte(acc>>24), byte(acc>>16), byte(acc>>8), byte(acc))
		data = data[5:]
	}
	return dst[:start+n], nil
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
	if dstSize > 1<<40 {
		return nil, fmt.Errorf("delta destination size %d is too large", dstSize)
	}
	out := make([]byte, 0, min(dstSize, 1<<20))
	for len(rest) > 0 {
		cmd := rest[0]
		rest = rest[1:]
		switch {
		case cmd&0x80 != 0:
			var off, size uint64
			for i := range 7 {
				if cmd&(1<<i) == 0 {
					continue
				}
				if len(rest) == 0 {
					return nil, io.ErrUnexpectedEOF
				}
				if i < 4 {
					off |= uint64(rest[0]) << (8 * i)
				} else {
					size |= uint64(rest[0]) << (8 * (i - 4))
				}
				rest = rest[1:]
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
	for i, b := range data {
		if i > 9 {
			return 0, nil, fmt.Errorf("delta varint overflow")
		}
		v |= uint64(b&0x7f) << (7 * i)
		if b&0x80 == 0 {
			return v, data[i+1:], nil
		}
	}
	return 0, nil, io.ErrUnexpectedEOF
}

func appendBinary(out, data []byte) []byte {
	var z bytes.Buffer
	zw, _ := zlib.NewWriterLevel(&z, zlib.BestSpeed)
	zw.Write(data)
	zw.Close()
	enc := z.Bytes()
	for len(enc) > 0 {
		n := min(len(enc), 52)
		if n <= 26 {
			out = append(out, 'A'+byte(n-1))
		} else {
			out = append(out, 'a'+byte(n-27))
		}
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
			out = append(out, group[:]...)
		}
		out = append(out, '\n')
		enc = enc[n:]
	}
	return out
}
