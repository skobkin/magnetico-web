package admin

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/skobkin/magnetico-web/internal/web/admin/diagnostics"
)

const (
	smtpDismissKey = `data-dismiss-key="diag-smtp-unconfigured"`
	smtpCallout    = `<div class="callout callout-warning" ` + smtpDismissKey + `><svg class="icon" aria-hidden="true" focusable="false">` +
		`<use href="#i-alert"></use></svg><div class="callout-body"><p class="callout-title">SMTP is not configured</p>` +
		`<p>Password reset by email is unavailable to users of this server because SMTP is not configured. Configure SMTP to let ` +
		`users verify their addresses and reset their passwords by email.</p><p>Set <code>MAGNETICO_WEB_SMTP_HOST</code> and the ` +
		`other SMTP settings described in the web deployment guide.</p></div><button type="button" class="callout-dismiss" ` +
		`data-dismiss aria-label="Dismiss" title="Dismiss" hidden>`
)

// The overview, and no other administrator page, shows the findings of the
// diagnostics as dismissible callouts.
func TestOnlyTheOverviewShowsTheDiagnostics(t *testing.T) {
	e := newAdminEnv(t)
	session := e.signIn("admin", "", false)
	for _, configured := range []bool{false, true} {
		var runs int
		counting := diagnostics.Check{ID: "counting", Run: func(context.Context) (diagnostics.Finding, bool, error) {
			runs++
			return diagnostics.Finding{}, false, nil
		}}
		srv := e.server(configured, diagnostics.New(counting, diagnostics.SMTPUnconfigured(configured)))
		for _, path := range adminPages {
			body := e.get(srv, session, path)
			stack, _ := stackAndContent(t, body)
			if path == "/admin" && !configured {
				if strings.Count(body, smtpDismissKey) != 1 || !strings.HasPrefix(stack, smtpCallout) {
					t.Errorf("%s: no dismissible SMTP finding leading the stack:\n%s", path, stack)
				}
				continue
			}
			if strings.Contains(body, "diag-") || strings.Contains(body, "SMTP is not configured") {
				t.Errorf("%s configured=%v shows the SMTP finding", path, configured)
			}
		}
		if runs != 1 {
			t.Errorf("the checks ran %d times over all pages, want once (the overview)", runs)
		}
		// The checks run on every request of the overview, and never for the JSON
		// endpoints, whose answers are unchanged.
		e.get(srv, session, "/admin")
		if body := e.get(srv, session, "/admin/api/overview"); strings.Contains(body, "SMTP") {
			t.Errorf("the JSON overview carries a finding: %s", body)
		}
		e.get(srv, session, "/admin/api/series?chart=queue&g=day")
		if runs != 2 {
			t.Errorf("the checks ran %d times, want 2", runs)
		}
	}
}

// Findings follow the callouts of the shared frame, and a failing check does
// not break the page.
func TestDiagnosticsFollowTheFrameCalloutsAndNeverBreakTheOverview(t *testing.T) {
	e := newAdminEnv(t)
	session := e.signIn("admin", "admin@example.org", false)
	failing := diagnostics.Check{ID: "broken", Run: func(context.Context) (diagnostics.Finding, bool, error) {
		return diagnostics.Finding{}, false, errors.New("broken")
	}}
	// Not a production combination: it puts both callouts on one page.
	srv := e.server(true, diagnostics.New(failing, diagnostics.SMTPUnconfigured(false)))
	stack, content := stackAndContent(t, e.get(srv, session, "/admin"))
	warning := strings.Index(stack, "Verify or remove your email address")
	finding := strings.Index(stack, smtpDismissKey)
	if warning < 0 || finding < warning {
		t.Fatalf("the email warning (%d) does not precede the finding (%d):\n%s", warning, finding, stack)
	}
	if !strings.Contains(content, `id="instances"`) {
		t.Fatal("the overview lacks its content")
	}
}
