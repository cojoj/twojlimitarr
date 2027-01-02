package adapter

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net/url"
	"strconv"
	"time"
)

const errReferenceURL clientError = "only local reference URLs are supported"

// Allow the legacy label only with a current, expiring signature.
const (
	previousReferenceType = "twojlimitarr"
	legacyReferenceType   = "twojlimit-adapter"
)

const nzbNS = "http://www.newzbin.com/DTD/2003/nzb"
const newznabNS = "http://www.newznab.com/DTD/2010/feeds/attributes/"

type meta struct {
	Type string `xml:"type,attr"`
	Text string `xml:",chardata"`
}
type ticket struct {
	XMLName   xml.Name     `xml:"nzb"`
	Namespace string       `xml:"xmlns,attr"`
	Meta      []meta       `xml:"head>meta"`
	Files     []ticketFile `xml:"file"`
}
type ticketFile struct {
	Poster   string    `xml:"poster,attr"`
	Date     string    `xml:"date,attr"`
	Subject  string    `xml:"subject,attr"`
	Groups   []string  `xml:"groups>group"`
	Segments []segment `xml:"segments>segment"`
}
type segment struct {
	Bytes  int    `xml:"bytes,attr"`
	Number int    `xml:"number,attr"`
	Text   string `xml:",chardata"`
}
type signedReference struct {
	ID        string `json:"id"`
	Expires   int64  `json:"expires"`
	Signature string `json:"signature"`
}

const referenceTTL = time.Hour

// Separate URL and ticket purposes. Rotating the admin key revokes both.
func (a *App) signature(purpose, id string, expires int64) string {
	h := hmac.New(sha256.New, a.Store.signingKey)
	fmt.Fprintf(h, "%s:%s:%d:%s", purpose, id, expires, a.Config.APIKey)
	return hex.EncodeToString(h.Sum(nil))
}
func (a *App) resultLink(id string) string {
	expires := time.Now().Add(referenceTTL).Unix()
	return a.Config.PublicURL + "/newznab/api?" + url.Values{"t": {"get"}, "id": {id}, "expires": {strconv.FormatInt(expires, 10)}, "sig": {a.signature("get", id, expires)}}.Encode()
}
func (a *App) validLink(p url.Values) bool {
	id := p.Get("id")
	expiry, err := strconv.ParseInt(p.Get("expires"), 10, 64)
	return err == nil && p.Get("t") == "get" && sourceIDPattern.MatchString(id) && expiry > time.Now().Unix() && hmac.Equal([]byte(p.Get("sig")), []byte(a.signature("get", id, expiry)))
}
func (a *App) Ticket(id string) ([]byte, error) {
	return a.ticketUntil(id, time.Now().Add(referenceTTL).Unix())
}
func (a *App) ticketUntil(id string, expires int64) ([]byte, error) {
	if _, e := a.Store.Source(id); e != nil {
		return nil, e
	}
	b, _ := json.Marshal(signedReference{id, expires, a.signature("ticket", id, expires)})
	v := ticket{Namespace: nzbNS, Meta: []meta{{"fetchbay", string(b)}}, Files: []ticketFile{{Poster: "fetchbay", Date: "0", Subject: "Fetchbay reference", Groups: []string{"alt.binaries.fetchbay"}, Segments: []segment{{1, 1, "reference@fetchbay.invalid"}}}}}
	b, e := xml.Marshal(v)
	return append([]byte(xml.Header), b...), e
}
func (a *App) ReadTicket(b []byte) (string, error) {
	bad := clientError("not a valid Fetchbay reference")
	if len(b) > 1024*1024 || bytes.Contains(bytes.ToUpper(b), []byte("<!DOCTYPE")) || bytes.Contains(bytes.ToUpper(b), []byte("<!ENTITY")) {
		return "", bad
	}
	var v ticket
	if xml.Unmarshal(b, &v) != nil || v.XMLName.Space != nzbNS {
		return "", bad
	}
	var data signedReference
	count := 0
	for _, m := range v.Meta {
		if m.Type == "fetchbay" || m.Type == previousReferenceType || m.Type == legacyReferenceType {
			count++
			if json.Unmarshal([]byte(m.Text), &data) != nil {
				return "", bad
			}
		}
	}
	if count != 1 || !sourceIDPattern.MatchString(data.ID) || data.Expires <= time.Now().Unix() || !hmac.Equal([]byte(a.signature("ticket", data.ID, data.Expires)), []byte(data.Signature)) {
		return "", bad
	}
	if _, e := a.Store.Source(data.ID); e != nil {
		return "", bad
	}
	return data.ID, nil
}

type rss struct {
	XMLName xml.Name `xml:"rss"`
	Version string   `xml:"version,attr"`
	NS      string   `xml:"xmlns:newznab,attr"`
	Channel channel  `xml:"channel"`
}
type channel struct {
	Title    string   `xml:"title"`
	Response response `xml:"newznab:response"`
	Items    []item   `xml:"item"`
}
type response struct {
	Offset int `xml:"offset,attr"`
	Total  int `xml:"total,attr"`
}
type item struct {
	Title     string      `xml:"title"`
	Date      string      `xml:"pubDate"`
	GUID      guid        `xml:"guid"`
	Link      string      `xml:"link"`
	Enclosure enclosure   `xml:"enclosure"`
	Attrs     []attribute `xml:"newznab:attr"`
}
type guid struct {
	Permanent bool   `xml:"isPermaLink,attr"`
	Value     string `xml:",chardata"`
}
type enclosure struct {
	URL    string `xml:"url,attr"`
	Length int64  `xml:"length,attr"`
	Type   string `xml:"type,attr"`
}
type attribute struct {
	Name  string `xml:"name,attr"`
	Value string `xml:"value,attr"`
}

func (a *App) newznab(ctx context.Context, p url.Values, signed bool) ([]byte, string, error) {
	var body []byte
	var err error
	kind := "application/xml"
	switch p.Get("t") {
	case "caps":
		body, err = a.capabilities()
	case "get":
		kind = "application/x-nzb"
		if signed {
			expires, _ := strconv.ParseInt(p.Get("expires"), 10, 64)
			body, err = a.ticketUntil(p.Get("id"), expires)
		} else {
			body, err = a.Ticket(p.Get("id"))
		}
	case "search", "tvsearch", "movie":
		body, err = a.searchFeed(ctx, p)
	default:
		err = clientError("unsupported Newznab operation")
	}
	return body, kind, err
}

func (a *App) searchFeed(ctx context.Context, p url.Values) ([]byte, error) {
	offset, err := number(p, "offset")
	if err != nil {
		return nil, err
	}
	limit, err := number(p, "limit")
	if err != nil {
		return nil, err
	}
	if limit == 0 {
		limit = 100
	}
	rows, err := a.Search(ctx, p)
	if err != nil {
		return nil, err
	}
	// A connection test against an empty feed still needs a category.
	placeholder := len(rows) == 0 && p.Get("q") == "" && p.Get("tvdbid") == "" && p.Get("imdbid") == "" && p.Get("tmdbid") == ""
	category := 8000
	if placeholder {
		if requested, _ := parseCategories(p.Get("cat")); len(requested) > 0 {
			category = requested[0]
		} else if p.Get("t") == "movie" {
			category = 2000
		} else if p.Get("t") == "tvsearch" {
			category = 5000
		}
	}
	return a.Feed(rows, offset, min(limit, 100), placeholder, category)
}

func (a *App) Feed(rows []Source, offset, limit int, placeholder bool, testCategory int) ([]byte, error) {
	r := rss{Version: "2.0", NS: newznabNS, Channel: channel{Title: "Fetchbay", Response: response{offset, len(rows)}}}
	if placeholder && offset == 0 {
		rows = []Source{{Category: testCategory, ID: "test-not-downloadable", Filename: "Fetchbay connection test - no matching releases", Size: 1}}
		r.Channel.Response.Total = 1
	}
	end := min(len(rows), offset+limit)
	for i := offset; i < end; i++ {
		v := rows[i]
		date := v.Published
		if date.IsZero() {
			date = time.Now()
		}
		link := a.resultLink(v.ID)
		attrs := []attribute{{"category", strconv.Itoa(v.CategoryID())}, {"size", strconv.FormatInt(v.Size, 10)}}
		if v.SeriesID > 0 && v.TVDB > 0 {
			attrs = append(attrs, attribute{"tvdbid", strconv.Itoa(v.TVDB)})
		}
		if v.TMDB > 0 {
			attrs = append(attrs, attribute{"tmdbid", strconv.Itoa(v.TMDB)})
		}
		if v.IMDB != "" {
			attrs = append(attrs, attribute{"imdb", v.IMDB})
		}
		r.Channel.Items = append(r.Channel.Items, item{Title: v.releaseName(), Date: date.UTC().Format("Mon, 02 Jan 2006 15:04:05 GMT"), GUID: guid{Value: v.ID}, Link: link, Enclosure: enclosure{link, v.Size, "application/x-nzb"}, Attrs: attrs})
	}
	b, e := xml.Marshal(r)
	return append([]byte(xml.Header), b...), e
}

// Resolve our own references locally. Never fetch arbitrary addurl targets or forward API keys.
func (a *App) referenceURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	base, baseErr := url.Parse(a.Config.PublicURL)
	if err != nil || baseErr != nil || u.Scheme != base.Scheme || u.Host != base.Host || u.Path != base.Path+"/newznab/api" || u.User != nil || u.Fragment != "" {
		return "", errReferenceURL
	}
	p, err := url.ParseQuery(u.RawQuery)
	if err != nil || !a.validLink(p) {
		return "", errReferenceURL
	}
	if _, err = a.Store.Source(p.Get("id")); err != nil {
		return "", err
	}
	return p.Get("id"), nil
}
