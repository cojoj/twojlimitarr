package connector

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sync"
	"time"
)

type Account struct {
	ID, Label string
	Client    Client `json:"-"`
	gate      chan struct{}
	statusMu  sync.RWMutex
	status    string
	checked   time.Time
	cache     map[searchKey]entry
	until     time.Time
	calls     int
}

type searchKey struct{ scope, query string }

type entry struct {
	hits  []Hit
	until time.Time
}

type Registry struct {
	accounts []*Account
	mu       sync.Mutex
	until    time.Time
	used     int
}

var validID = regexp.MustCompile("^[a-z][a-z0-9-]{0,62}$")

// Credentials are resolved only for the definition's declared fields.
// Rebuilding the registry replaces all clients, sessions and caches.
func Open(defs []Definition, resolve func(string, string) (string, error)) (*Registry, error) {
	r := new(Registry)
	seen := map[string]bool{}
	for _, d := range defs {
		if !validID.MatchString(d.ID) || !validID.MatchString(d.ID+"-default") || seen[d.ID] || d.Open == nil || d.Label == "" {
			return nil, fmt.Errorf("invalid or duplicate connector %q", d.ID)
		}
		seen[d.ID] = true
		c := Credentials{}
		for i, field := range d.Fields {
			if !validID.MatchString(field) || slices.Contains(d.Fields[:i], field) || resolve == nil {
				return nil, fmt.Errorf("invalid credential definition for %s", d.ID)
			}
			value, err := resolve(d.ID, field)
			if err != nil {
				return nil, err
			}
			if value != "" {
				c[field] = value
			}
		}
		if len(c) == 0 && len(d.Fields) > 0 {
			continue
		}
		if len(c) != len(d.Fields) {
			return nil, fmt.Errorf("incomplete credentials for %s", d.ID)
		}
		if err := r.Add(d.ID+"-default", d.Label, d.Open(c)); err != nil {
			return nil, err
		}
	}
	if len(r.accounts) == 0 {
		return nil, errors.New("configure at least one connector account")
	}
	return r, nil
}

// Add is for startup only.
func (r *Registry) Add(id, label string, c Client) error {
	if !validID.MatchString(id) || r.Get(id) != nil || c == nil || label == "" {
		return fmt.Errorf("invalid or duplicate account %q", id)
	}
	r.accounts = append(r.accounts, &Account{
		ID: id, Label: label, Client: c,
		gate: make(chan struct{}, 1), status: "untested", cache: make(map[searchKey]entry),
	})
	return nil
}

func (r *Registry) Accounts() []*Account { return slices.Clone(r.accounts) }
func (r *Registry) Get(id string) *Account {
	for _, a := range r.accounts {
		if a.ID == id {
			return a
		}
	}
	return nil
}

func (a *Account) Status() (string, time.Time) {
	a.statusMu.RLock()
	defer a.statusMu.RUnlock()
	return a.status, a.checked
}

func (a *Account) record(err error) {
	a.statusMu.Lock()
	defer a.statusMu.Unlock()
	a.status, a.checked = Message(err), time.Now().UTC()
}

func (r *Registry) allow(a *Account, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !now.Before(r.until) {
		r.used, r.until = 0, now.Add(time.Minute)
	}
	if !now.Before(a.until) {
		a.calls, a.until = 0, now.Add(time.Minute)
	}
	if r.used >= 60 || a.calls >= 60 {
		return false
	}
	a.calls++
	r.used++
	return true
}

func (a *Account) enter(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case a.gate <- struct{}{}:
		return nil
	}
}

func (r *Registry) Test(ctx context.Context, id string) error {
	a := r.Get(id)
	if a == nil {
		return ErrUnsupported
	}
	if err := a.enter(ctx); err != nil {
		return err
	}
	defer func() { <-a.gate }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !r.allow(a, time.Now()) {
		return ErrLimited
	}
	clear(a.cache)
	err := a.Client.Test(ctx)
	a.record(err)
	return err
}

// Serialize only this account. Concurrent identical requests reuse the
// completed result. Never cache library matches or provider failures.
// Scope distinguishes library identities and metadata revisions. The
// empty scope is shared by ordinary filename and browser searches.
func (r *Registry) Search(ctx context.Context, id, scope, query string) ([]Hit, error) {
	a := r.Get(id)
	if a == nil {
		return nil, ErrUnsupported
	}
	key := searchKey{scope, query}
	s, ok := a.Client.(Searcher)
	if !ok {
		return nil, ErrUnsupported
	}
	if err := a.enter(ctx); err != nil {
		return nil, err
	}
	defer func() { <-a.gate }()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := time.Now()
	if e, ok := a.cache[key]; ok && now.Before(e.until) {
		return slices.Clone(e.hits), nil
	}
	if !r.allow(a, now) {
		return nil, ErrLimited
	}
	hits, err := s.Search(ctx, query)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	a.record(err)
	if err != nil {
		if errors.Is(err, ErrLogin) || errors.Is(err, ErrChallenge) {
			clear(a.cache)
		}
		return nil, err
	}
	hits = hits[:min(100, len(hits))]
	if len(a.cache) >= 128 {
		clear(a.cache)
	}
	a.cache[key] = entry{slices.Clone(hits), now.Add(time.Minute)}
	return slices.Clone(hits), nil
}
