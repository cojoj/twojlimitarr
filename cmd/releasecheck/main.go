// Command releasecheck lets the release workflow continue only when the version
// has neither a Git tag nor a published image. Anything short of a confirmed
// absence fails, so an unreachable or refusing service can never lead to an overwrite.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

var (
	versionPattern = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-beta\.[0-9]+)?$`)
	repoPattern    = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]*[A-Za-z0-9_-][A-Za-z0-9._-]*$`)
	codePattern    = regexp.MustCompile(`^[A-Z_]{1,40}$`)
)

const manifestTypes = "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"

type check struct {
	client   *http.Client
	api      string
	registry string
	realm    string
	service  string
	repo     string
	version  string
	name     string
	tag      string
	user     string
	token    string
}

func main() {
	c, e := configure(os.Getenv)
	if e == nil {
		e = c.confirmAbsent(context.Background())
	}
	if e != nil {
		fmt.Fprintln(os.Stderr, "release check failed:", e)
		os.Exit(1)
	}
	fmt.Println("version has no tag and no image")
}

func configure(getenv func(string) string) (check, error) {
	c := check{
		// Credentials are never forwarded to a redirect target; a redirect is an unexpected answer.
		client:   &http.Client{Timeout: 20 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		api:      "https://api.github.com",
		registry: "https://ghcr.io",
		realm:    "https://ghcr.io/token",
		service:  "ghcr.io",
		repo:     getenv("GH_REPO"),
		version:  getenv("VERSION"),
		user:     getenv("GITHUB_ACTOR"),
		token:    getenv("GH_TOKEN"),
	}
	c.name, c.tag = strings.ToLower(c.repo), c.version
	switch {
	case !versionPattern.MatchString(c.version):
		return c, errors.New("VERSION is not a release version")
	case !repoPattern.MatchString(c.repo):
		return c, errors.New("GH_REPO is not an owner/name repository")
	case getenv("IMAGE") != "ghcr.io/"+c.name+":"+c.tag:
		return c, errors.New("IMAGE is not this repository's ghcr.io image for VERSION")
	case c.user == "" || c.token == "":
		return c, errors.New("GITHUB_ACTOR and GH_TOKEN are required")
	}
	return c, nil
}

func (c check) confirmAbsent(ctx context.Context) error {
	if exists, e := c.tagExists(ctx); e != nil {
		return fmt.Errorf("could not confirm that the tag is absent: %w", e)
	} else if exists {
		return errors.New("version already has a tag; choose a new version")
	}
	if exists, e := c.imageExists(ctx); e != nil {
		return fmt.Errorf("could not confirm that the image is absent: %w", e)
	} else if exists {
		return errors.New("version already has an image; choose a new version")
	}
	return nil
}

// tagExists lists matching references, so a missing tag is a successful empty answer and never an error status.
func (c check) tagExists(ctx context.Context) (bool, error) {
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, c.api+"/repos/"+c.repo+"/git/matching-refs/tags/v"+c.version+"?per_page=100", nil)
	if e != nil {
		return false, errors.New("invalid GitHub request")
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, e := c.client.Do(req)
	if e != nil {
		return false, errors.New("GitHub did not answer")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("GitHub answered HTTP %d", resp.StatusCode)
	}
	var refs []struct {
		Ref string `json:"ref"`
	}
	if decode(resp.Body, &refs) != nil || refs == nil {
		return false, errors.New("GitHub answered with an unexpected body")
	}
	exists := false
	for _, ref := range refs {
		if ref.Ref == "" {
			return false, errors.New("GitHub answered with an unexpected body")
		}
		// The endpoint also returns tags that merely start with the name.
		exists = exists || ref.Ref == "refs/tags/v"+c.version
	}
	if !exists && strings.Contains(resp.Header.Get("Link"), `rel="next"`) {
		return false, errors.New("GitHub answered with an incomplete list")
	}
	return exists, nil
}

// imageExists asks with the workflow credentials only, so an absence is never an anonymous answer.
func (c check) imageExists(ctx context.Context) (bool, error) {
	token, e := c.registryToken(ctx)
	if e != nil {
		return false, e
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, c.registry+"/v2/"+c.name+"/manifests/"+c.tag, nil)
	if e != nil {
		return false, errors.New("invalid registry request")
	}
	req.Header.Set("Accept", manifestTypes)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, e := c.client.Do(req)
	if e != nil {
		return false, errors.New("registry did not answer")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return true, nil
	}
	codes := errorCodes(resp.Body)
	if resp.StatusCode == http.StatusNotFound && len(codes) > 0 {
		absent := true
		for _, code := range codes {
			absent = absent && (code == "MANIFEST_UNKNOWN" || code == "NAME_UNKNOWN")
		}
		if absent {
			return false, nil
		}
	}
	return false, fmt.Errorf("registry answered HTTP %d %s", resp.StatusCode, describe(codes))
}

// registryToken exchanges the workflow credentials at the registry's fixed login address.
// Challenges from the registry are not followed, so the credentials cannot be sent anywhere else.
func (c check) registryToken(ctx context.Context) (string, error) {
	query := url.Values{"scope": {"repository:" + c.name + ":pull"}, "service": {c.service}}
	req, e := http.NewRequestWithContext(ctx, http.MethodGet, c.realm+"?"+query.Encode(), nil)
	if e != nil {
		return "", errors.New("invalid registry login request")
	}
	req.SetBasicAuth(c.user, c.token)
	resp, e := c.client.Do(req)
	if e != nil {
		return "", errors.New("registry login did not answer")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("registry login answered HTTP %d %s", resp.StatusCode, describe(errorCodes(resp.Body)))
	}
	var granted struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if decode(resp.Body, &granted) != nil {
		return "", errors.New("registry login answered with an unexpected body")
	}
	if granted.Token == "" {
		granted.Token = granted.AccessToken
	}
	if granted.Token == "" {
		return "", errors.New("registry login returned no token")
	}
	return granted.Token, nil
}

// decode accepts exactly one JSON document of a bounded size.
func decode(body io.Reader, into any) error {
	const limit = 1 << 20
	data, e := io.ReadAll(io.LimitReader(body, limit+1))
	if e != nil {
		return e
	}
	if len(data) > limit {
		return errors.New("answer is too large")
	}
	return json.Unmarshal(data, into)
}

// errorCodes returns the registry's structured error codes, or nil when the body does not follow that format.
func errorCodes(body io.Reader) []string {
	var failure struct {
		Errors []struct {
			Code string `json:"code"`
		} `json:"errors"`
	}
	if decode(body, &failure) != nil {
		return nil
	}
	codes := make([]string, 0, len(failure.Errors))
	for _, item := range failure.Errors {
		if !codePattern.MatchString(item.Code) {
			return nil
		}
		codes = append(codes, item.Code)
	}
	return codes
}

func describe(codes []string) string {
	if len(codes) == 0 {
		return "without an error code"
	}
	return "(" + strings.Join(codes, ", ") + ")"
}
