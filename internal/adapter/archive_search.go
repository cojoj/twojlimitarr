package adapter

import (
	"math"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

const maxVolumes = 32

// Search exposes filenames and sizes, but no manifest or last-volume marker.
var splitMediaSuffix = regexp.MustCompile(`^(.+)\.([0-9]{3})$`)
var archiveSuffix = regexp.MustCompile(`(?i)^(.+?)(?:\.part([0-9]+)\.rar|\.(7z|zip)\.([0-9]+)|\.r([0-9]{2,})|\.(rar|zip|7z)|\.z([0-9]{2,}))$`)

type volumeKey struct {
	name, domain, host, scheme string
}
type volumeSet struct {
	parts   map[int]SearchRow
	invalid bool
}

func archiveMatch(name string) (archive, media []string) {
	if m := archiveSuffix.FindStringSubmatch(name); m != nil {
		return m, nil
	}
	if m := splitMediaSuffix.FindStringSubmatch(name); m != nil && (videoFile(m[1]) || audioFile(m[1])) {
		return nil, m
	}
	return nil, nil
}

func searchSources(rows []SearchRow, archives bool) []Source {
	var out []Source
	groups := map[volumeKey]*volumeSet{}
	for _, r := range rows {
		valid := safeName(r.Filename) && validSourceURL(r.URL) && r.Size > 0
		var m, media []string
		if archives {
			m, media = archiveMatch(r.Filename)
		}
		if m == nil && media == nil {
			if valid {
				out = append(out, Source{Filename: r.Filename, Size: r.Size, URL: r.URL, Host: r.Host, Category: classify(r.Filename)})
			}
			continue
		}
		key := volumeKey{domain: (mirror{URL: r.URL}).domain(), host: strings.ToLower(r.Host)}
		index := 1
		switch {
		case media != nil:
			key.name, key.scheme = media[1], "media"
			index, _ = strconv.Atoi(media[2])
		case m[2] != "":
			key.name, key.scheme = m[1]+".rar", "part"
			index, _ = strconv.Atoi(m[2])
		case m[3] != "":
			key.name, key.scheme = m[1]+"."+strings.ToLower(m[3]), "split"
			index, _ = strconv.Atoi(m[4])
		case m[5] != "":
			key.name = m[1] + ".rar"
			index, _ = strconv.Atoi(m[5])
			index += 2
		case m[7] != "":
			// A .zNN disk invalidates the final .zip, in either search order.
			key.name, index = m[1]+".zip", 0
		default:
			key.name = m[1] + "." + strings.ToLower(m[6])
		}
		g := groups[key]
		if g == nil {
			g = &volumeSet{parts: make(map[int]SearchRow)}
			groups[key] = g
		}
		prev, exists := g.parts[index]
		if !valid || index < 1 || index > maxVolumes || (exists && prev != r) {
			g.invalid = true
		}
		g.parts[index] = r
	}
	for key, g := range groups {
		if g.invalid || len(g.parts) == 1 && key.scheme != "" {
			continue
		}
		first := g.parts[1]
		s := Source{Filename: key.name, URL: first.URL, Host: first.Host}
		used := map[string]bool{}
		for i := 1; i <= len(g.parts); i++ {
			r, ok := g.parts[i]
			// A full-size last volume could be a truncated result page.
			if !ok || used[r.URL] || r.Size > math.MaxInt64-s.Size ||
				(i < len(g.parts) && r.Size != first.Size) ||
				(i > 1 && i == len(g.parts) && r.Size >= first.Size) {
				break
			}
			used[r.URL] = true
			s.Parts = append(s.Parts, r)
			s.Size += r.Size
		}
		if len(s.Parts) == len(g.parts) && safeName(s.jobName()) {
			s.Category = classify(s.mediaName())
			out = append(out, s)
		}
	}
	return out
}

// Only the outer release name is known during search. The actual media
// extension is taken from the decoded entry before validation and import.
func (s Source) mediaName() string {
	if len(s.Parts) == 0 || videoFile(s.Filename) || audioFile(s.Filename) {
		return s.Filename
	}
	base := strings.TrimSuffix(s.Filename, filepath.Ext(s.Filename))
	if videoFile(base) || audioFile(base) {
		return base
	}
	return base + ".mkv"
}

func (s Source) volume(i int) Source {
	if len(s.Parts) == 0 {
		return s
	}
	p := s.Parts[i]
	return Source{Filename: p.Filename, URL: p.URL, Host: p.Host, Size: p.Size}
}
