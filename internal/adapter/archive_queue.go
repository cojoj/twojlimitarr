package adapter

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
)

// Numbered raw media requires a second, equally sized file for publication.
func (s Source) joinedSize() int64 {
	if !s.SeasonPack && len(s.Parts) > 0 && (videoFile(s.Filename) || audioFile(s.Filename)) {
		return s.Size
	}
	return 0
}

func (s Source) checkArchive(enabled bool) error {
	if len(s.Parts) == 0 {
		if enabled {
			if archive, media := archiveMatch(s.Filename); archive != nil || media != nil {
				return clientError("archive settings changed; search again")
			}
		}
		return nil
	}
	if s.SeasonPack {
		return nil
	}
	if !enabled {
		return clientError("archive extraction is disabled")
	}
	if s.joinedSize() > maxExtractedBytes {
		return errFileLimit
	}
	return nil
}

func (q *Queue) currentVolume(id string, s Source) (Source, error) {
	if len(s.Parts) == 0 {
		return s, nil
	}
	j, err := q.store.Job(id)
	if err != nil {
		return Source{}, errInterrupted
	}
	return j.currentVolume(s)
}

func (j Job) currentVolume(s Source) (Source, error) {
	if len(s.Parts) == 0 {
		return s, nil
	}
	if j.SourceID != s.ID || j.Volume < 0 || j.Volume >= len(s.Parts) {
		return Source{}, errInterrupted
	}
	return s.volume(j.Volume), nil
}

func (q *Queue) processParts(ctx context.Context, j Job, s Source, folder string, meter *transferMeter) error {
	if len(s.Parts) > maxVolumes || j.Volume < 0 || j.Volume > len(s.Parts) || j.Size != s.Size || q.maxFileBytes > 0 && s.Size > q.maxFileBytes {
		return fail("invalid archive or download exceeds file limit")
	}
	stage := filepath.Join(folder, ".archive")
	if s.SeasonPack {
		stage = seasonStage(folder)
		if _, err := q.root.Lstat(folder); err == nil {
			if j.Volume != len(s.Parts) {
				return fail("season folder already exists")
			}
			if j.ReviewKind == "" {
				return q.verifySeason(s, folder, j)
			}
			return q.checkCompletedSeason(ctx, j, &s, folder)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if j.Extracted != "" {
		if !safeName(j.Extracted) {
			return fail("invalid extracted filename")
		}
		if info, err := q.root.Lstat(filepath.Join(folder, j.Extracted)); err == nil {
			if !info.Mode().IsRegular() || info.Size() != j.ExtractedSize {
				return fail("unexpected extracted file")
			}
			return q.root.RemoveAll(stage)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if e := q.root.Mkdir(stage, 0700); e != nil && !errors.Is(e, os.ErrExist) {
		return e
	}
	info, e := q.root.Lstat(stage)
	if e != nil || !info.IsDir() {
		return fail("invalid archive staging directory")
	}
	paths := make([]string, len(s.Parts))
	var offset int64
	for i, p := range s.Parts {
		paths[i] = filepath.Join(stage, fmt.Sprintf("volume-%02d", i))
		if s.SeasonPack {
			paths[i] = filepath.Join(stage, p.Filename)
		}
		if i < j.Volume {
			offset += p.Size
		}
	}
	if offset != j.VolumeOffset {
		return fail("invalid archive progress")
	}
	if s.SeasonPack {
		if err := q.verifySeason(s, stage, j); err != nil {
			return err
		}
	}
	for i, path := range paths {
		if err := q.stageVolume(ctx, j, &s, i, path, meter); err != nil {
			return err
		}
		// A failed probe leaves the synced file and VolumeVerified intact.
		// Retry can probe it again without paying for a second copy.
		if s.SeasonPack {
			if err := q.validateFile(ctx, s.volume(i), filepath.Join(q.directory, path)); err != nil {
				return err
			}
		}
		if i < j.Volume {
			continue
		}
		// Persist the next volume and clear the previous charge and validator
		// together. A crash after rename can finish this step without a new POST.
		if err := q.changePartial(ctx, j.ID, func(current *Job) error {
			current.Volume = i + 1
			current.VolumeVerified = false
			current.VolumeOffset += s.Parts[i].Size
			current.Downloaded = current.VolumeOffset
			current.Validator, current.Server, current.AttemptID = "", nil, 0
			current.PriorAttemptID = 0
			current.PendingCopyID, current.PendingCopyQuote = "", nil
			j = *current
			return nil
		}); err != nil {
			return err
		}
	}
	if s.SeasonPack {
		if err := q.checkCompletedSeason(ctx, j, &s, stage); err != nil {
			return err
		}
		return q.root.Rename(stage, folder)
	}
	if _, err := q.recheck(ctx, j.ID, &s); err != nil {
		return fail(err.Error())
	}
	return q.publishArchive(ctx, j.ID, s, folder, stage, paths)
}

func (q *Queue) stageVolume(ctx context.Context, j Job, s *Source, i int, path string, meter *transferMeter) error {
	size := s.Parts[i].Size
	info, err := q.root.Lstat(path)
	if err == nil {
		if i > j.Volume || i == j.Volume && !j.VolumeVerified {
			return fail("unexpected unverified download part")
		}
		if !info.Mode().IsRegular() || info.Size() != size {
			return fail("unexpected archive volume")
		}
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) || i != j.Volume {
		return fail("missing completed archive volume")
	}
	if s.transferCosts == nil && j.Server == nil && !j.VolumeVerified {
		if err := q.checkPartPrices(ctx, j, s); err != nil {
			return err
		}
	}

	partial := path + ".part"
	info, err = q.root.Lstat(partial)
	if err == nil {
		if !info.Mode().IsRegular() || info.Size() > size {
			return fail("invalid partial archive volume")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if j.VolumeVerified {
		if info == nil || info.Size() != size {
			return fail("missing or incomplete verified archive volume")
		}
		return q.root.Rename(partial, path)
	}

	if err = q.download(ctx, j, s, partial, false, meter); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return q.root.Rename(partial, path)
}

func (q *Queue) checkPartPrices(ctx context.Context, j Job, s *Source) error {
	if s.Variant != nil && !q.verifyMembers(ctx, *s, j.Volume) {
		return fail(errSeasonUnavailable.Error())
	}
	requireQuote := s.SeasonPack || j.ReviewKind != "" || q.reviewAbove > 0
	if err := q.checkParts(ctx, s, j.firstUnpaid(), j.ReviewCopies, requireQuote, j.ID); err != nil {
		return err
	}
	if j.PendingCopyID != "" {
		s.transferCosts[j.Volume] = 0
	}
	return q.checkPrices(ctx, j.ID, j.Volume, s.transferCosts)
}

// Recheck each file before submission and never persist a provider hash.
func (q *Queue) checkParts(ctx context.Context, s *Source, start int, copies reviewCopies, requireQuote bool, workerID string) error {
	var total int64
	s.transferCosts = unknownPrices(len(s.Parts))
	var server serverProvider
	var files []serverFile
	for i := start; i < len(s.Parts); i++ {
		file := s.volume(i)
		quote, err := q.provider.Check(ctx, file)
		if err == nil {
			s.transferCosts[i] = quotedCost(quote.Charge)
			if err := q.observePrice(workerID, *s, start, i, s.transferCosts[i]); err != nil {
				return err
			}
		}
		if err != nil || quote.Server && !q.serverDownloads {
			if s.SeasonPack {
				return fail("season episode unavailable or requires server downloads")
			}
			return fail("archive volume unavailable or requires server downloads")
		}
		cost := s.transferCosts[i]
		if quote.Server {
			// Share one snapshot for preflight. Submission always rechecks.
			if server == nil {
				server, files, err = q.listServerFiles(ctx)
				if err != nil {
					return err
				}
			}
			reuse, err := copies.check(files, *s, i)
			if err != nil {
				return err
			}
			if reuse {
				s.transferCosts[i] = 0
				if err := q.observePrice(workerID, *s, start, i, 0); err != nil {
					return err
				}
				continue
			}
		} else if _, held := copies[i]; held {
			return errReview
		}
		if !s.SeasonPack && workerID != "" {
			if _, err := q.transferCost(quote); err != nil {
				return err
			}
		}
		if requireQuote {
			if quote.Hash == "" || cost < 0 || cost > math.MaxInt64-total {
				return fail("invalid transfer quote for download part")
			}
			total += cost
		}
	}
	return nil
}

func (q *Queue) publishArchive(ctx context.Context, id string, s Source, folder, stage string, paths []string) error {
	temp := filepath.Join(stage, "extracted")
	if err := q.root.Remove(temp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	defer q.root.Remove(temp)
	ext, size, err := q.extract(ctx, id, s, paths, temp)
	if err != nil {
		return err
	}
	if (s.CategoryID()/1000 == 2 || s.CategoryID()/1000 == 5) && !videoFile(ext) {
		return fail("archive does not contain a video")
	}
	name := s.jobName()
	if videoFile(name) || audioFile(name) {
		name = strings.TrimSuffix(name, filepath.Ext(name))
	}
	name += ext
	if !safeName(name) {
		return fail("invalid extracted filename")
	}
	media := Source{Filename: name}
	if err = q.validateFile(ctx, media, filepath.Join(q.directory, temp)); err != nil {
		return err
	}
	target := filepath.Join(folder, name)
	if _, err = q.root.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		return fail("extracted target already exists")
	}
	if err = q.changePartial(ctx, id, func(current *Job) error {
		current.Extracted, current.ExtractedSize = name, size
		return nil
	}); err != nil {
		return err
	}
	if err = q.root.Rename(temp, target); err != nil {
		return err
	}
	return q.root.RemoveAll(stage)
}
