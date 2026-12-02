package account

import (
	"regexp"
	"strings"
	"testing"
)

// The messages of the account, onboarding and recovery pages are callouts
// (#99); only a validation error of the form it sits in stays in that form.

const (
	emptyStack      = `<div class="callout-stack"></div>`
	openInfo        = `<div class="callout callout-info">`
	openSuccess     = `<div class="callout callout-success" role="status">`
	openWarning     = `<div class="callout callout-warning">`
	openError       = `<div class="callout callout-error" role="alert">`
	dismissButton   = `class="callout-dismiss" data-dismiss`
	formErrorNotice = `<div class="notice error" role="alert">`
)

var divRe = regexp.MustCompile(`<div\b|</div>`)

// splitStack returns the callout stack of a page and what follows it.
func splitStack(t *testing.T, body string) (stack, page string) {
	t.Helper()
	start := strings.Index(body, `<div class="callout-stack">`)
	if start < 0 {
		t.Fatalf("no callout stack:\n%s", body)
	}
	depth := 0
	for _, m := range divRe.FindAllStringIndex(body[start:], -1) {
		if body[start+m[0]+1] == '/' {
			depth--
		} else {
			depth++
		}
		if depth == 0 {
			return body[start : start+m[1]], body[start+m[1]:]
		}
	}
	t.Fatalf("unclosed callout stack:\n%s", body)
	return "", ""
}

func wantParts(t *testing.T, s string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(s, p) {
			t.Errorf("missing %q in:\n%s", p, s)
		}
	}
}

// noNotice fails when a message is still in the old markup.
func noNotice(t *testing.T, body string) {
	t.Helper()
	if strings.Contains(body, `class="notice`) {
		t.Errorf("old notice markup:\n%s", body)
	}
}

func TestUnverifiedEmailWarningIsOnEveryAccountTab(t *testing.T) {
	e := newEnv(t)
	c, u := e.signedIn("warn", pw1)
	e.setEmail(u.ID, "unverified", "me@example.org")
	check := func(name string) {
		t.Helper()
		stack, page := splitStack(t, c.body)
		wantParts(t, stack, openWarning, textWarningTitle, actionResend,
			`href="/account?tab=profile&amp;open=remove-email#remove-email"`)
		if strings.Contains(stack, "data-dismiss") || strings.Contains(page, textWarningTitle) {
			t.Errorf("%s: the warning is dismissible or repeated", name)
		}
	}
	for _, tab := range []string{"profile", "invitations", "rss", "api", "bogus"} {
		if res := c.get("/account?tab=" + tab); res.StatusCode != 200 {
			t.Fatalf("tab %s: %d", tab, res.StatusCode)
		}
		check(tab)
	}
	if res := c.post("/account/api-tokens", c.accountForm("api")); res.StatusCode != 200 {
		t.Fatalf("token creation: %d", res.StatusCode)
	}
	// The one-time secret must not be shown next to actions that leave the page.
	if stack, _ := splitStack(t, c.body); stack != emptyStack || strings.Contains(c.body, textWarningTitle) {
		t.Errorf("the new-token page shows the warning: %s", stack)
	}
}

func TestAccountDoneNoticeIsADismissibleSuccessCallout(t *testing.T) {
	e := newEnv(t)
	c, _ := e.signedIn("done", pw1)
	c.get("/account?tab=profile&done=password")
	stack, page := splitStack(t, c.body)
	wantParts(t, stack, openSuccess, "<p>"+notices["password"]+"</p>", dismissButton)
	if strings.Contains(page, notices["password"]) {
		t.Error("the notice is repeated below the stack")
	}
	noNotice(t, c.body)
	c.get("/account?tab=profile&done=unknown")
	if stack, _ := splitStack(t, c.body); stack != emptyStack {
		t.Errorf("unknown slug: %s", stack)
	}
}

func TestPasswordChangeErrorShowsTheWarningAndTheErrorCallout(t *testing.T) {
	e := newEnv(t)
	c, u := e.signedIn("both", pw1)
	e.setEmail(u.ID, "unverified", "me@example.org")
	res := c.post("/account/password", c.accountForm("profile",
		"current_password", pw1, "new_password", pw2, "new_password2", pw2+"x"))
	if res.StatusCode != 400 {
		t.Fatalf("status %d", res.StatusCode)
	}
	stack, _ := splitStack(t, c.body)
	wantParts(t, stack, openWarning, textWarningTitle, openError, "<p>The two passwords do not match.</p>")
	if strings.Index(stack, openWarning) > strings.Index(stack, openError) {
		t.Errorf("the permanent warning is not first:\n%s", stack)
	}
	if strings.Contains(stack, "data-dismiss") {
		t.Errorf("dismissible:\n%s", stack)
	}
	noNotice(t, c.body)
}

// The warning's "Remove email address" link opens the removal form without
// scripts; only the exact value does.
func TestOpenRemoveEmailOpensTheRemovalForm(t *testing.T) {
	e := newEnv(t)
	c, u := e.signedIn("openrm", pw1)
	e.setEmail(u.ID, "unverified", "me@example.org")
	const closed = `<details class="inline-panel">`
	const opened = `<details class="inline-panel" open>`
	const summaryAndForm = "<summary>Remove email address</summary>\n" +
		`<form id="remove-email" method="post" action="/account/email/remove">`

	c.get("/account?tab=profile&open=remove-email")
	wantParts(t, c.body, opened+summaryAndForm)
	if n := strings.Count(c.body, " open>"); n != 1 {
		t.Errorf("%d panels open", n)
	}
	for _, q := range []string{"", "&open=", "&open=1", "&open=REMOVE-EMAIL", "&open=remove-email2", "&open=x&open=remove-email"} {
		c.get("/account?tab=profile" + q)
		if !strings.Contains(c.body, closed+summaryAndForm) || strings.Contains(c.body, " open>") {
			t.Errorf("%q: the removal form is not closed", q)
		}
	}
}

func TestNewSecretNoticesAreWarningCallouts(t *testing.T) {
	e := newEnv(t)
	c, _ := e.signedIn("secret", pw1)
	for tab, text := range map[string]string{
		"rss": "This is the only time the token and feed URL are shown. Copy them now.",
		"api": "This is the only time the token is shown. Copy it now.",
	} {
		if res := c.post("/account/"+tab+"-tokens", c.accountForm(tab)); res.StatusCode != 200 {
			t.Fatalf("%s: %d", tab, res.StatusCode)
		}
		stack, page := splitStack(t, c.body)
		if stack != emptyStack {
			t.Errorf("%s: stack = %s", tab, stack)
		}
		_, reveal, ok := strings.Cut(page, `<div class="secret-reveal"`)
		if !ok {
			t.Fatalf("%s: no secret", tab)
		}
		reveal, _, _ = strings.Cut(reveal, `<span class="meta-label">`)
		wantParts(t, reveal, openWarning, "<p>"+text+"</p>")
		noNotice(t, c.body)
	}
}

func TestLoginNoticeIsADismissibleCalloutAndTheFormErrorStays(t *testing.T) {
	e := newEnv(t)
	e.mkUser("lg", pw1)
	c := e.client()
	c.get("/login?notice=registered")
	stack, _ := splitStack(t, c.body)
	wantParts(t, stack, openSuccess, "<p>Your account was created. Sign in to continue.</p>", dismissButton)
	noNotice(t, c.body)

	f := c.form("/login", "username", "lg", "password", "wrong-wrong-wrong")
	if stack, _ := splitStack(t, c.body); stack != emptyStack {
		t.Errorf("plain sign-in page: %s", stack)
	}
	res := c.post("/login", f)
	stack, page := splitStack(t, c.body)
	if res.StatusCode == 303 || stack != emptyStack {
		t.Fatalf("bad credentials: %d %s", res.StatusCode, stack)
	}
	wantParts(t, page, formErrorNotice)
}

func TestInvalidInvitationIsAnErrorCallout(t *testing.T) {
	e := newEnv(t)
	c := e.client()
	if res := c.get("/register/nope"); res.StatusCode != 404 {
		t.Fatalf("status %d", res.StatusCode)
	}
	// The message is the card's whole content, so it stays inside the card.
	stack, page := splitStack(t, c.body)
	if stack != emptyStack {
		t.Errorf("stack: %s", stack)
	}
	wantParts(t, page, openError, "<p>"+msgInviteGone+"</p>")
	if strings.Contains(page, "data-dismiss") {
		t.Errorf("dismissible:\n%s", page)
	}
	noNotice(t, c.body)
}

func TestForgotPasswordMessagesAreCallouts(t *testing.T) {
	t.Run("without SMTP", func(t *testing.T) {
		e := newEnv(t, func(o *envOpts) { o.noMail = true })
		c := e.client()
		c.get("/password/forgot")
		stack, page := splitStack(t, c.body)
		if stack != emptyStack {
			t.Errorf("stack: %s", stack)
		}
		wantParts(t, page, openInfo,
			"<p>Password recovery by email is not available on this server. Ask the administrator for a password link.</p>")
		if strings.Contains(page, "data-dismiss") {
			t.Errorf("dismissible:\n%s", page)
		}
		noNotice(t, c.body)
	})
	t.Run("sent", func(t *testing.T) {
		e := newEnv(t)
		c := e.client()
		f := c.form("/password/forgot", "email", "nobody@example.org")
		if stack, _ := splitStack(t, c.body); stack != emptyStack {
			t.Errorf("form: %s", stack)
		}
		if res := c.post("/password/forgot", f); res.StatusCode != 200 {
			t.Fatalf("status %d", res.StatusCode)
		}
		stack, page := splitStack(t, c.body)
		if stack != emptyStack {
			t.Errorf("stack: %s", stack)
		}
		wantParts(t, page, openSuccess,
			"<p>If the address you entered is registered and verified, a password reset link has been sent.</p>")
		if strings.Contains(page, "data-dismiss") {
			t.Errorf("dismissible:\n%s", page)
		}
		noNotice(t, c.body)
		e.settle()
	})
}

func TestPasswordLinkConsequencesAreAWarningCalloutInPlace(t *testing.T) {
	e := newEnv(t)
	c := e.client()
	const path = "/password/reset/whatever"
	f := c.form(path, "password", pw2, "password2", pw2+"x")
	const body = `<div class="callout-body"><p>Choosing a password with this link will:</p>` +
		`<ul><li>sign you out of every browser and device;</li>` +
		`<li>invalidate <strong>all of your existing API tokens</strong>;</li>` +
		`<li>stop <strong>all of your existing RSS tokens and RSS feed URLs</strong> from working;</li>` +
		`<li>cancel any email confirmation link that is still waiting (the email address stored on your account does not change).</li></ul>` +
		`<p>Afterwards you must create new API tokens and new RSS tokens and update your torrent clients, feed readers and scripts.</p></div></div>`
	check := func() {
		t.Helper()
		stack, page := splitStack(t, c.body)
		if stack != emptyStack {
			t.Errorf("stack = %s", stack)
		}
		wantParts(t, page, openWarning, body)
		if strings.Contains(page, "data-dismiss") {
			t.Error("dismissible")
		}
	}
	check()
	noNotice(t, c.body)
	if res := c.post(path, f); res.StatusCode != 400 {
		t.Fatalf("mismatch: %d", res.StatusCode)
	}
	check()
	wantParts(t, c.body, formErrorNotice)
}
