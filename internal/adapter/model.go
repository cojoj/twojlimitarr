package adapter

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"fetchbay/internal/connector"
)

var Version = "dev"

const ErrDisabled clientError = "downloads are disabled"

var episodePattern = regexp.MustCompile(`(?i)^(.*?)\bS([0-9]{1,3})E([0-9]{1,4})([ ._-])`)
var multiEpisode = regexp.MustCompile(`(?i)S[0-9]+E[0-9]+(?:[ ._-]*E[0-9]+|[ ._]*-[ ._]*[0-9]+)`)
var sourceIDPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)
var jobIDPattern = regexp.MustCompile(`^SABnzbd_nzo_[a-f0-9]{32}$`)

type Source struct {
	ID         string    `json:"id"`
	Category   int       `json:"category,omitempty"`
	Filename   string    `json:"filename"`
	ImportName string    `json:"import_name,omitempty"`
	Size       int64     `json:"size"`
	URL        string    `json:"url"`
	SeriesID   int       `json:"series_id"`
	TVDB       int       `json:"tvdb,omitempty"`
	MovieID    int       `json:"movie_id,omitempty"`
	TMDB       int       `json:"tmdb_id,omitempty"`
	IMDB       string    `json:"imdb_id,omitempty"`
	Season     int       `json:"season"`
	Episode    int       `json:"episode"`
	Host       string    `json:"host"`
	Mirrors    []mirror  `json:"mirrors,omitempty"`
	Published  time.Time `json:"published"`

	Upgrade         upgradeTarget `json:"upgrade,omitzero"`
	SeasonTitles    []string      `json:"season_titles,omitempty"`
	MazeTitle       *mazeTitle    `json:"tvmaze,omitempty"`
	SonarrEpisodeID int           `json:"sonarr_episode_id,omitempty"`
	VerifiedEpisode episodeMatch  `json:"verified_episode,omitzero"`
	SeasonPack      bool          `json:"season_pack,omitempty"`
	Variant         *seasonMatch  `json:"season_variant,omitempty"`
	transferCosts   []int64
	reviewEpisodes  []int
	reviewMirrors   *mirrorLookup
	quotedHost      int
	Parts           []SearchRow `json:"parts,omitempty"`
	lastSeen        int64
}

// Ordinary grabs learn their episode ID at admission. Only a verified
// title or an upgrade carries one in the original search result.
func (s Source) episodeID() int {
	return cmp.Or(s.VerifiedEpisode.ID, s.Upgrade.EpisodeID, s.SonarrEpisodeID)
}

func (s Source) sameLibraryMatch(other Source) bool {
	return s.Key() == other.Key() && s.episodeID() == other.episodeID()
}

func (s Source) singleVideo() bool {
	return len(s.Parts) == 0 && videoFile(s.Filename)
}

func (s Source) correctedEpisode() bool {
	return s.VerifiedEpisode.ID > 0 && s.ImportName != ""
}

func (s Source) releaseName() string {
	if s.MovieID > 0 && s.ImportName != "" || s.correctedEpisode() {
		return s.ImportName
	}
	return s.Filename
}

func (s Source) jobName() string {
	if s.SeasonPack {
		return s.Filename
	}
	name := s.releaseName()
	return strings.TrimSuffix(name, filepath.Ext(name))
}

func (s Source) FileKey() string {
	return fmt.Sprintf("file:%x", sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d", s.URL, s.Filename, s.Size))))
}
func (s Source) Key() string {
	if s.MovieID > 0 {
		return fmt.Sprintf("movie:%d", s.TMDB)
	}
	if s.SeasonPack {
		if s.TVDB > 0 {
			return fmt.Sprintf("season:tvdb:%d:%d", s.TVDB, s.Season)
		}
		return fmt.Sprintf("season:%d:%d", s.SeriesID, s.Season)
	}
	if s.SeriesID > 0 {
		return fmt.Sprintf("%d:%d:%d", s.SeriesID, s.Season, s.Episode)
	}
	return s.FileKey()
}

// Sonarr's local ID scopes search snapshots. A purchase follows the show
// across library rebuilds, even when Sonarr assigns a new local ID.
func (s Source) claimKey() string {
	if s.SeriesID > 0 && s.TVDB > 0 && !s.SeasonPack {
		return fmt.Sprintf("episode:tvdb:%d:%d:%d", s.TVDB, s.Season, s.Episode)
	}
	return s.Key()
}

func (s Source) CategoryID() int {
	if s.Category != 0 {
		return s.Category
	}
	if s.SeriesID > 0 {
		return 5040
	}
	return classify(s.Filename)
}
func (j Job) DownloadCategory() string {
	if j.Category == "" {
		return "tv"
	}
	return j.Category
}

type Job struct {
	Category       string `json:",omitempty"`
	ID             string
	SourceID       string
	EpisodeKey     string
	Name           string
	Size           int64
	Downloaded     int64
	Status         string
	Created        time.Time
	Started        time.Time
	Finished       time.Time
	Error          string
	Archived       bool
	Validator      string
	DeleteData     bool
	Import         *importRecord   `json:",omitempty"`
	RetryAt        int64           `json:",omitempty"`
	AttemptID      int64           `json:",omitempty"`
	PriorAttemptID int64           `json:",omitempty"`
	Server         *ServerTransfer `json:",omitempty"`

	MirrorLookup *mirrorLookup `json:",omitempty"`
	// One-based position in the signed source, primary first. Zero leaves host selection open.
	QuotedHost int `json:",omitempty"`
	// A pinned copy still needs local byte accounting.
	PendingCopyID    string `json:",omitempty"`
	PendingCopyQuote *int64 `json:",omitempty"`

	Volume         int           `json:",omitempty"`
	VolumeVerified bool          `json:",omitempty"`
	TitleReview    bool          `json:",omitempty"`
	ReviewKind     string        `json:",omitempty"`
	ReviewRevision uint64        `json:",omitempty"`
	CorrectionFrom string        `json:",omitempty"`
	SeasonTitles   []string      `json:",omitempty"`
	ReviewEpisodes []int         `json:",omitempty"`
	ReviewCopies   reviewCopies  `json:",omitempty"`
	TransferCosts  []int64       `json:"SeasonCosts,omitempty"`
	RetryReason    string        `json:",omitempty"`
	RetryVolume    int           `json:",omitempty"`
	PriorCosts     map[int]int64 `json:",omitempty"`
	PriorAuditIDs  map[int]int64 `json:",omitempty"`
	PreviousCosts  []int64       `json:",omitempty"`
	VolumeOffset   int64         `json:",omitempty"`
	Extracted      string        `json:",omitempty"`
	ExtractedSize  int64         `json:",omitempty"`

	RecoveryPending  bool   `json:",omitempty"`
	RecoverySourceID string `json:",omitempty"`
	UnavailableUntil int64  `json:",omitempty"`
}
type Series struct {
	ProfileID     int    `json:"qualityProfileId"`
	ID            int    `json:"id"`
	TVDB          int    `json:"tvdbId"`
	TVMaze        int    `json:"tvMazeId"`
	TMDB          int    `json:"tmdbId"`
	Title         string `json:"title"`
	OriginalTitle string `json:"originalTitle"`
	Translations  []struct {
		Language struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
		} `json:"language"`
		Title string `json:"title"`
	} `json:"translations"`
	Seasons         []sonarrSeason `json:"seasons"`
	Monitored       bool           `json:"monitored"`
	AlternateTitles []seriesTitle  `json:"alternateTitles"`
}

type seriesTitle struct {
	Title       string `json:"title"`
	Season      int    `json:"seasonNumber"`
	SceneSeason int    `json:"sceneSeasonNumber"`
}

const anySeason = -1 // Season zero is reserved for specials.

func (t seriesTitle) applies(season int) bool {
	return season == anySeason || (t.Season <= 0 || t.Season == season) && (t.SceneSeason <= 0 || t.SceneSeason == season)
}

func (s Series) names() tvNames {
	names := tvNames{Original: s.OriginalTitle}
	for _, v := range s.Translations {
		if (v.Language.ID == 12 || strings.EqualFold(v.Language.Name, "Polish")) && normalize(v.Title) != "" {
			names.Polish = v.Title
			break
		}
	}
	return names
}

func (s Series) titles(season int, names tvNames) []string {
	a := []string{s.Title, names.Polish, names.Original}
	for _, v := range s.AlternateTitles {
		if !v.applies(season) {
			continue
		}
		a = append(a, v.Title)
	}
	return a
}

type Candidate struct {
	Source
	show  Series
	movie *movie
}

// SearchRow is the schema-12 representation of a stored source part.
type SearchRow struct {
	Filename string
	Size     int64
	URL      string
	Host     string
}

func searchRow(h connector.Hit) SearchRow {
	return SearchRow{Filename: h.Name, Size: h.Bytes, URL: h.Ref, Host: h.Host}
}

type FileQuote = connector.Quote
type Provider interface {
	AllowedHosts() []string
	Check(context.Context, Source) (FileQuote, error)
	connector.BalanceReader
	// Download must call reserve after authentication, immediately before sending.
	Download(ctx context.Context, hash string, reserve func() error) (string, error)
}
type Catalog interface {
	Series(context.Context) ([]Series, error)
	MissingSeason(context.Context, int, int, int, time.Time) ([]int, error)
	EligibleEpisode(context.Context, Source, Series) (int, bool, error)
	QualityProfiles(context.Context) (qualityProfiles, error)
	UpgradeTargets(context.Context, Series, qualityProfiles) (upgradeTargets, error)
	Candidates(context.Context, time.Time, time.Time, qualityProfiles) ([]Candidate, []Series, error)
}

func normalize(s string) string {
	s = strings.NewReplacer("ł", "l", "Ł", "L").Replace(s)
	var b strings.Builder
	// Fold Latin accents, but keep marks that distinguish letters in other scripts.
	keepMarks := false
	for _, r := range norm.NFKD.String(strings.ToLower(s)) {
		if unicode.IsMark(r) {
			if keepMarks {
				b.WriteRune(r)
			}
			continue
		}
		keepMarks = unicode.IsLetter(r) && !unicode.Is(unicode.Latin, r)
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}
func safeName(s string) bool {
	if len(s) == 0 || len(s) > 240 || strings.TrimSpace(s) != s || strings.HasPrefix(s, ".") || strings.ContainsAny(s, "/\\:\x00\r\n") {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}
