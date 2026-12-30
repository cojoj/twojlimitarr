package adapter

import (
	"context"
	"io"
	"path/filepath"
	"time"
)

// A season becomes visible to Sonarr with a single directory rename.
func seasonStage(folder string) string {
	return filepath.Join(filepath.Dir(folder), "."+filepath.Base(folder)+".season")
}

// A restart can leave a renamed directory without a completion record.
// Check the mapping again before exposing that directory in SAB history.
func (q *Queue) checkCompletedSeason(ctx context.Context, j Job, s *Source, folder string) error {
	if err := q.verifySeason(*s, folder, j); err != nil {
		return err
	}
	if _, err := q.recheck(ctx, j.ID, s); err != nil {
		return fail(err.Error())
	}
	return ctx.Err()
}

// A restart can leave the current episode on either side of the .part
// rename. No later episode or unrelated file belongs in this directory.
func (q *Queue) verifySeason(s Source, folder string, j Job) error {
	info, err := q.root.Lstat(folder)
	if err != nil || !info.IsDir() {
		return fail("invalid season folder")
	}
	d, err := q.root.Open(folder)
	if err != nil {
		return err
	}
	defer d.Close()
	entries, err := d.ReadDir(len(s.Parts) + 1)
	if err != nil && err != io.EOF {
		return err
	}
	if len(entries) < j.Volume || len(entries) > j.Volume+1 {
		return fail("unexpected season folder contents")
	}
	for _, p := range s.Parts[:j.Volume] {
		path := filepath.Join(folder, p.Filename)
		info, err := q.root.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() != p.Size {
			return fail("invalid season episode")
		}
	}
	if len(entries) == j.Volume && !j.VolumeVerified {
		return nil
	}
	if j.Volume == len(s.Parts) {
		return fail("unexpected season folder contents")
	}
	p := s.Parts[j.Volume]
	path := filepath.Join(folder, p.Filename)
	if j.VolumeVerified {
		if info, err := q.root.Lstat(path); err == nil && info.Mode().IsRegular() && info.Size() == p.Size {
			return nil
		}
	}
	info, err = q.root.Lstat(path + ".part")
	if err != nil || !info.Mode().IsRegular() || info.Size() > p.Size || j.VolumeVerified && info.Size() != p.Size {
		return fail("unexpected season folder contents")
	}
	return nil
}

var errSeasonPrice = fail("season episode price changed; retry to refresh quotes")

func (j Job) needsPackApproval() bool {
	return j.PackRevision != 0 && (j.TitleReview || j.Status == "Failed")
}

func (s Source) priceChange() error {
	if s.Variant != nil {
		return fail("season price exceeds approval; check charges before removing and searching again")
	}
	return errSeasonPrice
}

// Only an ordinary pack can accept fresh ceilings on manual retry.
func (q *Queue) checkSeasonPrices(ctx context.Context, j Job, s *Source) error {
	if s.Variant != nil && !q.verifyMembers(ctx, *s, j.Volume) {
		return fail(errSeasonUnavailable.Error())
	}
	if err := q.checkParts(ctx, s, j.Volume); err != nil {
		return err
	}
	if len(j.SeasonCosts) != 0 {
		if len(j.SeasonCosts) != len(s.Parts) {
			return fail("invalid season price limits")
		}
		// Fresh quotes cover only the remaining files. Keep the approved
		// ceilings for earlier episodes visible in any later review.
		copy(s.seasonCosts[:j.Volume], j.SeasonCosts[:j.Volume])
		for i := j.Volume; i < len(s.Parts); i++ {
			if s.seasonCosts[i] > j.SeasonCosts[i] {
				return s.priceChange()
			}
		}
	}
	return q.changePartial(ctx, j.ID, func(current *Job) error {
		current.SeasonCosts = s.seasonCosts
		return nil
	})
}

// Called under the submission gate. Check the remaining set against current
// headroom, then let the usual per-file reservation record actual spending.
func (q *Queue) seasonBudget(ctx context.Context, id string, s Source, quote FileQuote, reuse bool) error {
	j, err := q.store.Job(id)
	if err != nil || j.SourceID != s.ID || len(s.seasonCosts) != len(s.Parts) || j.Volume < 0 || j.Volume >= len(s.Parts) {
		return errInterrupted
	}
	var cost int64
	if !reuse {
		if quote.Charge == nil || *quote.Charge < 0 || *quote.Charge > s.seasonCosts[j.Volume] {
			return s.priceChange()
		}
		cost = *quote.Charge
	}
	for _, n := range s.seasonCosts[j.Volume+1:] {
		cost += n
	}
	now := q.now()
	var used int64
	if q.dailyBytes > 0 {
		size := s.Size - j.VolumeOffset
		if size > q.dailyBytes {
			return fail("season exceeds the entire daily byte limit")
		}
		if err := q.store.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(used),0) FROM budget WHERE day=?", now.UTC().Format(time.DateOnly)).Scan(&used); err != nil {
			return fail("could not check season budget")
		}
		if used > q.dailyBytes-size {
			return fail("season exceeds today's remaining byte limit")
		}
	}
	if q.limits.Daily > 0 {
		local := now.In(warsaw)
		if cost > q.limits.Daily {
			return fail("season exceeds the entire daily transfer limit")
		}
		if err := q.store.db.QueryRowContext(ctx, "SELECT COALESCE(SUM(bytes),0) FROM transfer_attempts WHERE day=?", local.Format(time.DateOnly)).Scan(&used); err != nil {
			return fail("could not check season budget")
		}
		if used > q.limits.Daily-cost {
			return &budgetPause{until: nextMidnight(local).Unix(), message: seasonLimitMessage}
		}
	}
	if cost == 0 {
		return nil
	}
	if q.limits.Reserve > 0 {
		return q.checkBalance(ctx, cost)
	}
	balance, err := q.Webhooks.readBalance(ctx, q.provider)
	if err != nil || balance < cost {
		return fail("could not confirm enough transfer for remaining episodes")
	}
	return nil
}
