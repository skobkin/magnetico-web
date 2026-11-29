package feed

import (
	"encoding/xml"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/skobkin/magnetico-web/internal/web/trackers"
	"github.com/skobkin/magnetico-web/persistence"
)

// The RSS document. Item identity and structure follow the legacy feed
// (docs/specs/web-v1.md §8.2.1): guid and description are the info hash, title
// is the name, link and enclosure are the magnet URI (with the configured
// trackers and dn), comments is the details page, pubDate is the discovery
// time. The channel carries the legacy feed author twice, as laminas-feed
// 2.26.3 renders it: <author>Magnetico Web</author> (Writer/Renderer/Feed/Rss
// _setAuthors) and <dc:creator>Magnetico Web</dc:creator> (DublinCore
// extension). That channel-level <author> is not valid RSS 2.0 (author is an
// item element and holds an e-mail address), so the deprecated v1 feed keeps
// it for byte-level structural compatibility with the legacy output and the
// v2 feed, which has no legacy to match, emits only <dc:creator> (owner
// decision, task 07J). The legacy item setDateModified() is rendered by the
// RSS entry renderer as <pubDate>, which is the item pubDate emitted here.
//
// XML 1.0 cannot carry control characters, so encoding/xml writes U+FFFD for
// every character outside the XML 1.0 Char production (control characters
// other than tab, LF and CR, surrogates, U+FFFE and U+FFFF); that is the only
// normalisation. Characters XML 1.0 allows, bidirectional formatting characters
// included, are written unchanged.

const (
	atomNS    = "http://www.w3.org/2005/Atom"
	dcNS      = "http://purl.org/dc/elements/1.1/"
	feedOwner = "Magnetico Web"
	mimeTorr  = "application/x-bittorrent"
	feedTitle = "Last"
)

type rss struct {
	XMLName xml.Name `xml:"rss"`
	Version string   `xml:"version,attr"`
	AtomNS  string   `xml:"xmlns:atom,attr"`
	DCNS    string   `xml:"xmlns:dc,attr"`
	Channel channel  `xml:"channel"`
}

type channel struct {
	Title         string     `xml:"title"`
	Description   string     `xml:"description"`
	PubDate       string     `xml:"pubDate"`
	LastBuildDate string     `xml:"lastBuildDate"`
	Generator     string     `xml:"generator"`
	Link          string     `xml:"link"`
	Language      string     `xml:"language"`
	AtomLinks     []atomLink `xml:"atom:link"`
	Author        string     `xml:"author,omitempty"`
	Creator       string     `xml:"dc:creator"`
	Items         []item     `xml:"item"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
	Type string `xml:"type,attr"`
}

type item struct {
	Title       string    `xml:"title"`
	Description string    `xml:"description"`
	PubDate     string    `xml:"pubDate"`
	Link        string    `xml:"link"`
	GUID        guid      `xml:"guid"`
	Comments    string    `xml:"comments"`
	Enclosure   enclosure `xml:"enclosure"`
}

type guid struct {
	IsPermaLink string `xml:"isPermaLink,attr"`
	Value       string `xml:",chardata"`
}

type enclosure struct {
	URL    string `xml:"url,attr"`
	Length string `xml:"length,attr"`
	Type   string `xml:"type,attr"`
}

// pageLinks is what a feed page needs to link its neighbours (RFC 5005 section 3, paged feeds).
// The links carry only the page number, never a credential: the document is shared through the
// page cache and the token is never echoed (docs/specs/web-v1.md section 8.2.3), so a client
// that follows a link sends its own token again.
type pageLinks struct {
	page    int  // the page this document is, from 1
	hasNext bool // a following page may hold items
}

// links returns the atom:link elements of the document: self, then first and previous on every
// page after the first, then next when another page may follow. The self link of page 1 is the
// bare feed path, as it always was.
func (p pageLinks) links(root, selfPath string) []atomLink {
	at := func(rel string, page int) atomLink {
		return atomLink{Href: root + selfPath + "?page=" + strconv.Itoa(page), Rel: rel, Type: "application/rss+xml"}
	}
	self := atomLink{Href: root + selfPath, Rel: "self", Type: "application/rss+xml"}
	if p.page > 1 {
		self = at("self", p.page)
	}
	out := []atomLink{self}
	if p.page > 1 {
		out = append(out, at("first", 1), at("previous", p.page-1))
	}
	if p.hasNext {
		out = append(out, at("next", p.page+1))
	}
	return out
}

// render builds the document for the rows. base is the public URL (never the
// Host header); selfPath is the feed's own path WITHOUT any query, so the
// credential is never echoed into the document. A non-nil paging adds the RFC 5005 links
// of the paged v2 feed; the v1 document is generated without it and stays as it was.
func render(rows []persistence.Torrent, urls []string, base *url.URL, selfPath string, legacyAuthor bool, now time.Time, paging *pageLinks) ([]byte, error) {
	root := strings.TrimRight(base.String(), "/")
	date := now.UTC().Format(time.RFC1123Z)
	atomLinks := []atomLink{{Href: root + selfPath, Rel: "self", Type: "application/rss+xml"}}
	if paging != nil {
		atomLinks = paging.links(root, selfPath)
	}
	doc := rss{Version: "2.0", AtomNS: atomNS, DCNS: dcNS, Channel: channel{
		Title: feedTitle, Description: "Last Last torrents", PubDate: date, LastBuildDate: date,
		Generator: "Magnetico", Link: root + "/", Language: "en-US",
		AtomLinks: atomLinks,
		Creator:   feedOwner,
		Items:     make([]item, 0, len(rows)),
	}}
	if legacyAuthor {
		doc.Channel.Author = feedOwner
	}
	for _, t := range rows {
		hash := trackers.InfoHashHex(t.InfoHash)
		name := t.Name
		magnet := trackers.MagnetURI(hash, &name, urls)
		doc.Channel.Items = append(doc.Channel.Items, item{
			Title: t.Name, Description: hash,
			PubDate:   time.Unix(t.DiscoveredOn, 0).UTC().Format(time.RFC1123Z),
			Link:      magnet,
			GUID:      guid{IsPermaLink: "false", Value: hash},
			Comments:  root + "/torrents/" + strconv.FormatInt(int64(t.ID), 10),
			Enclosure: enclosure{URL: magnet, Length: strconv.FormatInt(t.TotalSize, 10), Type: mimeTorr},
		})
	}
	body, err := xml.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append([]byte(xml.Header), append(body, '\n')...), nil
}
