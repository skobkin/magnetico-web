package feed

import (
	"encoding/xml"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/skobkin/magnetico-web/persistence"
)

// Issue #30: the v2 feed links its neighbouring pages (RFC 5005 section 3). The links carry the page
// number and no credential; the v1 document is unchanged.

type atomL struct {
	Rel  string `xml:"rel,attr"`
	Href string `xml:"href,attr"`
}

func atomLinksOf(t *testing.T, body []byte) map[string]string {
	t.Helper()
	var doc struct {
		Channel struct {
			Links []atomL `xml:"http://www.w3.org/2005/Atom link"`
		} `xml:"channel"`
	}
	if err := xml.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, l := range doc.Channel.Links {
		if _, dup := out[l.Rel]; dup {
			t.Fatalf("two atom:link elements with rel=%q", l.Rel)
		}
		out[l.Rel] = l.Href
	}
	return out
}

func TestV2FeedLinksItsNeighbourPagesWithoutAToken(t *testing.T) {
	e := newEnv(t, func(o *envOpts) { o.noTrackers = true })
	e.exec(`INSERT INTO magneticod.torrents (info_hash, name, total_size, discovered_on, file_count)
	    SELECT decode(md5(i::text) || substr(md5((i+1)::text),1,8),'hex'), 'torrent ' || i, i, 1700000000 + i, 1 FROM generate_series(1, 1005) i`)
	tok := e.rssToken()
	root := e.srvPublicBase().String()
	root = strings.TrimRight(root, "/")
	get := func(path string) map[string]string {
		t.Helper()
		r := e.do(path, nil)
		if r.Status != 200 {
			t.Fatalf("%s: %d %s", path, r.Status, r.Body)
		}
		for _, secret := range []string{tok.Plaintext, strings.TrimPrefix(tok.Plaintext, "mgf_"), "feed_token", "api-token"} {
			if strings.Contains(string(r.Body), secret) {
				t.Fatalf("%s: the document contains %q", path, secret)
			}
		}
		return atomLinksOf(t, r.Body)
	}
	q := "?feed_token=" + tok.Plaintext

	// Page 1 is full: it has a next page, and neither first nor previous. Its self link is the bare path as before.
	p1 := get(V2Path + q)
	if got, want := p1, (map[string]string{"self": root + V2Path, "next": root + V2Path + "?page=2"}); !equalLinks(got, want) {
		t.Fatalf("page 1 links = %v, want %v", got, want)
	}
	// Page 2 holds the last five: first and previous, no next; self names the page.
	p2 := get(V2Path + q + "&page=2")
	if got, want := p2, (map[string]string{
		"self": root + V2Path + "?page=2", "first": root + V2Path + "?page=1", "previous": root + V2Path + "?page=1",
	}); !equalLinks(got, want) {
		t.Fatalf("page 2 links = %v, want %v", got, want)
	}
	// An empty page past the data is still a page of the feed.
	p3 := get(V2Path + q + "&page=3")
	if _, next := p3["next"]; next || p3["previous"] != root+V2Path+"?page=2" || p3["first"] != root+V2Path+"?page=1" {
		t.Fatalf("page 3 links = %v", p3)
	}
	// A client that follows a link adds its own token: the link plus the token is a working request.
	r := e.do(strings.TrimPrefix(p1["next"], root)+"&feed_token="+tok.Plaintext, nil)
	if r.Status != 200 || !strings.Contains(string(r.Body), "torrent 5<") {
		t.Fatalf("following the next link: %d", r.Status)
	}
	// The deprecated v1 feed keeps its legacy channel: the self link only.
	v1 := get(V1Path + "?api-token=" + tok.Plaintext)
	if !equalLinks(v1, map[string]string{"self": root + V1Path}) {
		t.Fatalf("v1 links = %v, want the self link only", v1)
	}
}

func equalLinks(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// The boundary rules of pageLinks and of the rendered document, without a database.
func TestPageLinksBoundaries(t *testing.T) {
	t.Parallel()
	base := &url.URL{Scheme: "https", Host: "magnet.example.org"}
	root := "https://magnet.example.org"
	cases := []struct {
		name string
		pl   *pageLinks
		want map[string]string
	}{
		{"no paging (v1)", nil, map[string]string{"self": root + V2Path}},
		{"a short first page is the whole feed", &pageLinks{page: 1}, map[string]string{"self": root + V2Path}},
		{"a full first page", &pageLinks{page: 1, hasNext: true}, map[string]string{"self": root + V2Path, "next": root + V2Path + "?page=2"}},
		{"a middle page", &pageLinks{page: 5, hasNext: true}, map[string]string{
			"self": root + V2Path + "?page=5", "first": root + V2Path + "?page=1", "previous": root + V2Path + "?page=4", "next": root + V2Path + "?page=6"}},
		{"the last allowed page has no next", &pageLinks{page: MaxPage}, map[string]string{
			"self": root + V2Path + "?page=10", "first": root + V2Path + "?page=1", "previous": root + V2Path + "?page=9"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			doc, err := render([]persistence.Torrent{{ID: 1, InfoHash: []byte(strings.Repeat("\x01", 20)), Name: "x", TotalSize: 1, DiscoveredOn: 1}},
				nil, base, V2Path, false, time.Unix(1_800_000_000, 0), tc.pl)
			if err != nil {
				t.Fatal(err)
			}
			if got := atomLinksOf(t, doc); !equalLinks(got, tc.want) {
				t.Fatalf("links = %v, want %v", got, tc.want)
			}
		})
	}
}
