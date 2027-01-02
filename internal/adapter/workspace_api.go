package adapter

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"fetchbay/internal/connector"
)

const (
	accountsPath = "/api/v1/accounts"
	testsPath    = accountsPath + "/test"
	searchPath   = "/api/v1/search"
	previewPath  = "/api/v1/preview"
	queuePath    = "/api/v1/queue"
)

func workspacePath(path string) bool {
	switch path {
	case accountsPath, testsPath, searchPath, previewPath, queuePath:
		return true
	}
	return false
}

func (a *App) serveWorkspace(w http.ResponseWriter, r *http.Request) {
	const kind = "application/json"
	registry := a.Config.Accounts
	if registry == nil {
		approvalError(w, 503, "no configured accounts")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 35*time.Second)
	defer cancel()
	if r.Method == http.MethodGet {
		switch r.URL.Path {
		case accountsPath:
			var accounts []accountView
			for _, ac := range registry.Accounts() {
				accounts = append(accounts, a.accountView(ac))
			}
			send(w, 200, accounts, kind)
		case queuePath:
			jobs, err := a.jobs()
			if err != nil {
				approvalError(w, 503, "queue unavailable")
				return
			}
			send(w, 200, jobs, kind)
		default:
			approvalError(w, 405, "POST required")
		}
		return
	}
	decode := func(out any) bool {
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		d.DisallowUnknownFields()
		if d.Decode(out) != nil || d.Decode(new(any)) != io.EOF {
			approvalError(w, 400, "invalid request")
			return false
		}
		return true
	}
	switch r.URL.Path {
	case testsPath:
		var input struct {
			Account string `json:"account"`
		}
		if !decode(&input) {
			return
		}
		ac := registry.Get(input.Account)
		if ac == nil {
			approvalError(w, 400, "unknown account")
			return
		}
		err := registry.Test(ctx, ac.ID)
		v := a.accountView(ac)
		v.Status = connector.Message(err)
		send(w, 200, v, kind)
	case searchPath:
		var input struct {
			Query    string   `json:"query"`
			Accounts []string `json:"accounts"`
		}
		if !decode(&input) {
			return
		}
		rows, err := a.findAll(ctx, input.Query, input.Accounts)
		if err != nil {
			approvalError(w, 400, publicError(err))
			return
		}
		send(w, 200, rows, kind)
	case previewPath:
		var input struct {
			Account string `json:"account"`
			ID      string `json:"id"`
		}
		if !decode(&input) {
			return
		}
		p, err := a.previewOffer(ctx, input.Account, input.ID)
		if err != nil {
			approvalError(w, 409, publicError(err))
			return
		}
		send(w, 200, p, kind)
	case queuePath:
		var p preview
		if !decode(&p) {
			return
		}
		id, err := a.enqueue(ctx, p)
		if err != nil {
			approvalError(w, 409, publicError(err))
			return
		}
		send(w, 200, map[string]string{"job_id": id}, kind)
	default:
		approvalError(w, 405, "GET required")
	}
}
