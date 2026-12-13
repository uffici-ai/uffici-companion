package setup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// releaseVersion is a release version read whole: MAJOR.MINOR.PATCH and its
// prerelease identifiers (`dev.426`, `rc.1`), ordered by semver's precedence
// (#3527). parseVersion ranks every prerelease of one release alike, which is
// right for "is this newer than that release" and wrong for "which build came
// before this one": `-dev.425` and `-dev.426` are different builds.
type releaseVersion struct {
	core [3]int
	pre  []string
}

// readReleaseVersion reads v (a leading `v` allowed); ok is false for anything
// parseVersion refuses, the development build included.
func readReleaseVersion(v string) (releaseVersion, bool) {
	if _, ok := parseVersion(v); !ok {
		return releaseVersion{}, false
	}
	core, pre, _ := strings.Cut(strings.TrimPrefix(v, "v"), "-")
	var out releaseVersion
	for i, part := range strings.Split(core, ".") {
		out.core[i], _ = strconv.Atoi(part)
	}
	if pre != "" {
		out.pre = strings.Split(pre, ".")
	}
	return out, true
}

// prerelease reports whether v is a prerelease (a dev train, an rc).
func (v releaseVersion) prerelease() bool { return len(v.pre) > 0 }

// compare orders two release versions by semver's precedence: the core, then a
// prerelease before its release, then identifier by identifier — numbers by
// value, words by their bytes, a number before a word, fewer before more.
func (v releaseVersion) compare(o releaseVersion) int {
	for i := range v.core {
		if c := compareInt(v.core[i], o.core[i]); c != 0 {
			return c
		}
	}
	switch {
	case !v.prerelease() && !o.prerelease():
		return 0
	case !v.prerelease():
		return 1
	case !o.prerelease():
		return -1
	}
	for i := 0; i < len(v.pre) && i < len(o.pre); i++ {
		a, aErr := strconv.Atoi(v.pre[i])
		b, bErr := strconv.Atoi(o.pre[i])
		var c int
		switch {
		case aErr == nil && bErr == nil:
			c = compareInt(a, b)
		case aErr == nil:
			c = -1
		case bErr == nil:
			c = 1
		default:
			c = strings.Compare(v.pre[i], o.pre[i])
		}
		if c != 0 {
			return c
		}
	}
	return compareInt(len(v.pre), len(o.pre))
}

func compareInt(a, b int) int {
	switch {
	case a > b:
		return 1
	case a < b:
		return -1
	}
	return 0
}

// CompareReleaseVersions orders a and b (1, 0, -1); ok is false when either is
// not a release version.
func CompareReleaseVersions(a, b string) (int, bool) {
	x, okA := readReleaseVersion(a)
	y, okB := readReleaseVersion(b)
	if !okA || !okB {
		return 0, false
	}
	return x.compare(y), true
}

// IsPrerelease reports whether v is a prerelease version.
func IsPrerelease(v string) bool {
	parsed, ok := readReleaseVersion(v)
	return ok && parsed.prerelease()
}

// ErrNoStableRelease is a repository with no stable release yet: a bare run has
// nothing to install, and never falls back to a prerelease (#3527).
var ErrNoStableRelease = errors.New("no stable release")

type noStableError struct {
	repo      string
	withToken bool
}

func (e noStableError) Error() string {
	if e.withToken {
		return fmt.Sprintf("no stable release of %s exists yet, or UFFICI_GITHUB_TOKEN cannot read it — check the token, or name the build to install with --version <v> (uffici upgrade, uffici setup or the installer), or UFFICI_VERSION=<v> in front of the installer", e.repo)
	}
	return fmt.Sprintf("no stable release of %s exists yet — name the build to install with --version <v> (uffici upgrade, uffici setup or the installer), or UFFICI_VERSION=<v> in front of the installer", e.repo)
}

func (e noStableError) Is(target error) bool { return target == ErrNoStableRelease }

// ErrNoEarlierRelease is a downgrade from the first release there is.
var ErrNoEarlierRelease = errors.New("no earlier release")

type firstReleaseError struct{ version string }

func (e firstReleaseError) Error() string {
	return fmt.Sprintf("%s is the first release; there is nothing to go back to", e.version)
}

func (e firstReleaseError) Is(target error) bool { return target == ErrNoEarlierRelease }

// listedRelease is one entry of a repository's release listing.
type listedRelease struct {
	TagName    string `json:"tag_name"`
	Prerelease bool   `json:"prerelease"`
	Draft      bool   `json:"draft"`
}

// releasesPerPage is the listing's page size, GitHub's largest.
const releasesPerPage = 100

// releasesMaxPages bounds the listing: a repository with more than ten
// thousand releases is not one this reads.
const releasesMaxPages = 100

// ReleaseVersions reads the repository's whole release listing, paged, and
// answers every published release's version — drafts, tags that are not release
// versions, and a prerelease flag its tag does not carry left out. A listing
// longer than releasesMaxPages is an error, never a partial answer.
func (r Release) ReleaseVersions(ctx context.Context) ([]string, error) {
	if !secureOrigin(r.api()) {
		return nil, fmt.Errorf("%s is not https — a token or a download over plain http is refused (loopback excepted, for tests)", r.api())
	}
	var out []string
	for page := 1; page <= releasesMaxPages; page++ {
		raw, err := r.get(ctx, fmt.Sprintf("%s/repos/%s/%s/releases?per_page=%d&page=%d", r.api(), r.Owner, r.Repo, releasesPerPage, page), "application/vnd.github+json", "the release listing")
		if errors.Is(err, ErrRateLimited) {
			// The limit's own sentence says when; "a minute" would be a guess.
			return nil, fmt.Errorf("reading the releases of %s/%s: %w", r.Owner, r.Repo, err)
		}
		if err != nil {
			return nil, fmt.Errorf("reading the releases of %s/%s: %w — try again in a minute", r.Owner, r.Repo, err)
		}
		var listing []listedRelease
		if err := json.Unmarshal(raw, &listing); err != nil {
			return nil, fmt.Errorf("the releases of %s/%s are not a release listing — try again in a minute", r.Owner, r.Repo)
		}
		for _, entry := range listing {
			version := strings.TrimPrefix(entry.TagName, "v")
			if entry.Draft || !strings.HasPrefix(entry.TagName, "v") || !IsReleaseVersion(version) {
				continue
			}
			// A prerelease flag the tag does not carry is still the listing's word.
			if entry.Prerelease && !IsPrerelease(version) {
				continue
			}
			out = append(out, version)
		}
		if len(listing) < releasesPerPage {
			return out, nil
		}
	}
	return nil, fmt.Errorf("the releases of %s/%s run past %d pages — more than this reads", r.Owner, r.Repo, releasesMaxPages)
}

// PreviousRelease is the release a downgrade goes to (#3527): the newest listed
// version older than installed. From a stable release only stable releases are
// candidates; from a prerelease (a dev train under test) every build is, so a
// downgrade goes one build back. Never computed by decrementing a number.
func (r Release) PreviousRelease(ctx context.Context, installed string) (string, error) {
	have, ok := readReleaseVersion(installed)
	if !ok {
		return "", fmt.Errorf("%s is a development build, not a release — reinstall a release to downgrade from it", installed)
	}
	listed, err := r.ReleaseVersions(ctx)
	if err != nil {
		return "", err
	}
	best, found := releaseVersion{}, ""
	for _, version := range listed {
		candidate, _ := readReleaseVersion(version)
		if candidate.prerelease() && !have.prerelease() {
			continue
		}
		if candidate.compare(have) < 0 && (found == "" || candidate.compare(best) > 0) {
			best, found = candidate, version
		}
	}
	if found == "" {
		return "", firstReleaseError{version: installed}
	}
	return found, nil
}
