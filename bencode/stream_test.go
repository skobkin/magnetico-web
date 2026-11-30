// Adapted from tgragnato/magnetico commit 4bc0471c.

package bencode

import (
	"errors"
	"io"
	"math"
	"strconv"
	"strings"
	"testing"
)

type streamPairs struct {
	keys []string
	n    int64
}

func (p *streamPairs) UnmarshalBencodeStream(s *Stream) error {
	if err := s.EnterDict(); err != nil {
		return err
	}
	for {
		key, ok, err := s.NextKey()
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		p.keys = append(p.keys, key)
		if err := s.Decode(&p.n); err != nil {
			return err
		}
	}
}

func TestStreamUnmarshaler(t *testing.T) {
	t.Parallel()

	var got struct {
		A streamPairs `bencode:"a"`
		B int         `bencode:"b"`
	}
	if err := Unmarshal([]byte("d1:ad1:xi1e1:yi2ee1:bi3ee"), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.A.keys) != 2 || got.A.keys[0] != "x" || got.A.keys[1] != "y" || got.A.n != 2 || got.B != 3 {
		t.Fatalf("unexpected result %+v", got)
	}
}

func TestStreamUnmarshalerErrors(t *testing.T) {
	t.Parallel()

	for _, in := range []string{"", "i1e", "d", "d1:x", "d2:xi1ee", "d01:xi1ee", "d1:xi1e", "d1:xi1eee"} {
		if err := Unmarshal([]byte(in), new(streamPairs)); err == nil {
			t.Errorf("expected error for %q", in)
		}
	}

	var ue *UnmarshalerError
	if err := Unmarshal([]byte("i1e"), new(streamPairs)); !errors.As(err, &ue) {
		t.Errorf("expected UnmarshalerError, got %v", err)
	} else if !strings.Contains(err.Error(), "UnmarshalBencodeStream for type *bencode.streamPairs") {
		t.Errorf("error does not name the stream method and receiver type: %v", err)
	}

	// Input that ends inside the value is an unexpected EOF, also where Stream.Decode hits it.
	for _, in := range []string{"d1:x", "d1:xi1"} {
		if err := Unmarshal([]byte(in), new(streamPairs)); err == nil || !strings.Contains(err.Error(), io.ErrUnexpectedEOF.Error()) {
			t.Errorf("expected unexpected EOF for %q, got %v", in, err)
		}
	}
}

// The stream path matches on static types, as the Unmarshaler path does: the value an interface holds is
// replaced, not decoded into, even if it implements StreamUnmarshaler (or is a typed nil pointer).
func TestStreamUnmarshalerNotThroughInterface(t *testing.T) {
	t.Parallel()

	for _, held := range []any{(*streamPairs)(nil), &streamPairs{}} {
		x := held
		if err := Unmarshal([]byte("d1:xi1ee"), &x); err != nil {
			t.Fatalf("holding %T: %v", held, err)
		}
		if m, ok := x.(map[string]any); !ok || m["x"] != int64(1) {
			t.Errorf("holding %T: got %#v", held, x)
		}
	}
}

func TestStreamLengthAndKeyErrors(t *testing.T) {
	t.Parallel()

	for _, in := range []string{
		"dxe",                    // key not a string
		"d1x",                    // invalid length byte
		"d12",                    // EOF inside length
		"d99999999999999999999:", // length exceeds the default MaxStrLen
		"d5:ab",                  // truncated key
	} {
		if err := Unmarshal([]byte(in), new(streamPairs)); err == nil {
			t.Errorf("expected error for %q", in)
		}
	}

	dec := NewDecoder(strings.NewReader("d4:abcdi1ee"))
	dec.MaxStrLen = 3
	if err := dec.Decode(new(streamPairs)); err == nil {
		t.Error("expected error for key exceeding MaxStrLen")
	}

	// Only a limit beyond the range of the digits reaches the overflow check. The limit is capped at
	// math.MaxInt, so on 32-bit platforms the cap rejects the length first.
	dec = NewDecoder(strings.NewReader("d99999999999999999999:"))
	dec.MaxStrLen = math.MaxInt64
	want := "string length overflows"
	if math.MaxInt != math.MaxInt64 {
		want = "string length exceeds limit (" + strconv.Itoa(math.MaxInt) + ")"
	}
	if err := dec.Decode(new(streamPairs)); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("expected %q, got %v", want, err)
	}

	// Keys longer than smallKeyLen are read incrementally.
	long := strings.Repeat("k", smallKeyLen+88)
	var got streamPairs
	if err := Unmarshal([]byte("d"+strconv.Itoa(len(long))+":"+long+"i1ee"), &got); err != nil || len(got.keys) != 1 || got.keys[0] != long {
		t.Errorf("long key: err %v, keys %q", err, got.keys)
	}
	if err := Unmarshal([]byte("d"+strconv.Itoa(len(long))+":"+long[:10]), new(streamPairs)); err == nil {
		t.Error("expected error for truncated long key")
	}
}

// streamRawThenInt keeps the raw value of key "a" and decodes every other value as an integer.
type streamRawThenInt struct {
	raw Bytes
	n   int64
}

func (p *streamRawThenInt) UnmarshalBencodeStream(s *Stream) error {
	if err := s.EnterDict(); err != nil {
		return err
	}
	for {
		key, ok, err := s.NextKey()
		if err != nil || !ok {
			return err
		}
		var v any = &p.n
		if key == "a" {
			v = &p.raw
		}
		if err := s.Decode(v); err != nil {
			return err
		}
	}
}

// A raw value captured for an Unmarshaler must not leak into the next value decoded through the Stream.
func TestStreamDecodeAfterUnmarshaler(t *testing.T) {
	t.Parallel()

	var got streamRawThenInt
	if err := Unmarshal([]byte("d1:a1:x1:bi5ee"), &got); err != nil {
		t.Fatal(err)
	}
	if string(got.raw) != "1:x" || got.n != 5 {
		t.Fatalf("unexpected result %+v", got)
	}
}

type streamTwice struct{}

func (streamTwice) UnmarshalBencodeStream(s *Stream) error {
	if err := s.EnterDict(); err != nil {
		return err
	}
	return s.EnterDict()
}

func TestStreamEnterDictEOF(t *testing.T) {
	t.Parallel()

	if err := Unmarshal([]byte("d"), new(streamTwice)); err == nil || !strings.Contains(err.Error(), io.ErrUnexpectedEOF.Error()) {
		t.Errorf("expected unexpected EOF, got %v", err)
	}
}

func TestStreamUnmarshalerInContainers(t *testing.T) {
	t.Parallel()

	var list []streamPairs
	if err := Unmarshal([]byte("ld1:xi1eed1:yi2eee"), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[1].keys[0] != "y" {
		t.Fatalf("unexpected list %+v", list)
	}

	var byValue struct{ A streamPairs }
	if err := Unmarshal([]byte("d1:Ad1:xi1eee"), &byValue); err != nil {
		t.Fatal(err)
	}
}

// The scanner behind NewDecoder does not return an unread byte from Read, so
// the stream path must never Read right after parseStream's UnreadByte.
func TestStreamUnmarshalerNewDecoder(t *testing.T) {
	t.Parallel()

	var got struct {
		A streamPairs `bencode:"a"`
		B int         `bencode:"b"`
	}
	const in = "d1:ad3:xyzi1e1:yi2ee1:bi3ee"
	dec := NewDecoder(strings.NewReader(in))
	if err := dec.Decode(&got); err != nil {
		t.Fatal(err)
	}
	if len(got.A.keys) != 2 || got.A.keys[0] != "xyz" || got.A.n != 2 || got.B != 3 {
		t.Fatalf("unexpected result %+v", got)
	}
	// ReadEOF does not report leftover input, so check the consumed length instead.
	if dec.Offset != int64(len(in)) {
		t.Fatalf("consumed %d of %d bytes", dec.Offset, len(in))
	}
}
