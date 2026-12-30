package adapter

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	Listen, PublicURL, StatePath, DownloadDir, FFprobe string
	Username, Password, APIKey                         string
	SonarrURL, SonarrKey, RadarrURL, RadarrKey         string
	TMDBToken                                          string
	WebhookURL, WebhookToken                           string
	WebhookLowBalance                                  int64
	SearchKey, DownloadKey                             string
	AllowDownloadDelete, DetailedLogs                  bool
	MaxFileBytes, DailyBytes, MaxQueue                 int64
	MaxConcurrentDownloads                             int
	Retention                                          time.Duration
	DownloadsEnabled, RSSEnabled                       bool
	ServerDownloadsEnabled, ArchiveExtractionEnabled   bool
	PreferredHosts                                     []string
	TVMazeSeasonTitles                                 bool
	SonarrEpisodeTitles                                bool
	SonarrEpisodeCorrections                           bool
	HostFallbackEnabled, SeasonPacksEnabled            bool
	SeasonPackVariants                                 bool
	FailureRecoveryEnabled                             bool
	SonarrUpgrades, RadarrUpgrades                     bool
	RSSSince                                           time.Time
	Limits                                             TransferLimits
}

func LoadConfig() (Config, error) {
	c := Config{Listen: env("LISTEN_ADDR", "127.0.0.1:8486"), PublicURL: env("PUBLIC_URL", "http://127.0.0.1:8486"), StatePath: env("STATE_PATH", "./state/adapter-go.db"), DownloadDir: env("DOWNLOAD_DIR", "./downloads"), SonarrURL: os.Getenv("SONARR_URL"), RadarrURL: os.Getenv("RADARR_URL"), FFprobe: os.Getenv("FFPROBE_PATH")}
	var err error
	for _, v := range []struct {
		name string
		dst  *string
	}{{"TWOJLIMIT_USERNAME", &c.Username}, {"TWOJLIMIT_PASSWORD", &c.Password}, {"ADAPTER_API_KEY", &c.APIKey}} {
		*v.dst, err = secret(v.name)
		if err != nil {
			return c, err
		}
	}
	if c.APIKey == "a-key-you-make-up-with-32-or-more-characters" {
		return c, errors.New("replace the example ADAPTER_API_KEY with a unique random key")
	}
	if len(c.APIKey) < 32 {
		return c, errors.New("ADAPTER_API_KEY must contain at least 32 characters")
	}
	keys := map[string]bool{c.APIKey: true}
	for _, service := range []struct {
		name, base string
		key        *string
	}{{"SONARR", c.SonarrURL, &c.SonarrKey}, {"RADARR", c.RadarrURL, &c.RadarrKey}} {
		name := service.name + "_API_KEY"
		if service.base == "" {
			if os.Getenv(name) != "" || os.Getenv(name+"_FILE") != "" {
				return c, fmt.Errorf("%s_URL is required with %s credentials", service.name, service.name)
			}
			continue
		}
		key, err := secret(name)
		if err != nil {
			return c, err
		}
		if keys[key] {
			return c, fmt.Errorf("%s must be distinct from other API keys", name)
		}
		keys[key] = true
		*service.key = key
	}
	for _, opt := range []struct {
		name string
		dst  *string
	}{
		{"SEARCH_API_KEY", &c.SearchKey}, {"DOWNLOAD_API_KEY", &c.DownloadKey},
	} {
		if os.Getenv(opt.name) == "" && os.Getenv(opt.name+"_FILE") == "" {
			continue
		}
		key, e := secret(opt.name)
		if e != nil {
			return c, e
		}
		if len(key) < 32 || keys[key] || key == "a-key-you-make-up-with-32-or-more-characters" {
			return c, fmt.Errorf("%s must be a distinct random key of at least 32 characters", opt.name)
		}
		keys[key] = true
		*opt.dst = key
	}
	if c.AllowDownloadDelete, err = flag("ALLOW_DOWNLOAD_DELETE"); err != nil {
		return c, err
	}
	if os.Getenv("TMDB_ACCESS_TOKEN") != "" || os.Getenv("TMDB_ACCESS_TOKEN_FILE") != "" {
		if c.SonarrURL == "" {
			return c, errors.New("TMDB_ACCESS_TOKEN requires SONARR_URL")
		}
		c.TMDBToken, err = secret("TMDB_ACCESS_TOKEN")
		if err != nil {
			return c, err
		}
		if keys[c.TMDBToken] || c.TMDBToken == c.Password || strings.ContainsAny(c.TMDBToken, " \r\n\t") {
			return c, errors.New("use a separate TMDB access token")
		}
	}
	if err = c.loadWebhooks(keys); err != nil {
		return c, err
	}
	if c.DetailedLogs, err = flag("DETAILED_LOGS"); err != nil {
		return c, err
	}
	days := int64(30)
	for _, opt := range []struct {
		name string
		dst  *int64
	}{
		{"MAX_FILE_BYTES", &c.MaxFileBytes}, {"DAILY_TRANSFER_BYTES", &c.DailyBytes}, {"MAX_QUEUE_SIZE", &c.MaxQueue}, {"RETENTION_DAYS", &days},
	} {
		if raw := os.Getenv(opt.name); raw != "" {
			n, e := strconv.ParseInt(raw, 10, 64)
			if e != nil || n < 0 {
				return c, fmt.Errorf("%s must be a nonnegative integer", opt.name)
			}
			*opt.dst = n
		}
	}
	if days > 36500 {
		return c, errors.New("RETENTION_DAYS exceeds 36500")
	}
	c.Retention = time.Duration(days) * 24 * time.Hour
	switch env("MAX_CONCURRENT_DOWNLOADS", "1") {
	case "1":
		c.MaxConcurrentDownloads = 1
	case "2":
		c.MaxConcurrentDownloads = 2
	default:
		return c, errors.New("MAX_CONCURRENT_DOWNLOADS must be 1 or 2")
	}
	c.DownloadsEnabled, err = flag("DOWNLOADS_ENABLED")
	if err != nil {
		return c, err
	}
	if c.PreferredHosts, err = parsePreferredHosts(os.Getenv("PREFERRED_HOSTS")); err != nil {
		return c, err
	}
	if c.HostFallbackEnabled, err = flag("HOST_FALLBACK_ENABLED"); err != nil {
		return c, err
	}
	if c.ArchiveExtractionEnabled, err = flag("ARCHIVE_EXTRACTION_ENABLED"); err != nil {
		return c, err
	}
	if c.SeasonPacksEnabled, err = flag("SEASON_PACKS_ENABLED"); err != nil {
		return c, err
	}
	if c.SeasonPacksEnabled && c.SonarrURL == "" {
		return c, errors.New("season packs require Sonarr configuration")
	}
	c.ServerDownloadsEnabled, err = flag("SERVER_DOWNLOADS_ENABLED")
	if err != nil {
		return c, err
	}
	c.Limits.Daily, err = transferSetting("DAILY_TRANSFER_LIMIT_GIB")
	if err != nil {
		return c, err
	}
	if c.DailyBytes > 0 && c.Limits.Daily > 0 {
		return c, errors.New("set only one of DAILY_TRANSFER_BYTES and DAILY_TRANSFER_LIMIT_GIB")
	}
	c.Limits.Reserve, err = transferSetting("MIN_TRANSFER_REMAINING_GIB")
	if err != nil {
		return c, err
	}
	for _, opt := range []struct {
		name string
		dst  *bool
	}{
		{"TVMAZE_SEASON_TITLES_ENABLED", &c.TVMazeSeasonTitles},
		{"SONARR_EPISODE_TITLE_MATCHING_ENABLED", &c.SonarrEpisodeTitles},
		{"SONARR_EPISODE_NUMBER_CORRECTION_ENABLED", &c.SonarrEpisodeCorrections},
		{"SEASON_PACK_VARIANTS_ENABLED", &c.SeasonPackVariants},
	} {
		if *opt.dst, err = flag(opt.name); err != nil {
			return c, err
		}
		if *opt.dst && c.SonarrURL == "" {
			return c, fmt.Errorf("%s requires Sonarr configuration", opt.name)
		}
		if *opt.dst && c.DownloadsEnabled && !c.Limits.requiresQuote() {
			return c, fmt.Errorf("%s with downloads requires MIN_TRANSFER_REMAINING_GIB or DAILY_TRANSFER_LIMIT_GIB", opt.name)
		}
	}
	if c.SeasonPackVariants && !c.SeasonPacksEnabled {
		return c, errors.New("SEASON_PACK_VARIANTS_ENABLED requires SEASON_PACKS_ENABLED")
	}
	if c.SonarrEpisodeCorrections && !c.SonarrEpisodeTitles {
		return c, errors.New("SONARR_EPISODE_NUMBER_CORRECTION_ENABLED requires SONARR_EPISODE_TITLE_MATCHING_ENABLED")
	}
	if c.FailureRecoveryEnabled, err = flag("ARR_FAILURE_RECOVERY_ENABLED"); err != nil {
		return c, err
	}
	if c.FailureRecoveryEnabled && (!c.Limits.requiresQuote() || c.SonarrURL == "" && c.RadarrURL == "") {
		return c, errors.New("ARR_FAILURE_RECOVERY_ENABLED requires a connected library and either MIN_TRANSFER_REMAINING_GIB or DAILY_TRANSFER_LIMIT_GIB")
	}
	for _, opt := range []struct {
		app     string
		base    string
		enabled *bool
	}{{"SONARR", c.SonarrURL, &c.SonarrUpgrades}, {"RADARR", c.RadarrURL, &c.RadarrUpgrades}} {
		name := opt.app + "_QUALITY_UPGRADES_ENABLED"
		if *opt.enabled, err = flag(name); err != nil {
			return c, err
		}
		if *opt.enabled && (opt.base == "" || !c.Limits.requiresQuote()) {
			return c, fmt.Errorf("%s requires %s configuration and either MIN_TRANSFER_REMAINING_GIB or DAILY_TRANSFER_LIMIT_GIB", name, opt.app)
		}
	}
	c.RSSEnabled, err = flag("RSS_ENABLED")
	if err != nil {
		return c, err
	}
	if c.RSSEnabled {
		if c.SonarrURL == "" && c.RadarrURL == "" {
			return c, errors.New("RSS discovery requires Sonarr or Radarr configuration")
		}
		c.RSSSince, err = time.Parse(time.RFC3339, os.Getenv("RSS_SINCE"))
		if err != nil {
			return c, errors.New("RSS_SINCE requires an RFC3339 timestamp with timezone")
		}
	}
	for _, v := range []string{c.PublicURL, c.SonarrURL, c.RadarrURL} {
		if v == "" {
			continue
		}
		u, e := url.Parse(v)
		if e != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return c, errors.New("invalid service URL")
		}
	}
	if _, _, err = net.SplitHostPort(c.Listen); err != nil {
		return c, errors.New("invalid LISTEN_ADDR")
	}
	c.PublicURL = strings.TrimRight(c.PublicURL, "/")
	c.SonarrURL = strings.TrimRight(c.SonarrURL, "/")
	c.RadarrURL = strings.TrimRight(c.RadarrURL, "/")
	c.StatePath, err = filepath.Abs(c.StatePath)
	if err != nil {
		return c, err
	}
	c.DownloadDir, err = filepath.Abs(c.DownloadDir)
	return c, err
}

func (c *Config) loadWebhooks(keys map[string]bool) error {
	var err error
	c.WebhookLowBalance, err = transferSetting("WEBHOOK_LOW_BALANCE_GIB")
	if err != nil {
		return err
	}
	tokenSet := os.Getenv("WEBHOOK_TOKEN") != "" || os.Getenv("WEBHOOK_TOKEN_FILE") != ""
	if os.Getenv("WEBHOOK_URL") == "" && os.Getenv("WEBHOOK_URL_FILE") == "" {
		if tokenSet || c.WebhookLowBalance > 0 {
			return errors.New("webhook settings require WEBHOOK_URL or WEBHOOK_URL_FILE")
		}
		return nil
	}
	c.WebhookURL, err = secret("WEBHOOK_URL")
	if err != nil {
		return err
	}
	u, err := url.Parse(c.WebhookURL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || strings.ContainsAny(c.WebhookURL, "# \r\n\t") || strings.HasSuffix(u.Host, ":") {
		return errors.New("invalid WEBHOOK_URL")
	}
	if u.Port() != "" {
		if port, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || port == 0 {
			return errors.New("invalid WEBHOOK_URL port")
		}
	}
	if tokenSet {
		c.WebhookToken, err = secret("WEBHOOK_TOKEN")
		if err != nil {
			return err
		}
		if keys[c.WebhookToken] || c.WebhookToken == c.Password || c.WebhookToken == c.TMDBToken || strings.IndexFunc(c.WebhookToken, func(r rune) bool { return r < '!' || r > '~' }) >= 0 {
			return errors.New("use a separate WEBHOOK_TOKEN with printable ASCII and no spaces")
		}
	}
	return nil
}

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
func flag(k string) (bool, error) {
	v := os.Getenv(k)
	if v == "" {
		return false, nil
	}
	b, e := strconv.ParseBool(v)
	if e != nil {
		return false, fmt.Errorf("%s must be true or false", k)
	}
	return b, nil
}
func secret(k string) (string, error) {
	v := os.Getenv(k)
	if p := os.Getenv(k + "_FILE"); p != "" {
		if v != "" {
			return "", fmt.Errorf("set only %s or %s_FILE", k, k)
		}
		b, e := os.ReadFile(p)
		if e != nil {
			return "", fmt.Errorf("cannot read %s_FILE", k)
		}
		v = string(b)
	}
	v = strings.TrimSpace(v)
	if v == "" {
		return "", fmt.Errorf("missing credential: %s", k)
	}
	return v, nil
}
