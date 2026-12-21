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
	Listen, PublicURL, StatePath, DownloadDir, SonarrURL, FFprobe string
	Username, Password, APIKey, SonarrKey                         string
	SearchKey, DownloadKey                                        string
	AllowDownloadDelete, DetailedLogs                             bool
	MaxFileBytes, DailyBytes, MaxQueue                            int64
	Retention                                                     time.Duration
	DownloadsEnabled, RSSEnabled                                  bool
	RSSSince                                                      time.Time
	Limits                                                        TransferLimits
}

func LoadConfig() (Config, error) {
	c := Config{Listen: env("LISTEN_ADDR", "127.0.0.1:8486"), PublicURL: env("PUBLIC_URL", "http://127.0.0.1:8486"), StatePath: env("STATE_PATH", "./state/adapter-go.db"), DownloadDir: env("DOWNLOAD_DIR", "./downloads"), SonarrURL: env("SONARR_URL", ""), FFprobe: os.Getenv("FFPROBE_PATH")}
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
	if c.SonarrURL != "" || os.Getenv("SONARR_API_KEY") != "" || os.Getenv("SONARR_API_KEY_FILE") != "" {
		if c.SonarrURL == "" {
			return c, errors.New("SONARR_URL is required with Sonarr credentials")
		}
		c.SonarrKey, err = secret("SONARR_API_KEY")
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
	if c.APIKey == c.SonarrKey {
		return c, errors.New("use separate credentials for Sonarr and the adapter")
	}
	keys := map[string]bool{c.APIKey: true, c.SonarrKey: true}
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
	c.DownloadsEnabled, err = flag("DOWNLOADS_ENABLED")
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
	c.RSSEnabled, err = flag("RSS_ENABLED")
	if err != nil {
		return c, err
	}
	if c.RSSEnabled {
		if c.SonarrURL == "" {
			return c, errors.New("RSS discovery requires optional Sonarr configuration")
		}
		c.RSSSince, err = time.Parse(time.RFC3339, os.Getenv("RSS_SINCE"))
		if err != nil {
			return c, errors.New("RSS_SINCE requires an RFC3339 timestamp with timezone")
		}
	}
	for _, v := range []string{c.PublicURL, c.SonarrURL} {
		if v == "" {
			continue
		}
		u, e := url.Parse(v)
		if e != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return c, errors.New("invalid service URL")
		}
	}
	if _, _, err = net.SplitHostPort(c.Listen); err != nil {
		return c, errors.New("invalid LISTEN_ADDR")
	}
	c.PublicURL = strings.TrimRight(c.PublicURL, "/")
	c.SonarrURL = strings.TrimRight(c.SonarrURL, "/")
	c.StatePath, err = filepath.Abs(c.StatePath)
	if err != nil {
		return c, err
	}
	c.DownloadDir, err = filepath.Abs(c.DownloadDir)
	return c, err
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
