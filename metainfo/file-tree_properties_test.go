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
