package adapter

import (
	"cmp"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"fetchbay/internal/connector"
)

type Config struct {
	Listen, PublicURL, StatePath, DownloadDir, FFprobe string
	APIKey                                             string
	Accounts                                           *connector.Registry `json:"-"`
	SonarrURL, SonarrKey, RadarrURL, RadarrKey         string
	SonarrImportClient, RadarrImportClient             string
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
	FailureRecoveryEnabled, ImportRetryEnabled         bool
	SonarrUpgrades, RadarrUpgrades                     bool
	RSSSince                                           time.Time
	Limits                                             TransferLimits
	ApprovalThreshold                                  int64
}

func LoadConfig() (Config, error) {
	c := Config{
		Listen:             cmp.Or(os.Getenv("LISTEN_ADDR"), "127.0.0.1:8486"),
		PublicURL:          cmp.Or(os.Getenv("PUBLIC_URL"), "http://127.0.0.1:8486"),
		StatePath:          cmp.Or(os.Getenv("STATE_PATH"), "./state/adapter-go.db"),
		DownloadDir:        cmp.Or(os.Getenv("DOWNLOAD_DIR"), "./downloads"),
		SonarrURL:          os.Getenv("SONARR_URL"),
		RadarrURL:          os.Getenv("RADARR_URL"),
		SonarrImportClient: os.Getenv("SONARR_IMPORT_CLIENT_NAME"),
		RadarrImportClient: os.Getenv("RADARR_IMPORT_CLIENT_NAME"),
		FFprobe:            os.Getenv("FFPROBE_PATH"),
	}
	if err := c.loadCredentials(); err != nil {
		return c, err
	}
	if err := c.loadLimits(); err != nil {
		return c, err
	}
	if err := c.loadFeatures(); err != nil {
		return c, err
	}
	if deliveryAccount(c.Accounts) == nil {
		c.DownloadsEnabled = false
		c.RSSEnabled = false
		c.ServerDownloadsEnabled = false
	}
	err := c.normalizePaths()
	return c, err
}

func secretSet(name string) bool {
	return os.Getenv(name) != "" || os.Getenv(name+"_FILE") != ""
}

func (c *Config) loadCredentials() error {
	const exampleKey = "a-key-you-make-up-with-32-or-more-characters"
	var err error
	c.APIKey, err = secret("ADAPTER_API_KEY")
	if err != nil {
		return err
	}
	if c.APIKey == exampleKey {
		return errors.New("replace the example ADAPTER_API_KEY with a unique random key")
	}
	if len(c.APIKey) < 32 {
		return errors.New("ADAPTER_API_KEY must contain at least 32 characters")
	}
	keys := map[string]bool{c.APIKey: true}
	for _, service := range []struct {
		name, base string
		key        *string
	}{{"SONARR", c.SonarrURL, &c.SonarrKey}, {"RADARR", c.RadarrURL, &c.RadarrKey}} {
		name := service.name + "_API_KEY"
		if service.base == "" {
			if secretSet(name) {
				return fmt.Errorf("%s_URL is required with %s credentials", service.name, service.name)
			}
			continue
		}
		key, err := secret(name)
		if err != nil {
			return err
		}
		if keys[key] {
			return fmt.Errorf("%s must be distinct from other API keys", name)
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
		if !secretSet(opt.name) {
			continue
		}
		key, e := secret(opt.name)
		if e != nil {
			return e
		}
		if len(key) < 32 || keys[key] || key == exampleKey {
			return fmt.Errorf("%s must be a distinct random key of at least 32 characters", opt.name)
		}
		keys[key] = true
		*opt.dst = key
	}
	if err := c.loadAccounts(keys); err != nil {
		return err
	}
	if secretSet("TMDB_ACCESS_TOKEN") {
		if c.SonarrURL == "" {
			return errors.New("TMDB_ACCESS_TOKEN requires SONARR_URL")
		}
		c.TMDBToken, err = secret("TMDB_ACCESS_TOKEN")
		if err != nil {
			return err
		}
		if keys[c.TMDBToken] || strings.ContainsAny(c.TMDBToken, " \r\n\t") {
			return errors.New("use a separate TMDB access token")
		}
	}
	return c.loadWebhooks(keys)
}

func (c *Config) loadLimits() error {
	var err error
	days := int64(30)
	for _, opt := range []struct {
		name string
		dst  *int64
	}{
		{"MAX_FILE_BYTES", &c.MaxFileBytes},
		{"DAILY_TRANSFER_BYTES", &c.DailyBytes},
		{"MAX_QUEUE_SIZE", &c.MaxQueue},
		{"RETENTION_DAYS", &days},
	} {
		if raw := os.Getenv(opt.name); raw != "" {
			n, e := strconv.ParseInt(raw, 10, 64)
			if e != nil || n < 0 {
				return fmt.Errorf("%s must be a nonnegative integer", opt.name)
			}
			*opt.dst = n
		}
	}
	if days > 36500 {
		return errors.New("RETENTION_DAYS exceeds 36500")
	}
	c.Retention = time.Duration(days) * 24 * time.Hour
	switch cmp.Or(os.Getenv("MAX_CONCURRENT_DOWNLOADS"), "1") {
	case "1":
		c.MaxConcurrentDownloads = 1
	case "2":
		c.MaxConcurrentDownloads = 2
	default:
		return errors.New("MAX_CONCURRENT_DOWNLOADS must be 1 or 2")
	}
	c.Limits.Daily, err = transferSetting("DAILY_TRANSFER_LIMIT_GIB")
	if err != nil {
		return err
	}
	if c.DailyBytes > 0 && c.Limits.Daily > 0 {
		return errors.New("set only one of DAILY_TRANSFER_BYTES and DAILY_TRANSFER_LIMIT_GIB")
	}
	c.Limits.Reserve, err = transferSetting("MIN_TRANSFER_REMAINING_GIB")
	if err != nil {
		return err
	}
	c.ApprovalThreshold, err = transferSetting("TRANSFER_APPROVAL_THRESHOLD_GIB")
	return err
}

func readFlag(name string, dst *bool) error {
	value, err := strconv.ParseBool(cmp.Or(os.Getenv(name), "false"))
	if err != nil {
		return fmt.Errorf("%s must be true or false", name)
	}
	*dst = value
	return nil
}

func (c *Config) loadFeatures() error {
	for _, app := range []struct{ name, base, client string }{
		{"SONARR", c.SonarrURL, c.SonarrImportClient},
		{"RADARR", c.RadarrURL, c.RadarrImportClient},
	} {
		if app.client != "" && (app.base == "" || strings.TrimSpace(app.client) != app.client || strings.ContainsAny(app.client, "\r\n")) {
			return fmt.Errorf("%s_IMPORT_CLIENT_NAME requires a connected library and an exact client name", app.name)
		}
	}
	hosts, err := parsePreferredHosts(os.Getenv("PREFERRED_HOSTS"))
	if err != nil {
		return err
	}
	c.PreferredHosts = hosts
	type feature struct {
		name string
		dst  *bool
	}
	for _, opt := range []feature{
		{"ALLOW_DOWNLOAD_DELETE", &c.AllowDownloadDelete},
		{"DETAILED_LOGS", &c.DetailedLogs},
		{"DOWNLOADS_ENABLED", &c.DownloadsEnabled},
		{"HOST_FALLBACK_ENABLED", &c.HostFallbackEnabled},
		{"ARCHIVE_EXTRACTION_ENABLED", &c.ArchiveExtractionEnabled},
		{"SEASON_PACKS_ENABLED", &c.SeasonPacksEnabled},
		{"SERVER_DOWNLOADS_ENABLED", &c.ServerDownloadsEnabled},
		{"ARR_FAILURE_RECOVERY_ENABLED", &c.FailureRecoveryEnabled},
		{"ARR_IMPORT_RETRY_ENABLED", &c.ImportRetryEnabled},
		{"RSS_ENABLED", &c.RSSEnabled},
	} {
		if err := readFlag(opt.name, opt.dst); err != nil {
			return err
		}
	}
	if c.ImportRetryEnabled && c.SonarrImportClient == "" && c.RadarrImportClient == "" {
		return errors.New("ARR_IMPORT_RETRY_ENABLED requires import verification")
	}
	if c.SeasonPacksEnabled && c.SonarrURL == "" {
		return errors.New("season packs require Sonarr configuration")
	}
	for _, opt := range []feature{
		{"TVMAZE_SEASON_TITLES_ENABLED", &c.TVMazeSeasonTitles},
		{"SONARR_EPISODE_TITLE_MATCHING_ENABLED", &c.SonarrEpisodeTitles},
		{"SONARR_EPISODE_NUMBER_CORRECTION_ENABLED", &c.SonarrEpisodeCorrections},
		{"SEASON_PACK_VARIANTS_ENABLED", &c.SeasonPackVariants},
	} {
		if err := readFlag(opt.name, opt.dst); err != nil {
			return err
		}
		if *opt.dst && c.SonarrURL == "" {
			return fmt.Errorf("%s requires Sonarr configuration", opt.name)
		}
		if *opt.dst && c.DownloadsEnabled && !c.Limits.requiresQuote() {
			return fmt.Errorf("%s with downloads requires MIN_TRANSFER_REMAINING_GIB or DAILY_TRANSFER_LIMIT_GIB", opt.name)
		}
	}
	if c.SeasonPackVariants && !c.SeasonPacksEnabled {
		return errors.New("SEASON_PACK_VARIANTS_ENABLED requires SEASON_PACKS_ENABLED")
	}
	if c.SonarrEpisodeCorrections && !c.SonarrEpisodeTitles {
		return errors.New("SONARR_EPISODE_NUMBER_CORRECTION_ENABLED requires SONARR_EPISODE_TITLE_MATCHING_ENABLED")
	}
	if c.FailureRecoveryEnabled && (!c.Limits.requiresQuote() || c.SonarrURL == "" && c.RadarrURL == "") {
		return errors.New("ARR_FAILURE_RECOVERY_ENABLED requires a connected library and either MIN_TRANSFER_REMAINING_GIB or DAILY_TRANSFER_LIMIT_GIB")
	}
	for _, opt := range []struct {
		app, base string
		dst       *bool
	}{
		{"SONARR", c.SonarrURL, &c.SonarrUpgrades},
		{"RADARR", c.RadarrURL, &c.RadarrUpgrades},
	} {
		name := opt.app + "_QUALITY_UPGRADES_ENABLED"
		if err := readFlag(name, opt.dst); err != nil {
			return err
		}
		if *opt.dst && (opt.base == "" || !c.Limits.requiresQuote()) {
			return fmt.Errorf("%s requires %s configuration and either MIN_TRANSFER_REMAINING_GIB or DAILY_TRANSFER_LIMIT_GIB", name, opt.app)
		}
	}
	if c.RSSEnabled {
		if c.SonarrURL == "" && c.RadarrURL == "" {
			return errors.New("RSS discovery requires Sonarr or Radarr configuration")
		}
		c.RSSSince, err = time.Parse(time.RFC3339, os.Getenv("RSS_SINCE"))
		if err != nil {
			return errors.New("RSS_SINCE requires an RFC3339 timestamp with timezone")
		}
	}
	return nil
}

func (c *Config) normalizePaths() error {
	var err error
	for _, v := range []*string{&c.PublicURL, &c.SonarrURL, &c.RadarrURL} {
		if *v == "" {
			continue
		}
		u, e := url.Parse(*v)
		if e != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return errors.New("invalid service URL")
		}
		*v = strings.TrimRight(*v, "/")
	}
	if _, _, err = net.SplitHostPort(c.Listen); err != nil {
		return errors.New("invalid LISTEN_ADDR")
	}
	c.StatePath, err = filepath.Abs(c.StatePath)
	if err != nil {
		return err
	}
	c.DownloadDir, err = filepath.Abs(c.DownloadDir)
	return err
}

func (c *Config) loadWebhooks(keys map[string]bool) error {
	var err error
	c.WebhookLowBalance, err = transferSetting("WEBHOOK_LOW_BALANCE_GIB")
	if err != nil {
		return err
	}
	tokenSet := secretSet("WEBHOOK_TOKEN")
	if !secretSet("WEBHOOK_URL") {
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
		if keys[c.WebhookToken] || c.WebhookToken == c.TMDBToken || strings.IndexFunc(c.WebhookToken, func(r rune) bool { return r < '!' || r > '~' }) >= 0 {
			return errors.New("use a separate WEBHOOK_TOKEN with printable ASCII and no spaces")
		}
	}
	return nil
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
