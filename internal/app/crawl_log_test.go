package app

import (
	"fmt"
	"strings"
	"testing"

	"github.com/skobkin/magnetico-web/internal/crawler"
	"github.com/skobkin/magnetico-web/persistence"
)

// The dropped-record warning obeys the crawler's log level and is throttled;
// the record is dropped (and counted) either way.
func TestInvalidRecordWarningObeysLevel(t *testing.T) {
	var lines []string
	printf := func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }
	err := fmt.Errorf("%w: name: %w", persistence.ErrInvalidMetadata, persistence.ErrInvalidTextEncoding)

	quiet := &invalidRecords{log: crawler.NewLogger(crawler.LevelError, printf)}
	quiet.drop(err)
	if len(lines) != 0 {
		t.Fatalf("level error wrote %q", lines)
	}

	loud := &invalidRecords{log: crawler.NewLogger(crawler.LevelWarn, printf)}
	loud.drop(err)
	loud.drop(err) // within the interval: suppressed
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "dropping an invalid metadata record: ") {
		t.Fatalf("level warn wrote %q, want one warning", lines)
	}
}
