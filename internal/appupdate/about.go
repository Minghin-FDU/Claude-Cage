package appupdate

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/version"
	"golang.org/x/mod/semver"
)

const repositoryAPI = "https://api.github.com/repos/" + repository

// CheckItem keeps independent failures visible without discarding other results.
type CheckItem struct {
	Status  string `json:"status"`
	Version string `json:"version,omitempty"`
	Commit  string `json:"commit,omitempty"`
	// ReleaseName titles a newer build published under this version.
	ReleaseName string `json:"releaseName,omitempty"`
	Prerelease  bool   `json:"prerelease,omitempty"`
	AheadBy     int    `json:"aheadBy,omitempty"`
	BehindBy    int    `json:"behindBy,omitempty"`
	Error       string `json:"error,omitempty"`
	RetryAt     string `json:"retryAt,omitempty"`
}

type AboutCheck struct {
	Build     version.Build `json:"build"`
	Source    CheckItem     `json:"source"`
	Release   CheckItem     `json:"release"`
	CheckedAt string        `json:"checkedAt"`
}

// CheckAbout only reads metadata. It never downloads, installs, or changes the
// native updater's stable/prerelease channel.
func CheckAbout(ctx context.Context, configPath string) AboutCheck {
	ctx, cancel := context.WithTimeout(ctx, 75*time.Second)
	defer cancel()
	b := version.CurrentBuild()
	client := updateClient(configPath)
	defer client.CloseIdleConnections()
	return checkAbout(ctx, client, b)
}

func checkAbout(ctx context.Context, client *http.Client, b version.Build) AboutCheck {
	result := AboutCheck{Build: b}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); result.Source = checkSource(ctx, client, b.Commit) }()
	go func() { defer wg.Done(); result.Release = checkPublishedRelease(ctx, client, b, runtime.GOOS) }()
	wg.Wait()
	result.CheckedAt = time.Now().UTC().Format(time.RFC3339)
	return result
}

func checkFailure(err error) CheckItem {
	item := CheckItem{Status: "failed", Error: err.Error()}
	var delayed interface{ RetryAt() time.Time }
	if errors.As(err, &delayed) {
		item.RetryAt = delayed.RetryAt().UTC().Format(time.RFC3339)
	}
	return item
}

func metadata(ctx context.Context, client *http.Client, raw string, value any) error {
	resp, err := request(ctx, client, raw)
	if err != nil {
		return err
	}
	b, err := limitedBody(resp, maxMetadata)
	if err != nil {
		return err
	}
	if json.Unmarshal(b, value) != nil {
		return errors.New("更新源返回了无效的信息")
	}
	return nil
}

func validCommit(s string) bool {
	return len(s) == 40 && strings.Trim(s, "0123456789abcdef") == ""
}

func checkSource(ctx context.Context, client *http.Client, current string) CheckItem {
	var latest struct {
		SHA string `json:"sha"`
	}
	if err := metadata(ctx, client, repositoryAPI+"/commits/main", &latest); err != nil {
		return checkFailure(err)
	}
	if !validCommit(latest.SHA) {
		return checkFailure(errors.New("源码更新源未返回有效提交"))
	}
	item := CheckItem{Status: "unknown", Commit: latest.SHA}
	if !validCommit(current) {
		return item
	}
	if current == latest.SHA {
		item.Status = "current"
		return item
	}
	comparison, err := compareCommits(ctx, client, current, latest.SHA)
	if err != nil {
		failure := checkFailure(err)
		failure.Commit = latest.SHA
		return failure
	}
	// GitHub describes the main-branch head relative to the executable's base.
	status, ok := relationStatus(comparison.Status, "available")
	if !ok {
		return checkFailure(errors.New("源码更新源未返回有效的提交关系"))
	}
	item.Status, item.AheadBy, item.BehindBy = status, comparison.Ahead, comparison.Behind
	return item
}

type commitComparison struct {
	Status string `json:"status"`
	Ahead  int    `json:"ahead_by"`
	Behind int    `json:"behind_by"`
}

// compareCommits asks how head relates to base; GitHub's "ahead" means head
// has commits base lacks.
func compareCommits(ctx context.Context, client *http.Client, base, head string) (commitComparison, error) {
	var c commitComparison
	err := metadata(ctx, client, repositoryAPI+"/compare/"+base+"..."+head+"?per_page=1", &c)
	return c, err
}

// relationStatus reads a comparison from this build's side. Only what a head
// ahead of the build means differs between the main branch and a release.
func relationStatus(relation, update string) (string, bool) {
	switch relation {
	case "ahead":
		return update, true
	case "behind":
		return "ahead", true
	case "identical":
		return "current", true
	case "diverged":
		return "diverged", true
	}
	return "", false
}

func checkPublishedRelease(ctx context.Context, client *http.Client, b version.Build, goos string) CheckItem {
	var releases []release
	if err := metadata(ctx, client, releasesURL, &releases); err != nil {
		return checkFailure(err)
	}
	item := CheckItem{Status: "missing"}
	var best release
	for _, r := range releases {
		if r.Draft || !semver.IsValid(r.Tag) || semver.Canonical(r.Tag) != r.Tag {
			continue
		}
		if item.Version != "" && semver.Compare(r.Tag, "v"+item.Version) <= 0 {
			continue
		}
		best = r
		item.Version, item.Prerelease = strings.TrimPrefix(r.Tag, "v"), r.Prerelease || semver.Prerelease(r.Tag) != ""
	}
	if item.Version == "" {
		return item
	}
	item.Status = "unknown"
	if tag := "v" + b.Version; semver.IsValid(tag) && semver.Canonical(tag) == tag {
		switch semver.Compare("v"+item.Version, tag) {
		case 1:
			item.Status = "available"
		case 0:
			item.Status = "current"
			return checkReleaseBuild(ctx, client, item, best.Name, releaseBuildCommit(best, goos), b.Commit)
		case -1:
			item.Status = "ahead"
		}
	}
	return item
}

// Release notes record which commit built which package.
// scripts/release-control.mjs writes the commit every platform was built
// from; scripts/publish-platform-preview.mjs adds Windows and Linux packages
// built from a later commit to an existing release and records that commit.
var (
	releaseRunCommit       = regexp.MustCompile(`<!-- cage-release-run:[^;>]*; commit:([0-9A-Fa-f]{40}) -->`)
	platformPackagesCommit = regexp.MustCompile(`<!-- cage-platform-packages source=([0-9A-Fa-f]{40}) `)
)

// releaseBuildCommit is the commit that built this platform's package of a
// release, or "" when the notes do not say so unambiguously: a release
// published by hand, or a platform the release flow does not build. The
// tag and target_commitish say nothing here: an added package can come
// from another commit than the tag's. A Windows release that offers both
// the release flow's installer and an added one does not say which one
// this build came from.
func releaseBuildCommit(r release, goos string) string {
	only := func(pattern *regexp.Regexp) (string, bool) {
		commit := ""
		for _, m := range pattern.FindAllStringSubmatch(r.Body, -1) {
			found := strings.ToLower(m[1])
			if commit != "" && commit != found {
				return "", true
			}
			commit = found
		}
		return commit, commit != ""
	}
	switch goos {
	case "windows", "linux":
		added, ok := only(platformPackagesCommit)
		if !ok {
			break
		}
		if goos == "windows" {
			for _, a := range r.Assets {
				if strings.HasSuffix(a.Name, "-windows-amd64-setup.exe") {
					if built, _ := only(releaseRunCommit); built != added {
						return ""
					}
				}
			}
		}
		return added
	case "darwin":
	default:
		return ""
	}
	built, _ := only(releaseRunCommit)
	return built
}

// checkReleaseBuild tells a newer build published under this version from
// this build. Without two commit IDs, such as a release without a recorded
// build for this platform or a build without VCS information, the version
// answer stands. A failed comparison stays failed, never current.
func checkReleaseBuild(ctx context.Context, client *http.Client, item CheckItem, name, head, current string) CheckItem {
	current = strings.ToLower(current)
	if !validCommit(head) || !validCommit(current) {
		return item
	}
	item.Commit = head
	if head == current {
		return item
	}
	keep := func(err error) CheckItem {
		failure := checkFailure(err)
		failure.Version, failure.Prerelease, failure.Commit = item.Version, item.Prerelease, head
		return failure
	}
	comparison, err := compareCommits(ctx, client, current, head)
	if err != nil {
		return keep(err)
	}
	status, ok := relationStatus(comparison.Status, "rebuild_available")
	if !ok {
		return keep(errors.New("源码更新源未返回有效的提交关系"))
	}
	item.Status, item.AheadBy, item.BehindBy = status, comparison.Ahead, comparison.Behind
	if status == "rebuild_available" {
		item.ReleaseName = name
	}
	return item
}
