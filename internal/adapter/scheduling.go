package adapter

import (
	"context"
	"log"
	"slices"
	"time"
)

// A job keeps its cancellation handle and disk reservation during preparation.
// Only its local slot changes hands. All slot transitions hold actionMu.
func (q *Queue) waitingLocked() int {
	waiting := 0
	for _, a := range q.active {
		if a.waiting {
			waiting++
		}
	}
	return waiting
}

func (q *Queue) localSlotsLocked() int {
	return q.workers - (len(q.active) - q.waitingLocked())
}

func (q *Queue) hasLocalSlot() bool {
	q.actionMu.Lock()
	defer q.actionMu.Unlock()
	return q.localSlotsLocked() > 0
}

func (q *Queue) parkServer(id string, file Source, server ServerTransfer) error {
	q.actionMu.Lock()
	defer q.actionMu.Unlock()
	a := q.active[id]
	if a == nil || a.waiting {
		return nil
	}
	// A restart with a lower limit or a manual resume may bring back
	// more submitted jobs than we can poll concurrently.
	if q.waitingLocked() >= q.workers {
		return &serverBusy{file: file, server: server}
	}
	a.waiting = true
	q.wakeReadyLocked()
	return nil
}

// Give finished copies the next free slot before workers can claim new jobs.
func (q *Queue) wakeReadyLocked() {
	if q.localSlotsLocked() == 0 {
		return
	}
	var next *activeDownload
	for _, a := range q.active {
		if a.ready != nil && (next == nil || a.readySeq < next.readySeq) {
			next = a
		}
	}
	if next != nil {
		next.waiting = false
		close(next.ready)
		next.ready = nil
	}
}

// A signed link may have expired if we had to wait for a local slot.
func (q *Queue) takeLocalSlot(ctx context.Context, id, fileID string) (refresh bool, err error) {
	q.actionMu.Lock()
	a := q.active[id]
	if a == nil || !a.waiting || q.localSlotsLocked() > 0 {
		if a != nil {
			a.waiting = false
			a.localCopy = fileID
		}
		q.actionMu.Unlock()
		return false, nil
	}
	ready := make(chan struct{})
	q.readySeq++
	a.readySeq = q.readySeq
	a.ready = ready
	q.actionMu.Unlock()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-ready:
		return true, nil
	}
}

type serverBusy struct {
	file   Source
	quote  *int64
	server ServerTransfer
}

func (*serverBusy) Error() string { return "waiting for server capacity" }

// Count persisted claims too, even before a restarted worker begins polling.
func (q *Queue) serverFullLocked(jobs []Job) bool {
	n := 0
	for _, j := range jobs {
		if j.Server != nil && !j.Archived && (j.Status == "Queued" || j.Status == "Downloading") {
			if a := q.active[j.ID]; a != nil && a.localCopy != "" && a.localCopy == j.Server.ID {
				continue
			}
			n++
		}
	}
	return n >= q.workers
}

func (q *Queue) prioritizeServerJobs(jobs []Job) {
	q.actionMu.Lock()
	if !q.serverFullLocked(jobs) {
		clear(q.blocked)
	} else if len(q.blocked) > 0 && q.waitingLocked() < q.workers {
		// Deferred submissions count their own persisted claim. After a
		// limit reduction they must be able to resume the next free poller.
		for _, j := range jobs {
			if j.Server != nil {
				delete(q.blocked, j.ID)
			}
		}
	}
	q.actionMu.Unlock()
	slices.SortStableFunc(jobs, func(a, b Job) int {
		first := a.Server != nil || a.PendingCopyID != ""
		second := b.Server != nil || b.PendingCopyID != ""
		if first == second {
			return 0
		}
		if first {
			return -1
		}
		return 1
	})
}

// Reuse the normal poll to notice an existing copy finishing at capacity.
// Do not repeatedly quote every blocked job on each queue tick.
func (q *Queue) noticeFinished(files []serverFile) {
	q.actionMu.Lock()
	defer q.actionMu.Unlock()
	for id, wait := range q.blocked {
		// A deferred purchase may still have pending copies on other hosts.
		// Check the whole group before accepting an ID on the selected host.
		if wait.server.Submitted.IsZero() && len(wait.file.Mirrors) > 0 {
			j, err := q.store.Job(id)
			if err != nil {
				continue
			}
			if j.MirrorLookup != nil {
				_, copyID, err := q.readyMirror(j, files, wait.file)
				if err != nil {
					q.failBlockedLocked(id, err, nil)
				} else if copyID != "" {
					delete(q.blocked, id)
				}
				continue
			}
		}
		f, err := matchServerFile(files, wait.file, wait.server.ID)
		if err != nil {
			// A later lookup could hide the conflict or switch to direct mode.
			q.failBlockedLocked(id, err, files)
			continue
		}
		if f == nil {
			if wait.server.missingTooLong(q.now()) {
				q.failBlockedLocked(id, errServerMissing, nil)
			}
			continue
		}
		if wait.server.ID == "" {
			// Keep the identity even if the listing changes before a worker
			// claims the job. The normal submission gate handles accounting.
			if err := q.store.Mutate(id, func(j *Job) error {
				if j.Status != "Queued" || j.Archived {
					return errInterrupted
				}
				if j.Server != nil {
					j.Server.ID = f.ID.String()
				} else {
					j.PendingCopyID, j.PendingCopyQuote = f.ID.String(), wait.quote
				}
				return nil
			}); err != nil {
				continue
			}
			wait.server.ID = f.ID.String()
			if wait.server.Submitted.IsZero() {
				wait.server.Submitted = q.now()
			}
		}
		if ready, err := f.ready(); err != nil {
			q.failBlockedLocked(id, err, nil)
		} else if ready {
			delete(q.blocked, id)
		}
	}
}

func (q *Queue) failBlockedLocked(id string, cause error, conflicts []serverFile) {
	message := safeDownloadError(cause)
	if err := q.store.Mutate(id, func(j *Job) error {
		if j.Status != "Queued" || j.Archived {
			return errInterrupted
		}
		if conflicts != nil {
			src, err := q.store.Source(j.SourceID)
			if err != nil {
				return err
			}
			cause = listingConflict(conflicts, src, j.Volume, cause)
		}
		j.holdCopyConflict(cause)
		j.Status, j.Error, j.Finished = "Failed", message, time.Now()
		return nil
	}); err != nil {
		log.Printf("job %s could not persist deferred failure", id)
		return
	}
	delete(q.blocked, id)
	q.releaseSpace(id)
	q.reportOutcome(id, "failed and stays paused until retried: "+message, message)
}

func (q *Queue) releaseSpace(id string) {
	q.spaceMu.Lock()
	delete(q.space, id)
	q.spaceMu.Unlock()
}

// Account for unfinished sets and submitted jobs before another worker
// can claim their remaining space. Preflight checks the actual files again.
func (q *Queue) restoreSpace() bool {
	q.actionMu.Lock()
	defer q.actionMu.Unlock()
	jobs, err := q.store.queueJobs()
	if err != nil {
		return false
	}
	q.spaceMu.Lock()
	defer q.spaceMu.Unlock()
	for _, j := range jobs {
		if j.Status != "Queued" || j.Archived || (j.Volume == 0 && j.Server == nil) {
			continue
		}
		if src, err := q.store.Source(j.SourceID); err == nil {
			remaining := j.queuedBytes() + src.joinedSize()
			q.space[j.ID] = &remaining
		}
	}
	return true
}
