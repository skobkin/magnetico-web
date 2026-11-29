package ui

import (
	"io/fs"
	"regexp"
	"strings"
	"testing"
)

// Static accessibility invariants of the page templates (issue #51): the structure assistive
// technology depends on, checked on the template source so a later page cannot lose it silently.
// They are not a substitute for a browser or screen-reader review (docs/wip/51-accessibility-audit.md).

var (
	tableRe    = regexp.MustCompile(`(?is)<table\b.*?</table>`)
	thTagRe    = regexp.MustCompile(`(?i)<th(?:\s[^>]*)?>`)
	controlRe  = regexp.MustCompile(`(?i)<(input|select|textarea)\b[^>]*>`)
	labelOpen  = regexp.MustCompile(`(?i)<label\b`)
	labelClose = regexp.MustCompile(`(?i)</label>`)
	svgTagRe   = regexp.MustCompile(`(?i)<svg\b[^>]*>`)
	imgTagRe   = regexp.MustCompile(`(?i)<img\b[^>]*>`)
	typeAttrRe = regexp.MustCompile(`(?i)\btype="([a-z]+)"`)
	idAttrRe   = regexp.MustCompile(`(?i)\bid="([^"]+)"`)
)

func eachTemplate(t *testing.T, fn func(name, src string)) {
	t.Helper()
	entries, err := fs.ReadDir(embedded, "templates")
	if err != nil || len(entries) < 10 {
		t.Fatalf("templates: %d entries, %v", len(entries), err)
	}
	for _, e := range entries {
		b, err := fs.ReadFile(embedded, "templates/"+e.Name())
		if err != nil {
			t.Fatal(err)
		}
		fn(e.Name(), string(b))
	}
}

func TestTemplatesTablesHaveACaptionAndScopedHeaders(t *testing.T) {
	t.Parallel()
	tables := 0
	eachTemplate(t, func(name, src string) {
		for _, tbl := range tableRe.FindAllString(src, -1) {
			tables++
			if !strings.Contains(strings.ToLower(tbl), "<caption") {
				t.Errorf("%s: a table has no <caption>: %.80q", name, tbl)
			}
		}
		for _, th := range thTagRe.FindAllString(src, -1) {
			if !strings.Contains(th, "scope=") {
				t.Errorf("%s: a header cell has no scope: %s", name, th)
			}
		}
	})
	if tables < 8 {
		t.Fatalf("found only %d tables; the check is not looking at the templates", tables)
	}
}

func TestTemplatesFormControlsAreLabelled(t *testing.T) {
	t.Parallel()
	controls := 0
	eachTemplate(t, func(name, src string) {
		forIDs := map[string]bool{}
		for _, m := range regexp.MustCompile(`(?i)<label\b[^>]*\bfor="([^"]+)"`).FindAllStringSubmatch(src, -1) {
			forIDs[m[1]] = true
		}
		for _, loc := range controlRe.FindAllStringIndex(src, -1) {
			tag := src[loc[0]:loc[1]]
			if m := typeAttrRe.FindStringSubmatch(tag); m != nil {
				switch strings.ToLower(m[1]) {
				case "hidden", "submit", "button", "reset", "image":
					continue
				}
			}
			controls++
			if strings.Contains(tag, "aria-label=") || strings.Contains(tag, "aria-labelledby=") {
				continue
			}
			if m := idAttrRe.FindStringSubmatch(tag); m != nil && forIDs[m[1]] {
				continue
			}
			// Wrapped: the nearest label opened before the control is still open.
			before := src[:loc[0]]
			if o := labelOpen.FindAllStringIndex(before, -1); len(o) > 0 {
				lastOpen := o[len(o)-1][0]
				if !labelClose.MatchString(before[lastOpen:]) {
					continue
				}
			}
			t.Errorf("%s: a form control has no label: %s", name, tag)
		}
	})
	if controls < 15 {
		t.Fatalf("found only %d form controls; the check is not looking at the templates", controls)
	}
}

func TestTemplatesImagesAndIconsHaveATextAlternativeOrAreHidden(t *testing.T) {
	t.Parallel()
	svgs := 0
	eachTemplate(t, func(name, src string) {
		for _, svg := range svgTagRe.FindAllString(src, -1) {
			svgs++
			if !strings.Contains(svg, `aria-hidden="true"`) && !(strings.Contains(svg, `role="img"`) && strings.Contains(svg, "aria-label")) {
				t.Errorf("%s: an <svg> is neither aria-hidden nor a labelled image: %s", name, svg)
			}
		}
		for _, img := range imgTagRe.FindAllString(src, -1) {
			if !strings.Contains(img, "alt=") {
				t.Errorf("%s: an <img> has no alt attribute: %s", name, img)
			}
		}
	})
	if svgs == 0 {
		t.Fatal("found no <svg>; the check is not looking at the templates")
	}
}

// Every page names itself with a heading level one. layout.html is the shared frame, not a page, and
// api_docs.html is a standalone page whose heading and main landmark are rendered by Swagger UI itself
// (the browser check of #51 found exactly one of each at run time).
func TestEveryPageTemplateHasAnH1(t *testing.T) {
	t.Parallel()
	eachTemplate(t, func(name, src string) {
		if name == "layout.html" || name == "api_docs.html" {
			return
		}
		if !strings.Contains(strings.ToLower(src), "<h1") {
			t.Errorf("%s has no <h1>", name)
		}
	})
}

// The standalone documentation page must not add a second <main> or <h1> of its own: Swagger UI renders
// both, and a duplicate landmark was a regression of an earlier revision (axe: landmark-no-duplicate-main).
func TestDocsPageAddsNoLandmarkOrHeadingOfItsOwn(t *testing.T) {
	t.Parallel()
	b, err := fs.ReadFile(embedded, "templates/api_docs.html")
	if err != nil {
		t.Fatal(err)
	}
	src := strings.ToLower(string(b))
	for _, forbidden := range []string{"<main", "<h1"} {
		if strings.Contains(src, forbidden) {
			t.Errorf("api_docs.html contains %q: Swagger UI already renders it", forbidden)
		}
	}
	if !strings.Contains(src, `<html lang="en">`) {
		t.Error("api_docs.html lacks the page language")
	}
}

// The light theme's primary button and the skip link take their text colour from the theme token, in
// every block that defines the accent (dark, explicit light, and the system light preference). A fixed
// dark colour on the light accent was 3.2:1 (axe: color-contrast).
func TestAccentTextColourComesFromTheTokenInEveryTheme(t *testing.T) {
	t.Parallel()
	b, err := fs.ReadFile(embedded, "static/app.css")
	if err != nil {
		t.Fatal(err)
	}
	css := string(b)
	if n, a := strings.Count(css, "--on-accent:"), strings.Count(css, "--accent:"); n != a || n != 3 {
		t.Errorf("--on-accent is defined %d times, --accent %d times: every theme block needs both", n, a)
	}
	for _, fixed := range []string{"color:#072219", "color: #072219"} {
		if strings.Contains(css, fixed) {
			t.Errorf("app.css has %q: use var(--on-accent)", fixed)
		}
	}
}
