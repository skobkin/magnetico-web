package ui

import (
	"errors"
	"fmt"
)

// A callout is the one component for messages on a page (#99). Its formatted
// text exists only as structured spans, so html/template escapes every string
// and sanitizes every link.

// CalloutKind selects a callout's colour, icon and ARIA role.
type CalloutKind string

// The callout kinds.
const (
	CalloutInfo    CalloutKind = "info"
	CalloutSuccess CalloutKind = "success"
	CalloutWarning CalloutKind = "warning"
	CalloutError   CalloutKind = "error"
)

// Span is a run of text, optionally emphasised, set as code or linked.
type Span struct {
	Text         string
	Strong, Code bool
	Href         string
}

// Block is a paragraph (Text), or a bulleted list when Items is not nil.
type Block struct {
	Text  []Span
	Items [][]Span
}

// CalloutAction is a button of a callout: a GET link (Href), or a form that
// POSTs to Post with the CSRF token.
type CalloutAction struct {
	Label     string
	Href      string
	Post      string
	CSRFToken string
	Primary   bool
}

// Callout is one message box.
type Callout struct {
	Kind    CalloutKind
	Title   string
	Body    []Block
	Actions []CalloutAction
	// Dismissible offers a close button (shown only when scripts run). With a
	// DismissKey the browser remembers the dismissal.
	Dismissible bool
	DismissKey  string
}

// Role is the callout's ARIA role: errors interrupt, successes are announced
// politely, the rest is ordinary content.
func (c Callout) Role() string {
	switch c.Kind {
	case CalloutError:
		return "alert"
	case CalloutSuccess:
		return "status"
	default:
		return ""
	}
}

// Icon is the sprite icon of the callout's kind.
func (c Callout) Icon() string {
	switch c.Kind {
	case CalloutSuccess:
		return "check"
	case CalloutWarning, CalloutError:
		return "alert"
	default:
		return "info"
	}
}

// Callouts is the stack of callouts above a page's content. A page's data
// embeds it to have the layout render them.
type Callouts []Callout

func (c Callouts) stackCallouts() []Callout { return c }

// calloutSource is page data that holds a callout stack.
type calloutSource interface{ stackCallouts() []Callout }

// Chrome is the shared frame of signed-in pages.
type Chrome struct {
	Username  string
	CSRFToken string
	IsAdmin   bool
	Callouts
}

// Para is a paragraph of spans.
func Para(spans ...Span) Block { return Block{Text: spans} }

// Plain is an unformatted span.
func Plain(text string) Span { return Span{Text: text} }

// Note is a callout of one plain paragraph.
func Note(kind CalloutKind, text string) Callout {
	return Callout{Kind: kind, Body: []Block{Para(Plain(text))}}
}

// UnverifiedEmailWarning asks the user to verify or remove an unverified email
// address. It is deliberately not dismissible.
func UnverifiedEmailWarning(csrfToken string) Callout {
	c := Note(CalloutWarning, "Your email address is not verified. Verify it if you want to be able to reset "+
		"your password by email, or remove it if you do not need password reset. Password reset by email is "+
		"unavailable while the address is unverified, and stays unavailable if you remove it. This warning "+
		"keeps showing until you choose.")
	c.Title = "Verify or remove your email address"
	c.Actions = []CalloutAction{
		{Label: "Send verification email", Post: "/account/email/resend", CSRFToken: csrfToken, Primary: true},
		{Label: "Remove email address", Href: "/account?tab=profile&open=remove-email#remove-email"},
	}
	return c
}

// The template functions behind the layout's callout stack.

// calloutsOf returns the callouts of page data that holds a stack, else nil.
func calloutsOf(data any) []Callout {
	if s, ok := data.(calloutSource); ok {
		return s.stackCallouts()
	}
	return nil
}

// templateCallout builds a one-paragraph callout in a template from plain
// strings and spans. Any mistake fails the render.
func templateCallout(kind string, parts ...any) (Callout, error) {
	switch CalloutKind(kind) {
	case CalloutInfo, CalloutSuccess, CalloutWarning, CalloutError:
	default:
		return Callout{}, fmt.Errorf("unknown callout kind %q", kind)
	}
	if len(parts) == 0 {
		return Callout{}, errors.New("callout: no parts")
	}
	spans := make([]Span, 0, len(parts))
	for _, part := range parts {
		switch p := part.(type) {
		case string:
			spans = append(spans, Plain(p))
		case Span:
			spans = append(spans, p)
		default:
			return Callout{}, fmt.Errorf("callout: unsupported part type %T", part)
		}
	}
	return Callout{Kind: CalloutKind(kind), Body: []Block{Para(spans...)}}, nil
}

func strongSpan(s string) Span { return Span{Text: s, Strong: true} }

func codeSpan(s string) Span { return Span{Text: s, Code: true} }

// dismissibleCallout returns a dismissible copy of c.
func dismissibleCallout(c Callout) Callout {
	c.Dismissible = true
	return c
}
