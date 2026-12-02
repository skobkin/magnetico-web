package ui

import (
	"io/fs"
	"net/http/httptest"
	"strings"
	"testing"
)

const emptyStack = `<div class="callout-stack"></div>`

// calloutHolder is a page with a callout holder: the generic error page's data
// plus the embedded Callouts, rendered through the real layout.
type calloutHolder struct {
	ErrorPage
	Callouts
}

func testRenderer(t *testing.T) *Renderer {
	t.Helper()
	a, err := NewAssets()
	if err != nil {
		t.Fatal(err)
	}
	r, err := NewRenderer(a, "")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func renderPage(t *testing.T, r *Renderer, page string, data any) (string, error) {
	t.Helper()
	rec := httptest.NewRecorder()
	err := r.Render(rec, 200, page, data)
	return rec.Body.String(), err
}

func renderCallouts(t *testing.T, callouts ...Callout) string {
	t.Helper()
	body, err := renderPage(t, testRenderer(t), "error", calloutHolder{
		ErrorPage: ErrorPage{Status: 200, Heading: "Heading", Message: "Message"},
		Callouts:  callouts,
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// renderStack renders the error page with a template-built "stack" definition,
// the way a page adds its own callouts.
func renderStack(t *testing.T, stack string) (string, error) {
	t.Helper()
	r := testRenderer(t)
	page, err := r.pages["error"].Clone()
	if err != nil {
		t.Fatal(err)
	}
	r.pages["error"], err = page.Parse(`{{define "stack"}}` + stack + `{{end}}`)
	if err != nil {
		t.Fatal(err)
	}
	return renderPage(t, r, "error", ErrorPage{Status: 200, Heading: "Heading"})
}

// stackOf cuts the callout stack out of a rendered page: everything between the
// start of <main> and the page content.
func stackOf(t *testing.T, body string) string {
	t.Helper()
	_, rest, ok := strings.Cut(body, `<main id="main" class="container" tabindex="-1">`)
	if !ok {
		t.Fatalf("no <main>:\n%s", body)
	}
	stack, _, ok := strings.Cut(rest, `<div class="empty-state">`)
	if !ok {
		t.Fatalf("no page content after the stack:\n%s", body)
	}
	return strings.TrimSpace(stack)
}

func wantAll(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

func TestCalloutKindsHaveClassRoleAndIcon(t *testing.T) {
	t.Parallel()
	layout, err := fs.ReadFile(embedded, "templates/layout.html")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		kind       CalloutKind
		name       string
		role, icon string
	}{
		{CalloutInfo, "info", "", "info"},
		{CalloutSuccess, "success", "status", "check"},
		{CalloutWarning, "warning", "", "alert"},
		{CalloutError, "error", "alert", "alert"},
	} {
		c := Note(tc.kind, "Body text")
		if string(tc.kind) != tc.name || c.Role() != tc.role || c.Icon() != tc.icon {
			t.Errorf("%s: kind=%q role=%q icon=%q", tc.name, tc.kind, c.Role(), c.Icon())
		}
		if !strings.Contains(string(layout), `<symbol id="i-`+c.Icon()+`"`) {
			t.Errorf("%s: icon %q is not in the sprite", tc.name, c.Icon())
		}
		open := `<div class="callout callout-` + tc.name + `">`
		if tc.role != "" {
			open = `<div class="callout callout-` + tc.name + `" role="` + tc.role + `">`
		}
		stack := stackOf(t, renderCallouts(t, c))
		wantAll(t, stack, `<div class="callout-stack">`+open, `<use href="#i-`+tc.icon+`">`,
			`<div class="callout-body">`, `<p>Body text</p>`)
		for _, absent := range []string{"callout-title", "callout-actions", "data-dismiss"} {
			if strings.Contains(stack, absent) {
				t.Errorf("%s: plain note renders %q:\n%s", tc.name, absent, stack)
			}
		}
	}
}

func TestCalloutRendersStructuredBlocksAndActionsInOrder(t *testing.T) {
	t.Parallel()
	stack := stackOf(t, renderCallouts(t,
		Callout{
			Kind:  CalloutInfo,
			Title: "Title",
			Body: []Block{
				Para(Plain("a "), Span{Text: "b", Strong: true}, Plain(" "), Span{Text: "c", Code: true},
					Plain(" "), Span{Text: "d", Href: "/d"}),
				{Items: [][]Span{{Plain("one")}, {Plain("two")}}},
			},
			Actions: []CalloutAction{
				{Label: "Do", Post: "/do", CSRFToken: "tok"},
				{Label: "Go", Href: "/go", Primary: true},
			},
		},
		Note(CalloutError, "second"),
	))
	wantAll(t, stack,
		`<p class="callout-title">Title</p>`,
		`<p>a <strong>b</strong> <code>c</code> <a href="/d">d</a></p>`,
		`<ul><li>one</li><li>two</li></ul>`,
		`<div class="callout-actions">`,
		`<form method="post" action="/do"><input type="hidden" name="csrf_token" value="tok"><button type="submit" class="btn small">Do</button></form>`,
		`<a class="btn small primary" href="/go">Go</a>`,
	)
	if strings.Index(stack, ">Do<") > strings.Index(stack, ">Go<") {
		t.Errorf("actions out of order:\n%s", stack)
	}
	if strings.Index(stack, "callout-info") > strings.Index(stack, "callout-error") {
		t.Errorf("callouts out of order:\n%s", stack)
	}
}

func TestCalloutEscapesTextAndSanitizesLinks(t *testing.T) {
	t.Parallel()
	const evil = `<script>x</script>`
	const bad = "javascript:alert(1)"
	stack := stackOf(t, renderCallouts(t, Callout{
		Kind:  CalloutWarning,
		Title: evil,
		Body: []Block{
			Para(Plain(evil), Span{Text: evil, Strong: true}, Span{Text: evil, Code: true}, Span{Text: evil, Href: bad}),
			{Items: [][]Span{{Plain(evil)}}},
		},
		Actions: []CalloutAction{
			{Label: evil, Href: bad},
			{Label: evil, Post: bad, CSRFToken: `"><script>x</script>`},
		},
		Dismissible: true,
		DismissKey:  `"><script>x</script>`,
	}))
	if strings.Contains(stack, "<script") || strings.Contains(stack, "javascript:") {
		t.Fatalf("unescaped content:\n%s", stack)
	}
	wantAll(t, stack, `<p class="callout-title">&lt;script&gt;x&lt;/script&gt;</p>`, `href="#ZgotmplZ"`, `action="#ZgotmplZ"`)
}

func TestUnverifiedEmailWarning(t *testing.T) {
	t.Parallel()
	c := UnverifiedEmailWarning("tok123")
	if c.Kind != CalloutWarning || c.Dismissible || c.DismissKey != "" {
		t.Fatalf("%+v", c)
	}
	stack := stackOf(t, renderCallouts(t, c))
	wantAll(t, stack,
		`<div class="callout callout-warning">`,
		`<p class="callout-title">Verify or remove your email address</p>`,
		`<p>Your email address is not verified. Verify it if you want to be able to reset your password by email, `+
			`or remove it if you do not need password reset. Password reset by email is unavailable while the `+
			`address is unverified, and stays unavailable if you remove it. This warning keeps showing until `+
			`you choose.</p>`,
		`<form method="post" action="/account/email/resend"><input type="hidden" name="csrf_token" value="tok123">`+
			`<button type="submit" class="btn small primary">Send verification email</button></form>`,
		`<a class="btn small" href="/account?tab=profile&amp;open=remove-email#remove-email">Remove email address</a>`,
	)
	if strings.Index(stack, "Send verification email") > strings.Index(stack, "Remove email address") {
		t.Errorf("actions out of order:\n%s", stack)
	}
	for _, absent := range []string{"data-dismiss", "callout-dismiss"} {
		if strings.Contains(stack, absent) {
			t.Errorf("the warning is dismissible (%q):\n%s", absent, stack)
		}
	}
}

func TestCalloutDismissButtonIsHiddenAndKeyedOnlyWhenAsked(t *testing.T) {
	t.Parallel()
	const button = `<button type="button" class="callout-dismiss" data-dismiss aria-label="Dismiss" title="Dismiss" hidden>`

	c := Note(CalloutSuccess, "Saved")
	c.Dismissible = true
	stack := stackOf(t, renderCallouts(t, c))
	wantAll(t, stack, button, `<use href="#i-close">`)
	if strings.Contains(stack, "data-dismiss-key") {
		t.Errorf("unkeyed callout has a key:\n%s", stack)
	}

	c.DismissKey = "saved-1"
	wantAll(t, stackOf(t, renderCallouts(t, c)), button,
		`<div class="callout callout-success" role="status" data-dismiss-key="saved-1">`)

	c.Dismissible = false
	if stack := stackOf(t, renderCallouts(t, c)); strings.Contains(stack, "data-dismiss") {
		t.Errorf("a callout that is not dismissible has dismiss markup:\n%s", stack)
	}

	layout, err := fs.ReadFile(embedded, "templates/layout.html")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(layout), `<symbol id="i-close"`) {
		t.Error("the close icon is not in the sprite")
	}
}

func TestPagesWithoutCalloutsRenderAnEmptyStack(t *testing.T) {
	t.Parallel()
	r := testRenderer(t)
	for page, data := range map[string]any{
		"error":   ErrorPage{Status: 500, Heading: "Oops"},
		"message": MessagePage{Heading: "Notice", Message: "Text"},
	} {
		body, err := renderPage(t, r, page, data)
		if err != nil {
			t.Fatalf("%s: %v", page, err)
		}
		if got := stackOf(t, body); got != emptyStack {
			t.Errorf("%s: stack = %q", page, got)
		}
	}
	// A holder with nothing in it, and Chrome as the holder of a signed-in page.
	if got := stackOf(t, renderCallouts(t)); got != emptyStack {
		t.Errorf("empty holder: stack = %q", got)
	}
	body, err := renderPage(t, r, "error", struct {
		ErrorPage
		Chrome
	}{Chrome: Chrome{Callouts: Callouts{Note(CalloutInfo, "From chrome")}}})
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, stackOf(t, body), "<p>From chrome</p>")
}

func TestTemplateBuiltCalloutsJoinTheStack(t *testing.T) {
	t.Parallel()
	body, err := renderStack(t, `{{template "callout" (dismissible (callout "success" "Saved " (strong "<name>") " as " (code "id") "."))}}`)
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, stackOf(t, body),
		`<div class="callout-stack"><div class="callout callout-success" role="status">`,
		`<p>Saved <strong>&lt;name&gt;</strong> as <code>id</code>.</p>`,
		`data-dismiss aria-label="Dismiss"`,
	)
	for _, kind := range []string{"info", "success", "warning", "error"} {
		body, err := renderStack(t, `{{template "callout" (callout "`+kind+`" "text")}}`)
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		stack := stackOf(t, body)
		wantAll(t, stack, `callout-`+kind)
		if strings.Contains(stack, "data-dismiss") {
			t.Errorf("%s: dismissible without being asked:\n%s", kind, stack)
		}
	}
}

func TestDismissibleReturnsACopy(t *testing.T) {
	t.Parallel()
	c := Note(CalloutSuccess, "Saved")
	if got := dismissibleCallout(c); !got.Dismissible || c.Dismissible {
		t.Fatalf("copy = %v, original = %v", got.Dismissible, c.Dismissible)
	}
}

func TestCalloutFuncRejectsBadInput(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ stack, want string }{
		"unknown kind":      {`{{template "callout" (callout "danger" "text")}}`, `unknown callout kind "danger"`},
		"empty kind":        {`{{template "callout" (callout "" "text")}}`, `unknown callout kind ""`},
		"unknown part type": {`{{template "callout" (callout "info" "text" 7)}}`, "unsupported part type int"},
		"no parts":          {`{{template "callout" (callout "info")}}`, "no parts"},
	} {
		body, err := renderStack(t, tc.stack)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
		if body != "" {
			t.Errorf("%s: a failed render wrote %q", name, body)
		}
	}
}
