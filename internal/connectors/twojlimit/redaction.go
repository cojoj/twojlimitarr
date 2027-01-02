package twojlimit

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"fetchbay/internal/upstream"
)

var linkPattern = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*(?::|%3a)(?:/|%2f){2}\S+`)

// With detailed logs enabled, provider messages are logged for diagnosis. Links and anything echoing the account are removed first.
// The provider's format is undocumented, so this is best effort.
func (p *Client) redact(raw json.RawMessage) string {
	s := string(raw)
	var value any
	if json.Unmarshal(raw, &value) == nil {
		s = flatten(value)
	}
	// Control characters go first, or one placed inside a credential would hide it from the match below.
	s = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, s)
	s = linkPattern.ReplaceAllString(s, "[link]")
	for _, secret := range []string{p.password, p.token, p.username} {
		if secret == "" {
			continue
		}
		escaped, _ := json.Marshal(secret)
		for _, form := range []string{secret, url.QueryEscape(secret), url.PathEscape(secret), strings.Trim(string(escaped), `"`)} {
			s = regexp.MustCompile("(?i)"+regexp.QuoteMeta(form)).ReplaceAllString(s, "[redacted]")
		}
	}
	return upstream.Printable(s, 200)
}

// flatten renders a JSON value as plain text, so no escape sequence can hide a link or credential.
func flatten(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case []any:
		parts := make([]string, len(v))
		for i, item := range v {
			parts[i] = flatten(item)
		}
		return strings.Join(parts, ", ")
	case map[string]any:
		parts := make([]string, 0, len(v))
		for _, key := range slices.Sorted(maps.Keys(v)) {
			parts = append(parts, key+": "+flatten(v[key]))
		}
		return strings.Join(parts, ", ")
	}
	return fmt.Sprint(value)
}
