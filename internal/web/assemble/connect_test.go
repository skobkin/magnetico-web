package assemble

import (
	"testing"

	"github.com/skobkin/magnetico-web/opflags"
)

// New connections are calibrated only when the search fallback that needs it is
// on (#57). An options literal that names nothing keeps it on.
func TestConnectHook(t *testing.T) {
	if ConnectHook(&opflags.WebOptions{}) == nil {
		t.Error("no connect hook, want the search calibration")
	}
	if ConnectHook(&opflags.WebOptions{SearchFallbackDisabled: true}) != nil {
		t.Error("a connect hook although the search fallback is off")
	}
}
