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
	return metainfo.FileTree{File: metainfo.FileTreeFile{Length: length}, HasProperties: true, HasLength: true}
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
		{"single file under its name", hybridInfo(hybridPiece, nil,
			treeDir(map[string]metainfo.FileTree{"hybrid": treeFile(hybridPiece)}))},
		{"single file under its UTF-8 name", func() *metainfo.Info {
			info := hybridInfo(hybridPiece, nil,
				treeDir(map[string]metainfo.FileTree{"h\u00fcbrid": treeFile(hybridPiece)}))
			info.NameUtf8 = "h\u00fcbrid"
			return info
		}()},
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
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			wantHybridReason(t, validateHybrid(tt.info), hybridFilesMismatch)
		})
	}
}

// TestValidateHybridRejectsShape pins the rules of #89 beyond a differing file
// list: the single file's place, the tree's root and empty nodes.
func TestValidateHybridRejectsShape(t *testing.T) {
	t.Parallel()

	withEmptyNode := hybridBaseTree()
	withEmptyNode.Dir["c"] = metainfo.FileTree{}

	for _, tt := range []struct {
		name string
		info *metainfo.Info
		want hybridReason
	}{
		{"single file with two tree files", hybridInfo(hybridPiece, nil,
			treeDir(map[string]metainfo.FileTree{"hybrid": treeFile(hybridPiece), "y": treeFile(0)})), hybridSingleFileShape},
		{"single file with a different length", hybridInfo(hybridPiece, nil,
			treeDir(map[string]metainfo.FileTree{"hybrid": treeFile(hybridPiece - 1)})), hybridSingleFileShape},
		{"single file at the tree root", hybridInfo(hybridPiece, nil, treeFile(hybridPiece)), hybridSingleFileShape},
		{"single file under another name", hybridInfo(hybridPiece, nil,
			treeDir(map[string]metainfo.FileTree{"x": treeFile(hybridPiece)})), hybridSingleFileShape},
		{"single file in a directory", hybridInfo(hybridPiece, nil,
			treeDir(map[string]metainfo.FileTree{
				"hybrid": treeDir(map[string]metainfo.FileTree{"hybrid": treeFile(hybridPiece)}),
			})), hybridSingleFileShape},
		{"multi-file tree is a file at its root", hybridInfo(0,
			[]metainfo.FileInfo{v1File(hybridPiece)}, treeFile(hybridPiece)), hybridFilesMismatch},
		{"empty node beside the files", hybridInfo(0, hybridBase(), withEmptyNode), hybridEmptyNode},
		{"empty tree", hybridInfo(hybridPiece, nil, metainfo.FileTree{}), hybridEmptyNode},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			wantHybridReason(t, validateHybrid(tt.info), tt.want)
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
	for path, node := range treeFiles(&tree) {
		got = append(got, file{slices.Clone(path), node.File.Length})
	}
	want := []file{{[]string{"a", "b", "c"}, 1}, {[]string{"a", "d"}, 2}, {[]string{"a.txt"}, 3}, {[]string{"e"}, 4}}
	if !slices.EqualFunc(got, want, func(a, b file) bool { return a.length == b.length && slices.Equal(a.path, b.path) }) {
		t.Errorf("treeFiles() = %v, want %v", got, want)
	}
}

// TestTreeMismatchStopsAtFirstMismatch pins #84: a tree far larger than the
// v1 file list is rejected at the first file that disagrees, not after a
// walk of the whole tree.
func TestTreeMismatchStopsAtFirstMismatch(t *testing.T) {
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
		reason := treeMismatch(&tree, tt.n, func(int, []string, int64) bool {
			calls++
			return tt.match
		})
		if reason != hybridFilesMismatch || calls != 1 {
			t.Errorf("%s: treeMismatch() = %q after %d match calls, want %q after 1",
				tt.name, reason, calls, hybridFilesMismatch)
		}
	}
}

// BEP 52 limits that the file comparison does not cover: the piece length is a
// power of two of at least 16 KiB, a file's properties hold its length, and a
// node with a length has no other entries, the tree's root included. Raw
// bencode, because only that can leave a length out.
func TestExtractMetadataEnforcesBEP52HybridRules(t *testing.T) {
	t.Parallel()

	str := func(s string) string { return strconv.Itoa(len(s)) + ":" + s }
	info := func(files, tree, length string, pieceLength, pieces int) []byte {
		raw := "d"
		if files != "" {
			raw += "5:filesl" + files + "e"
		}
		raw += "9:file tree" + tree
		if length != "" {
			raw += "6:lengthi" + length + "e"
		}
		raw += "12:meta versioni2e4:name5:a.txt12:piece lengthi" + strconv.Itoa(pieceLength) + "e6:pieces" +
			str(string(make([]byte, 20*pieces))) + "e"
		return []byte(raw)
	}
	v1 := func(path ...string) string {
		p := ""
		for _, c := range path {
			p += str(c)
		}
		return "d6:lengthi0e4:pathl" + p + "ee"
	}
	const (
		file     = "d0:d6:lengthi0eee"          // a file node of length 0
		noLength = "d0:dee"                     // properties without a length
		one      = "d5:a.txtd0:d6:lengthi0eeee" // a.txt of length 0
		single   = "d5:a.txtd0:d6:lengthi5eeee" // a.txt of length 5
	)

	for _, tt := range []struct {
		name string
		raw  []byte
		want hybridReason // "" for accepted
	}{
		{"piece length 16 KiB", info(v1("a.txt"), one, "", 16384, 0), ""},
		{"piece length 32 KiB", info("", single, "5", 32768, 1), ""},
		{"piece length below 16 KiB", info("", single, "5", 8192, 1), hybridPieceLength},
		{"piece length not a power of two", info("", single, "5", 49152, 1), hybridPieceLength},
		{"file without a length", info(v1("a.txt"), "d5:a.txt"+noLength+"e", "", 16384, 0), hybridNoLength},
		{
			"file with a pieces root only",
			info(v1("a.txt"), "d5:a.txtd0:d11:pieces root1:xeee", "", 16384, 0), hybridNoLength,
		},
		{"single file without a length", info("", "d5:a.txt"+noLength+"e", "5", 16384, 1), hybridNoLength},
		{"root without a length or files", info(v1("a.txt"), noLength, "", 16384, 0), hybridNoLength},
		{
			"directory with a length",
			info(v1("d", "b"), "d1:dd0:d6:lengthi0ee1:b"+file+"ee", "", 16384, 0), hybridFileWithEntries,
		},
		{
			"directory properties without a length",
			info(v1("d", "b"), "d1:dd0:de1:b"+file+"ee", "", 16384, 0), "",
		},
		{
			"root with a length",
			info(v1("a.txt"), "d0:d6:lengthi0ee5:a.txt"+file+"e", "", 16384, 0), hybridFileWithEntries,
		},
		{
			"single file with a child",
			info("", "d5:a.txtd0:d6:lengthi5ee1:b"+file+"ee", "5", 16384, 1), hybridFileWithEntries,
		},
		// The v1 layer on its own has no such limits.
		{"v1 only, any piece length", []byte("d6:lengthi5e4:name1:n12:piece lengthi1000e6:pieces20:" +
			string(make([]byte, 20)) + "e"), ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := auditExtract(t, tt.raw)
			if tt.want == "" {
				if err != nil {
					t.Errorf("extractMetadata() = %v, want it accepted", err)
				}
				return
			}
			wantHybridReason(t, err, tt.want)
		})
	}
}

func wantHybridReason(t *testing.T, err error, want hybridReason) {
	t.Helper()
	var mismatch *hybridMismatchError
	if !errors.Is(err, errHybridMismatch) || !errors.As(err, &mismatch) || mismatch.reason != want {
		t.Errorf("error = %v, want errHybridMismatch with reason %q", err, want)
	}
}

// TestExtractMetadataRejectsMalformedHybridLayouts runs the examples of #89 (A
// to E, with C the control case) through the crawler's real path. They are raw
// bencode because marshalling a Go tree cannot produce an empty node.
func TestExtractMetadataRejectsMalformedHybridLayouts(t *testing.T) {
	t.Parallel()

	str := func(s string) string { return strconv.Itoa(len(s)) + ":" + s }
	pad := func(n int) string {
		return "d4:attr1:p6:lengthi" + strconv.Itoa(n) + "e4:pathl4:.pad" + str(strconv.Itoa(n)) + "ee"
	}
	info := func(files, tree, length, name string, pieces int) []byte {
		raw := "d"
		if files != "" {
			raw += "5:filesl" + files + "e"
		}
		raw += "9:file tree" + tree
		if length != "" {
			raw += "6:lengthi" + length + "e"
		}
		raw += "12:meta versioni2e4:name" + str(name) + "12:piece lengthi16384e6:pieces" +
			str(string(make([]byte, 20*pieces))) + "e"
		return []byte(raw)
	}
	const (
		realFile  = "d6:lengthi0e4:pathl5:a.txtee"
		emptyTree = "d5:a.txtd0:d6:lengthi0eeee" // a.txt, a zero-length file
	)

	for _, tt := range []struct {
		name string
		raw  []byte
		want hybridReason
	}{
		{"A: one padding entry and no real file", info(pad(16384), emptyTree, "", "demo", 1), hybridPaddingOnly},
		{"B: misplaced padding and no real file", info(pad(100)+pad(16000), emptyTree, "", "demo", 1), hybridPaddingOnly},
		{"C: padding after an aligned real file", info(realFile+pad(16384), emptyTree, "", "demo", 1), hybridLayout},
		{
			"D: single-file hybrid under another path",
			info("", "d3:dird5:b.bind0:d6:lengthi5eeeee", "5", "a.txt", 1), hybridSingleFileShape,
		},
		{"E: empty dictionary as a file", info(realFile, "d5:a.txtdee", "", "demo", 0), hybridEmptyNode},
		{"empty dictionary as the single file", info("", "d5:a.txtdee", "5", "a.txt", 1), hybridEmptyNode},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := auditExtract(t, tt.raw)
			wantHybridReason(t, err, tt.want)
		})
	}
}
