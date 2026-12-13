package setup

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// webLatest serves `/<owner>/<repo>/releases/latest` with handler and counts
// every read of the API, which a public read of "latest" must never make.
func webLatest(t *testing.T, handler http.HandlerFunc) (Release, *int, *[]string) {
	release, apiReads, methods, _ := webLatestAt(t, handler)
	return release, apiReads, methods
}

// webLatestAt is webLatest, also answering the server's own origin.
func webLatestAt(t *testing.T, handler http.HandlerFunc) (Release, *int, *[]string, string) {
	t.Helper()
	apiReads := 0
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/repos/") {
			apiReads++
			_, _ = w.Write([]byte(`{"tag_name":"v9.9.9"}`))
			return
		}
		if r.URL.Path == "/o/r/releases/latest" {
			methods = append(methods, r.Method)
			handler(w, r)
			return
		}
		// The page a redirect points at is never fetched: the redirect is the answer.
		http.Error(w, "followed", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	return Release{Owner: "o", Repo: "r", BaseURL: srv.URL, APIURL: srv.URL, Client: srv.Client()}, &apiReads, &methods, srv.URL
}

func redirectTo(location string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, location, http.StatusFound) }
}

// 🔴 #3639: without a token, "latest" is the web's redirect — the API's
// anonymous allowance (60 an hour per address) is never spent on it.
func TestLatestVersionReadsTheWebRedirectNeverTheAPI(t *testing.T) {
	for _, location := range []string{"/o/r/releases/tag/v1.4.2", "{origin}/O/R/releases/tag/v1.4.2"} {
		var origin string
		r, apiReads, methods, origin := webLatestAt(t, func(w http.ResponseWriter, req *http.Request) {
			redirectTo(strings.ReplaceAll(location, "{origin}", origin))(w, req)
		})
		got, err := r.LatestVersion(context.Background())
		if err != nil || got != "1.4.2" {
			t.Fatalf("%s: %q %v", location, got, err)
		}
		if *apiReads != 0 {
			t.Fatalf("%s: the API was read %d times", location, *apiReads)
		}
		if len(*methods) != 1 || (*methods)[0] != http.MethodHead {
			t.Fatalf("%s: asked with %v, want one HEAD", location, *methods)
		}
	}
	// With a token (a private repository has no anonymous redirect) the API.
	r, apiReads, methods := webLatest(t, redirectTo("/o/r/releases/tag/v1.4.2"))
	r.Token = "t"
	if got, err := r.LatestVersion(context.Background()); err != nil || got != "9.9.9" || *apiReads != 1 || len(*methods) != 0 {
		t.Fatalf("with a token: %q %v, %d API reads, %d web reads", got, err, *apiReads, len(*methods))
	}
}

func TestLatestVersionFromTheRedirectRefusesWhatIsNotAStableTag(t *testing.T) {
	for name, tc := range map[string]struct {
		handler  http.HandlerFunc
		noStable bool
		want     string
	}{
		// GitHub's answer when there is no stable release: the list, never a guess.
		"the list of releases": {handler: redirectTo("/o/r/releases"), noStable: true},
		"no such repository":   {handler: func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }, noStable: true},
		"another repository":   {handler: redirectTo("/o/other/releases/tag/v1.0.0"), want: "redirects somewhere that names no version tag"},
		// #3646 review: the tag is read only from the origin asked.
		"another host":        {handler: redirectTo("https://example.invalid/o/r/releases/tag/v1.0.0"), want: "redirects to another host"},
		"a tag not a version": {handler: redirectTo("/o/r/releases/tag/nightly"), want: `is tagged "nightly", which is not a release version`},
		"a page, not a redirect": {handler: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) },
			want: "fetching from o/r (latest release) answered 200"},
		"a redirect with no location": {handler: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusFound) },
			want: "redirects nowhere"},
	} {
		t.Run(name, func(t *testing.T) {
			r, _, _ := webLatest(t, tc.handler)
			_, err := r.LatestVersion(context.Background())
			if tc.noStable {
				if !errors.Is(err, ErrNoStableRelease) {
					t.Fatalf("err = %v, want no stable release", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
	insecure := Release{Owner: "o", Repo: "r", BaseURL: "http://example.invalid"}
	if _, err := insecure.LatestVersion(context.Background()); err == nil || !strings.Contains(err.Error(), "not https") {
		t.Fatalf("a plain-http web origin off loopback was asked: %v", err)
	}
	unreachable := Release{Owner: "o", Repo: "r", BaseURL: "http://127.0.0.1:1", Client: &http.Client{}}
	if _, err := unreachable.LatestVersion(context.Background()); err == nil || strings.Contains(err.Error(), "127.0.0.1") {
		t.Fatalf("an unreachable host must be reported without its URL: %v", err)
	}
}

// 🔴 #3639: a 403 or 429 is GitHub's rate limit only when GitHub says so, and
// when to try again comes from its headers — never guessed.
func TestRateLimitIsSaidInPlainWordsWithGitHubsOwnTime(t *testing.T) {
	const reset = 1797188456
	at := time.Unix(reset, 0).UTC().Format("15:04") + " UTC"
	for name, tc := range map[string]struct {
		status  int
		headers map[string]string
		want    string // "" = not the rate limit
	}{
		"the hourly allowance spent": {403, map[string]string{"X-RateLimit-Remaining": "0", "X-RateLimit-Reset": "1797188456"},
			"answered 403: GitHub's hourly limit on reads without a GitHub account was reached for this network — try again after " + at},
		"the hourly allowance spent, no reset": {403, map[string]string{"X-RateLimit-Remaining": "0"},
			"answered 403: GitHub's hourly limit on reads without a GitHub account was reached for this network — try again later"},
		"a secondary limit, seconds": {403, map[string]string{"Retry-After": "90"},
			"answered 403: GitHub's rate limit on reads without a GitHub account was reached for this network — try again in 90 seconds"},
		"a secondary limit, minutes": {429, map[string]string{"Retry-After": "600"},
			"answered 429: GitHub's rate limit on reads without a GitHub account was reached for this network — try again in 10 minutes"},
		"a 429 that says nothing": {429, nil,
			"answered 429: GitHub's rate limit on reads without a GitHub account was reached for this network — try again later"},
		"a 403 that is not the limit": {403, map[string]string{"X-RateLimit-Remaining": "12"}, ""},
		"a 403 without a word":        {403, nil, ""},
	} {
		t.Run(name, func(t *testing.T) {
			handler := func(w http.ResponseWriter, _ *http.Request) {
				for k, v := range tc.headers {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.status)
			}
			// The listing a downgrade reads, and the redirect "latest" reads.
			srv := httptest.NewServer(http.HandlerFunc(handler))
			t.Cleanup(srv.Close)
			r := Release{Owner: "o", Repo: "r", BaseURL: srv.URL, APIURL: srv.URL, Client: srv.Client()}
			_, listErr := r.ReleaseVersions(context.Background())
			_, latestErr := r.LatestVersion(context.Background())
			for which, err := range map[string]error{"listing": listErr, "latest": latestErr} {
				if tc.want == "" {
					if errors.Is(err, ErrRateLimited) || err == nil || strings.Contains(err.Error(), RateLimitedSays) {
						t.Fatalf("%s: a 403 without the limit's headers read as the limit: %v", which, err)
					}
					// 🔴 #3646 review: never the bare "answered 403" a release
					// before #3639 said for the limit too.
					if !strings.Contains(err.Error(), "answered 403, which is not GitHub's rate limit") {
						t.Fatalf("%s: a 403 that is not the limit does not say so: %v", which, err)
					}
					continue
				}
				if !errors.Is(err, ErrRateLimited) || !strings.HasSuffix(err.Error(), tc.want) {
					t.Fatalf("%s: err = %v\nwant suffix %q", which, err, tc.want)
				}
			}
		})
	}
}

// #3646 review: with UFFICI_GITHUB_TOKEN the token's own allowance was spent,
// never "reads without a GitHub account".
func TestRateLimitWithATokenNamesTheToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	r := Release{Owner: "o", Repo: "r", Token: "t", BaseURL: srv.URL, APIURL: srv.URL, Client: srv.Client()}
	_, err := r.ReleaseVersions(context.Background())
	if !errors.Is(err, ErrRateLimited) || !strings.HasSuffix(err.Error(), "answered 403: GitHub's hourly "+RateLimitedTokenSays+" — try again later") || strings.Contains(err.Error(), RateLimitedSays) {
		t.Fatalf("err = %v", err)
	}
}
