package metainfo

import (
	"testing"

	"github.com/skobkin/magnetico-web/bencode"
)

// A node's "" entry is what makes it a file (BEP 52). An empty dictionary has
// neither that entry nor children, and the decoder must keep the difference
// visible (#89).
func TestFileTreeDecodeRecordsPropertiesEntry(t *testing.T) {
	t.Parallel()

	var tree FileTree
	if err := bencode.Unmarshal([]byte("d5:emptyde4:filed0:d6:lengthi0eee3:dird1:xd0:deeee"), &tree); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	for _, tt := range []struct {
		name string
		node FileTree
		want bool
	}{
		{"root", tree, false},
		{"empty node", tree.Dir["empty"], false},
		{"zero-length file", tree.Dir["file"], true},
		{"directory", tree.Dir["dir"], false},
		{"file with an empty properties dictionary", tree.Dir["dir"].Dir["x"], true},
	} {
		if tt.node.HasProperties != tt.want {
			t.Errorf("%s: HasProperties = %v, want %v", tt.name, tt.node.HasProperties, tt.want)
		}
	}
}

// "length" in the properties is what BEP 52 says makes a node a file, so a
// decoded length of zero must differ from none at all.
func TestFileTreeDecodeRecordsLengthPresence(t *testing.T) {
	t.Parallel()

	var tree FileTree
	// "twice" repeats the properties key, and the later one replaces the
	// earlier one, its length included.
	raw := "d4:zerod0:d6:lengthi0eee4:noned0:d11:pieces root1:xee5:twiced0:d6:lengthi7ee0:deee"
	if err := bencode.Unmarshal([]byte(raw), &tree); err != nil {
		t.Fatalf("Unmarshal() error = %v", err)
	}
	for _, tt := range []struct {
		name   string
		has    bool
		length int64
		root   string
	}{
		{"zero", true, 0, ""},
		{"none", false, 0, "x"},
		{"twice", false, 0, ""},
	} {
		node := tree.Dir[tt.name]
		if node.HasLength != tt.has || node.File.Length != tt.length || node.File.PiecesRoot != tt.root {
			t.Errorf("%s: HasLength = %v, File = %+v, want %v, length %d, pieces root %q",
				tt.name, node.HasLength, node.File, tt.has, tt.length, tt.root)
		}
	}
}
