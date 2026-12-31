package adapter

import (
	"context"
	"errors"
	"os"
	"path/filepath"
)

const errSonarrCheck clientError = "Sonarr eligibility check failed"
const errEpisodeUnavailable clientError = "episode is unmonitored or already exists in Sonarr"

func (q *Queue) unmatchedMovie(src Source) bool {
	if q.radarr == nil || src.MovieID != 0 || src.SeriesID != 0 {
		return false
	}
	if src.CategoryID() == 2000 {
		return true
	}
	// Keep checking ambiguous generic revisions even after classifying them as TV.
	name := normalizeEpisodeTokens(src.mediaName())
	return videoFile(name) && episodeRevision.MatchString(name) && yearPattern.MatchString(name)
}

// A year and an episode revision can make the same release look like a movie
// and an episode. An empty Radarr match must still pass Sonarr validation.
func (q *Queue) matchLibrary(ctx context.Context, src *Source) (tvIndex, error) {
	if q.unmatchedMovie(*src) {
		movie, err := q.radarr.identify(ctx, *src)
		if err != nil {
			return nil, err
		}
		if movie.MovieID != 0 {
			if src.genericEpisode() {
				return nil, errSonarrCheck
			}
			*src = movie
		}
	}
	return q.checkLibrary(ctx, src)
}

// Claim a late library match before spending, including after a restart.
func (q *Queue) recheck(ctx context.Context, id string, src *Source) (tvIndex, error) {
	matched := *src
	index, err := q.matchLibrary(ctx, &matched)
	if err != nil {
		return nil, err
	}
	if matched.Variant != nil {
		j, err := q.store.Job(id)
		if err != nil || j.ReviewRevision < 2 || j.SourceID != matched.ID || j.Volume < 0 || j.Volume > len(matched.Parts) {
			return nil, errSeasonUnavailable
		}
		// At publication Sonarr imports each original name independently.
		if j.Volume == len(matched.Parts) {
			if !q.verifyMembers(ctx, matched, 0) {
				return nil, errSeasonUnavailable
			}
		} else if !q.verifyMember(ctx, matched, j.Volume) {
			return nil, errSeasonUnavailable
		}
	}
	if index != nil {
		if err := q.store.recheckTVClaim(id, matched, index); err != nil {
			return nil, err
		}
	}
	if !matched.sameLibraryMatch(*src) {
		if err := q.claimLibraryMatch(id, src, matched); err != nil {
			return nil, err
		}
	}
	return index, nil
}

func (q *Queue) claimLibraryMatch(id string, src *Source, matched Source) error {
	if matched.releaseName() != src.releaseName() {
		j, err := q.store.Job(id)
		if err != nil || !validDownloadCategory(j.DownloadCategory()) || !safeName(matched.releaseName()) {
			return errRadarrCheck
		}
		target := filepath.Join(j.DownloadCategory(), id, matched.releaseName())
		if _, err := q.root.Lstat(target); !errors.Is(err, os.ErrNotExist) {
			return errors.New("cannot safely use the matched movie filename")
		}
	}
	matched, err := q.store.SaveSource(matched)
	if err != nil {
		return errors.New("could not save library match")
	}
	err = q.store.Mutate(id, func(j *Job) error {
		if j.Status != "Downloading" || j.Archived || j.SourceID != src.ID {
			return errInterrupted
		}
		j.SourceID, j.EpisodeKey = matched.ID, matched.claimKey()
		j.Name = matched.jobName()
		return nil
	})
	if err != nil {
		return errors.New("could not claim library item; check for another queued release")
	}
	*src = matched
	return nil
}

func (q *Queue) eligible(ctx context.Context, src Source) error {
	return q.checkEligibility(ctx, &src)
}

func (q *Queue) checkEligibility(ctx context.Context, src *Source) error {
	if err := q.store.checkMazeClaim(*src); err != nil {
		return err
	}
	_, err := q.checkLibrary(ctx, src)
	return err
}

// Return the same title snapshot used for eligibility so the store can
// check episode and pack overlaps under its lock without making network calls.
func (q *Queue) checkLibrary(ctx context.Context, src *Source) (tvIndex, error) {
	if src.isUpgrade() {
		if !q.limits.requiresQuote() || !src.singleVideo() ||
			!(src.MovieID > 0 && q.radarrUpgrades || src.SeriesID > 0 && q.sonarrUpgrades) {
			return nil, errUpgrade
		}
	}
	if src.MovieID != 0 {
		// Old movie tickets may predate recognition of episode revisions.
		if hasEpisodeMarker(src.mediaName()) {
			return nil, errRadarrCheck
		}
		return nil, q.radarr.eligible(ctx, *src, "")
	}
	var season int
	var title, base string
	if src.SeriesID == 0 {
		if !src.genericEpisode() {
			return nil, nil
		}
		season, title, base = src.episodeNames()
		if q.episodeTitles == nil || !src.singleVideo() {
			base = ""
		}
		// Recheck aliases when another job may already own this episode.
		// Disabling new packs does not release existing jobs' claims.
		active, err := q.store.hasTVClaims(ctx, q.catalog != nil)
		if err != nil {
			return nil, errSonarrCheck
		}
		if !active && !q.sonarrUpgrades && base == "" {
			return nil, nil
		}
	}
	if q.catalog == nil {
		return nil, errSonarrCheck
	}
	shows, err := q.catalog.Series(ctx)
	if err != nil {
		return nil, errSonarrCheck
	}
	index := indexTV(shows, q.tvTitles)
	if src.SeriesID == 0 {
		// Only a unique owner in this season can claim the full resolution name.
		if base != "" && len(index[base]) != 0 && index.owner(title, season) == 0 {
			return nil, errSonarrCheck
		}
		// Plain search tickets cannot authorize upgrades of known episodes.
		if !q.sonarrUpgrades || len(index[title]) == 0 {
			return index, nil
		}
		owner, ep := index.episode(src.mediaName())
		if owner.id == 0 {
			return nil, errSonarrCheck
		}
		src.SeriesID, src.TVDB, src.Season, src.Episode = owner.id, owner.tvdb, ep.season, ep.number
	}
	show, err := monitoredSeries(shows, *src)
	if err != nil {
		return nil, err
	}
	if src.VerifiedEpisode.ID != 0 {
		if err := q.verifyEpisodeTitle(ctx, *src, shows, *show, index); err != nil {
			return nil, err
		}
		return index, nil
	}
	if src.MazeTitle != nil {
		if err := q.verifyMazeTitle(ctx, *src, shows, *show, index); err != nil {
			return nil, err
		}
	}
	if src.SeasonPack {
		return index, q.checkSeason(ctx, src, *show, index)
	}
	if !index.matches(*src) {
		index.enrich(ctx, *show, q.tvTitles)
		if !index.matches(*src) {
			return nil, errSonarrCheck
		}
	}
	if err := q.checkEpisode(ctx, src, *show); err != nil {
		return nil, err
	}
	return index, nil
}

func monitoredSeries(shows []Series, src Source) (*Series, error) {
	var show *Series
	for i := range shows {
		if shows[i].ID == src.SeriesID {
			if show != nil {
				return nil, errSonarrCheck
			}
			show = &shows[i]
		}
	}
	if show == nil || src.TVDB > 0 && show.TVDB != src.TVDB {
		return nil, errSonarrCheck
	}
	if !show.Monitored {
		return nil, errEpisodeUnavailable
	}
	return show, nil
}

func (q *Queue) checkEpisode(ctx context.Context, src *Source, show Series) error {
	id, ok, err := q.catalog.EligibleEpisode(ctx, *src, show)
	if err != nil {
		return errSonarrCheck
	}
	if !ok {
		if src.isUpgrade() {
			return errUpgrade
		}
		return errEpisodeUnavailable
	}
	if src.reviewKind() == reviewMaze && id <= 0 || src.SonarrEpisodeID > 0 && id != src.SonarrEpisodeID {
		return errSonarrCheck
	}
	if !src.isUpgrade() && id > 0 {
		src.SonarrEpisodeID = id
	}
	return nil
}
