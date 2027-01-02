// Package connector defines account-local provider capabilities. Only the
// application decides whether an account may own durable work.
package connector

import (
	"context"
	"errors"
)

type Definition struct {
	ID, Label string
	Fields    []string
	Open      func(Credentials) Client
}

type Credentials map[string]string
type Client interface{ Test(context.Context) error }
type Hit struct {
	Name, Host  string
	Bytes       int64
	Approximate bool
	Ref         string `json:"-"`
}

type Searcher interface {
	Search(context.Context, string) ([]Hit, error)
}

type BalanceReader interface {
	Balance(context.Context) (int64, error)
}

type Quote struct {
	Hash   string `json:"-"`
	Charge *int64
	Server bool
}

type Quoter interface {
	Preview(context.Context, Hit) (Quote, error)
}

type Downloader interface {
	Quoter
	// Call reserve exactly once immediately before a chargeable request.
	Download(context.Context, string, func() error) (string, error)
	AllowedHosts() []string
}

var (
	ErrLogin       = errors.New("sign-in required")
	ErrChallenge   = errors.New("interactive verification required")
	ErrLimited     = errors.New("rate limited")
	ErrPage        = errors.New("unexpected provider response")
	ErrUnavailable = errors.New("provider unavailable")
	ErrUnsupported = errors.New("operation unavailable")
)

// Never pass raw upstream errors (which may include URLs) to callers.
func Message(err error) string {
	if err == nil {
		return "ready"
	}
	for _, e := range []error{ErrLogin, ErrChallenge, ErrLimited, ErrPage, ErrUnsupported} {
		if errors.Is(err, e) {
			return e.Error()
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timed out"
	}
	return ErrUnavailable.Error()
}
