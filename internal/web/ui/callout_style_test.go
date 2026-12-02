package ui

import (
	"io/fs"
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The .notice element is left only for the validation errors of a form, inside
// that form's card (#99). Every other message is a callout.
func TestNoticeMarkupIsOnlyUsedForFormValidation(t *testing.T) {
	t.Parallel()
	want := map[string]int{"login.html": 1, "password_link.html": 1, "register.html": 1, "torrents.html": 1}
	entries, err := fs.ReadDir(embedded, "templates")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, err := fs.ReadFile(embedded, "templates/"+e.Name())
		if err != nil {
			t.Fatal(err)
		}
		src := string(b)
		got := strings.Count(src, `class="notice`)
		if got != want[e.Name()] {
			t.Errorf("%s has %d .notice blocks, want %d", e.Name(), got, want[e.Name()])
		}
		if errs := strings.Count(src, `<div class="notice error" role="alert">`); errs != got {
			t.Errorf("%s: %d of %d .notice blocks are form errors", e.Name(), errs, got)
		}
	}
	css, err := fs.ReadFile(embedded, "static/app.css")
	if err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{".notice.ok", ".notice.warning", ".notice.recovery", ".secret-reveal .notice", ".consequences"} {
		if strings.Contains(string(css), gone) {
			t.Errorf("app.css still styles %s", gone)
		}
	}
}

// The colour pairs a callout puts on screen meet web-v1 §11.2 in both themes:
// 4.5:1 for text, 3:1 for icons, control boundaries and the focus ring. Run with
// -v for the table in docs/wip/99-measurements/contrast.txt.
func TestCalloutColoursMeetContrast(t *testing.T) {
	t.Parallel()
	b, err := fs.ReadFile(embedded, "static/app.css")
	if err != nil {
		t.Fatal(err)
	}
	css := string(b)
	if !strings.Contains(css, ".callout-success .btn:not(.primary) {\n  border-color:var(--accent);") {
		t.Error("app.css lacks the accent boundary of a secondary button in a success callout")
	}
	backgrounds := []string{"raised", "accent-bg", "warning-bg", "danger-bg"}
	type pair struct {
		fg, bg string
		min    float64
	}
	var pairs []pair
	for _, bg := range backgrounds {
		secondary := "border-strong"
		if bg == "accent-bg" {
			secondary = "accent" // the success callout's override, checked above
		}
		pairs = append(pairs,
			pair{"text", bg, 4.5},
			pair{"accent", bg, 4.5}, // links, and the boundary of a primary button
			pair{"subtext", bg, 3},  // dismiss button, info icon
			pair{secondary, bg, 3},  // boundary of a secondary button
			pair{"focus", bg, 3},
		)
	}
	pairs = append(pairs,
		pair{"warning", "warning-bg", 3}, // icons
		pair{"danger", "danger-bg", 3},
		pair{"on-accent", "accent", 4.5}, // primary button label
	)
	for theme, start := range map[string]string{"dark": ":root {", "light": `:root[data-theme="light"] {`} {
		i := strings.Index(css, start)
		if i < 0 {
			t.Fatalf("css lacks %q", start)
		}
		block := css[i : i+strings.Index(css[i:], "}")]
		tokens := map[string]string{}
		for _, m := range regexp.MustCompile(`--([a-z-]+):(#[0-9a-f]+);`).FindAllStringSubmatch(block, -1) {
			tokens[m[1]] = m[2]
		}
		for _, p := range pairs {
			r := contrast(t, tokens[p.fg], tokens[p.bg])
			t.Logf("%-5s %-13s on %-10s %5.2f (>= %.1f)", theme, p.fg, p.bg, r, p.min)
			if r < p.min {
				t.Errorf("%s theme: %s on %s is %.2f:1, want at least %.1f:1", theme, p.fg, p.bg, r, p.min)
			}
		}
	}
}

// contrast is the WCAG 2 contrast ratio of two #rgb or #rrggbb colours.
func contrast(t *testing.T, a, b string) float64 {
	t.Helper()
	la, lb := luminance(t, a), luminance(t, b)
	return (math.Max(la, lb) + 0.05) / (math.Min(la, lb) + 0.05)
}

func luminance(t *testing.T, colour string) float64 {
	t.Helper()
	h := strings.TrimPrefix(colour, "#")
	if len(h) == 3 {
		h = string([]byte{h[0], h[0], h[1], h[1], h[2], h[2]})
	}
	if len(h) != 6 {
		t.Fatalf("unsupported colour %q", colour)
	}
	var channel [3]float64
	for i := range channel {
		v, err := strconv.ParseUint(h[2*i:2*i+2], 16, 8)
		if err != nil {
			t.Fatalf("colour %q: %v", colour, err)
		}
		c := float64(v) / 255
		if c <= 0.04045 {
			channel[i] = c / 12.92
		} else {
			channel[i] = math.Pow((c+0.055)/1.055, 2.4)
		}
	}
	return 0.2126*channel[0] + 0.7152*channel[1] + 0.0722*channel[2]
}
