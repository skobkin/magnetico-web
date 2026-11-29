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

// Every page names itself with a heading level one. layout.html is the shared frame, not a page.
func TestEveryPageTemplateHasAnH1(t *testing.T) {
	t.Parallel()
	eachTemplate(t, func(name, src string) {
		if name == "layout.html" {
			return
		}
		if !strings.Contains(strings.ToLower(src), "<h1") {
			t.Errorf("%s has no <h1>", name)
		}
	})
}

// The standalone documentation page carries its own landmark, because it does not use the layout.
func TestDocsPageHasAMainLandmark(t *testing.T) {
	t.Parallel()
	b, err := fs.ReadFile(embedded, "templates/api_docs.html")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	for _, want := range []string{`<main id="main">`, `</main>`, `<html lang="en">`, `<h1 class="sr-only">`} {
		if !strings.Contains(src, want) {
			t.Errorf("api_docs.html lacks %q", want)
		}
	}
	css, _ := fs.ReadFile(embedded, "static/docs.css")
	if !strings.Contains(string(css), ".sr-only") {
		t.Error("docs.css does not define .sr-only, which the page's heading needs")
	}
}
