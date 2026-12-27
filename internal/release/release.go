// Package release discovers Talos releases and picks the one an auto-update should roll out.
package release

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"

	utilversion "k8s.io/apimachinery/pkg/util/version"
)

const (
	// DefaultURL lists the Talos GitHub releases, newest first.
	DefaultURL = "https://api.github.com/repos/siderolabs/talos/releases?per_page=50"

	// AllowPatch only permits updates within the current minor version.
	AllowPatch = "patch"
	// AllowMinor additionally permits stepping to the next minor version.
	AllowMinor = "minor"

	// The release notes make 100 releases ~10MB.
	maxResponseBytes = 32 << 20
)

// Release is a published stable Talos release.
type Release struct {
	Version     Version
	PublishedAt time.Time
	// Body is the release notes in GitHub markdown.
	Body string
	// URL is the GitHub page of the release.
	URL string
}

// Fetcher lists releases from the GitHub releases API anonymously.
type Fetcher struct {
	HTTPClient *http.Client
	// URL defaults to DefaultURL.
	URL string
}

type githubRelease struct {
	TagName     string    `json:"tag_name"`
	Draft       bool      `json:"draft"`
	Prerelease  bool      `json:"prerelease"`
	PublishedAt time.Time `json:"published_at"`
	Body        string    `json:"body"`
	HTMLURL     string    `json:"html_url"`
}

// List returns the stable releases; drafts, prereleases and unparsable tags are skipped.
func (f *Fetcher) List(ctx context.Context) ([]Release, error) {
	url := f.URL
	if url == "" {
		url = DefaultURL
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "kangal-patch")

	resp, err := f.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch releases: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("releases endpoint returned status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to read releases: %w", err)
	}
	if len(body) > maxResponseBytes {
		return nil, fmt.Errorf("releases response exceeds %d bytes", maxResponseBytes)
	}

	var raw []githubRelease
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("failed to decode releases: %w", err)
	}

	releases := make([]Release, 0, len(raw))
	for _, r := range raw {
		if r.Draft || r.Prerelease {
			continue
		}
		v, err := ParseVersion(r.TagName)
		if err != nil || v.PreRelease() != "" {
			continue
		}
		releases = append(releases, Release{Version: v, PublishedAt: r.PublishedAt, Body: r.Body, URL: r.HTMLURL})
	}
	return releases, nil
}

// Result is the outcome of Select.
type Result struct {
	// Latest is the newest stable release, regardless of age or allow.
	Latest *Release
	// Target is the release to roll out now, nil if there is nothing to do.
	Target *Release
	// Pending is a newer allowed release that is still younger than minAge.
	Pending *Release
	// Held maps the versions old enough but refused by the gate, and newer than Target, to the reason.
	Held map[string]string
	// Evidence is what the gate reported for Target.
	Evidence string
}

// Gate is an extra condition a release must meet. It returns a non-empty held reason to refuse
// the version, otherwise optional evidence for why it passed.
type Gate func(Version) (held, evidence string)

// Select picks the newest release that is newer than current, permitted by allow, at least minAge
// old at now, and passed by gate (nil passes everything). Versions (formatted by Version.String) in
// exclude are never chosen. The gate is asked newest first and only until a release passes, so a
// gate that calls out is not asked about releases that would be superseded anyway.
func Select(releases []Release, current Version, allow string, minAge time.Duration, now time.Time, exclude map[string]bool, gate Gate) Result {
	var res Result
	var eligible []*Release

	for i := range releases {
		r := &releases[i]
		if res.Latest == nil || r.Version.Compare(res.Latest.Version) > 0 {
			res.Latest = r
		}

		if exclude[r.Version.String()] || !Permitted(current, r.Version, allow) {
			continue
		}

		if now.Sub(r.PublishedAt) >= minAge {
			eligible = append(eligible, r)
		} else if res.Pending == nil || r.Version.Compare(res.Pending.Version) > 0 {
			res.Pending = r
		}
	}

	slices.SortFunc(eligible, func(a, b *Release) int { return b.Version.Compare(a.Version) })
	for _, r := range eligible {
		var evidence string
		if gate != nil {
			var held string
			if held, evidence = gate(r.Version); held != "" {
				if res.Held == nil {
					res.Held = map[string]string{}
				}
				res.Held[r.Version.String()] = held
				continue
			}
		}
		res.Target, res.Evidence = r, evidence
		break
	}

	if res.Pending != nil && res.Target != nil && res.Pending.Version.Compare(res.Target.Version) <= 0 {
		res.Pending = nil
	}
	return res
}

// Permitted reports whether allow lets current move to candidate.
func Permitted(current, candidate Version, allow string) bool {
	if candidate.Compare(current) <= 0 || candidate.Major() != current.Major() {
		return false
	}
	if allow == AllowMinor {
		return candidate.Minor() <= current.Minor()+1
	}
	return candidate.Minor() == current.Minor()
}

// Version is a parsed Talos version such as v1.14.8 or v1.14.0-beta.0.
type Version struct{ *utilversion.Version }

// ParseVersion parses "vMAJOR.MINOR.PATCH[-pre]"; the leading "v" is optional.
func ParseVersion(s string) (Version, error) {
	v, err := utilversion.ParseSemantic(s)
	return Version{v}, err
}

// Compare returns -1, 0 or 1. A prerelease sorts before its stable release.
func (v Version) Compare(o Version) int {
	switch {
	case v.LessThan(o.Version):
		return -1
	case v.GreaterThan(o.Version):
		return 1
	}
	return 0
}

// String formats the version with a leading "v".
func (v Version) String() string { return "v" + v.Version.String() }
