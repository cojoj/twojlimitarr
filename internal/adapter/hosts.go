package adapter

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

const maxMirrors = 2

type mirror struct {
	URL  string `json:"url"`
	Host string `json:"host,omitempty"`
}

var hostName = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)*$`)

func parsePreferredHosts(raw string) ([]string, error) {
	var hosts []string
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	for entry := range strings.SplitSeq(raw, ",") {
		host := strings.ToLower(strings.TrimSpace(entry))
		if len(host) > 253 || !hostName.MatchString(host) {
			return nil, errors.New("PREFERRED_HOSTS must contain comma-separated host names")
		}
		if !slices.Contains(hosts, host) {
			hosts = append(hosts, host)
		}
	}
	return hosts, nil
}

func (m mirror) domain() string {
	u, err := url.Parse(m.URL)
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
}

func (m mirror) rank(hosts []string) int {
	domain := m.domain()
	rank, longest := len(hosts), 0
	for i, host := range hosts {
		// An explicitly configured subdomain takes precedence over its parent.
		if len(host) > longest && (domain == host || strings.HasSuffix(domain, "."+host)) {
			rank, longest = i, len(host)
		} else if rank == len(hosts) && strings.EqualFold(strings.TrimSpace(m.Host), host) {
			rank = i
		}
	}
	return rank
}

func (s Source) primary() mirror { return mirror{s.URL, s.Host} }

func (s Source) sharesFile(other Source) bool {
	if len(s.Parts) > 0 || len(other.Parts) > 0 {
		// A pre-upgrade reference may identify just one volume of this set.
		urls := map[string]bool{s.URL: true}
		for _, p := range s.Parts {
			urls[p.URL] = true
		}
		for _, m := range s.Mirrors {
			urls[m.URL] = true
		}
		return urls[other.URL] || slices.ContainsFunc(other.Parts, func(p SearchRow) bool { return urls[p.URL] }) || slices.ContainsFunc(other.Mirrors, func(m mirror) bool { return urls[m.URL] })
	}
	if s.Filename != other.Filename || s.Size != other.Size {
		return false
	}
	contains := func(raw string) bool {
		return other.URL == raw || slices.ContainsFunc(other.Mirrors, func(m mirror) bool { return m.URL == raw })
	}
	return contains(s.URL) || slices.ContainsFunc(s.Mirrors, func(m mirror) bool { return contains(m.URL) })
}

func (s *Source) addMirror(m mirror, hosts []string) {
	if len(s.Mirrors) >= maxMirrors {
		return
	}
	domain, label := m.domain(), strings.TrimSpace(m.Host)
	rank := m.rank(hosts)
	sameHost := func(v mirror) bool {
		otherDomain := v.domain()
		if strings.TrimPrefix(otherDomain, "www.") == strings.TrimPrefix(domain, "www.") {
			return domain == otherDomain || !slices.Contains(hosts, domain) || !slices.Contains(hosts, otherDomain)
		}
		if other := v.rank(hosts); rank < len(hosts) && other < len(hosts) {
			return rank == other
		}
		return label != "" && strings.EqualFold(strings.TrimSpace(v.Host), label)
	}
	if !sameHost(s.primary()) && !slices.ContainsFunc(s.Mirrors, sameHost) {
		s.Mirrors = append(s.Mirrors, m)
	}
}

func (a *App) rankHosts(rows []Source) {
	var ranks map[string]int
	if hosts := a.Config.PreferredHosts; len(hosts) > 0 {
		ranks = make(map[string]int, len(rows))
		for _, s := range rows {
			ranks[s.ID] = s.primary().rank(hosts)
		}
	} else if len(rows) == 0 || rows[0].Published.IsZero() {
		return
	}
	slices.SortStableFunc(rows, func(x, y Source) int {
		if order := y.Published.Compare(x.Published); order != 0 {
			return order
		}
		return ranks[x.ID] - ranks[y.ID]
	})
}

type releaseKey struct {
	name, imdb                                     string
	size                                           int64
	category, series, season, episode, movie, tmdb int
}

func (s Source) releaseKey() releaseKey {
	return releaseKey{s.Filename, s.IMDB, s.Size, s.CategoryID(), s.SeriesID, s.Season, s.Episode, s.MovieID, s.TMDB}
}

// Group only within one search, after merging library title variants. Cached
// rows and previously issued download links keep their original identities.
func (a *App) hostResults(rows []Source) ([]Source, error) {
	a.rankHosts(rows)
	if !a.Config.HostFallbackEnabled {
		return rows[:min(len(rows), 100)], nil
	}
	groups := make(map[releaseKey]int)
	out := make([]Source, 0, min(len(rows), 100))
	for _, s := range rows {
		// Never splice volumes from different hosts, even for equal totals.
		if len(s.Parts) > 0 {
			if len(out) < 100 {
				out = append(out, s)
			}
			continue
		}
		key := s.releaseKey()
		if i, ok := groups[key]; ok {
			out[i].addMirror(s.primary(), a.Config.PreferredHosts)
		} else if len(out) < 100 {
			groups[key] = len(out)
			out = append(out, s)
		}
	}
	for i, s := range out {
		if len(s.Mirrors) > 0 {
			saved, err := a.Store.SaveSource(s)
			if err != nil {
				return nil, errSaveResults
			}
			out[i] = saved
		}
	}
	return out, nil
}

func (s Source) withMirror(i int) Source {
	primary := s.primary()
	s.URL, s.Host = s.Mirrors[i].URL, s.Mirrors[i].Host
	s.Mirrors = slices.Clone(s.Mirrors)
	s.Mirrors[i] = primary
	return s
}

// Keep the full mirror group for duplicate detection. Store the winning
// source and any known server ID together before accounting or polling.
func (q *Queue) pinHost(ctx context.Context, id string, src, next Source, copyID string) (Source, error) {
	if next.URL != src.URL {
		var err error
		next, err = q.store.SaveSource(next)
		if err != nil {
			return Source{}, err
		}
	}
	err := q.changePartial(ctx, id, func(j *Job) error {
		if j.SourceID != src.ID || j.PendingCopyID != "" || j.Server != nil {
			return errInterrupted
		}
		j.SourceID, j.EpisodeKey, j.PendingCopyID = next.ID, next.claimKey(), copyID
		j.MirrorLookup = nil
		return nil
	})
	return next, err
}

func (q *Queue) checkMirrors(ctx context.Context, src Source) (Source, FileQuote, error) {
	for i := range src.Mirrors {
		if err := ctx.Err(); err != nil {
			return Source{}, FileQuote{}, err
		}
		next := src.withMirror(i)
		quote, err := q.provider.Check(ctx, next)
		if errors.Is(err, errFileUnavailable) {
			continue
		}
		if err != nil {
			return Source{}, FileQuote{}, fail("TwojLimit could not check selected download")
		}
		return next, quote, nil
	}
	return Source{}, FileQuote{}, errHostsUnavailable
}
