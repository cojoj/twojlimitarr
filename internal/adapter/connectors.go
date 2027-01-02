package adapter

import (
	"context"
	"strings"

	"fetchbay/internal/connector"
	"fetchbay/internal/connectors/twojlimit"
	"fetchbay/internal/connectors/xt7"
)

const ownerID = "twojlimit-default"

var (
	errFileUnavailable = twojlimit.ErrFileUnavailable
	errServerRequired  = twojlimit.ErrServerRequired
)

type serverFile twojlimit.ServerFile

// Only the original account owns schema-12 jobs, server copies and ledger.
// Do not choose a replacement by position or by advertised capabilities.
func (c *Config) loadAccounts(keys map[string]bool) error {
	defs := []connector.Definition{
		twojlimit.Definition(twojlimit.Options{Version: Version}),
		xt7.Definition,
	}
	var err error
	c.Accounts, err = connector.Open(defs, func(id, field string) (string, error) {
		key := strings.ToUpper(strings.ReplaceAll(id+"_"+field, "-", "_"))
		if !secretSet(key) {
			return "", nil
		}
		value, e := secret(key)
		if field == "password" && e == nil {
			keys[value] = true
		}
		return value, e
	})
	return err
}

// Bind the queue to the same client that was registered for search.
// The bridge maps persisted sources and the existing server-copy protocol.
type transferAccount struct{ *twojlimit.Client }

func (c Config) Delivery(hooks *Webhooks) Provider {
	ac := deliveryAccount(c.Accounts)
	if ac == nil {
		return nil
	}
	client, ok := ac.Client.(*twojlimit.Client)
	if !ok {
		return nil
	}
	client.DetailedLogs = c.DetailedLogs
	client.Notify = hooks.authentication
	return transferAccount{client}
}

func (h *Webhooks) authentication(event, message string) {
	h.notify(webhookEvent{Event: event, Message: message})
}

func (p transferAccount) Check(ctx context.Context, s Source) (FileQuote, error) {
	return p.Preview(ctx, connector.Hit{Ref: s.URL, Name: s.Filename, Bytes: s.Size, Host: s.Host})
}

func (p transferAccount) startServer(ctx context.Context, hash string, reserve func() error) error {
	return p.StartServer(ctx, hash, reserve)
}

func (p transferAccount) serverFiles(ctx context.Context) ([]serverFile, error) {
	rows, err := p.ServerFiles(ctx)
	if err != nil {
		return nil, err
	}
	files := make([]serverFile, len(rows))
	for i, r := range rows {
		files[i] = serverFile(r)
	}
	return files, nil
}

func deliveryAccount(r *connector.Registry) *connector.Account {
	if r == nil {
		return nil
	}
	return r.Get(ownerID)
}

// Only TwójLimit supplies the server-copy protocol.
func (f serverFile) validateURL() error { return downloadHosts(twojlimit.Hosts()).validate(f.URL) }
