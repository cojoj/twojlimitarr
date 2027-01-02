package adapter

import (
	"context"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type importPreview struct {
	importReport
	Recovery   string `json:"recovery"`
	Candidates []int  `json:"candidate_target_ids,omitempty"`
}

// These fields are evidence for a manual review. Paths and rejection messages
// stay inside the adapter and never become command arguments.
type manualFile struct {
	DownloadID, Path           string
	Size                       int64
	Series                     *Series
	Episodes                   []episode
	Movie                      *movie
	EpisodeFileID, MovieFileID int
	Rejections                 []struct{}
}

func (q *Queue) previewImport(ctx context.Context, r importReport, rows []arrItem) importPreview {
	out := importPreview{importReport: r, Recovery: "unverified"}
	if r.Status == "unverified" || r.CheckError != "" {
		return out
	}
	if r.Status == "imported" {
		out.Recovery = "already_imported"
		return out
	}
	v := q.imports[r.Library]
	blocked := r.blockedTargets(rows, v.name)
	if len(blocked) == 0 {
		out.Recovery = "not_blocked"
		return out
	}
	j, err := q.store.Job(r.JobID)
	if err != nil || j.Status != "Completed" || j.Archived {
		out.Recovery = "inactive"
		return out
	}
	src, err := q.store.Source(j.SourceID)
	if err != nil || src.ID != j.SourceID || src.SeriesID != r.SeriesID || src.MovieID != r.MovieID || src.isUpgrade() {
		return out
	}

	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var files []manualFile
	endpoint := v.base + "manualimport?downloadId=" + url.QueryEscape(r.JobID)
	if requestJSON(ctx, v.client, http.MethodGet, endpoint, nil, v.key, &files) != nil || files == nil {
		out.Recovery = "preview_unavailable"
		return out
	}
	// The client can clear SAB history while Arr inspects the folder.
	current, err := q.store.Job(r.JobID)
	if err != nil || current.Status != "Completed" || current.Archived || current.SourceID != j.SourceID {
		out.Recovery = "inactive"
		return out
	}
	out.Recovery = "no_match"
	for i, id := range r.targets() {
		if !blocked[id] || slices.Contains(r.Failed, id) || slices.Contains(r.Ignored, id) {
			continue
		}
		if r.Library == "sonarr" && !slices.Contains(r.Missing, id) {
			continue
		}
		if q.matchesManualFile(j, src, files, i, id) {
			out.Candidates = append(out.Candidates, id)
		}
	}
	if len(out.Candidates) > 0 {
		out.Recovery = "manual_review"
		out.Action = "Open Manual Import from the Arr queue. Verify the suggested targets and files, then refresh after import."
	}
	return out
}

func (r importReport) blockedTargets(rows []arrItem, client string) map[int]bool {
	blocked := make(map[int]bool)
	for _, row := range rows {
		if !strings.EqualFold(row.DownloadID, r.JobID) {
			continue
		}
		id, known := r.target(row)
		if !known || blocked[id] || row.DownloadID != r.JobID || row.DownloadClient != client || row.queueIssue() != "import_blocked" {
			return nil
		}
		blocked[id] = true
	}
	return blocked
}

func (q *Queue) matchesManualFile(j Job, src Source, files []manualFile, index, id int) bool {
	name, size, number := src.releaseName(), src.Size, src.Episode
	switch {
	case src.SeasonPack:
		if index >= len(src.Parts) {
			return false
		}
		name, size, number = src.Parts[index].Filename, src.Parts[index].Size, index+1
	case j.Extracted != "":
		name, size = j.Extracted, j.ExtractedSize
	}
	folder, err := q.jobFolder(j)
	if err != nil || !safeName(name) || size <= 0 {
		return false
	}
	path := filepath.Join(folder, name)
	matched := false
	for _, f := range files {
		if f.Path != path && !f.references(id, src.MovieID > 0) {
			continue
		}
		if matched || f.Path != path || f.DownloadID != j.ID || f.Size != size || f.Rejections == nil || len(f.Rejections) != 0 ||
			f.MovieFileID != 0 || f.EpisodeFileID != 0 || !f.missingTarget(src, number, id) {
			return false
		}
		matched = true
	}
	if !matched {
		return false
	}
	for _, dir := range []string{j.DownloadCategory(), j.relativeFolder()} {
		info, err := q.root.Lstat(dir)
		if err != nil || !info.IsDir() {
			return false
		}
	}
	info, err := q.root.Lstat(filepath.Join(j.relativeFolder(), name))
	return err == nil && info.Mode().IsRegular() && info.Size() == size
}

func (f manualFile) references(id int, film bool) bool {
	if film {
		return f.Movie != nil && f.Movie.ID == id
	}
	return slices.ContainsFunc(f.Episodes, func(ep episode) bool { return ep.ID == id })
}

func (f manualFile) missingTarget(src Source, number, id int) bool {
	if src.MovieID > 0 {
		return f.Movie != nil && f.Series == nil && len(f.Episodes) == 0 && f.Movie.ID == id &&
			id == src.MovieID && f.Movie.TMDB == src.TMDB && f.Movie.missing()
	}
	if f.Movie != nil || f.Series == nil || !f.Series.Monitored || f.Series.ID != src.SeriesID ||
		src.TVDB <= 0 || f.Series.TVDB != src.TVDB || len(f.Episodes) != 1 {
		return false
	}
	ep := f.Episodes[0]
	return ep.ID == id && ep.SeriesID == src.SeriesID && ep.Season == src.Season && ep.Episode == number && ep.missing()
}
