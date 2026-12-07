package appupdate

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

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
			got := checkPublishedRelease(context.Background(), client, version.Build{Version: current.version})
			if got.Status != current.status || got.Version != "0.3.0-rc.10" || !got.Prerelease {
				t.Fatalf("%+v", got)
			}
		})
	}
	if got := checkPublishedRelease(context.Background(), responseClient(`[{"tag_name":"v0.1.0","draft":true}]`, 200), version.Build{Version: "0.1.0"}); got.Status != "missing" {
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

// releaseBuildClient publishes v0.2.5 built from target and answers the
// comparison of a local build at a×40 with it.
func releaseBuildClient(t *testing.T, target string, compare func() (int, any), compared *int) *http.Client {
	t.Helper()
	local := strings.Repeat("a", 40)
	return aboutClient(t, func(r *http.Request) (int, any) {
		switch r.URL.Path {
		case "/repos/" + repository + "/releases":
			return 200, []map[string]any{{"tag_name": "v0.2.5", "name": "Cage 0.2.5", "target_commitish": target}}
		case "/repos/" + repository + "/commits/main":
			return 503, nil
		case "/repos/" + repository + "/compare/" + local + "..." + target:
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
			client := releaseBuildClient(t, published, func() (int, any) {
				return 200, map[string]any{"status": test.relation, "ahead_by": 2, "behind_by": 1}
			}, &compared)
			got := checkPublishedRelease(context.Background(), client, build)
			if got.Status != test.status || got.Version != "0.2.5" || got.Commit != published || got.ReleaseName != test.name ||
				got.AheadBy != 2 || got.BehindBy != 1 || got.Error != "" || compared != 1 {
				t.Fatalf("%+v; compared=%d", got, compared)
			}
		})
	}
	t.Run("same build", func(t *testing.T) {
		compared := 0
		got := checkPublishedRelease(context.Background(), releaseBuildClient(t, local, nil, &compared), build)
		if got.Status != "current" || got.Commit != local || got.ReleaseName != "" || compared != 0 {
			t.Fatalf("%+v; compared=%d", got, compared)
		}
	})
	t.Run("about check", func(t *testing.T) {
		compared := 0
		client := releaseBuildClient(t, published, func() (int, any) {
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
	for _, test := range []struct{ name, target, commit, version, status string }{
		{"branch target", "main", local, "0.2.5", "current"},
		{"build without commit", published, "", "0.2.5", "current"},
		{"invalid build commit", published, "not-a-commit", "0.2.5", "current"},
		{"older version", published, local, "0.2.4", "available"},
		{"newer version", published, local, "0.2.6", "ahead"},
	} {
		t.Run(test.name, func(t *testing.T) {
			compared := 0
			client := releaseBuildClient(t, test.target, func() (int, any) { return 200, map[string]any{"status": "ahead"} }, &compared)
			got := checkPublishedRelease(context.Background(), client, version.Build{Version: test.version, Commit: test.commit})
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
			client := releaseBuildClient(t, published, func() (int, any) { return test.status, test.body }, &compared)
			got := checkPublishedRelease(context.Background(), client, version.Build{Version: "0.2.5", Commit: local})
			if got.Status != "failed" || got.Version != "0.2.5" || got.Commit != published || got.Error == "" || compared != 1 ||
				(test.error != "" && got.Error != test.error) || (got.RetryAt != "") != test.retry {
				t.Fatalf("%+v; compared=%d", got, compared)
			}
		})
	}
}
