package setup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/uffici-ai/uffici-companion/internal/waits"
)

// MaxAssetBytes bounds every download: a plugin tarball is kilobytes, the
// companion's own archive a few megabytes, and a server that answers with more
// is not the one we asked.
const MaxAssetBytes = 64 << 20

// ChecksumsFile is the checksum list every release publishes beside its assets:
// `<sha256 hex>  <asset name>` per line, the format `sha256sum -c` reads.
const ChecksumsFile = "checksums.txt"

// Release names one repository's release to fetch assets from.
//
// Without a token the public download URL is used, which redirects to the
// asset. With one — needed while a repository is private — the release is
// looked up through the API and the asset fetched by its API URL, because the
// public URL answers a private repository with a login page.
type Release struct {
	Owner, Repo string
	// Version pins a release (`0.1.1`); empty means the latest.
	Version string
	// Token is a GitHub token for a private repository; empty for a public one.
	// 🔴 Never logged, never printed.
	Token string
	// BaseURL is the web origin (`https://github.com`); APIURL the API origin
	// (`https://api.github.com`). Both overridable so a test serves a release
	// from loopback.
	BaseURL, APIURL string
	Client          *http.Client
	// Verifier checks the release's Sigstore signature (#3118); FetchVerified
	// refuses without one.
	Verifier SignatureVerifier
	// DevIdentity is the development switch's pattern (DevReleaseIdentityEnv),
	// replacing the official signer; empty on every real machine.
	DevIdentity string
	// ListingRetryDelay is the wait between reads of a named release's listing
	// that does not name the asset yet (#3524); zero is DefaultListingRetryDelay.
	ListingRetryDelay time.Duration
}

// ListingAttempts bounds how many times a named release's listing is read
// before its missing asset is reported (#3524): GitHub's read of a release by
// tag can lag its own publication by a little, never by a run.
const ListingAttempts = 3

// DefaultListingRetryDelay is the wait between those reads.
const DefaultListingRetryDelay = 2 * time.Second

// version is the release's version without a leading `v` — THE one place it is
// normalised (#3118 review), so a caller passing `v1.2.3` and one passing
// `1.2.3` name the same release, URL and signer, and nothing builds
// `@refs/tags/vv…`.
func (r Release) version() string {
	return strings.TrimPrefix(r.Version, "v")
}

func (r Release) base() string {
	if r.BaseURL != "" {
		return strings.TrimRight(r.BaseURL, "/")
	}
	return "https://github.com"
}

func (r Release) api() string {
	if r.APIURL != "" {
		return strings.TrimRight(r.APIURL, "/")
	}
	return "https://api.github.com"
}

func (r Release) client() *http.Client {
	if r.Client != nil {
		return r.Client
	}
	return http.DefaultClient
}

// Describe names the release for a log line or a plan: no token, no URL
// beyond the repository.
func (r Release) Describe() string {
	if r.version() == "" {
		return fmt.Sprintf("%s/%s (latest release)", r.Owner, r.Repo)
	}
	return fmt.Sprintf("%s/%s v%s", r.Owner, r.Repo, r.version())
}

// LatestVersion is the version of the repository's latest STABLE release,
// without its `v`.
//
// 🔴 Without a token it is read from the web's `releases/latest` redirect
// (`…/releases/tag/vX.Y.Z`), the way install.sh reads it (#3639): GitHub's
// anonymous API allows 60 requests an hour per address, and every machine
// behind one shared address spends the same 60. The API — which a private
// repository needs, with its token — only when a token is configured.
func (r Release) LatestVersion(ctx context.Context) (string, error) {
	if r.Token == "" {
		return r.latestFromRedirect(ctx)
	}
	if !secureOrigin(r.api()) {
		return "", fmt.Errorf("%s is not https — a token or a download over plain http is refused (loopback excepted, for tests)", r.api())
	}
	raw, err := r.get(ctx, fmt.Sprintf("%s/repos/%s/%s/releases/latest", r.api(), r.Owner, r.Repo), "application/vnd.github+json", "the latest release's listing")
	// GitHub's `releases/latest` is the newest STABLE release, and answers 404
	// while there is none (#3527): nothing to install, never a prerelease.
	if errors.Is(err, errNoSuchAsset) {
		// A private repository answers a missing or wrong token with the same
		// 404 (#3537 review): with a token configured, say it may be that.
		return "", noStableError{repo: r.Repo, withToken: true}
	}
	if err != nil {
		return "", err
	}
	var listing struct {
		TagName string `json:"tag_name"`
	}
	if err := json.Unmarshal(raw, &listing); err != nil || !strings.HasPrefix(listing.TagName, "v") {
		return "", fmt.Errorf("the latest release of %s/%s names no version tag", r.Owner, r.Repo)
	}
	return r.latestTag(listing.TagName)
}

// latestTag checks a latest release's tag: a tag that is not a release version
// would compare as 0.0.0 and read as "a downgrade" or "current" — never trusted.
func (r Release) latestTag(tag string) (string, error) {
	version := strings.TrimPrefix(tag, "v")
	if _, ok := parseVersion(version); !ok || !strings.HasPrefix(tag, "v") {
		return "", fmt.Errorf("the latest release of %s/%s is tagged %q, which is not a release version", r.Owner, r.Repo, tag)
	}
	return version, nil
}

// latestFromRedirect asks the web origin for `releases/latest` and reads the
// tag from where it redirects, without following it. With no stable release
// GitHub redirects to the list of releases instead: never a guess, and never a
// prerelease.
func (r Release) latestFromRedirect(ctx context.Context) (string, error) {
	if !secureOrigin(r.base()) {
		return "", fmt.Errorf("%s is not https — a download over plain http is refused (loopback excepted, for tests)", r.base())
	}
	page := fmt.Sprintf("%s/%s/%s/releases/latest", r.base(), r.Owner, r.Repo)
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, page, nil)
	if err != nil {
		return "", fmt.Errorf("building the request for %s: %w", r.Describe(), err)
	}
	client := *r.client()
	// The redirect itself is the answer.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetching from %s: the request failed (%s)", r.Describe(), classify(err))
	}
	_ = resp.Body.Close()
	if limited := rateLimitError(r.Describe(), resp, r.Token != ""); limited != nil {
		return "", limited
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return "", noStableError{repo: r.Repo}
	case resp.StatusCode < 300 || resp.StatusCode > 399:
		return "", answeredError(r.Describe(), resp.StatusCode)
	}
	location, err := resp.Location()
	if err != nil {
		return "", fmt.Errorf("the latest release of %s/%s redirects nowhere", r.Owner, r.Repo)
	}
	// 🔴 The redirect stays on the origin asked (#3646 review): a location on
	// another host names no release of ours. A renamed repository answers with
	// a redirect to its new name, which is refused here too — the repositories
	// read are fixed names, and a rename is a release of this program.
	if origin, err := url.Parse(r.base()); err != nil || !strings.EqualFold(location.Host, origin.Host) {
		return "", fmt.Errorf("the latest release of %s/%s redirects to another host", r.Owner, r.Repo)
	}
	segments := strings.Split(strings.Trim(location.EscapedPath(), "/"), "/")
	ours := len(segments) >= 3 && strings.EqualFold(segments[0], r.Owner) && strings.EqualFold(segments[1], r.Repo) && segments[2] == "releases"
	switch {
	case ours && len(segments) == 3:
		return "", noStableError{repo: r.Repo}
	case ours && len(segments) == 5 && segments[3] == "tag":
		return r.latestTag(segments[4])
	}
	return "", fmt.Errorf("the latest release of %s/%s redirects somewhere that names no version tag", r.Owner, r.Repo)
}

// Fetch downloads one asset by name.
func (r Release) Fetch(ctx context.Context, asset string) ([]byte, error) {
	for _, origin := range []string{r.base(), r.api()} {
		if !secureOrigin(origin) {
			return nil, fmt.Errorf("%s is not https — a token or a download over plain http is refused (loopback excepted, for tests)", origin)
		}
	}
	if r.Token == "" {
		return r.get(ctx, r.publicURL(asset), "", "the download of "+asset)
	}
	url, err := r.assetAPIURL(ctx, asset)
	if err != nil {
		return nil, err
	}
	return r.get(ctx, url, "application/octet-stream", "the download of "+asset)
}

func (r Release) publicURL(asset string) string {
	if r.version() == "" {
		return fmt.Sprintf("%s/%s/%s/releases/latest/download/%s", r.base(), r.Owner, r.Repo, asset)
	}
	return fmt.Sprintf("%s/%s/%s/releases/download/v%s/%s", r.base(), r.Owner, r.Repo, r.version(), asset)
}

// assetAPIURL resolves an asset's API URL through the release listing. A
// named release whose listing answers 404 or does not name the asset yet is
// read again, at most ListingAttempts times (#3524), before it is reported.
func (r Release) assetAPIURL(ctx context.Context, asset string) (string, error) {
	attempts := 1
	if r.version() != "" {
		attempts = ListingAttempts
	}
	delay := r.ListingRetryDelay
	if delay == 0 {
		delay = DefaultListingRetryDelay
	}
	for attempt := 1; ; attempt++ {
		url, err := r.readAssetAPIURL(ctx, asset)
		if err == nil || !errors.Is(err, errNoSuchAsset) || attempt >= attempts {
			return url, err
		}
		if err := waits.Sleep(ctx, delay); err != nil {
			return "", err
		}
	}
}

// readAssetAPIURL is one read of the release listing.
func (r Release) readAssetAPIURL(ctx context.Context, asset string) (string, error) {
	release := "latest"
	if r.version() != "" {
		release = "tags/v" + r.version()
	}
	raw, err := r.get(ctx, fmt.Sprintf("%s/repos/%s/%s/releases/%s", r.api(), r.Owner, r.Repo, release), "application/vnd.github+json", "the release listing")
	if err != nil {
		return "", err
	}
	var listing struct {
		Assets []struct {
			Name string `json:"name"`
			URL  string `json:"url"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(raw, &listing); err != nil {
		return "", fmt.Errorf("reading the release listing of %s: %w", r.Describe(), err)
	}
	for _, a := range listing.Assets {
		if a.Name == asset {
			// 🔴 The Bearer header goes wherever this URL points, so the listing
			// may only send it back to the API it came from.
			if !strings.HasPrefix(a.URL, r.api()+"/repos/") {
				return "", fmt.Errorf("the release listing of %s names an asset outside its API — refusing it", r.Describe())
			}
			return a.URL, nil
		}
	}
	if r.version() != "" {
		return "", notFound(fmt.Sprintf("%s: the release listing names no asset %s — %s", r.Describe(), asset, noAssetsYet(r.version())))
	}
	return "", notFound(fmt.Sprintf("%s has no asset named %s", r.Describe(), asset))
}

// errNoSuchAsset is what a missing release or asset is, under its sentence.
var errNoSuchAsset = errors.New("no such release or asset")

// notFoundError is a refusal whose sentence a person reads and whose kind
// code tests with errors.Is(err, errNoSuchAsset).
type notFoundError string

func notFound(sentence string) error { return notFoundError(sentence) }

func (e notFoundError) Error() string { return string(e) }

// Is makes a missing asset errNoSuchAsset.
func (e notFoundError) Is(target error) bool { return target == errNoSuchAsset }

// errAssetNotListed is a release, read and verified, whose checksum list does
// not name the asset: the release leaves it out (#3254 requirement 40).
var errAssetNotListed = errors.New("the release does not list the asset")

// unlistedError is errAssetNotListed under its sentence.
type unlistedError string

func (e unlistedError) Error() string { return string(e) }

// Is makes an unlisted asset errAssetNotListed.
func (e unlistedError) Is(target error) bool { return target == errAssetNotListed }

// noAssetsYet is the sentence for a named release whose assets are missing.
func noAssetsYet(version string) string {
	return fmt.Sprintf("release v%s has no assets yet — a release's files are published a few minutes after it is tagged; try again in a few minutes", version)
}

// get fetches one URL; what names the request in a 404's sentence (#3524), so
// a person reading it knows WHICH read failed: the listing, or a download.
func (r Release) get(ctx context.Context, url, accept, what string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("building the request for %s: %w", r.Describe(), err)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if r.Token != "" {
		// Go drops Authorization on a redirect to another host, which is what a
		// pre-signed asset redirect expects.
		req.Header.Set("Authorization", "Bearer "+r.Token)
	}
	resp, err := r.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching from %s: the request failed (%s)", r.Describe(), classify(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		if r.version() != "" {
			// 🔴 A release's assets are built a few minutes AFTER its tag (#2382),
			// and a gateway names a version the moment it deploys: a machine
			// upgrading in that window gets here. Say which version it waited for.
			return nil, notFound(fmt.Sprintf("%s: %s answered 404 — %s", r.Describe(), what, noAssetsYet(r.version())))
		}
		return nil, notFound(fmt.Sprintf("%s: %s answered 404 — there is no stable release yet, or its files are not published yet (they appear a few minutes after it is tagged); to install a prerelease, name it with --version <v>", r.Describe(), what))
	}
	if limited := rateLimitError(r.Describe(), resp, r.Token != ""); limited != nil {
		return nil, limited
	}
	if resp.StatusCode != http.StatusOK {
		return nil, answeredError(r.Describe(), resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxAssetBytes+1))
	if err != nil {
		return nil, fmt.Errorf("reading from %s: %w", r.Describe(), err)
	}
	if len(body) > MaxAssetBytes {
		return nil, fmt.Errorf("an asset of %s is larger than %d bytes, which no release of ours is", r.Describe(), MaxAssetBytes)
	}
	return body, nil
}

// ErrRateLimited is GitHub refusing a read for its rate limit (#3639): GitHub
// allows a network a fixed number of reads without a GitHub account each hour,
// and every machine behind one shared address spends the same allowance.
var ErrRateLimited = errors.New("GitHub's rate limit")

// RateLimitedSays is the words every rate-limit sentence carries — the version
// moves check matches them (#3640), so it never mistakes another 403 for one.
const RateLimitedSays = "limit on reads without a GitHub account was reached for this network"

type rateLimitedError string

func (e rateLimitedError) Error() string { return string(e) }

// Is makes a rate-limited read ErrRateLimited.
func (e rateLimitedError) Is(target error) bool { return target == ErrRateLimited }

// rateLimitError reads a 403 or 429 as GitHub's rate limit only when GitHub
// says so: no reads left this hour (`X-RateLimit-Remaining: 0`), or a
// `Retry-After` (its shorter, secondary limit), or a 429. When to try again
// comes from those headers and is never guessed: without one, it says "later".
func rateLimitError(describe string, resp *http.Response, withToken bool) error {
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
		return nil
	}
	hourly := resp.Header.Get("X-RateLimit-Remaining") == "0"
	retryAfter := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if !hourly && retryAfter == "" && resp.StatusCode != http.StatusTooManyRequests {
		return nil
	}
	when := "try again later"
	if seconds, err := strconv.ParseInt(retryAfter, 10, 64); err == nil && seconds >= 0 {
		when = "try again in " + inDuration(seconds)
	} else if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil && reset > 0 && hourly {
		when = "try again after " + time.Unix(reset, 0).UTC().Format("15:04 UTC")
	}
	kind := "rate"
	if hourly {
		kind = "hourly"
	}
	if withToken {
		// A token reads on its own, larger allowance (#3646 review): the
		// sentence names the token, never the network's anonymous reads.
		return rateLimitedError(fmt.Sprintf("fetching from %s answered %d: GitHub's %s %s — %s", describe, resp.StatusCode, kind, RateLimitedTokenSays, when))
	}
	return rateLimitedError(fmt.Sprintf("fetching from %s answered %d: GitHub's %s %s — %s", describe, resp.StatusCode, kind, RateLimitedSays, when))
}

// RateLimitedTokenSays is the limit's words when UFFICI_GITHUB_TOKEN was sent.
const RateLimitedTokenSays = "limit for UFFICI_GITHUB_TOKEN was reached"

// answeredError is a status other than 200 that is not GitHub's rate limit.
// A 403 says so in words (#3646 review), so it never reads as the bare
// "answered 403" a release before #3639 said for the limit too.
func answeredError(describe string, status int) error {
	if status == http.StatusForbidden || status == http.StatusTooManyRequests {
		return fmt.Errorf("fetching from %s answered %d, which is not GitHub's rate limit", describe, status)
	}
	return fmt.Errorf("fetching from %s answered %d", describe, status)
}

// inDuration says a wait in seconds the way a person reads it.
func inDuration(seconds int64) string {
	switch {
	case seconds < 120:
		return fmt.Sprintf("%d seconds", seconds)
	default:
		return fmt.Sprintf("%d minutes", (seconds+59)/60)
	}
}

// secureOrigin admits https anywhere and plain http on loopback only, where a
// test serves a release from the same machine.
func secureOrigin(origin string) bool {
	parsed, err := url.Parse(origin)
	// 🔴 No user name either (#3118 review): `…@host` reads as another host to
	// anyone checking the origin by eye, and the install line refuses it too.
	if err != nil || parsed.Host == "" || parsed.User != nil {
		return false
	}
	if parsed.Scheme == "https" {
		return true
	}
	// 🔴 The HOST, compared exactly: a prefix match admitted
	// `http://localhost.attacker.test` and `http://127.0.0.1.nip.io`, which would carry
	// the token in the clear to whoever answers them.
	switch parsed.Hostname() {
	case "127.0.0.1", "localhost", "::1":
		return parsed.Scheme == "http"
	}
	return false
}

// classify keeps a transport error's kind and drops its text: an error from
// the HTTP stack embeds the URL, and a URL is not something to print twice.
func classify(err error) string {
	var netErr interface{ Timeout() bool }
	if errors.As(err, &netErr) && netErr.Timeout() {
		return "timeout"
	}
	return "unreachable"
}

// FetchVerified downloads an asset and checks it against the release's
// checksum list, AFTER checking the release's signature (#3118). A missing
// entry is a refusal: an asset the release did not vouch for is not installed.
//
// 🔴 The signature comes first: the checksum list is trusted only once its own
// bundle (`checksums.txt.sigstore.json`) proves Uffici's release workflow
// signed exactly those bytes, at this release's tag. A release that signs its
// assets one by one instead (a plugin's, today) is held to the asset's own
// bundle, by the same signer, before the asset is returned. A release with
// neither is refused — never a warning, never installed.
func (r Release) FetchVerified(ctx context.Context, asset string) ([]byte, error) {
	body, _, err := r.FetchSigned(ctx, asset)
	return body, err
}

// FetchSigned is FetchVerified that also returns the release version the
// signature was made at — the version of a release fetched by the latest path,
// which whatever the asset claims about itself must then equal.
func (r Release) FetchSigned(ctx context.Context, asset string) ([]byte, string, error) {
	want, err := r.signer()
	if err != nil {
		return nil, "", err
	}
	sums, err := r.Fetch(ctx, ChecksumsFile)
	if err != nil {
		return nil, "", err
	}
	sumsBundle, err := r.Fetch(ctx, ChecksumsFile+BundleSuffix)
	signedList := err == nil
	if err != nil && !errors.Is(err, errNoSuchAsset) {
		return nil, "", err
	}
	version := ""
	if signedList {
		if version, err = r.verifySignature(ctx, ChecksumsFile, sumsBundle, sums, want); err != nil {
			return nil, "", err
		}
	}
	expected, err := ParseChecksums(sums)
	if err != nil {
		return nil, "", fmt.Errorf("%s of %s: %w", ChecksumsFile, r.Describe(), err)
	}
	wantSum, ok := expected[asset]
	if !ok {
		return nil, "", unlistedError(fmt.Sprintf("%s of %s does not list %s — refusing an asset the release did not vouch for", ChecksumsFile, r.Describe(), asset))
	}
	body, err := r.Fetch(ctx, asset)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(body)
	if got := hex.EncodeToString(sum[:]); got != wantSum {
		return nil, "", fmt.Errorf("%s from %s does not match its published checksum — refusing to install it", asset, r.Describe())
	}
	if !signedList {
		assetBundle, err := r.Fetch(ctx, asset+BundleSuffix)
		if errors.Is(err, errNoSuchAsset) {
			return nil, "", fmt.Errorf("%s carries no signature — neither %s nor %s — refusing an unsigned release", r.Describe(), ChecksumsFile+BundleSuffix, asset+BundleSuffix)
		}
		if err != nil {
			return nil, "", err
		}
		if version, err = r.verifySignature(ctx, asset, assetBundle, body, want); err != nil {
			return nil, "", err
		}
	}
	return body, version, nil
}

// ParseChecksums reads `<hex>  <name>` lines. Blank lines are skipped;
// anything else is a refusal.
func ParseChecksums(raw []byte) (map[string]string, error) {
	out := map[string]string{}
	for i, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 || len(fields[0]) != 64 {
			return nil, fmt.Errorf("line %d is not `<sha256> <name>`", i+1)
		}
		if _, err := hex.DecodeString(fields[0]); err != nil {
			return nil, fmt.Errorf("line %d is not a hex checksum", i+1)
		}
		out[strings.TrimPrefix(fields[1], "*")] = strings.ToLower(fields[0])
	}
	if len(out) == 0 {
		return nil, errors.New("lists nothing")
	}
	return out, nil
}
