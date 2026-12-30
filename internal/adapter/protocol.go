package adapter

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Allow the legacy label only with a current, expiring signature.
const legacyReferenceType = "twojlimit-adapter"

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
	v := ticket{Namespace: nzbNS, Meta: []meta{{"twojlimitarr", string(b)}}, Files: []ticketFile{{Poster: "twojlimitarr", Date: "0", Subject: "TwojLimitarr reference", Groups: []string{"alt.binaries.twojlimitarr"}, Segments: []segment{{1, 1, "reference@twojlimitarr.invalid"}}}}}
	b, e := xml.Marshal(v)
	return append([]byte(xml.Header), b...), e
}
func (a *App) ReadTicket(b []byte) (string, error) {
	bad := errors.New("not a valid TwojLimitarr reference")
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
		if m.Type == "twojlimitarr" || m.Type == legacyReferenceType {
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

func (a *App) Feed(rows []Source, offset, limit int, placeholder bool, testCategory int) ([]byte, error) {
	r := rss{Version: "2.0", NS: newznabNS, Channel: channel{Title: "TwojLimitarr", Response: response{offset, len(rows)}}}
	if placeholder && offset == 0 {
		rows = []Source{{Category: testCategory, ID: "test-not-downloadable", Filename: "TwojLimitarr connection test - no matching releases", Size: 1}}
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
func mb(n int64) string { return strconv.FormatFloat(float64(n)/1048576, 'f', 6, 64) }

func matchesDownloadCategory(category string, p url.Values) bool {
	filter := p.Get("cat")
	if filter == "" {
		filter = p.Get("category")
	}
	if filter == "" || filter == "*" {
		return true
	}
	for _, value := range strings.Split(filter, ",") {
		if value == category {
			return true
		}
	}
	return false
}

// Resolve our own references locally. Never fetch arbitrary addurl targets or forward API keys.
func (a *App) referenceURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	base, baseErr := url.Parse(a.Config.PublicURL)
	if err != nil || baseErr != nil || u.Scheme != base.Scheme || u.Host != base.Host || u.Path != base.Path+"/newznab/api" || u.User != nil || u.Fragment != "" {
		return "", errors.New("only local reference URLs are supported")
	}
	p, err := url.ParseQuery(u.RawQuery)
	if err != nil || !a.validLink(p) {
		return "", errors.New("only local reference URLs are supported")
	}
	if _, err = a.Store.Source(p.Get("id")); err != nil {
		return "", err
	}
	return p.Get("id"), nil
}

func (a *App) Sab(ctx context.Context, p url.Values, upload []byte) (any, error) {
	mode, action := p.Get("mode"), p.Get("name")
	switch mode {
	case "version":
		return map[string]any{"version": "4.3.0", "adapter_version": Version}, nil
	case "get_config":
		cats := []any{map[string]string{"name": "*", "dir": ""}}
		for _, c := range categories {
			cats = append(cats, map[string]string{"name": c.Directory, "dir": c.Directory})
		}
		return map[string]any{"config": map[string]any{"misc": map[string]any{"complete_dir": a.Queue.directory, "history_retention": "0", "history_retention_option": "all", "enable_tv_sorting": false, "enable_movie_sorting": false, "enable_date_sorting": false}, "categories": cats, "sorters": []any{}}}, nil
	case "fullstatus":
		return map[string]any{"status": map[string]any{"complete_dir": a.Queue.directory, "version": "4.3.0"}}, nil
	case "get_cats":
		names := []string{"*"}
		for _, c := range categories {
			names = append(names, c.Directory)
		}
		return map[string]any{"categories": names}, nil
	case "addfile", "addurl":
		cat := p.Get("cat")
		if cat != "" && cat != "*" && !validDownloadCategory(cat) {
			return nil, errors.New("unsupported download category")
		}
		var id string
		var e error
		if mode == "addfile" {
			id, e = a.ReadTicket(upload)
		} else {
			id, e = a.referenceURL(p.Get("name"))
		}
		if e != nil {
			return nil, e
		}
		if cat == "*" {
			cat = ""
		}
		id, e = a.Queue.Add(ctx, id, p.Get("priority") == "-2", cat)
		if e != nil {
			return nil, e
		}
		return map[string]any{"status": true, "nzo_ids": []string{id}}, nil
	case "retry":
		if e := a.Queue.Action(p.Get("value"), "retry", false); e != nil {
			return nil, e
		}
		return map[string]any{"status": true, "nzo_id": p.Get("value")}, nil
	case "queue", "history":
		if action != "" {
			if action != "delete" && action != "pause" && action != "resume" && action != "approve" {
				return nil, errors.New("unsupported queue action")
			}
			for _, id := range strings.Split(p.Get("value"), ",") {
				if e := a.Queue.action(id, action, p.Get("del_files") == "1", p.Get("review_revision")); e != nil {
					return nil, e
				}
			}
			return map[string]any{"status": true}, nil
		}
		jobs, e := a.Store.Jobs()
		if e != nil {
			return nil, errors.New("could not read jobs")
		}
		slots := []any{}
		var progress queueProgress
		if mode == "queue" {
			progress = a.Queue.progress(jobs)
		} else {
			// Arr polls only the first page of recent history.
			sort.SliceStable(jobs, func(i, j int) bool { return jobs[i].Finished.After(jobs[j].Finished) })
		}
		for _, j := range jobs {
			if j.Archived && !(j.reportedFailure() && a.Queue.recoveryAllowed(j)) {
				continue
			}
			if !matchesDownloadCategory(j.DownloadCategory(), p) {
				continue
			}
			active := j.Status != "Completed" && !j.reportedFailure()
			if (mode == "queue") != active {
				continue
			}
			v := map[string]any{"nzo_id": j.ID, "status": j.Status, "cat": j.DownloadCategory(), "category": j.DownloadCategory()}
			if j.Status == "Failed" && active {
				v["status"] = "Paused"
			}
			if j.needsPackApproval() {
				source, err := a.Store.Source(j.SourceID)
				if err != nil || source.Variant == nil || len(source.Parts) != len(j.SeasonCosts) || j.Volume < 0 || j.Volume > len(source.Parts) {
					v["error"] = "Season review unavailable. Remove this job and search again."
				} else {
					var total int64
					var files []any
					// Probing a synced file or polling a pinned server copy cannot buy it again.
					next := j.Volume
					if j.VolumeVerified || j.Server != nil || j.PendingCopyID != "" {
						next++
					}
					for i, part := range source.Parts {
						files = append(files, map[string]any{"filename": part.Filename, "size_bytes": part.Size, "max_transfer_bytes": j.SeasonCosts[i]})
						if i >= next {
							total += j.SeasonCosts[i]
						}
					}
					v["season_files"], v["max_transfer_bytes"], v["completed_episodes"] = files, total, j.Volume
					v["review_revision"] = j.PackRevision
					v["error"] = strings.TrimSpace(j.Error + " Review season files and transfer limits before approving with the admin key.")
				}
				v["fail_message"] = v["error"]
			} else if j.TitleReview && j.CorrectionFrom != "" {
				v["original_filename"] = j.CorrectionFrom
				v["error"] = "Review episode numbering and approve this job with the admin key"
				v["fail_message"] = v["error"]
			} else if j.TitleReview {
				v["error"] = "Review the TVmaze title and resume with the admin key to approve"
				v["fail_message"] = v["error"]
			} else if j.Status == "Failed" || j.RetryAt > 0 {
				v["error"] = j.Error
				v["fail_message"] = j.Error
			}
			if mode == "queue" {
				v["filename"] = j.Name
				v["mb"] = mb(j.Size)
				v["mbleft"] = mb(max(int64(0), j.Size-j.Downloaded))
				v["percentage"] = fmt.Sprint(int(float64(j.Downloaded) / float64(j.Size) * 100))
				v["timeleft"] = timeLeft(progress.slots[j.ID])
				v["priority"] = "Normal"
			} else {
				folder, e := a.Queue.Folder(j.ID)
				if e != nil {
					return nil, e
				}
				v["name"] = j.Name
				v["nzb_name"] = j.Name + ".nzb"
				v["bytes"] = j.Size
				v["storage"] = folder
				v["fail_message"] = j.Error
				v["completed"] = j.Finished.Unix()
				v["download_time"] = int64(max(time.Duration(0), j.Finished.Sub(j.Started)).Seconds())
			}
			slots = append(slots, v)
		}
		start, e := number(p, "start")
		if e != nil {
			return nil, e
		}
		limit, e := number(p, "limit")
		if e != nil {
			return nil, e
		}
		total := len(slots)
		start = min(start, total)
		end := total
		if limit > 0 {
			end = min(total, start+limit)
		}
		status := "Idle"
		if progress.rate > 0 {
			status = "Downloading"
		}
		free, _ := a.Queue.freeSpace()
		result := map[string]any{"slots": slots[start:end], "paused": false, "status": status, "noofslots": total, "speed": "0", "diskspace1": fmt.Sprint(float64(free) / (1 << 30))}
		if mode == "queue" {
			result["speed"] = speedText(progress.rate)
			result["kbpersec"] = fmt.Sprintf("%.2f", progress.rate/1024)
			result["timeleft"] = timeLeft(progress.seconds)
		}
		return map[string]any{mode: result}, nil
	default:
		return nil, errors.New("unsupported SABnzbd operation")
	}
}
