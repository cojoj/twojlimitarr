package adapter

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"
)

var errMazeClaim = errors.New("TVmaze title requires an unambiguous Sonarr search by TVDB ID")

// Record evidence even when the provider has no files. These claims can veto
// a purchase, but only a fresh lookup against Sonarr can authorize one.
func (q *Queue) mazeTitles(ctx context.Context, shows []Series, show Series, season int, index tvIndex) ([]mazeTitle, error) {
	titles := q.tvmaze.lookup(ctx, shows, show, season, index)
	return q.store.recordMazeTitles(ctx, show.TVDB, season, titles)
}

func (s *Store) recordMazeTitles(ctx context.Context, tvdb, season int, titles []mazeTitle) ([]mazeTitle, error) {
	if len(titles) == 0 {
		return nil, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, errSonarrCheck
	}
	defer tx.Rollback()
	usable := titles[:0]
	var keys []string
	for _, title := range titles {
		key := normalize(title.Name)
		keys = append(keys, key)
		if _, err := tx.Exec(`INSERT INTO tvmaze_titles(season,title,tvdb,seen) VALUES(?,?,?,unixepoch())
			ON CONFLICT(season,title,tvdb) DO UPDATE SET seen=unixepoch()`, season, key, tvdb); err != nil {
			return nil, errSonarrCheck
		}
		var ambiguous bool
		if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM tvmaze_titles WHERE season=? AND title=? AND tvdb<>?)", season, key, tvdb).Scan(&ambiguous); err != nil {
			return nil, errSonarrCheck
		}
		if !ambiguous {
			usable = append(usable, title)
		}
	}
	// A native pack may predate discovery or have been grabbed during an outage.
	pack := Source{SeasonPack: true, TVDB: tvdb, Season: season}
	var data []byte
	err = tx.QueryRow("SELECT data FROM jobs WHERE episode_key=? AND archived=0", pack.Key()).Scan(&data)
	if err == nil {
		var job Job
		if json.Unmarshal(data, &job) != nil || rememberTitles(tx, &job, keys) != nil {
			return nil, errSonarrCheck
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, errSonarrCheck
	}
	if err := tx.Commit(); err != nil {
		return nil, errSonarrCheck
	}
	return usable, nil
}

func (s *Store) includeMazeTitles(src *Source) error {
	rows, err := s.db.Query("SELECT title FROM tvmaze_titles WHERE season=? AND tvdb=?", src.Season, src.TVDB)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var title string
		if err := rows.Scan(&title); err != nil {
			return err
		}
		src.SeasonTitles = append(src.SeasonTitles, title)
	}
	slices.Sort(src.SeasonTitles)
	src.SeasonTitles = slices.Compact(src.SeasonTitles)
	return rows.Err()
}

// A generic ticket may refer to either name. A managed ticket only uses
// the shorter name when episode verification established that identity.
func (src Source) episodeNames() (season int, title, base string) {
	name := src.mediaName()
	if src.SeasonPack && len(src.Parts) > 0 {
		name = src.Parts[0].Filename
	}
	match := seasonEpisode.FindStringSubmatch(normalizeEpisodeTokens(name))
	if match == nil {
		return 0, "", ""
	}
	season, _ = strconv.Atoi(match[2])
	if src.VerifiedEpisode.ID != 0 || src.SeriesID == 0 && src.MovieID == 0 {
		base = resolutionBase(match[1])
	}
	return season, normalize(match[1]), base
}

// A generic ticket has no verified owner and cannot inherit approval from
// another search. Recheck under the same lock as the durable reservation.
func (s *Store) checkMazeClaim(src Source) error {
	season, title, base := src.episodeNames()
	if season <= 0 || title == "" {
		return nil
	}
	var conflict bool
	err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM tvmaze_titles WHERE season=? AND title IN (?,?) AND tvdb<>?)", season, title, base, src.TVDB).Scan(&conflict)
	if err != nil {
		return errSonarrCheck
	}
	if conflict {
		return errMazeClaim
	}
	return nil
}

func (src Source) sameMazeClaim(other Source) bool {
	if src.MazeTitle == nil || other.MazeTitle == nil {
		return src.MazeTitle == other.MazeTitle
	}
	return src.TVDB == other.TVDB && src.Season == other.Season && *src.MazeTitle == *other.MazeTitle
}

// Keep conflicting owners together while a job depends on the title.
// Removing one owner's evidence would make the other appear unambiguous.
func (s *Store) retainMazeTitles(cutoff time.Time) error {
	var expired bool
	if err := s.db.QueryRow("SELECT EXISTS(SELECT 1 FROM tvmaze_titles WHERE seen<?)", cutoff.Unix()).Scan(&expired); err != nil || !expired {
		return err
	}
	jobs, err := s.Jobs()
	if err != nil {
		return err
	}
	for _, job := range jobs {
		if job.Archived {
			continue
		}
		src, err := s.claimedSource(job)
		if err != nil {
			return err
		}
		season, title, base := src.episodeNames()
		if season <= 0 {
			continue
		}
		keys := append(src.SeasonTitles, title)
		if base != "" {
			keys = append(keys, base)
		}
		for _, key := range keys {
			if _, err := s.db.Exec("UPDATE tvmaze_titles SET seen=? WHERE season=? AND title=? AND seen<?", cutoff.Unix(), season, key, cutoff.Unix()); err != nil {
				return err
			}
		}
	}
	return nil
}
