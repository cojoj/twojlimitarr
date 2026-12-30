package adapter

import (
	"context"
	"errors"
	"net/url"
	"strconv"
)

// Part of the signed source identity. A ticket for a missing item never
// acquires permission to replace a file, even after an import or restart.
type upgradeTarget struct {
	FileID    int `json:"file_id"`
	QualityID int `json:"quality_id"`
	ProfileID int `json:"profile_id"`
	EpisodeID int `json:"episode_id,omitempty"`
}

// A zero target means the item is missing. An absent key is ineligible.
type upgradeTargets map[[2]int]upgradeTarget

func (targets upgradeTargets) includes(season, episode int) bool {
	if targets == nil {
		return true
	}
	for key := range targets {
		if (season == anySeason || key[0] == season) && (episode == 0 || key[1] == episode) {
			return true
		}
	}
	return false
}

func (targets upgradeTargets) includesMissing(season, episode int) bool {
	if targets == nil {
		return true
	}
	for key, target := range targets {
		if key[0] == season && (episode == 0 || key[1] == episode) && target == (upgradeTarget{}) {
			return true
		}
	}
	return false
}

var errUpgradeConflict = errors.New("another release for this title is still in the queue or history")
var errUpgrade = errors.New("quality upgrade is disabled or no longer eligible")

type quality struct {
	ID int `json:"id"`
}

type qualityModel struct {
	Quality quality `json:"quality"`
}

type libraryFile struct {
	ID      int          `json:"id"`
	Quality qualityModel `json:"quality"`
}

type profileItem struct {
	ID      int           `json:"id"`
	Allowed bool          `json:"allowed"`
	Quality *quality      `json:"quality"`
	Items   []profileItem `json:"items"`
}

type qualityProfile struct {
	MinFormatScore *int          `json:"minFormatScore"`
	ID             int           `json:"id"`
	UpgradeAllowed bool          `json:"upgradeAllowed"`
	Cutoff         int           `json:"cutoff"`
	Items          []profileItem `json:"items"`
}

// Arr orders tiers from lowest to highest. Qualities in one group tie,
// and a cutoff can refer to the group itself.
func (p qualityProfile) ranks(current, candidate int) (bool, bool) {
	if !p.UpgradeAllowed || p.Cutoff <= 0 || current <= 0 {
		return false, false
	}
	old, next, cutoff := -1, -1, -1
	for i, item := range p.Items {
		members := item.Items
		id := item.ID
		if item.Quality != nil {
			if len(members) != 0 {
				return false, false
			}
			id = item.Quality.ID
			members = []profileItem{item}
		}
		if id == p.Cutoff {
			if cutoff >= 0 || !item.Allowed {
				return false, false
			}
			cutoff = i
		}
		for _, member := range members {
			if member.Quality == nil {
				return false, false
			}
			switch member.Quality.ID {
			case current:
				if old >= 0 {
					return false, false
				}
				old = i
			case candidate:
				if candidate > 0 {
					if next >= 0 || !item.Allowed || !member.Allowed {
						return false, false
					}
					next = i
				}
			}
		}
	}
	below := old >= 0 && old < cutoff
	return below, below && next > old
}

type libraryReader interface {
	get(context.Context, string, any) error
}

type qualityProfiles map[int]qualityProfile

func loadProfiles(ctx context.Context, client libraryReader) (qualityProfiles, error) {
	var list []qualityProfile
	if err := client.get(ctx, "qualityprofile", &list); err != nil {
		return nil, err
	}
	out := make(qualityProfiles, len(list))
	for _, p := range list {
		if _, ok := out[p.ID]; ok || p.ID <= 0 {
			return nil, errUpgrade
		}
		out[p.ID] = p
	}
	return out, nil
}

func (u upgradeTarget) belowCutoff(profiles qualityProfiles) bool {
	below, _ := profiles[u.ProfileID].ranks(u.QualityID, 0)
	return below
}

func (s Source) isUpgrade() bool { return s.Upgrade != (upgradeTarget{}) }

func (s Source) validateUpgrade(ctx context.Context, client libraryReader) error {
	var profile qualityProfile
	if err := client.get(ctx, "qualityprofile/"+strconv.Itoa(s.Upgrade.ProfileID), &profile); err != nil || profile.ID != s.Upgrade.ProfileID {
		return errUpgrade
	}
	type seriesState struct {
		ID        int   `json:"id"`
		Monitored *bool `json:"monitored"`
		ProfileID *int  `json:"qualityProfileId"`
	}
	var parsed struct {
		Episode   libraryFile        `json:"parsedEpisodeInfo"`
		MovieInfo libraryFile        `json:"parsedMovieInfo"`
		Series    seriesState        `json:"series"`
		Movie     struct{ ID int }   `json:"movie"`
		Episodes  []struct{ ID int } `json:"episodes"`
	}
	if err := client.get(ctx, "parse?title="+url.QueryEscape(s.releaseName()), &parsed); err != nil {
		return errUpgrade
	}
	candidate := parsed.MovieInfo.Quality.Quality.ID
	if s.SeriesID != 0 {
		if parsed.Series.ID != s.SeriesID || len(parsed.Episodes) != 1 || parsed.Episodes[0].ID != s.Upgrade.EpisodeID {
			return errUpgrade
		}
		// The series can change while parsing. Some Sonarr responses contain
		// only the ID, in which case we need a fresh series snapshot.
		state := parsed.Series
		if state.Monitored != nil && !*state.Monitored || state.ProfileID != nil && *state.ProfileID != s.Upgrade.ProfileID {
			return errUpgrade
		}
		if state.Monitored == nil || state.ProfileID == nil {
			var current Series
			if err := client.get(ctx, "series/"+strconv.Itoa(s.SeriesID), &current); err != nil ||
				current.ID != s.SeriesID || current.TVDB != s.TVDB || !current.Monitored || current.ProfileID != s.Upgrade.ProfileID {
				return errUpgrade
			}
		}
		candidate = parsed.Episode.Quality.Quality.ID
	} else if parsed.Movie.ID != s.MovieID {
		return errUpgrade
	}
	if _, better := profile.ranks(s.Upgrade.QualityID, candidate); !better {
		return errUpgrade
	}
	return nil
}

// Enrich after the provider cache. Cached rows must not carry permission
// from a different library snapshot.
func (a *App) bindUpgrades(rows []Source, targets upgradeTargets) ([]Source, error) {
	if targets == nil {
		return rows, nil
	}
	out := rows[:0]
	for _, src := range rows {
		target, ok := targets[[2]int{src.Season, src.Episode}]
		if !ok {
			continue
		}
		if target != (upgradeTarget{}) {
			if src.VerifiedEpisode.ID != 0 || src.MazeTitle != nil || !videoFile(src.Filename) || len(src.Parts) != 0 {
				continue
			}
			src.Upgrade = target
			saved, err := a.Store.SaveSource(src)
			if err != nil {
				return nil, errSaveResults
			}
			src = saved
		}
		out = append(out, src)
	}
	return out, nil
}
