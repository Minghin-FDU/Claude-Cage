package appupdate

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"testing"

	"github.com/Lee-xeo/Claude-Cage/internal/appupdate/catalog"
	"github.com/Lee-xeo/Claude-Cage/internal/version"
)

func aboutClient(t *testing.T, handle func(*http.Request) (int, any)) *http.Client {
	t.Helper()
	return &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.UserAgent(), "Cage") {
			t.Errorf("product identity in user agent: %q", r.UserAgent())
		}
		status, value := handle(r)
		b, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(string(b))), ContentLength: int64(len(b)), Request: r}, nil
	})}
}

func TestAboutReleaseIncludesPrereleasesWithoutRequiringPlatformAssets(t *testing.T) {
	for _, current := range []struct{ version, status string }{{"0.1.0", "available"}, {"0.3.0-rc.10", "current"}, {"0.3.0", "ahead"}, {"development", "unknown"}} {
		t.Run(current.version, func(t *testing.T) {
			client := aboutClient(t, func(r *http.Request) (int, any) {
				return 200, []release{{Tag: "v0.2.0"}, {Tag: "v0.3.0-rc.9", Prerelease: true}, {Tag: "v0.3.0-rc.10", Prerelease: true}, {Tag: "v0.4.0", Draft: true}, {Tag: "not-a-version"}}
			})
			got := checkPublishedRelease(context.Background(), client, version.Build{Version: current.version}, "darwin")
			if got.Status != current.status || got.Version != "0.3.0-rc.10" || !got.Prerelease {
				t.Fatalf("%+v", got)
			}
		})
	}
	if got := checkPublishedRelease(context.Background(), responseClient(`[{"tag_name":"v0.1.0","draft":true}]`, 200), version.Build{Version: "0.1.0"}, "darwin"); got.Status != "missing" {
		t.Fatalf("%+v", got)
	}
}

func TestAboutSourceComparisonDirection(t *testing.T) {
	base, head := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, test := range []struct{ relation, status string }{{"ahead", "available"}, {"behind", "ahead"}, {"diverged", "diverged"}, {"identical", "current"}} {
		t.Run(test.relation, func(t *testing.T) {
			client := aboutClient(t, func(r *http.Request) (int, any) {
				switch r.URL.Path {
				case "/repos/" + repository + "/commits/main":
					return 200, map[string]any{"sha": head}
				case "/repos/" + repository + "/compare/" + base + "..." + head:
					return 200, map[string]any{"status": test.relation, "ahead_by": 3, "behind_by": 2}
				default:
					t.Errorf("unexpected request: %s", r.URL)
					return 404, nil
				}
			})
			got := checkSource(context.Background(), client, base)
			if got.Status != test.status || got.Commit != head || got.AheadBy != 3 || got.BehindBy != 2 {
				t.Fatalf("%+v", got)
			}
		})
	}
	for _, test := range []struct{ commit, status string }{{head, "current"}, {"", "unknown"}, {"not-a-commit", "unknown"}} {
		calls := 0
		client := aboutClient(t, func(r *http.Request) (int, any) { calls++; return 200, map[string]any{"sha": head} })
		got := checkSource(context.Background(), client, test.commit)
		if got.Status != test.status || calls != 1 {
			t.Fatalf("%+v; calls=%d", got, calls)
		}
	}
}

func TestAboutChecksPreservePartialSuccess(t *testing.T) {
	client := aboutClient(t, func(r *http.Request) (int, any) {
		if strings.HasSuffix(r.URL.Path, "/releases") {
			return 200, []release{{Tag: "v0.2.0-beta.1", Prerelease: true}}
		}
		return 503, nil
	})
	got := checkAbout(context.Background(), client, version.Build{Version: "0.1.0"})
	if got.Source.Status != "failed" || got.Source.Error == "" || got.Release.Status != "available" || got.CheckedAt == "" {
		t.Fatalf("%+v", got)
	}
	client = aboutClient(t, func(r *http.Request) (int, any) {
		if strings.HasSuffix(r.URL.Path, "/commits/main") {
			return 200, map[string]any{"sha": strings.Repeat("a", 40)}
		}
		return 429, nil
	})
	got = checkAbout(context.Background(), client, version.Build{Version: "0.1.0"})
	if got.Source.Status != "unknown" || got.Release.Status != "failed" || got.Release.RetryAt == "" {
		t.Fatalf("%+v", got)
	}
}

func TestAboutMetadataRejectsUntrustedPaths(t *testing.T) {
	for _, path := range []string{"commits/other", "compare/../../main", "compare/" + strings.Repeat("a", 40) + "...main", "issues", "../Other/releases"} {
		u, _ := url.Parse(repositoryAPI + "/" + path)
		if allowedURL(u, false) {
			t.Fatalf("accepted %s", u)
		}
	}
	if got := checkSource(context.Background(), responseClient(`{"sha":"invalid"}`, 200), ""); got.Status != "failed" {
		t.Fatalf("%+v", got)
	}
}

// releaseRunNotes and platformPackageNotes are the records
// scripts/release-control.mjs and scripts/publish-platform-preview.mjs leave
// in release notes.
func releaseRunNotes(commit string) string {
	return "<!-- cage-release-run:123; commit:" + commit + " -->\n\nRelease notes."
}

func platformPackageNotes(commit string) string {
	return "\n\n## Windows 与 Linux 下载\n\n<!-- cage-platform-packages source=" + commit + " ci=456 -->\n"
}

// releaseBuildClient publishes v0.2.5 with notes and target_commitish, and
// answers the comparison of a local build at a×40 with head.
func releaseBuildClient(t *testing.T, notes, target, head string, compare func() (int, any), compared *int) *http.Client {
	t.Helper()
	local := strings.Repeat("a", 40)
	return aboutClient(t, func(r *http.Request) (int, any) {
		switch r.URL.Path {
		case "/repos/" + repository + "/releases":
			return 200, []map[string]any{{"tag_name": "v0.2.5", "name": "Cage 0.2.5", "body": notes, "target_commitish": target}}
		case "/repos/" + repository + "/commits/main":
			return 503, nil
		case "/repos/" + repository + "/compare/" + local + "..." + head:
			if r.URL.Query().Get("per_page") != "1" {
				t.Errorf("comparison without per_page=1: %s", r.URL)
			}
			*compared++
			return compare()
		}
		t.Errorf("unexpected request: %s", r.URL)
		return 404, nil
	})
}

func TestAboutReleaseBuildComparison(t *testing.T) {
	local, published := strings.Repeat("a", 40), strings.Repeat("b", 40)
	build := version.Build{Version: "0.2.5", Commit: local}
	for _, test := range []struct{ relation, status, name string }{
		{"ahead", "rebuild_available", "Cage 0.2.5"},
		{"identical", "current", ""},
		{"behind", "ahead", ""},
		{"diverged", "diverged", ""},
	} {
		t.Run(test.relation, func(t *testing.T) {
			compared := 0
			client := releaseBuildClient(t, releaseRunNotes(published), published, published, func() (int, any) {
				return 200, map[string]any{"status": test.relation, "ahead_by": 2, "behind_by": 1}
			}, &compared)
			got := checkPublishedRelease(context.Background(), client, build, "darwin")
			if got.Status != test.status || got.Version != "0.2.5" || got.Commit != published || got.ReleaseName != test.name ||
				got.AheadBy != 2 || got.BehindBy != 1 || got.Error != "" || compared != 1 {
				t.Fatalf("%+v; compared=%d", got, compared)
			}
		})
	}
	t.Run("same build", func(t *testing.T) {
		compared := 0
		got := checkPublishedRelease(context.Background(), releaseBuildClient(t, releaseRunNotes(strings.ToUpper(local)), local, local, nil, &compared), build, "darwin")
		if got.Status != "current" || got.Commit != local || got.ReleaseName != "" || compared != 0 {
			t.Fatalf("%+v; compared=%d", got, compared)
		}
	})
	t.Run("about check", func(t *testing.T) {
		compared := 0
		notes := releaseRunNotes(published)
		if runtime.GOOS == "windows" || runtime.GOOS == "linux" {
			notes = releaseRunNotes(local) + platformPackageNotes(published)
		}
		client := releaseBuildClient(t, notes, local, published, func() (int, any) {
			return 200, map[string]any{"status": "ahead", "ahead_by": 3}
		}, &compared)
		got := checkAbout(context.Background(), client, build)
		if got.Release.Status != "rebuild_available" || got.Release.AheadBy != 3 || got.Source.Status != "failed" || compared != 1 {
			t.Fatalf("%+v; compared=%d", got, compared)
		}
	})
}

func TestAboutReleaseBuildKeepsVersionAnswerWithoutCommits(t *testing.T) {
	local, published := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, test := range []struct{ name, notes, commit, version, goos, status string }{
		// target_commitish names the tag's commit, not necessarily the package's.
		{"published by hand", "Notes without a build record.", local, "0.2.5", "darwin", "current"},
		{"platform the release flow does not build", releaseRunNotes(published), local, "0.2.5", "android", "current"},
		{"two installers for Windows", releaseRunNotes(published) + platformPackageNotes(strings.Repeat("c", 40)), local, "0.2.5", "windows-signed", "current"},
		{"conflicting records", releaseRunNotes(published) + releaseRunNotes(strings.Repeat("c", 40)), local, "0.2.5", "darwin", "current"},
		{"build without commit", releaseRunNotes(published), "", "0.2.5", "darwin", "current"},
		{"invalid build commit", releaseRunNotes(published), "not-a-commit", "0.2.5", "darwin", "current"},
		{"older version", releaseRunNotes(published), local, "0.2.4", "darwin", "available"},
		{"newer version", releaseRunNotes(published), local, "0.2.6", "darwin", "ahead"},
	} {
		t.Run(test.name, func(t *testing.T) {
			compared := 0
			client := releaseBuildClient(t, test.notes, published, published, func() (int, any) { return 200, map[string]any{"status": "ahead"} }, &compared)
			goos := test.goos
			if goos == "windows-signed" {
				// The release flow's own installer sits beside the added one.
				goos = "windows"
				client = aboutClient(t, func(r *http.Request) (int, any) {
					if strings.HasSuffix(r.URL.Path, "/releases") {
						return 200, []release{{Tag: "v0.2.5", Body: test.notes, Assets: []catalog.Asset{{Name: "Cage-0.2.5-windows-amd64-setup.exe"}, {Name: "Cage-0.2.5-windows-amd64-setup-unsigned.exe"}}}}
					}
					compared++
					return 404, nil
				})
			}
			got := checkPublishedRelease(context.Background(), client, version.Build{Version: test.version, Commit: test.commit}, goos)
			if got.Status != test.status || got.Version != "0.2.5" || got.Commit != "" || got.ReleaseName != "" || compared != 0 {
				t.Fatalf("%+v; compared=%d", got, compared)
			}
		})
	}
}

func TestAboutReleaseBuildFailureKeepsRetryAndVersion(t *testing.T) {
	local, published := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, test := range []struct {
		name   string
		status int
		body   any
		error  string
		retry  bool
	}{
		{"rate limited", 429, nil, "", true},
		{"unknown build", 404, nil, "当前构建提交未被源码仓库收录，无法核对提交关系", false},
		{"invalid relation", 200, map[string]any{"status": "weird"}, "源码更新源未返回有效的提交关系", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			compared := 0
			client := releaseBuildClient(t, releaseRunNotes(published), local, published, func() (int, any) { return test.status, test.body }, &compared)
			got := checkPublishedRelease(context.Background(), client, version.Build{Version: "0.2.5", Commit: local}, "darwin")
			if got.Status != "failed" || got.Version != "0.2.5" || got.Commit != published || got.Error == "" || compared != 1 ||
				(test.error != "" && got.Error != test.error) || (got.RetryAt != "") != test.retry {
				t.Fatalf("%+v; compared=%d", got, compared)
			}
		})
	}
}

func TestReleaseBuildCommitFollowsThePlatformPackage(t *testing.T) {
	tagged, added := strings.Repeat("a", 40), strings.Repeat("b", 40)
	signed := []catalog.Asset{{Name: "Cage-0.2.5-windows-amd64-setup.exe"}}
	for _, test := range []struct {
		name, notes, goos string
		assets            []catalog.Asset
		want              string
	}{
		{"macOS keeps the tag's build", releaseRunNotes(tagged) + platformPackageNotes(added), "darwin", nil, tagged},
		{"Linux package added later", releaseRunNotes(tagged) + platformPackageNotes(added), "linux", nil, added},
		{"Windows package added later", releaseRunNotes(tagged) + platformPackageNotes(added), "windows", nil, added},
		{"Windows with both installers", releaseRunNotes(tagged) + platformPackageNotes(added), "windows", signed, ""},
		{"Windows installers from one build", releaseRunNotes(tagged) + platformPackageNotes(tagged), "windows", signed, tagged},
		{"every platform from the release flow", releaseRunNotes(tagged), "linux", signed, tagged},
		{"mixed-case record", releaseRunNotes(strings.ToUpper(tagged)), "darwin", nil, tagged},
		{"no record", "<!-- other -->", "darwin", nil, ""},
		{"unbuilt platform", releaseRunNotes(tagged), "android", nil, ""},
		{"conflicting added packages", releaseRunNotes(tagged) + platformPackageNotes(added) + platformPackageNotes(strings.Repeat("c", 40)), "linux", nil, ""},
		{"short commit", "<!-- cage-release-run:1; commit:abc1234 -->", "darwin", nil, ""},
	} {
		if got := releaseBuildCommit(release{Body: test.notes, Assets: test.assets}, test.goos); got != test.want {
			t.Errorf("%s: got %q, want %q", test.name, got, test.want)
		}
	}
}
