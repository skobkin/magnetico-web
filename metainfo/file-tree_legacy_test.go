package metainfo

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/skobkin/magnetico-web/bencode"
)

// legacyUnmarshalFileTree is the map-based FileTree parser that preceded the
// linear one (#46), kept as a test-only reference: the decoder captured the
// tree as raw bytes, and every level was decoded into a map of raw values and
// re-parsed (O(depth × size)).
func legacyUnmarshalFileTree(b []byte, strictDirs bool) (FileTree, error) {
	var raw bencode.Bytes
	if err := bencode.Unmarshal(b, &raw); err != nil {
		return FileTree{}, err
	}
	var ft FileTree
	err := legacyParseFileTree(&ft, raw, strictDirs)
	return ft, err
}

// errLegacyStrict marks input that the strict variant of the legacy parser
// refuses: a directory that is not a dict or a directory key that is not a
// byte string (the decoder unwraps one-element lists, so the legacy parser
// accepted "l<dict>e" as a directory and "l<string>e" as a key), or a repeated
// key in a directory (the legacy map kept, and validated, only the last value).
var errLegacyStrict = errors.New("legacy file tree: non-dict directory, non-string key or repeated key")

func legacyParseFileTree(ft *FileTree, b []byte, strictDirs bool) error {
	if strictDirs && (len(b) == 0 || b[0] != 'd' || !legacyDictKeysStrict(b)) {
		return errLegacyStrict
	}
	var dir map[string]bencode.Bytes
	if err := bencode.Unmarshal(b, &dir); err != nil {
		return err
	}
	if propBytes, ok := dir[FileTreePropertiesKey]; ok {
		if err := bencode.Unmarshal(propBytes, &ft.File); err != nil {
			return err
		}
		ft.HasProperties = true
		var presence struct {
			Length *int64 `bencode:"length"`
		}
		if err := bencode.Unmarshal(propBytes, &presence); err != nil {
			return err
		}
		ft.HasLength = presence.Length != nil
	}
	delete(dir, FileTreePropertiesKey)
	ft.Dir = make(map[string]FileTree, len(dir))
	for key, sub := range dir {
		var subTree FileTree
		if err := legacyParseFileTree(&subTree, sub, strictDirs); err != nil {
			return err
		}
		ft.Dir[key] = subTree
	}
	return nil
}

// legacyDictKeysStrict reports whether every key of the dict b is a byte
// string and unique; input malformed in any other way reports true and is
// left to the parser.
func legacyDictKeysStrict(b []byte) bool {
	dec := bencode.NewDecoder(bytes.NewReader(b[1:]))
	seen := make(map[string]bool)
	for {
		off := 1 + int(dec.Offset)
		if off >= len(b) || b[off] == 'e' {
			return true
		}
		if b[off] < '0' || b[off] > '9' {
			return false
		}
		var key string
		if dec.Decode(&key) != nil {
			return true
		}
		if seen[key] {
			return false
		}
		seen[key] = true
		var value bencode.Bytes
		if dec.Decode(&value) != nil {
			return true
		}
	}
}

// Whatever the linear parser accepts, the legacy parser accepted, with the
// same tree: no silent normalisation of peer-supplied metadata. The linear
// parser rejects more only in the errLegacyStrict classes, all outside
// BEP 3/52 (dict keys are unique byte strings, file tree nodes are dicts).
func FuzzFileTreeLegacyEquivalence(f *testing.F) {
	matches, err := filepath.Glob(filepath.FromSlash("testdata/*.torrent"))
	if err != nil {
		f.Fatal(err)
	}
	for _, m := range matches {
		b, err := os.ReadFile(m)
		if err != nil {
			f.Fatal(err)
		}
		var torrent struct {
			Info struct {
				FileTree bencode.Bytes `bencode:"file tree"`
			} `bencode:"info"`
		}
		if bencode.Unmarshal(b, &torrent) == nil && len(torrent.Info.FileTree) > 0 {
			f.Add([]byte(torrent.Info.FileTree))
		}
	}
	for _, s := range []string{
		"de",
		"d0:d6:lengthi1eee",
		"d1:ad1:fd0:d6:lengthi7e11:pieces root4:rootee",
		"d1:ad0:d6:lengthi1eee1:ad0:d6:lengthi2eeee",           // duplicate directory key
		"d0:d6:lengthi1e11:pieces root4:roote0:d6:lengthi2eee", // duplicate properties key
		"d0:d1:xli1ee6:lengthi1eee",                            // unknown property
		"d0:d6:lengthi1e1:xd1:yd1:zi0eeeee",                    // unknown nested property
		"d01:ad0:d6:lengthi1eeee",                              // leading zero in a key length
		"d0:d6:lengthi01eee",                                   // leading zero in an integer
		"d1:ai1ee", "d1:a1:be", "d1:alee", "d0:i1ee", "d0:lee", // non-dict values
		"", "e", "i1e", "le", "d", "d1:a", "d1:adeee", "d5:abe", "dex", // malformed
		"di1ed0:d6:lengthi1eeee",                          // non-string key
		"ldee", "d1:aldeee", "d1:alld0:d6:lengthi1eeeeee", // one-element lists as directories
		"dl1:aedee", "dl0:ed6:lengthi1eee", "d1:adl1:bed0:d6:lengthi1eeeee", // one-element lists as keys
		"d0:d6:lengthi01ee0:d6:lengthi1eee", // invalid repeated properties
		"d1:ad1:ai1ee1:adee",                // invalid repeated directory
	} {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, b []byte) {
		t.Parallel()

		want, wantErr := legacyUnmarshalFileTree(b, false)
		var got FileTree
		gotErr := bencode.Unmarshal(b, &got)
		if gotErr == nil {
			if wantErr != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("input %q: linear %+v, legacy %+v (error %v)", b, got, want, wantErr)
			}
			return
		}
		if wantErr == nil {
			// Rejecting what the legacy parser accepted is allowed only for
			// the documented classes of non-conforming input.
			if _, strictErr := legacyUnmarshalFileTree(b, true); !errors.Is(strictErr, errLegacyStrict) {
				t.Fatalf("input %q: linear error %v, legacy accepted %+v", b, gotErr, want)
			}
		}
	})
}
