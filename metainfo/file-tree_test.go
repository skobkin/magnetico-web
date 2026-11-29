package metainfo

import (
	"bytes"
	"strconv"
	"strings"
	"testing"

	"github.com/skobkin/magnetico-web/bencode"
)

func TestMarshalBencode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		fileTree FileTree
		wantErr  bool
	}{
		{
			name: "Empty directory",
			fileTree: FileTree{
				Dir: make(map[string]FileTree),
			},
			wantErr: false,
		},
		{
			name: "Single file",
			fileTree: FileTree{
				File: FileTreeFile{
					Length:     1234,
					PiecesRoot: "abcdef",
				},
			},
			wantErr: false,
		},
		{
			name: "Nested directories",
			fileTree: FileTree{
				Dir: map[string]FileTree{
					"subdir": {
						Dir: map[string]FileTree{
							"file": {
								File: FileTreeFile{
									Length:     5678,
									PiecesRoot: "ghijkl",
								},
							},
						},
					},
				},
			},
			wantErr: false,
		},
		{
			name: "Missing subfile",
			fileTree: FileTree{
				Dir: map[string]FileTree{
					"subdir": {},
				},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := tt.fileTree.MarshalBencode()
			if (err != nil) != tt.wantErr {
				t.Errorf("MarshalBencode() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestFileTree_upvertedFilesInner(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		fileTree    FileTree
		pieceLength int64
		wantFiles   []FileInfo
	}{
		{
			name: "Single file",
			fileTree: FileTree{
				File: FileTreeFile{
					Length:     1234,
					PiecesRoot: "abcdef",
				},
			},
			pieceLength: 512,
			wantFiles: []FileInfo{
				{
					Length: 1234,
				},
			},
		},
		{
			name: "Nested directories",
			fileTree: FileTree{
				Dir: map[string]FileTree{
					"subdir": {
						Dir: map[string]FileTree{
							"file": {
								File: FileTreeFile{
									Length:     5678,
									PiecesRoot: "ghijkl",
								},
							},
						},
					},
				},
			},
			pieceLength: 1024,
			wantFiles: []FileInfo{
				{
					Length:   5678,
					Path:     []string{"subdir", "file"},
					PathUtf8: []string{"subdir", "file"},
				},
			},
		},
		{
			name: "Multiple files",
			fileTree: FileTree{
				Dir: map[string]FileTree{
					"file1": {
						File: FileTreeFile{
							Length:     1000,
							PiecesRoot: "mnopqr",
						},
					},
					"file2": {
						File: FileTreeFile{
							Length:     2000,
							PiecesRoot: "stuvwx",
						},
					},
				},
			},
			pieceLength: 512,
			wantFiles: []FileInfo{
				{
					Length:        1000,
					Path:          []string{"file1"},
					PathUtf8:      []string{"file1"},
					TorrentOffset: 0,
				},
				{
					Length:        2000,
					Path:          []string{"file2"},
					PathUtf8:      []string{"file2"},
					TorrentOffset: 1024,
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotFiles []FileInfo
			for fi := range tt.fileTree.upvertedFilesInner(tt.pieceLength, nil, new(int64)) {
				gotFiles = append(gotFiles, fi)
			}

			if len(gotFiles) != len(tt.wantFiles) {
				t.Fatalf("expected %d files, got %d", len(tt.wantFiles), len(gotFiles))
			}

			for i, got := range gotFiles {
				want := tt.wantFiles[i]
				if got.Length != want.Length || got.TorrentOffset != want.TorrentOffset || !equalPaths(got.Path, want.Path) || !equalPaths(got.PathUtf8, want.PathUtf8) || got.PiecesRoot != want.PiecesRoot {
					t.Errorf("file %d: got %+v, want %+v", i, got, want)
				}
			}
		})
	}
}

func equalPaths(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// fileTreeInput returns a file tree whose innermost directory holds file
// entries up to about size bytes, under chain single-entry directories.
func fileTreeInput(chain, size int) []byte {
	var b bytes.Buffer
	b.Grow(size + 8*chain + 64)
	b.WriteString(strings.Repeat("d1:a", chain))
	b.WriteByte('d')
	for i := 0; b.Len() < size; i++ {
		k := strconv.Itoa(i)
		b.WriteString(strconv.Itoa(len(k)) + ":" + k + "d0:d6:lengthi1eee")
	}
	b.WriteByte('e')
	b.WriteString(strings.Repeat("e", chain))
	return b.Bytes()
}

func BenchmarkFileTreeUnmarshal(b *testing.B) {
	for _, c := range []struct {
		name        string
		chain, size int
	}{
		{"chain250", 250, 0},
		{"wide1MiB", 0, 1 << 20},
		{"wide10MiB", 0, 10 << 20},
		{"chain250-wide1MiB", 250, 1 << 20},
	} {
		in := fileTreeInput(c.chain, c.size)
		b.Run(c.name, func(b *testing.B) {
			b.SetBytes(int64(len(in)))
			b.ReportAllocs()
			for b.Loop() {
				var ft FileTree
				if err := bencode.Unmarshal(in, &ft); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// Adapted from tgragnato/magnetico commits 3b69869a and 4bc0471c.
func TestFileTreeUnmarshalRoundTripAndDeep(t *testing.T) {
	t.Parallel()

	orig := FileTree{Dir: map[string]FileTree{
		"a": {Dir: map[string]FileTree{
			"f": {File: FileTreeFile{Length: 7, PiecesRoot: "root"}},
		}},
	}}
	enc, err := orig.MarshalBencode()
	if err != nil {
		t.Fatal(err)
	}
	var got FileTree
	if err := bencode.Unmarshal(enc, &got); err != nil {
		t.Fatal(err)
	}
	if f := got.Dir["a"].Dir["f"].File; f.Length != 7 || f.PiecesRoot != "root" {
		t.Fatalf("unexpected file %+v", f)
	}
	var viaMethod FileTree
	if err := viaMethod.UnmarshalBencode(enc); err != nil {
		t.Fatal(err)
	}
	if f := viaMethod.Dir["a"].Dir["f"].File; f.Length != 7 || f.PiecesRoot != "root" {
		t.Fatalf("unexpected file via UnmarshalBencode %+v", f)
	}

	const depth = 200000
	deep := strings.Repeat("d1:a", depth) + "de" + strings.Repeat("e", depth)
	if err := bencode.Unmarshal([]byte(deep), new(FileTree)); err != nil {
		t.Fatal(err)
	}

	for _, bad := range []string{"", "i1e", "d1:a", "d1:ai1ee", "d1:adeee", "d5:abe"} {
		if err := bencode.Unmarshal([]byte(bad), new(FileTree)); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}
