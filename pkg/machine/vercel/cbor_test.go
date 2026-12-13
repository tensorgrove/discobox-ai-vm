package vercel

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
)

// TestCBOR reads what a command's stream holds, refuses what it does not,
// and tells a stream that ended from one cut inside an item.
func TestCBOR(t *testing.T) {
	long := []byte(strings.Repeat("x", 70000))
	in := []any{int64(1), map[string]any{"id": "cmd_1", "exitCode": nil, "n": int64(-7), "big": int64(1797166415313)}, long}
	enc := cbor([]any{1, map[string]any{"id": "cmd_1", "exitCode": nil, "n": -7, "big": 1797166415313}, long})
	r := bufio.NewReader(bytes.NewReader(append(append([]byte{}, enc...), 0xf5, 0xfb, 0x3f, 0xf8, 0, 0, 0, 0, 0, 0)))
	for _, want := range []any{in, true, 1.5} {
		if got, err := readCBOR(r); err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("read %v, %v", got, err)
		}
	}
	if _, err := readCBOR(r); !errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("the end: %v, want io.EOF", err)
	}
	if _, err := readCBOR(bufio.NewReader(bytes.NewReader(enc[:len(enc)-1]))); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("a cut item: %v, want io.ErrUnexpectedEOF", err)
	}
	for name, bad := range map[string][]byte{
		"a string of no length": {0x5f}, "a huge string": {0x5b, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
		"a tag": {0xc1, 0}, "a huge array": {0x9a, 0xff, 0xff, 0xff, 0xff}, "a nest": bytes.Repeat([]byte{0x81}, 100), "a number for a key": {0xa1, 1, 1},
	} {
		if _, err := readCBOR(bufio.NewReader(bytes.NewReader(bad))); !errors.Is(err, errCBOR) {
			t.Errorf("%s: %v, want errCBOR", name, err)
		}
	}
}
