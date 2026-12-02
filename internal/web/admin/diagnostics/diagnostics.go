// Package diagnostics finds problems of the instance that an administrator
// should know about (#100). The checks are read-only and cheap: they run on
// each request of the administrator overview, and never read credentials or
// content.
package diagnostics

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/skobkin/magnetico-web/internal/web/ui"
)

// Finding is one problem an administrator should know about.
type Finding struct {
	ID    string         // stable slug, e.g. "smtp-unconfigured"; also the dismiss key ("diag-"+ID)
	Kind  ui.CalloutKind // info | warning | error
	Title string
	Body  []ui.Block
}

// Check inspects one aspect of the instance. It is read-only and cheap, and
// never reads credentials or content.
type Check struct {
	ID  string
	Run func(ctx context.Context) (Finding, bool, error) // false = no problem
}

// Set is the checks of one instance. The nil Set has none.
type Set struct{ checks []Check }

// New returns the set of checks, in the order their findings are reported.
func New(checks ...Check) *Set { return &Set{checks: slices.Clone(checks)} }

// Run runs every check and returns the findings in the order of the checks. A
// failing check yields no finding; only its id and the type of its error are
// logged, because the text of an error may carry a credential or an address.
func (s *Set) Run(ctx context.Context, log *slog.Logger) []Finding {
	if s == nil {
		return nil
	}
	var out []Finding
	for _, c := range s.checks {
		f, found, err := c.Run(ctx)
		if err != nil {
			log.Warn("admin diagnostic check failed", "check", c.ID, "error_type", strings.TrimPrefix(fmt.Sprintf("%T", err), "*"))
			continue
		}
		if found {
			out = append(out, f)
		}
	}
	return out
}
