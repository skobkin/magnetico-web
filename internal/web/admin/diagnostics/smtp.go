package diagnostics

import (
	"context"

	"github.com/skobkin/magnetico-web/internal/web/ui"
)

// SMTPUnconfigured reports that the server cannot send email, so its users
// cannot reset their passwords by email. configured is the web service's own
// answer to whether SMTP is configured; the check reads nothing else.
func SMTPUnconfigured(configured bool) Check {
	const id = "smtp-unconfigured"
	return Check{ID: id, Run: func(context.Context) (Finding, bool, error) {
		if configured {
			return Finding{}, false, nil
		}
		return Finding{
			ID: id, Kind: ui.CalloutWarning, Title: "SMTP is not configured",
			Body: []ui.Block{
				ui.Para(ui.Plain("Password reset by email is unavailable to users of this server because SMTP is not configured. " +
					"Configure SMTP to let users verify their addresses and reset their passwords by email.")),
				ui.Para(ui.Plain("Set "), ui.Span{Text: "MAGNETICO_WEB_SMTP_HOST", Code: true},
					ui.Plain(" and the other SMTP settings described in the web deployment guide.")),
			},
		}, true, nil
	}}
}
