package bencode

import (
	"runtime"
	"strings"
	"testing"
)

// Unmarshal refuses a string whose declared length exceeds the input before
// allocating it; a 19-byte blob used to cost DefaultDecodeMaxStrLen bytes.
// Not parallel: it measures the allocation total of the process.
func TestUnmarshalDeclaredLengthBeyondInput(t *testing.T) {
	type target struct {
		Pieces []byte   `bencode:"pieces"`
		Name   string   `bencode:"name"`
		Root   [32]byte `bencode:"root"`
		Length int64    `bencode:"length"`
	}
	for _, in := range []string{
		"d6:pieces134217727:", // []byte: make
		"d4:name134217727:",   // string: make
		"d4:root134217727:",   // array: buffer
		"d6:length134217727:", // string for an int: buffer
		"d134217727:",         // dict key
	} {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		err := Unmarshal([]byte(in), new(target))
		runtime.ReadMemStats(&after)
		if err == nil || !strings.Contains(err.Error(), "exceeds limit") {
			t.Errorf("%q: err = %v, want a length-limit error", in, err)
		}
		if got := after.TotalAlloc - before.TotalAlloc; got > 1<<20 {
			t.Errorf("%q: allocated %d bytes", in, got)
		}
	}

	// A string that fills the input exactly still decodes.
	var s string
	if err := Unmarshal([]byte("5:hello"), &s); err != nil || s != "hello" {
		t.Fatalf("exact fit: %q, %v", s, err)
	}
	if err := Unmarshal([]byte("0:"), &s); err != nil || s != "" {
		t.Fatalf("empty string: %q, %v", s, err)
	}
}
