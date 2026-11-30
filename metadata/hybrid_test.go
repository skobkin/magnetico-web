package metadata

import (
	"errors"
	"slices"
	"strconv"
	"testing"

	"github.com/skobkin/magnetico-web/metainfo"
)

const hybridPiece = 16384

func treeFile(length int64) metainfo.FileTree {
	return metainfo.FileTree{File: metainfo.FileTreeFile{Length: length}}
}

func treeDir(entries map[string]metainfo.FileTree) metainfo.FileTree {
	return metainfo.FileTree{Dir: entries}
}

func v1File(length int64, path ...string) metainfo.FileInfo {
	return metainfo.FileInfo{Length: length, Path: path}
}

func v1Padding(length int64) metainfo.FileInfo {
	return metainfo.FileInfo{Length: length, Path: []string{".pad", strconv.FormatInt(length, 10)},
		ExtendedFileAttrs: metainfo.ExtendedFileAttrs{Attr: "p"}}
}

// hybridInfo builds a hybrid info dictionary whose v1 piece count matches its
// v1 layout, so validateHybrid reaches the tree and alignment checks.
func hybridInfo(length int64, files []metainfo.FileInfo, tree metainfo.FileTree) *metainfo.Info {
	total := length
	for _, f := range files {
		total += f.Length
	}
	return &metainfo.Info{
		PieceLength: hybridPiece,
		Pieces:      make([]byte, 20*((total+hybridPiece-1)/hybridPiece)),
		Name:        "hybrid",
		MetaVersion: 2,
		Length:      length,
		Files:       files,
		FileTree:    tree,
	}
}

// hybridBase is a two-file hybrid layout (a file in the root and one in a
// directory) that hybridBaseTree matches; each rejection case changes one
// side of it.
func hybridBase() []metainfo.FileInfo {
	return []metainfo.FileInfo{v1File(hybridPiece, "a"), v1File(hybridPiece, "d", "b")}
}

func hybridBaseTree() metainfo.FileTree {
	return treeDir(map[string]metainfo.FileTree{
		"a": treeFile(hybridPiece),
		"d": treeDir(map[string]metainfo.FileTree{"b": treeFile(hybridPiece)}),
	})
}

func TestValidateHybridAccepts(t *testing.T) {
	t.Parallel()

	withProperties := hybridBaseTree()
	withProperties.Dir[metainfo.FileTreePropertiesKey] = treeFile(1)

	tests := []struct {
		name string
		info *metainfo.Info
	}{
		{"multi-file", hybridInfo(0, hybridBase(), hybridBaseTree())},
		{"multi-file with padding", hybridInfo(0,
			[]metainfo.FileInfo{
				v1File(1000, "a"),
				v1Padding(hybridPiece - 1000),
				v1File(2000, "d", "b"),
				v1Padding(hybridPiece - 2000),
				v1File(3000, "d", "c"),
			},
			treeDir(map[string]metainfo.FileTree{
				"a": treeFile(1000),
				"d": treeDir(map[string]metainfo.FileTree{"b": treeFile(2000), "c": treeFile(3000)}),
			}))},
		{"properties entry of a directory is not a file", hybridInfo(0, hybridBase(), withProperties)},
		{"single file at the tree root", hybridInfo(hybridPiece, nil, treeFile(hybridPiece))},
		{"single file under its name", hybridInfo(hybridPiece, nil,
			treeDir(map[string]metainfo.FileTree{"hybrid": treeFile(hybridPiece)}))},
		// BEP 52 orders a directory's entries by the bytes of their names:
		// "B" (0x42) before "a" (0x61), and per component, so the directory
		// "a" comes before "a.txt" although the full path "a.txt" sorts
		// before "a/z".
		{"byte order across case", hybridInfo(0,
			[]metainfo.FileInfo{v1File(hybridPiece, "B"), v1File(hybridPiece, "a")},
			treeDir(map[string]metainfo.FileTree{"a": treeFile(hybridPiece), "B": treeFile(hybridPiece)}))},
		{"byte order per component", hybridInfo(0,
			[]metainfo.FileInfo{v1File(hybridPiece, "a", "z"), v1File(hybridPiece, "a.txt")},
			treeDir(map[string]metainfo.FileTree{
				"a.txt": treeFile(hybridPiece),
				"a":     treeDir(map[string]metainfo.FileTree{"z": treeFile(hybridPiece)}),
			}))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if err := validateHybrid(tt.info); err != nil {
				t.Errorf("validateHybrid() = %v, want nil", err)
			}
		})
	}
}

func TestValidateHybridRejectsTreeMismatch(t *testing.T) {
	t.Parallel()

	withTree := func(edit func(dir map[string]metainfo.FileTree)) *metainfo.Info {
		tree := hybridBaseTree()
		edit(tree.Dir)
		return hybridInfo(0, hybridBase(), tree)
	}

	tests := []struct {
		name string
		info *metainfo.Info
	}{
		{"extra leaf", withTree(func(dir map[string]metainfo.FileTree) {
			dir["e"] = treeFile(hybridPiece)
		})},
		{"extra leaf in a directory", withTree(func(dir map[string]metainfo.FileTree) {
			dir["d"].Dir["c"] = treeFile(hybridPiece)
		})},
		{"missing leaf", withTree(func(dir map[string]metainfo.FileTree) {
			delete(dir, "d")
		})},
		{"different length", withTree(func(dir map[string]metainfo.FileTree) {
			dir["d"].Dir["b"] = treeFile(2 * hybridPiece)
		})},
		{"tree file deeper", withTree(func(dir map[string]metainfo.FileTree) {
			dir["d"].Dir["b"] = treeDir(map[string]metainfo.FileTree{"x": treeFile(hybridPiece)})
		})},
		{"tree file shallower", withTree(func(dir map[string]metainfo.FileTree) {
			dir["d"] = treeFile(hybridPiece)
		})},
		{"different file name", withTree(func(dir map[string]metainfo.FileTree) {
			dir["d"] = treeDir(map[string]metainfo.FileTree{"c": treeFile(hybridPiece)})
		})},
		{"different directory name", withTree(func(dir map[string]metainfo.FileTree) {
			dir["e"] = dir["d"]
			delete(dir, "d")
		})},
		{"v1 files in declaration rather than byte order", hybridInfo(0,
			[]metainfo.FileInfo{v1File(hybridPiece, "a"), v1File(hybridPiece, "B")},
			treeDir(map[string]metainfo.FileTree{"a": treeFile(hybridPiece), "B": treeFile(hybridPiece)}))},
		{"v1 files in full-path rather than per-component order", hybridInfo(0,
			[]metainfo.FileInfo{v1File(hybridPiece, "a.txt"), v1File(hybridPiece, "a", "z")},
			treeDir(map[string]metainfo.FileTree{
				"a.txt": treeFile(hybridPiece),
				"a":     treeDir(map[string]metainfo.FileTree{"z": treeFile(hybridPiece)}),
			}))},
		{"single file with two tree files", hybridInfo(hybridPiece, nil,
			treeDir(map[string]metainfo.FileTree{"x": treeFile(hybridPiece), "y": treeFile(0)}))},
		{"single file with a different length", hybridInfo(hybridPiece, nil,
			treeDir(map[string]metainfo.FileTree{"x": treeFile(hybridPiece - 1)}))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if err := validateHybrid(tt.info); !errors.Is(err, errHybridMismatch) {
				t.Errorf("validateHybrid() = %v, want errHybridMismatch", err)
			}
		})
	}
}

func TestTreeFilesOrderAndPaths(t *testing.T) {
	t.Parallel()

	tree := treeDir(map[string]metainfo.FileTree{
		"e":     treeFile(4),
		"a.txt": treeFile(3),
		"a": treeDir(map[string]metainfo.FileTree{
			"d": treeFile(2),
			"b": treeDir(map[string]metainfo.FileTree{"c": treeFile(1)}),
		}),
	})
	type file struct {
		path   []string
		length int64
	}
	var got []file
	for path, length := range treeFiles(&tree) {
		got = append(got, file{slices.Clone(path), length})
	}
	want := []file{{[]string{"a", "b", "c"}, 1}, {[]string{"a", "d"}, 2}, {[]string{"a.txt"}, 3}, {[]string{"e"}, 4}}
	if !slices.EqualFunc(got, want, func(a, b file) bool { return a.length == b.length && slices.Equal(a.path, b.path) }) {
		t.Errorf("treeFiles() = %v, want %v", got, want)
	}
}

// TestTreeMatchesStopsAtFirstMismatch pins #84: a tree far larger than the
// v1 file list is rejected at the first file that disagrees, not after a
// walk of the whole tree.
func TestTreeMatchesStopsAtFirstMismatch(t *testing.T) {
	t.Parallel()

	dir := make(map[string]metainfo.FileTree, 1000)
	for i := range 1000 {
		dir[strconv.Itoa(i)] = treeFile(1)
	}
	tree := treeDir(dir)

	for _, tt := range []struct {
		name  string
		n     int
		match bool
	}{
		{"first file differs", 1000, false},
		{"more files than expected", 1, true},
	} {
		calls := 0
		ok := treeMatches(&tree, tt.n, func(int, []string, int64) bool {
			calls++
			return tt.match
		})
		if ok || calls != 1 {
			t.Errorf("%s: treeMatches() = %v after %d match calls, want false after 1", tt.name, ok, calls)
		}
	}
}
