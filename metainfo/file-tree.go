package metainfo

import (
	"errors"
	"iter"
	"maps"
	"slices"

	"github.com/skobkin/magnetico-web/bencode"
	infohash_v2 "github.com/skobkin/magnetico-web/types/infohash-v2"
)

const FileTreePropertiesKey = ""

type FileTreeFile struct {
	Length     int64  `bencode:"length"`
	PiecesRoot string `bencode:"pieces root"`
}

// The fields here don't need bencode tags as the marshalling is done manually.
type FileTree struct {
	File FileTreeFile
	Dir  map[string]FileTree
	// HasProperties records that the decoded node carries the properties
	// entry (""), which is what makes it a file: without it an empty node is
	// indistinguishable from a zero-length file. Marshalling ignores it.
	HasProperties bool
	// HasLength records that the properties entry holds "length", which BEP 52
	// says is what describes a file. Marshalling ignores it.
	HasLength bool
}

// UnmarshalBencodeStream decodes the tree in a single pass over the input, iteratively, so that
// cost is linear in the input size and independent of nesting depth.
//
// Adapted from tgragnato/magnetico commits 3b69869a and 4bc0471c.
func (ft *FileTree) UnmarshalBencodeStream(s *bencode.Stream) error {
	type frame struct {
		tree FileTree
		key  string // key of the child currently being parsed
	}

	if err := s.EnterDict(); err != nil {
		return err
	}
	stack := []frame{{tree: FileTree{Dir: make(map[string]FileTree)}}}

	for {
		top := &stack[len(stack)-1]
		key, ok, err := s.NextKey()
		if err != nil {
			return err
		}

		if !ok {
			done := top.tree
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				*ft = done
				return nil
			}
			parent := &stack[len(stack)-1]
			parent.tree.Dir[parent.key] = done
			continue
		}

		if key == FileTreePropertiesKey {
			// A repeated properties key replaces the earlier one rather than
			// merging into it, as the map-based parser before #46 did.
			// FileTreeFile with a length that can be told from an absent one.
			var props struct {
				Length     *int64 `bencode:"length"`
				PiecesRoot string `bencode:"pieces root"`
			}
			if err := s.Decode(&props); err != nil {
				return err
			}
			top.tree.File = FileTreeFile{PiecesRoot: props.PiecesRoot}
			top.tree.HasProperties = true
			top.tree.HasLength = props.Length != nil
			if props.Length != nil {
				top.tree.File.Length = *props.Length
			}
			continue
		}

		if err := s.EnterDict(); err != nil {
			return err
		}
		top.key = key
		stack = append(stack, frame{tree: FileTree{Dir: make(map[string]FileTree)}})
	}
}

var _ bencode.StreamUnmarshaler = (*FileTree)(nil)

// UnmarshalBencode keeps the buffer-based API; the decoder itself prefers UnmarshalBencodeStream.
func (ft *FileTree) UnmarshalBencode(data []byte) error {
	return bencode.Unmarshal(data, ft)
}

var _ bencode.Unmarshaler = (*FileTree)(nil)

func (ft *FileTree) MarshalBencode() (bytes []byte, err error) {
	if ft.IsDir() {
		dir := make(map[string]bencode.Bytes, len(ft.Dir))
		for _, key := range ft.orderedKeys() {
			if key == FileTreePropertiesKey {
				continue
			}
			sub, ok := ft.Dir[key]
			if !ok {
				return nil, errors.New("missing subfile")
			}
			subBytes, err := sub.MarshalBencode()
			if err != nil {
				return nil, err
			}
			dir[key] = subBytes
		}
		return bencode.Marshal(dir)
	} else {
		fileBytes, err := bencode.Marshal(ft.File)
		if err != nil {
			return nil, err
		}
		res := map[string]bencode.Bytes{
			"": fileBytes,
		}
		return bencode.Marshal(res)
	}
}

var _ bencode.Marshaler = (*FileTree)(nil)

func (ft *FileTree) NumEntries() (num int) {
	num = len(ft.Dir)
	if _, ok := ft.Dir[FileTreePropertiesKey]; ok {
		num--
	}
	return
}

func (ft *FileTree) IsDir() bool {
	return ft.NumEntries() != 0
}

func (ft *FileTree) orderedKeys() []string {
	return slices.Sorted(maps.Keys(ft.Dir))
}

func (ft *FileTree) upvertedFiles(pieceLength int64) iter.Seq[FileInfo] {
	var offset int64
	return ft.upvertedFilesInner(pieceLength, nil, &offset)
}

func (ft *FileTree) upvertedFilesInner(
	pieceLength int64,
	path []string,
	offset *int64,
) iter.Seq[FileInfo] {
	return func(yield func(FileInfo) bool) {
		if ft.IsDir() {
			for _, key := range ft.orderedKeys() {
				if key == FileTreePropertiesKey {
					continue
				}
				sub, ok := ft.Dir[key]
				if !ok {
					return
				}
				for fi := range sub.upvertedFilesInner(pieceLength, append(path, key), offset) {
					if !yield(fi) {
						return
					}
				}
			}
		} else {
			yield(FileInfo{
				Length: ft.File.Length,
				Path:   append([]string(nil), path...),
				// BEP 52 requires paths be UTF-8 if possible.
				PathUtf8:      append([]string(nil), path...),
				PiecesRoot:    ft.PiecesRootAsByteArray(),
				TorrentOffset: *offset,
			})
			// v2 files are piece aligned. This bumps up the offset to the next piece boundary.
			*offset += (ft.File.Length + pieceLength - 1) / pieceLength * pieceLength
		}
	}
}

func (ft *FileTree) Walk(path []string, f func(path []string, ft *FileTree)) {
	f(path, ft)
	for key, sub := range ft.Dir {
		if key == FileTreePropertiesKey {
			continue
		}
		sub.Walk(append(path, key), f)
	}
}

func (ft *FileTree) PiecesRootAsByteArray() (ret infohash_v2.T) {
	if ft.File.PiecesRoot == "" {
		return [32]byte{}
	}
	n := copy(ret[:], ft.File.PiecesRoot)
	if n != 32 {
		// Must be 32 bytes for meta version 2 and non-empty files. See BEP 52.
		return [32]byte{}
	}
	return
}
