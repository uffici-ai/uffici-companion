package setup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestCompareReleaseVersionsOrdersBuildsOfOneRelease(t *testing.T) {
	ordered := []string{
		"0.25.0", "0.26.0-dev.9", "0.26.0-dev.10", "0.26.0-dev.425", "0.26.0-dev.426",
		"0.26.0-rc.1", "0.26.0-rc.2", "0.26.0", "v0.26.1", "1.0.0",
	}
	for i := range ordered {
		for j := range ordered {
			got, ok := CompareReleaseVersions(ordered[i], ordered[j])
			if !ok {
				t.Fatalf("%s or %s not read", ordered[i], ordered[j])
			}
			if want := compareInt(i, j); got != want {
				t.Errorf("compare(%s, %s) = %d, want %d", ordered[i], ordered[j], got, want)
			}
		}
	}
	if _, ok := CompareReleaseVersions("dev", "1.0.0"); ok {
		t.Error("a development build compared as a release")
	}
	if !IsPrerelease("0.26.0-dev.426") || IsPrerelease("0.26.0") || IsPrerelease("dev") {
		t.Error("IsPrerelease")
	}
}

// listing serves one repository's paged release listing.
func listing(t *testing.T, releases []listedRelease, status int) (*httptest.Server, *[]string) {
	t.Helper()
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.RequestURI())
		if status != 0 {
			http.Error(w, "nope", status)
			return
		}
		// The web's redirect (#3639): to the latest stable tag, else the list.
		if r.URL.Path == "/uffici-ai/x/releases/latest" {
			for _, rel := range releases {
				if !rel.Prerelease && !rel.Draft {
					http.Redirect(w, r, "/uffici-ai/x/releases/tag/"+rel.TagName, http.StatusFound)
					return
				}
			}
			http.Redirect(w, r, "/uffici-ai/x/releases", http.StatusFound)
			return
		}
		if r.URL.Path == "/repos/uffici-ai/x/releases/latest" {
			for _, rel := range releases {
				if !rel.Prerelease && !rel.Draft {
					_ = json.NewEncoder(w).Encode(rel)
					return
				}
			}
			http.NotFound(w, r)
			return
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		from := (page - 1) * per
		end := min(from+per, len(releases))
		if from > len(releases) {
			from = end
		}
		_ = json.NewEncoder(w).Encode(releases[from:end])
	}))
	t.Cleanup(srv.Close)
	return srv, &asked
}

func rel(tag string, pre bool) listedRelease { return listedRelease{TagName: tag, Prerelease: pre} }

func TestPreviousReleaseIsTheNewestOlderListedVersion(t *testing.T) {
	releases := []listedRelease{
		// Newest first, as GitHub lists by date — the choice reads versions, never order.
		rel("v1.3.0-dev.7", true), rel("v1.2.0", false), rel("v1.3.0", false), rel("v1.3.0-rc.1", true),
		rel("v1.2.0-dev.5", true), {TagName: "v1.2.5", Draft: true}, rel("v1.1.0", false), rel("not-a-version", false),
	}
	srv, _ := listing(t, releases, 0)
	r := Release{Owner: "uffici-ai", Repo: "x", APIURL: srv.URL, BaseURL: srv.URL, Client: srv.Client()}
	for installed, want := range map[string]string{
		"1.3.0":       "1.2.0", // stable: prereleases and the draft 1.2.5 skipped
		"1.2.0":       "1.1.0",
		"1.3.0-dev.8": "1.3.0-dev.7", // a dev train goes one build back
		"1.3.0-dev.7": "1.2.0",       // the build before it is 1.2.0 (1.3.0's prereleases rank under 1.3.0)
		"1.3.0-rc.2":  "1.3.0-rc.1",
	} {
		got, err := r.PreviousRelease(context.Background(), installed)
		if err != nil || got != want {
			t.Errorf("from %s: %q %v, want %q", installed, got, err, want)
		}
	}
	_, err := r.PreviousRelease(context.Background(), "1.1.0")
	if !errors.Is(err, ErrNoEarlierRelease) || err.Error() != "1.1.0 is the first release; there is nothing to go back to" {
		t.Errorf("the first release: %v", err)
	}
	if _, err := r.PreviousRelease(context.Background(), "dev"); err == nil || !strings.Contains(err.Error(), "development build") {
		t.Errorf("a development build: %v", err)
	}
}

func TestReleaseVersionsReadsEveryPage(t *testing.T) {
	var releases []listedRelease
	for i := 1; i <= releasesPerPage+3; i++ {
		releases = append(releases, rel(fmt.Sprintf("v0.%d.0", i), false))
	}
	srv, asked := listing(t, releases, 0)
	r := Release{Owner: "uffici-ai", Repo: "x", APIURL: srv.URL, BaseURL: srv.URL, Client: srv.Client()}
	got, err := r.ReleaseVersions(context.Background())
	if err != nil || len(got) != releasesPerPage+3 || len(*asked) != 2 {
		t.Fatalf("%d versions over %d reads: %v", len(got), len(*asked), err)
	}
	previous, err := r.PreviousRelease(context.Background(), fmt.Sprintf("0.%d.0", releasesPerPage+3))
	if err != nil || previous != fmt.Sprintf("0.%d.0", releasesPerPage+2) {
		t.Errorf("across pages: %q %v", previous, err)
	}
}

func TestAListingThatCannotBeReadIsNeverAGuess(t *testing.T) {
	srv, _ := listing(t, nil, http.StatusBadGateway)
	r := Release{Owner: "uffici-ai", Repo: "x", APIURL: srv.URL, BaseURL: srv.URL, Client: srv.Client()}
	_, err := r.PreviousRelease(context.Background(), "1.2.0")
	if err == nil || !strings.Contains(err.Error(), "reading the releases of uffici-ai/x") || !strings.Contains(err.Error(), "try again") {
		t.Errorf("err = %v", err)
	}
}

func TestLatestVersionIsTheLatestStableAndSaysWhenThereIsNone(t *testing.T) {
	srv, _ := listing(t, []listedRelease{rel("v1.3.0-dev.7", true), rel("v1.2.0", false)}, 0)
	r := Release{Owner: "uffici-ai", Repo: "x", APIURL: srv.URL, BaseURL: srv.URL, Client: srv.Client()}
	if got, err := r.LatestVersion(context.Background()); err != nil || got != "1.2.0" {
		t.Errorf("%q %v", got, err)
	}
	none, _ := listing(t, []listedRelease{rel("v1.3.0-dev.7", true)}, 0)
	r = Release{Owner: "uffici-ai", Repo: "x", APIURL: none.URL, BaseURL: none.URL, Client: none.Client()}
	_, err := r.LatestVersion(context.Background())
	if !errors.Is(err, ErrNoStableRelease) || err.Error() != "no stable release of x exists yet — name the build to install with --version <v> (uffici upgrade, uffici setup or the installer), or UFFICI_VERSION=<v> in front of the installer" {
		t.Errorf("err = %v", err)
	}
}

// 🔴 #3537 review: a private repository answers a missing or wrong token with
// the same 404 — with a token configured, the sentence says it may be that.
func TestNoStableReleaseWithATokenNamesTheToken(t *testing.T) {
	none, _ := listing(t, []listedRelease{rel("v1.3.0-dev.7", true)}, 0)
	r := Release{Owner: "uffici-ai", Repo: "x", APIURL: none.URL, BaseURL: none.URL, Client: none.Client(), Token: "t"}
	_, err := r.LatestVersion(context.Background())
	if !errors.Is(err, ErrNoStableRelease) || !strings.Contains(err.Error(), "or UFFICI_GITHUB_TOKEN cannot read it") {
		t.Errorf("err = %v", err)
	}
}

// 🔴 #3537 review: a listing past the page bound is an error, never a partial
// answer a downgrade would pick its target from.
func TestReleaseVersionsPastThePageBoundIsAnError(t *testing.T) {
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked++
		page := make([]listedRelease, releasesPerPage)
		for i := range page {
			page[i] = rel(fmt.Sprintf("v0.%d.%d", asked, i), false)
		}
		_ = json.NewEncoder(w).Encode(page)
	}))
	t.Cleanup(srv.Close)
	r := Release{Owner: "uffici-ai", Repo: "x", APIURL: srv.URL, BaseURL: srv.URL, Client: srv.Client()}
	got, err := r.ReleaseVersions(context.Background())
	if err == nil || got != nil || !strings.Contains(err.Error(), "run past") || asked != releasesMaxPages {
		t.Errorf("%d versions over %d reads: %v", len(got), asked, err)
	}
}
