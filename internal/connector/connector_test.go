package connector

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type searchFunc func(context.Context, string) ([]Hit, error)

func (f searchFunc) Test(context.Context) error                          { return nil }
func (f searchFunc) Search(ctx context.Context, q string) ([]Hit, error) { return f(ctx, q) }
func TestAccountIsolation(t *testing.T) {
	r := new(Registry)
	slow, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	if err := r.Add("alpha", "Home", searchFunc(func(ctx context.Context, q string) ([]Hit, error) {
		if calls.Add(1) == 1 {
			close(slow)
		}
		select {
		case <-release:
			return []Hit{{Name: "alpha", Ref: "same-id"}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})); err != nil {
		t.Fatal(err)
	}
	if err := r.Add("beta", "Home", searchFunc(func(context.Context, string) ([]Hit, error) { return []Hit{{Name: "beta", Ref: "same-id"}}, nil })); err != nil {
		t.Fatal(err)
	}
	if err := r.Add("alpha", "Other", r.Get("beta").Client); err == nil {
		t.Fatal("duplicate account allowed")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			hits, err := r.Search(ctx, "alpha", "", "q")
			if err != nil || len(hits) != 1 || hits[0].Name != "alpha" {
				t.Error("wrong cached result", err)
				return
			}
			hits[0].Name = "mutated"
		})
	}
	<-slow
	hits, err := r.Search(ctx, "beta", "", "q")
	if err != nil || len(hits) != 1 || hits[0].Name != "beta" {
		t.Fatal("blocked by another account", err)
	}
	stopped, stop := context.WithCancel(ctx)
	stop()
	if _, err = r.Search(stopped, "alpha", "", "q"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	close(release)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatal("duplicated upstream search")
	}
	for i := range 58 {
		if _, err = r.Search(ctx, "beta", "", strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = r.Search(ctx, "alpha", "", "over-budget"); err != ErrLimited {
		t.Fatal("installation budget ignored")
	}
}

func TestRegistration(t *testing.T) {
	d := Definition{ID: "first", Label: "First", Fields: []string{"name", "password"}, Open: func(c Credentials) Client {
		return searchFunc(func(context.Context, string) ([]Hit, error) { return nil, nil })
	}}
	get := func(id, field string) (string, error) { return "value", nil }
	if _, err := Open([]Definition{d, d}, get); err == nil {
		t.Fatal("duplicate definition")
	}
	if _, err := Open([]Definition{d}, func(id, field string) (string, error) {
		if field == "password" {
			return "", nil
		}
		return "user", nil
	}); err == nil {
		t.Fatal("partial credentials accepted")
	}
	if Message(errors.New("https://example.test/secret")) != ErrUnavailable.Error() {
		t.Fatal("unsafe provider message")
	}
}

type testOnly struct{}

func (testOnly) Test(context.Context) error { return nil }

func TestRegistryCapabilitiesAndSessionBoundaries(t *testing.T) {
	r := new(Registry)
	if err := r.Add("limited", "Test only", testOnly{}); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := r.Test(ctx, "limited"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"unknown", "limited"} {
		if _, err := r.Search(ctx, id, "", "query"); err != ErrUnsupported {
			t.Fatal(id, err)
		}
	}
	calls := 0
	backing := []Hit{{Name: "first"}}
	err := r.Add("search", "Search", searchFunc(func(_ context.Context, q string) ([]Hit, error) {
		calls++
		if q == "expired" {
			return nil, ErrLogin
		}
		return backing, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	check := func(scope, name string) {
		t.Helper()
		hits, err := r.Search(ctx, "search", scope, "query")
		if err != nil || len(hits) != 1 || hits[0].Name != name {
			t.Fatal(scope, hits, err)
		}
		hits[0].Name = "caller copy"
	}
	check("", "first")
	if backing[0].Name != "first" {
		t.Fatal("caller mutated the provider's slice")
	}
	backing[0].Name = "second"
	check("movie:12", "second")
	check("", "first")
	if _, err := r.Search(ctx, "search", "", "expired"); err != ErrLogin {
		t.Fatal(err)
	}
	check("", "second")
	if calls != 4 {
		t.Fatal(calls)
	}
}

func TestBadDefinitionFailsBeforeOpening(t *testing.T) {
	for _, fields := range [][]string{{"password", "password"}, {"Username"}, {"_"}} {
		d := Definition{ID: "service", Label: "Service", Fields: fields, Open: func(Credentials) Client { t.Fatal("opened invalid definition"); return nil }}
		if _, err := Open([]Definition{d}, func(string, string) (string, error) { return "", nil }); err == nil {
			t.Fatal(fields)
		}
	}
}
