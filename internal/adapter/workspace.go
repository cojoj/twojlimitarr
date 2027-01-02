package adapter

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"fetchbay/internal/connector"
)

type accountView struct {
	ID       string     `json:"id"`
	Label    string     `json:"label"`
	Status   string     `json:"status"`
	Checked  *time.Time `json:"checked_at,omitempty"`
	Search   bool       `json:"search"`
	Balance  bool       `json:"balance"`
	Delivery bool       `json:"delivery"`
	Enabled  bool       `json:"downloads_enabled"`
}

func (a *App) supportsDelivery(ac *connector.Account) bool {
	_, ok := ac.Client.(connector.Downloader)
	return ok && ac == deliveryAccount(a.Config.Accounts) && a.Queue.provider != nil
}

func (a *App) accountView(ac *connector.Account) accountView {
	_, search := ac.Client.(connector.Searcher)
	_, balance := ac.Client.(connector.BalanceReader)
	delivery := a.supportsDelivery(ac)
	status, t := ac.Status()
	v := accountView{
		ID: ac.ID, Label: ac.Label, Status: status,
		Search: search, Balance: balance && ac == deliveryAccount(a.Config.Accounts),
		Delivery: delivery, Enabled: delivery && a.Queue.enabled,
	}
	if !t.IsZero() {
		v.Checked = &t
	}
	return v
}

type offer struct {
	Name        string `json:"name"`
	Host        string `json:"host"`
	Size        int64  `json:"bytes"`
	Approximate bool   `json:"approximate"`
	ID          string `json:"id,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

type batch struct {
	Account accountView `json:"account"`
	Offers  []offer     `json:"offers"`
	Error   string      `json:"error,omitempty"`
}

// Some services return neighboring episodes and similarly named shows.
// Keep those suggestions out of both the workspace and saved sources.
var workspaceEpisode = regexp.MustCompile(`(?i)^(.*?)[ ._-]+(?:s(\d{1,3}))?e(\d{1,4})(?:[ ._-]|$)`)

func filenameMatcher(query string) func(string) bool {
	normalized := normalizeEpisodeTokens(query)
	want := workspaceEpisode.FindStringSubmatch(normalized)
	if want != nil {
		query = normalized[len(want[0]):]
	}
	terms := strings.Fields(query)
	for i, term := range terms {
		terms[i] = normalize(term)
	}
	return func(name string) bool {
		if want != nil && !matchesEpisode(want, name) {
			return false
		}
		folded := normalize(name)
		for _, term := range terms {
			if !strings.Contains(folded, term) {
				return false
			}
		}
		return true
	}
}

func matchesEpisode(want []string, name string) bool {
	got := workspaceEpisode.FindStringSubmatch(normalizeEpisodeTokens(name))
	if got == nil || normalize(want[1]) != normalize(got[1]) {
		return false
	}
	equal := func(a, b string) bool { return strings.TrimLeft(a, "0") == strings.TrimLeft(b, "0") }
	if want[2] != "" && (got[2] == "" || !equal(want[2], got[2])) {
		return false
	}
	return equal(want[3], got[3])
}

func (a *App) findOffers(ctx context.Context, ac *connector.Account, q string) batch {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	hits, err := a.Config.Accounts.Search(ctx, ac.ID, "", q)
	result := batch{Account: a.accountView(ac), Offers: []offer{}}
	if err != nil {
		result.Error = connector.Message(err)
		return result
	}
	matches := filenameMatcher(q)
	delivery := a.supportsDelivery(ac)
	for _, h := range hits {
		if h.Name == "" || len(h.Name) > 1024 || len(h.Host) > 128 || strings.Contains(h.Host, "://") || strings.Contains(h.Name, "://") || !matches(h.Name) {
			continue
		}
		o := offer{Name: h.Name, Size: h.Bytes, Approximate: h.Approximate, Host: h.Host}
		switch {
		case !delivery || h.Ref == "" || h.Approximate:
			o.Reason = "Search only"
		case !a.Queue.enabled:
			o.Reason = "Downloads disabled"
		default:
			src := Source{Filename: h.Name, Size: h.Bytes, URL: h.Ref, Host: h.Host, Category: classify(h.Name)}
			if !a.Queue.manualFile(src) {
				o.Reason = "Not eligible for single-file download"
			} else {
				saved, e := a.Store.SaveSource(src)
				if e != nil {
					result.Error = "Cannot save results"
					return result
				}
				o.ID = saved.ID
			}
		}
		result.Offers = append(result.Offers, o)
	}
	return result
}

func (a *App) findAll(ctx context.Context, q string, filter []string) ([]batch, error) {
	q = strings.TrimSpace(q)
	if len(q) > 500 || normalize(q) == "" || strings.ContainsAny(q, "\x00\r\n") {
		return nil, errInvalidQuery
	}
	reg := a.Config.Accounts
	for _, id := range filter {
		if reg.Get(id) == nil {
			return nil, clientError("unknown account")
		}
	}
	accounts := slices.DeleteFunc(reg.Accounts(), func(ac *connector.Account) bool {
		_, ok := ac.Client.(connector.Searcher)
		return !ok || len(filter) > 0 && !slices.Contains(filter, ac.ID)
	})
	results := make([]batch, len(accounts))
	var wg sync.WaitGroup
	for i, ac := range accounts {
		wg.Go(func() { results[i] = a.findOffers(ctx, ac, q) })
	}
	wg.Wait()
	return results, nil
}
