package adapter

import (
	"context"
	"crypto/hmac"
	"strconv"
	"time"
)

// The signed preview covers a single stored source and spend ceiling.
// No provider token or direct link leaves the server.
type preview struct {
	Account   string `json:"account"`
	ID        string `json:"id"`
	Cost      int64  `json:"max_transfer_bytes"`
	Expires   int64  `json:"expires"`
	Signature string `json:"signature"`
}

func (a *App) signPreview(p preview) string {
	return a.signature("preview:"+p.Account+":"+strconv.FormatInt(p.Cost, 10), p.ID, p.Expires)
}

func (a *App) canQueue(id string) bool {
	owner := deliveryAccount(a.Config.Accounts)
	return owner != nil && owner.ID == id && a.supportsDelivery(owner) && a.Queue.enabled
}

// Use one eligibility rule at discovery, preview and submission, including
// stored IDs that originated in a different interface.
func (q *Queue) manualFile(s Source) bool {
	if len(s.Parts) > 0 || s.SeasonPack || len(s.Mirrors) > 0 || s.reviewKind() != "" || !safeName(s.Filename) || !validSourceURL(s.URL) {
		return false
	}
	archive, media := archiveMatch(s.Filename)
	return archive == nil && media == nil && s.Size > 0 && s.Size <= maxExtractedBytes && (q.maxFileBytes == 0 || s.Size <= q.maxFileBytes)
}

func (a *App) previewOffer(ctx context.Context, account, id string) (preview, error) {
	if !a.canQueue(account) {
		return preview{}, ErrDisabled
	}
	s, err := a.Store.Source(id)
	if err != nil || !a.Queue.manualFile(s) {
		return preview{}, errUnknownRelease
	}
	quote, err := a.Queue.provider.Check(ctx, s)
	if err != nil || quote.Hash == "" || quote.Charge == nil || *quote.Charge < 0 {
		return preview{}, clientError("Cost unavailable")
	}
	if quote.Server && !a.Queue.serverDownloads {
		return preview{}, clientError("server downloads disabled")
	}
	if _, err = a.Queue.transferCost(quote); err != nil {
		return preview{}, clientError("Cost unavailable")
	}
	p := preview{Account: account, ID: id, Cost: *quote.Charge, Expires: time.Now().Add(2 * time.Minute).Unix()}
	p.Signature = a.signPreview(p)
	return p, nil
}

func (a *App) enqueue(ctx context.Context, p preview) (string, error) {
	if !a.canQueue(p.Account) || !sourceIDPattern.MatchString(p.ID) || p.Cost < 0 || p.Expires <= time.Now().Unix() || !hmac.Equal([]byte(p.Signature), []byte(a.signPreview(p))) {
		return "", clientError("preview missing or expired")
	}
	return a.Queue.add(ctx, p.ID, false, "", &p.Cost)
}

type jobView struct {
	ID         string `json:"id"`
	Account    string `json:"account"`
	Name       string `json:"name"`
	Size       int64  `json:"bytes"`
	Downloaded int64  `json:"downloaded"`
	Status     string `json:"status"`
	Review     bool   `json:"review"`
}

func (a *App) jobs() ([]jobView, error) {
	rows, err := a.Store.Jobs()
	if err != nil {
		return nil, err
	}
	jobs := []jobView{}
	for _, j := range rows {
		if j.Archived {
			continue
		}
		status := j.Status
		if !a.Queue.enabled && (status == "Queued" || status == "Downloading") {
			status = "Paused"
		}
		jobs = append(jobs, jobView{j.ID, ownerID, j.Name, j.Size, j.Downloaded, status, j.needsApproval()})
	}
	return jobs, nil
}
