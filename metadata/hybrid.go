package metadata

// BEP 52 hybrid torrent support (v1 fields plus a v2 file tree).
//
// The pipeline verifies a hybrid's identity through its v1 layer only: the
// SHA-1 infohash the DHT metadata exchange checks is the v1 infohash, and
// the v1 piece hashes cover the padded v1 payload. The v2 per-file piece
// roots ("pieces root") are NOT verified — hybrid ingestion must not be
// presented as complete v2 hash-layer verification.

import (
	"errors"
	"fmt"
	"iter"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/skobkin/magnetico-web/metainfo"
)

// errHybridMismatch reports a hybrid whose v1 layer and v2 file tree carry
// conflicting file information, or whose v2 fields break BEP 52.
var errHybridMismatch = errors.New("hybrid torrent metadata refused")

// minHybridPieceLength is BEP 52's smallest piece length. A v1 torrent has no
// such limit.
const minHybridPieceLength = 16 << 10

// hybridReason says which hybrid rule refused the metadata. The crawler counts
// rejections by it (#89).
type hybridReason string

const (
	hybridPaddingOnly     hybridReason = "padding_only"      // a v1 file list without a real file
	hybridSingleFileShape hybridReason = "single_file_shape" // not exactly the one file under its name
	hybridEmptyNode       hybridReason = "empty_node"        // neither a file nor a directory
	hybridFilesMismatch   hybridReason = "files_mismatch"    // file count, paths, sizes or order
	hybridLayout          hybridReason = "layout"            // alignment or padding placement
	hybridPieceLength     hybridReason = "piece_length"      // not a power of two, or below 16 KiB
	hybridNoLength        hybridReason = "no_length"         // a file's properties without a length
	hybridFileWithEntries hybridReason = "file_with_entries" // a node with a length and children
)

// hybridMismatchError is errHybridMismatch with the rule that failed.
type hybridMismatchError struct{ reason hybridReason }

func (e *hybridMismatchError) Error() string {
	return errHybridMismatch.Error() + " (" + string(e.reason) + ")"
}

func (e *hybridMismatchError) Unwrap() error { return errHybridMismatch }

func hybridMismatch(reason hybridReason) error { return &hybridMismatchError{reason: reason} }

// isPaddingFile reports whether a v1 file entry is a synthetic BEP 52
// padding file. Padding is identified by the "p" file attribute (BEP 47)
// only — never by its file name, so real files called ".padding" or
// ".pad/123" remain real files.
func isPaddingFile(fi *metainfo.FileInfo) bool {
	return strings.ContainsRune(fi.Attr, 'p')
}

// validateHybrid validates a hybrid info dictionary against its authoritative
// v1 layer:
//
//  1. the v1 layout (padding entries included) must accumulate (checked) to
//     exactly the v1 piece count len(info.Pieces)/20 — the piece hashes the
//     v1 layer actually ships;
//  2. the v1 real files (padding excluded) must be exactly the v2 file
//     tree's files — same paths, sizes and order. A single-file hybrid (no v1
//     file list) keeps its one file under the torrent's name; a file list
//     without a real file (padding only, or empty), a tree that is itself a
//     file and a node that is neither file nor directory are refused (#89), as
//     are a file without a length and a node with a length and children;
//  3. every real file must start at a piece boundary — including the last;
//     a BEP 47 padding entry is accepted only where a filler is required:
//     directly after a real file that ended mid-piece, filling the exact
//     remainder of that piece.
//
// The piece length must be a power of two of at least 16 KiB (BEP 52).
//
// The v2 tree walk (NumPieces) is deliberately not used to validate v1
// piece hashes: it would count per-file piece spans and reject any layout
// that needs padding.
func validateHybrid(info *metainfo.Info) error {
	if info.PieceLength < minHybridPieceLength || info.PieceLength&(info.PieceLength-1) != 0 {
		return hybridMismatch(hybridPieceLength)
	}

	var total int64
	if len(info.Files) == 0 {
		// Single-file hybrid: the v1 payload is info.Length.
		if info.Length < 0 {
			return errors.New("negative v1 file length")
		}
		total = info.Length
	}
	for i := range info.Files {
		f := &info.Files[i]
		if f.Length < 0 {
			return errors.New("negative v1 file length")
		}
		if math.MaxInt64-total < f.Length {
			return fmt.Errorf("hybrid v1 file lengths: %w", ErrTotalSizeOverflow)
		}
		total += f.Length
	}

	var expected int64
	if total > 0 {
		expected = (total-1)/info.PieceLength + 1
	}
	if expected != int64(len(info.Pieces)/20) {
		return fmt.Errorf("hybrid v1 layer: %w", errPieceCount)
	}

	return validateHybridTree(info)
}

func validateHybridTree(info *metainfo.Info) error {
	root := &info.FileTree
	// A single-file hybrid has no v1 files list; the v1 file is info.Length.
	// The decoder leaves Files nil only when the key is absent, so an empty
	// list is a list without a real file.
	singleFile := info.Files == nil
	shape := hybridFilesMismatch
	if singleFile {
		shape = hybridSingleFileShape
	}
	// The root is a directory: BEP 52 puts even a single file under its name.
	switch {
	case root.IsDir():
		if root.HasLength {
			return hybridMismatch(hybridFileWithEntries)
		}
	case !root.HasProperties:
		return hybridMismatch(hybridEmptyNode)
	case !root.HasLength:
		return hybridMismatch(hybridNoLength)
	default:
		return hybridMismatch(shape)
	}

	if singleFile {
		reason := treeMismatch(root, 1, func(_ int, path []string, length int64) bool {
			return length == info.Length && len(path) == 1 &&
				(path[0] == info.Name || (info.NameUtf8 != "" && path[0] == info.NameUtf8))
		})
		switch reason {
		case "":
			return nil
		case hybridFilesMismatch:
			return hybridMismatch(hybridSingleFileShape)
		}
		return hybridMismatch(reason)
	}

	var real []*metainfo.FileInfo
	for i := range info.Files {
		if !isPaddingFile(&info.Files[i]) {
			real = append(real, &info.Files[i])
		}
	}
	if len(real) == 0 {
		return hybridMismatch(hybridPaddingOnly)
	}
	if reason := treeMismatch(root, len(real), func(i int, path []string, length int64) bool {
		return real[i].Length == length && slices.Equal(real[i].BestPath(), path)
	}); reason != "" {
		return hybridMismatch(reason)
	}

	// Alignment and padding placement (BEP 52 with BEP 47 padding): every
	// real file — including the last — must begin on a piece boundary. A
	// padding entry is valid only as the exact filler directly after a real
	// file that ended mid-piece; the final entry may end unaligned without
	// a trailing filler.
	filled := false // the previous real file ended mid-piece, no filler yet
	var offset int64
	for i := range info.Files {
		f := &info.Files[i]
		rem := offset % info.PieceLength
		if isPaddingFile(f) {
			if !filled || f.Length != info.PieceLength-rem {
				return hybridMismatch(hybridLayout)
			}
			filled = false
		} else {
			if rem != 0 {
				return hybridMismatch(hybridLayout)
			}
			filled = f.Length%info.PieceLength != 0
		}
		if math.MaxInt64-offset < f.Length {
			return fmt.Errorf("hybrid v1 file lengths: %w", ErrTotalSizeOverflow)
		}
		offset += f.Length
	}
	return nil
}

// treeMismatch compares the v2 file tree with the n files expected of it: the
// tree's i-th file (in treeFiles order) must satisfy match. It returns "" when
// they agree. It stops at the first node that does not, so a peer-supplied
// tree far larger than the v1 file list is rejected without being walked to
// the end (#84).
func treeMismatch(ft *metainfo.FileTree, n int, match func(i int, path []string, length int64) bool) hybridReason {
	i := 0
	for path, node := range treeFiles(ft) {
		switch {
		case !node.HasProperties:
			return hybridEmptyNode
		case !node.HasLength:
			return hybridNoLength
		case node.IsDir():
			return hybridFileWithEntries
		case i == n || !match(i, path, node.File.Length):
			return hybridFilesMismatch
		}
		i++
	}
	if i != n {
		return hybridFilesMismatch
	}
	return ""
}

// treeFiles yields the leaves of the v2 file tree under a root directory,
// depth-first in component byte order — the order BEP 52 requires the v1
// layer's real files to mirror — as their path and node. A node without
// entries other than the properties key ("") is a leaf: a file if it has that
// entry, an empty node if not. A node with a length and other entries is
// yielded like a leaf and not entered, for the caller to refuse. The properties
// entry of any other directory is skipped.
//
// The walk is iterative and reuses one path buffer, so its cost does not
// grow with the number of files times their depth; the yielded path is
// valid only until the next iteration.
func treeFiles(root *metainfo.FileTree) iter.Seq2[[]string, *metainfo.FileTree] {
	return func(yield func([]string, *metainfo.FileTree) bool) {
		type frame struct {
			dir  map[string]metainfo.FileTree
			keys []string // sorted
			next int      // cursor into keys
		}
		stack := []frame{{dir: root.Dir, keys: slices.Sorted(maps.Keys(root.Dir))}}
		var path []string // the components of the directories on the stack below the root
		for len(stack) > 0 {
			top := &stack[len(stack)-1]
			if top.next == len(top.keys) {
				stack = stack[:len(stack)-1]
				if len(stack) > 0 {
					path = path[:len(stack)-1]
				}
				continue
			}
			key := top.keys[top.next]
			top.next++
			if key == metainfo.FileTreePropertiesKey {
				continue
			}
			child := top.dir[key]
			if !child.IsDir() || child.HasLength {
				if !yield(append(path, key), &child) {
					return
				}
				continue
			}
			path = append(path, key)
			stack = append(stack, frame{dir: child.Dir, keys: slices.Sorted(maps.Keys(child.Dir))})
		}
	}
}
