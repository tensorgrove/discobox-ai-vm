package vercel

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
)

// A command's output comes as a sequence of CBOR items (RFC 8742), since
// Vercel's other form, NDJSON, carries output as text, which loses bytes
// that are not UTF-8. The driver reads the little of CBOR the stream uses,
// and refuses the rest, rather than take a dependency for it.

// maxCBORItem is the longest string a frame may carry, and maxCBORLen the
// most items of an array or a map. Vercel's frames were at most 64 KiB (Dec
// 13, 2026).
const (
	maxCBORItem  = 16 << 20
	maxCBORLen   = 1 << 16
	maxCBORDepth = 16
)

var errCBOR = errors.New("an item the driver does not read")

// readCBOR reads one item: an unsigned or negative integer as int64, a
// byte string as []byte, text as string, an array as []any, a map of text
// keys as map[string]any, a float as float64, a boolean, or nil. It returns
// io.EOF only where the sequence ends between two items.
func readCBOR(r *bufio.Reader) (any, error) {
	if _, err := r.Peek(1); err != nil {
		return nil, err
	}
	v, err := readItem(r, 0)
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return v, err
}

func readItem(r *bufio.Reader, depth int) (any, error) {
	head, err := r.ReadByte()
	if err != nil {
		return nil, err
	}
	if depth > maxCBORDepth {
		return nil, fmt.Errorf("%w: nested too deep", errCBOR)
	}
	major, info := head>>5, head&0x1f
	if major == 7 {
		return readSimple(r, info)
	}
	n, err := readLength(r, info)
	if err != nil {
		return nil, err
	}
	switch major {
	case 0, 1:
		if n > math.MaxInt64 {
			return nil, fmt.Errorf("%w: an integer past 64 bits", errCBOR)
		}
		if major == 1 {
			return -1 - int64(n), nil
		}
		return int64(n), nil
	case 2, 3:
		if n > maxCBORItem {
			return nil, fmt.Errorf("%w: a string of %d bytes", errCBOR, n)
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(r, b); err != nil {
			return nil, err
		}
		if major == 3 {
			return string(b), nil
		}
		return b, nil
	case 4:
		if n > maxCBORLen {
			return nil, fmt.Errorf("%w: an array of %d", errCBOR, n)
		}
		out := make([]any, 0, min(n, 64))
		for range n {
			v, err := readItem(r, depth+1)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
		}
		return out, nil
	case 5:
		if n > maxCBORLen {
			return nil, fmt.Errorf("%w: a map of %d", errCBOR, n)
		}
		out := map[string]any{}
		for range n {
			k, err := readItem(r, depth+1)
			if err != nil {
				return nil, err
			}
			key, ok := k.(string)
			if !ok {
				return nil, fmt.Errorf("%w: a map key that is not text", errCBOR)
			}
			if out[key], err = readItem(r, depth+1); err != nil {
				return nil, err
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("%w: major type %d", errCBOR, major)
}

// readLength is an item's argument: its value, or its length.
func readLength(r io.Reader, info byte) (uint64, error) {
	if info < 24 {
		return uint64(info), nil
	}
	if info > 27 {
		return 0, fmt.Errorf("%w: a length of no bound", errCBOR)
	}
	return readUint(r, 1<<(info-24))
}

func readUint(r io.Reader, size int) (uint64, error) {
	var b [8]byte
	if _, err := io.ReadFull(r, b[8-size:]); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(b[:]), nil
}

func readSimple(r io.Reader, info byte) (any, error) {
	switch info {
	case 20, 21:
		return info == 21, nil
	case 22, 23:
		return nil, nil //nolint:nilnil // null and undefined are read as nil
	case 26:
		n, err := readUint(r, 4)
		return float64(math.Float32frombits(uint32(n))), err //nolint:gosec // G115: 4 bytes were read
	case 27:
		n, err := readUint(r, 8)
		return math.Float64frombits(n), err
	}
	return nil, fmt.Errorf("%w: simple value %d", errCBOR, info)
}
