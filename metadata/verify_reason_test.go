package metadata

import (
	"crypto/sha1"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Every verification failure is counted under the rule that refused the
// metadata (#89), each case produced by extractMetadata itself.
func TestVerifyRejectionCounts(t *testing.T) {
	t.Parallel()

	pieces := func(n int) string {
		return "12:piece lengthi16384e6:pieces" + strconv.Itoa(20*n) + ":" + strings.Repeat("x", 20*n) + "e"
	}
	const emptyFile = "d0:d6:lengthi0eee"
	hybrid := "12:meta versioni2e4:name1:n"

	extract := func(raw string) error {
		_, err := extractMetadata([]byte(raw), sha1.Sum([]byte(raw)), time.Unix(0, 0))
		return err
	}
	_, mismatchedHash := extractMetadata([]byte("de"), [20]byte{}, time.Unix(0, 0))

	for _, tt := range []struct {
		name string
		err  error
		want VerifyRejections
	}{
		{"wrong info hash", mismatchedHash, VerifyRejections{InfohashMismatch: 1}},
		{"too deep", extract(strings.Repeat("l", MaxNestingDepth+1)), VerifyRejections{TooDeep: 1}},
		{"not bencode", extract("nonsense"), VerifyRejections{Decode: 1}},
		{"v2 only", extract("d9:file treed1:n" + emptyFile + "e" + hybrid + pieces(0)), VerifyRejections{V2Only: 1}},
		{"pieces length", extract("d6:lengthi1e4:name1:n12:piece lengthi16384e6:pieces1:xe"), VerifyRejections{Pieces: 1}},
		{"zero piece length", extract("d6:lengthi1e4:name1:n12:piece lengthi0e6:pieces0:e"), VerifyRejections{Pieces: 1}},
		// Its piece count looks right, because the division truncates.
		{
			"negative piece length",
			extract("d6:lengthi30000e4:name1:n12:piece lengthi-16384e6:pieces0:e"),
			VerifyRejections{Pieces: 1},
		},
		{"piece count", extract("d6:lengthi1e4:name1:n" + pieces(2)), VerifyRejections{Pieces: 1}},
		{
			"hybrid piece count",
			extract("d9:file treed1:n" + emptyFile + "e6:lengthi1e" + hybrid + pieces(2)),
			VerifyRejections{Pieces: 1},
		},
		{
			"padding only",
			extract("d5:filesld4:attr1:p6:lengthi1e4:pathl1:peee9:file treed1:n" + emptyFile + "e" + hybrid + pieces(1)),
			VerifyRejections{HybridPaddingOnly: 1},
		},
		// A files list that is present but empty is not a single-file hybrid,
		// although the rest matches one.
		{
			"empty file list",
			extract("d5:filesle9:file treed1:nd0:d6:lengthi1eeee6:lengthi1e" + hybrid + pieces(1)),
			VerifyRejections{HybridPaddingOnly: 1},
		},
		{
			"single file shape",
			extract("d9:file treed1:m" + emptyFile + "e6:lengthi1e" + hybrid + pieces(1)),
			VerifyRejections{HybridSingleFileShape: 1},
		},
		{
			"empty node",
			extract("d9:file treed1:ndee6:lengthi1e" + hybrid + pieces(1)),
			VerifyRejections{HybridEmptyNode: 1},
		},
		{
			"files mismatch",
			extract("d5:filesld6:lengthi1e4:pathl1:aeee9:file treed1:b" + emptyFile + "e" + hybrid + pieces(1)),
			VerifyRejections{HybridFilesMismatch: 1},
		},
		{
			"layout",
			extract("d5:filesld6:lengthi0e4:pathl1:aeed4:attr1:p6:lengthi1e4:pathl1:peee9:file treed1:a" +
				emptyFile + "e" + hybrid + pieces(1)),
			VerifyRejections{HybridLayout: 1},
		},
		{
			"hybrid piece length",
			extract("d9:file treed1:n" + emptyFile + "e6:lengthi1e12:meta versioni2e4:name1:n12:piece lengthi3e6:pieces20:" +
				strings.Repeat("x", 20) + "e"),
			VerifyRejections{HybridPieceLength: 1},
		},
		{
			"no length",
			extract("d9:file treed1:nd0:deee6:lengthi1e" + hybrid + pieces(1)),
			VerifyRejections{HybridNoLength: 1},
		},
		{
			"file with entries",
			extract("d9:file treed1:nd0:d6:lengthi1ee1:m" + emptyFile + "ee6:lengthi1e" + hybrid + pieces(1)),
			VerifyRejections{HybridFileWithEntries: 1},
		},
		{
			"no files",
			extract("d5:filesld4:attr1:p6:lengthi1e4:pathl1:peee4:name1:n" + pieces(1)),
			VerifyRejections{NoFiles: 1},
		},
		{"anything else", extract("d6:lengthi-1e4:name1:n" + pieces(0)), VerifyRejections{Other: 1}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if tt.err == nil {
				t.Fatal("extractMetadata() succeeded, want a rejection")
			}
			failure := &AttemptError{Stage: StageVerify, Cause: "verify_failed", Err: tt.err}
			var c retrievalCounters
			c.verification(ClassifyAttempt(false, failure), failure)
			if got := c.snapshot().Verify; got != tt.want {
				t.Errorf("rejections after %v = %+v, want %+v", tt.err, got, tt.want)
			}
		})
	}
}

// Only a completed verification is counted: not a transfer failure, and not an
// attempt the shutdown cancelled.
func TestVerifyRejectionCountsIgnoreOtherFailures(t *testing.T) {
	t.Parallel()

	var c retrievalCounters
	transfer := &AttemptError{Stage: StageTransfer, Err: errNoFiles}
	c.verification(ClassifyAttempt(false, transfer), transfer)
	cancelled := &AttemptError{Stage: StageVerify, Err: errNoFiles}
	c.verification(ClassifyAttempt(true, cancelled), cancelled)
	if got := c.snapshot().Verify; got != (VerifyRejections{}) {
		t.Errorf("rejections = %+v, want none", got)
	}
}
