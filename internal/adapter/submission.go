package adapter

import (
	"context"
	"errors"
)

func (q *Queue) resolve(ctx context.Context, id string, src *Source, fresh bool) (string, error) {
	// Serialize the balance check through submission, never the server
	// polling or the local transfer. A cancelled waiter must not spend.
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case q.submitting <- struct{}{}:
	}
	raw, server, err := q.submit(ctx, id, src, fresh)
	<-q.submitting
	if err != nil || server == nil {
		return raw, err
	}
	return q.waitForServer(ctx, id, src, server)
}

// Host selection and copy lookup must finish before a new purchase can
// reserve a budget. A populated server ID means reuse, never a new POST.
type transferPlan struct {
	file    Source
	quote   FileQuote
	staging serverProvider
	server  *ServerTransfer
}

func (q *Queue) planTransfer(ctx context.Context, j Job, src *Source, fresh bool) (transferPlan, error) {
	if err := q.mirrorSettings(j); err != nil {
		return transferPlan{}, err
	}
	file, err := j.currentVolume(*src)
	if err != nil {
		return transferPlan{}, err
	}
	file = j.quotedSource(file)
	var quote FileQuote
	if j.PendingCopyID != "" {
		if !q.serverDownloads {
			return transferPlan{}, fail("server download requires SERVER_DOWNLOADS_ENABLED")
		}
		quote = FileQuote{Server: true, Charge: j.PendingCopyQuote}
	} else {
		quote, err = q.provider.Check(ctx, file)
		if err == nil {
			if err := q.observePrice(j.ID, *src, j.Volume, j.Volume, quotedCost(quote.Charge)); err != nil {
				return transferPlan{}, err
			}
		}
	}
	offline := errors.Is(err, errFileUnavailable)
	var staging serverProvider
	var server *ServerTransfer
	switch {
	case j.MirrorLookup != nil:
		if err != nil && !offline {
			// A failed initial quote keeps the original host on manual retry.
			// Never discard an outstanding listing check from a prior attempt.
			if fresh && j.ReviewKind == "" {
				if _, pinErr := q.pinHost(ctx, j.ID, *src, *src, "", nil); pinErr != nil {
					return transferPlan{}, pinErr
				}
			}
			return transferPlan{}, fail("TwojLimit could not check selected download")
		}
		quote, staging, server, err = q.selectMirror(ctx, j, src, file, quote, offline)
		if err != nil {
			return transferPlan{}, err
		}
		file = *src
	case fresh && offline && len(src.Mirrors) == 0 && q.failureRecovery:
		return transferPlan{}, errHostsUnavailable
	case fresh && offline && j.QuotedHost == 0 && q.hostFallback && len(src.Mirrors) > 0 && len(src.Parts) == 0:
		file, quote, err = q.checkMirrors(ctx, *src, j.ID)
		if err != nil {
			return transferPlan{}, err
		}
	case err != nil:
		return transferPlan{}, fail("TwojLimit could not check selected download")
	}
	if len(src.Parts) == 0 && file.URL != src.URL {
		file, err = q.pinHost(ctx, j.ID, *src, file, "", nil)
		if err != nil {
			return transferPlan{}, err
		}
		*src = file
	}
	if len(src.Parts) > 0 && quote.Server && !q.serverDownloads {
		return transferPlan{}, fail("archive volume requires server downloads")
	}
	if server == nil && quote.Server && q.serverDownloads {
		var files []serverFile
		staging, files, err = q.listServerFiles(ctx)
		if err != nil {
			return transferPlan{}, err
		}
		server, err = serverTransferFor(files, file, j.PendingCopyID)
		if err != nil {
			if j.PendingCopyID == "" {
				return transferPlan{}, listingConflict(files, *src, j.Volume, err)
			}
			return transferPlan{}, err
		}
		if bound, held := j.ReviewCopies[j.Volume]; held && server.ID != bound {
			return transferPlan{}, errServerMissing
		}
		if server.ID != "" && j.PendingCopyID == "" {
			// Save copy evidence even when a pause or deletion cancelled the worker.
			if err := q.store.Mutate(j.ID, func(current *Job) error {
				if current.SourceID != j.SourceID || current.Volume != j.Volume ||
					current.Server != nil || current.PendingCopyID != "" {
					return errInterrupted
				}
				current.PendingCopyID, current.PendingCopyQuote = server.ID, quote.Charge
				return nil
			}); err != nil {
				return transferPlan{}, err
			}
		}
	}
	return transferPlan{file: file, quote: quote, staging: staging, server: server}, nil
}

func (q *Queue) submit(ctx context.Context, id string, src *Source, fresh bool) (string, *ServerTransfer, error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	j, err := q.store.Job(id)
	if err != nil {
		return "", nil, err
	}
	plan, err := q.planTransfer(ctx, j, src, fresh)
	if err != nil {
		return "", nil, err
	}
	file, quote, server := plan.file, plan.quote, plan.server
	reuse := server != nil && server.ID != ""
	cost := quotedCost(quote.Charge)
	if reuse {
		cost = 0
	}
	if len(src.Parts) == 0 {
		if err := q.checkPrices(ctx, id, 0, []int64{cost}); err != nil {
			return "", nil, err
		}
	} else {
		if len(src.transferCosts) != len(src.Parts) {
			return "", nil, errReview
		}
		src.transferCosts[j.Volume] = cost
		if err := q.checkPrices(ctx, id, j.Volume, src.transferCosts); err != nil {
			return "", nil, err
		}
	}
	if src.SeasonPack {
		if err := q.seasonBudget(ctx, id, *src, quote, reuse); err != nil {
			return "", nil, err
		}
	}
	if reuse {
		return q.reuseCopy(ctx, id, src, plan)
	}
	// A capacity wait automatically retries. Reject unsafe quotes first.
	charge, err := q.transferCost(quote)
	if err != nil {
		return "", nil, err
	}
	if !src.SeasonPack && q.limits.Reserve > 0 && charge > 0 {
		if err := q.checkBalance(ctx, charge); err != nil {
			return "", nil, err
		}
	}
	if server != nil {
		// The submission gate covers this check through the durable reservation.
		jobs, err := q.store.queueJobs()
		if err != nil {
			return "", nil, fail("could not check server capacity")
		}
		q.actionMu.Lock()
		full := q.serverFullLocked(jobs)
		q.actionMu.Unlock()
		if full {
			return "", nil, &serverBusy{file: file, quote: quote.Charge}
		}
	}
	return q.purchase(ctx, id, src, plan, charge)
}

func (q *Queue) purchase(ctx context.Context, id string, src *Source, plan transferPlan, charge int64) (string, *ServerTransfer, error) {
	quote, server := plan.quote, plan.server
	var attempt *reservation
	var reservationErr error
	reserve := func() error {
		index, e := q.recheck(ctx, id, src)
		if e != nil {
			reservationErr = fail(e.Error())
			return reservationErr
		}
		// Waiting for the submission slot, login or library may take minutes.
		if reservationErr = q.checkSpace(); reservationErr != nil {
			return reservationErr
		}
		attempt, reservationErr = q.reserveDownload(ctx, id, plan.file.Size, charge, server, quote.Charge, index)
		return reservationErr
	}
	var raw string
	var err error
	if plan.staging != nil {
		err = plan.staging.startServer(ctx, quote.Hash, reserve)
	} else {
		raw, err = q.provider.Download(ctx, quote.Hash, reserve)
	}
	if reservationErr != nil {
		return "", nil, reservationErr
	}
	submitted := attempt != nil
	if submitted {
		q.Webhooks.refreshBalance()
	}
	if err != nil {
		if errors.Is(err, errServerRequired) && !q.serverDownloads {
			return "", nil, fail("TwojLimit requires a server download; enable SERVER_DOWNLOADS_ENABLED")
		}
		if submitted {
			return "", nil, fail("transfer charge uncertain; check TwojLimit before retrying")
		}
		return "", nil, fail("TwojLimit could not resolve selected download")
	}
	if attempt != nil && attempt.accept(q.store, id) != nil {
		return "", nil, fail("could not record download acceptance; check TwojLimit before retrying")
	}
	return raw, server, nil
}

// A stored copy needs no new charge, but still counts against a local byte cap.
func (q *Queue) reuseCopy(ctx context.Context, id string, src *Source, plan transferPlan) (string, *ServerTransfer, error) {
	var index tvIndex
	if src.SeriesID > 0 || src.genericEpisode() {
		var err error
		index, err = q.recheck(ctx, id, src)
		if err != nil {
			return "", nil, fail(err.Error())
		}
	}
	if _, err := q.reserveDownload(ctx, id, plan.file.Size, 0, plan.server, plan.quote.Charge, index); err != nil {
		return "", nil, err
	}
	return "", plan.server, nil
}
