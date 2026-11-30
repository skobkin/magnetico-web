package ui

import (
	"encoding/xml"
	"io"
	"io/fs"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

const faviconLink = `<link rel="icon" href="{{asset "favicon.svg"}}" type="image/svg+xml">`

// Issue #86: every page that writes its own <head> must advertise the
// project icon, otherwise browsers fall back to requesting /favicon.ico.
func TestEveryTemplateWithAHeadLinksTheFavicon(t *testing.T) {
	t.Parallel()
	entries, err := fs.ReadDir(embedded, "templates")
	if err != nil || len(entries) == 0 {
		t.Fatalf("templates: %d entries, %v", len(entries), err)
	}
	heads := 0
	for _, e := range entries {
		b, err := fs.ReadFile(embedded, "templates/"+e.Name())
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "<head>") {
			continue
		}
		heads++
		if !strings.Contains(string(b), faviconLink) {
			t.Errorf("%s has a <head> without %s", e.Name(), faviconLink)
		}
	}
	if heads < 2 {
		t.Fatalf("found %d templates with a <head>; the check is not looking at the templates", heads)
	}
}

func TestFaviconIsASelfContainedSVG(t *testing.T) {
	t.Parallel()
	b, err := fs.ReadFile(embedded, "static/favicon.svg")
	if err != nil {
		t.Fatal(err)
	}
	if len(b) > 1024 {
		t.Errorf("favicon.svg is %d bytes, want at most 1024", len(b))
	}
	dec := xml.NewDecoder(strings.NewReader(string(b)))
	root := ""
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("favicon.svg is not well-formed XML: %v", err)
		}
		se, ok := tok.(xml.StartElement)
		if !ok {
			continue
		}
		if root == "" {
			root = se.Name.Local
			if se.Name.Local != "svg" || se.Name.Space != "http://www.w3.org/2000/svg" {
				t.Errorf("root element is {%s}%s, want an svg in the SVG namespace", se.Name.Space, se.Name.Local)
			}
		}
		switch se.Name.Local {
		case "script", "image", "use", "foreignObject":
			t.Errorf("favicon.svg contains <%s>", se.Name.Local)
		}
		for _, a := range se.Attr {
			if strings.HasPrefix(strings.ToLower(a.Name.Local), "on") {
				t.Errorf("favicon.svg has the event attribute %q", a.Name.Local)
			}
			if strings.EqualFold(a.Name.Local, "href") {
				t.Errorf("favicon.svg has a reference attribute %q", a.Name.Local)
			}
		}
	}
	if root == "" {
		t.Fatal("favicon.svg has no root element")
	}
	s := strings.ToLower(string(b))
	for _, bad := range []string{"<script", "href", "url(", "@import", "<!entity"} {
		if strings.Contains(s, bad) {
			t.Errorf("favicon.svg contains %q", bad)
		}
	}
	if re := regexp.MustCompile(`\bon[a-z]+\s*=`); re.MatchString(s) {
		t.Errorf("favicon.svg contains an event handler: %q", re.FindString(s))
	}
	// The header badge colours of app.css: light and dark accent on accent-bg.
	for _, want := range []string{"#087b60", "#e4f6ee", "#62cbae", "#17342d", "@media (prefers-color-scheme:dark)"} {
		if !strings.Contains(s, want) {
			t.Errorf("favicon.svg lacks %q", want)
		}
	}
}

func TestFaviconIsServedAsSVG(t *testing.T) {
	t.Parallel()
	a, err := NewAssets()
	if err != nil {
		t.Fatal(err)
	}
	u, err := a.URL("favicon.svg")
	if err != nil || !strings.HasPrefix(u, StaticPrefix+"favicon.") || !strings.HasSuffix(u, ".svg") || u == StaticPrefix+"favicon.svg" {
		t.Fatalf("url = %q err=%v", u, err)
	}
	rec := httptest.NewRecorder()
	a.ServeFile(rec, httptest.NewRequest("GET", u, nil), strings.TrimPrefix(u, StaticPrefix))
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/svg+xml" || rec.Body.Len() == 0 {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
}
