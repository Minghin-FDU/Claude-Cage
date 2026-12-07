package workbench

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/appupdate"
	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"github.com/Lee-xeo/Claude-Cage/internal/version"
	"golang.org/x/crypto/ssh"
)

// testPython3 finds the Python 3 the Linux guest probes need, or skips.
func testPython3(t *testing.T) string {
	t.Helper()
	names := []string{"python3", "python"}
	if runtime.GOOS == "windows" {
		names = []string{"python", "python3"} // python3.exe may be a Windows Store alias.
	}
	for _, name := range names {
		path, err := exec.LookPath(name)
		if err == nil {
			version, err := exec.Command(path, "--version").Output()
			if err == nil && strings.HasPrefix(string(version), "Python 3.") {
				return path
			}
		}
	}
	t.Skip("Python 3 is required to exercise the Linux guest version probe")
	return ""
}

func TestGuestVersionSnapshotFiltersCodeServerOutput(t *testing.T) {
	python := testPython3(t)
	_, script, _ := strings.Cut(guestVersionSnapshot, "\n")
	script = strings.TrimSuffix(script, "\nCAGE_VERSIONS")
	const mockTools = `
import subprocess,sys
def run(args, **kwargs):
    if args[0] == 'code-server':
        assert args == ['code-server', '--version', '--config', '/dev/null']
        return subprocess.CompletedProcess(args, int(sys.argv[2]), sys.argv[1])
    output = 'other tool version\nsecond line'
    return subprocess.CompletedProcess(args, 0, output)
subprocess.run = run
`
	const notice = "[2026-11-16T00:00:00.000Z] info  Wrote default config file to /home/guest/.config/code-server/config.yaml"
	const version = "4.145.0 2cb3ad3e258891fbb51001ba465c2348d5021644 with Code 1.145.0"
	for _, test := range []struct{ name, output, status, want string }{
		{"first run", notice + "\n" + version + "\n", "0", version},
		{"later run", version + "\n", "0", version},
		{"no version", notice + "\n", "0", ""},
		{"failed command", version + "\n", "1", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			output, err := exec.Command(python, "-c", mockTools+script, test.output, test.status).CombinedOutput()
			if err != nil {
				t.Fatalf("version probe: %v\n%s", err, output)
			}
			var snapshot struct{ Tools map[string]string }
			if err := json.Unmarshal(output, &snapshot); err != nil {
				t.Fatal(err)
			}
			if snapshot.Tools["code_server"] != test.want || snapshot.Tools["git"] != "other tool version" {
				t.Fatalf("unexpected versions: %v", snapshot.Tools)
			}
		})
	}
}

func TestGuestConnectionRequiresSuccessfulMatchingManifest(t *testing.T) {
	required := cage.RequiredGuestManifest()
	for _, name := range []string{"current", "missing", "old-revision", "old-protocol", "broken", "interrupted", "interrupted-current", "interrupted-during-read"} {
		t.Run(name, func(t *testing.T) {
			manifest := required
			if name == "old-revision" {
				manifest.Revision = "previous"
			}
			if name == "old-protocol" {
				manifest.Protocol++
			}
			if name == "interrupted" {
				manifest = cage.GuestManifest{Updating: true}
			}
			if name == "interrupted-current" {
				manifest.Updating = true
			}
			encoded, _ := json.Marshal(manifest)
			if name == "missing" {
				encoded = []byte("null")
			}
			if name == "broken" {
				encoded = []byte("{")
			}
			if name == "interrupted-during-read" {
				encoded = append(encoded, []byte("\nupdating")...)
			}
			credentials, current, err := parseGuestConnection(append([]byte("{\"token\":\"guest-test\"}\npassword\n"), encoded...))
			if name == "current" {
				if err != nil || current == nil || credentials.Token != "guest-test" || credentials.VNCPassword != "password" {
					t.Fatal(current, err)
				}
			} else if name == "old-revision" || name == "old-protocol" {
				if !errors.Is(err, errGuestUpdateRequired) {
					t.Fatalf("outdated guest did not require an update: %v", err)
				}
			} else if !errors.Is(err, errGuestRecoveryRequired) || errors.Is(err, errGuestUpdateRequired) || !guestComponentsUnavailable(err) {
				t.Fatalf("stale guest accepted: %v", err)
			}
			if err != nil && current != nil && current.Current() {
				t.Fatal("interrupted guest reported current")
			}
		})
	}
}

func TestGuestConnectionSnapshotDetectsInterruptedStart(t *testing.T) {
	for _, state := range []string{"current", "missing", "outdated", "interrupted", "interrupted-during-read"} {
		t.Run(state, func(t *testing.T) {
			dir := filepath.ToSlash(t.TempDir())
			if err := os.MkdirAll(filepath.Join(dir, ".config", "workbench"), 0700); err != nil {
				t.Fatal(err)
			}
			manifest := cage.RequiredGuestManifest()
			if state == "outdated" {
				manifest.Revision = "previous"
			}
			encoded, _ := json.Marshal(manifest)
			files := map[string][]byte{
				"browser-control.json":               []byte(`{"token":"fixture"}`),
				".config/workbench/browser-password": []byte("password"),
			}
			if state != "missing" {
				files["components.json"] = encoded
			}
			if state == "interrupted" {
				files["components.updating"] = nil
			}
			for name, data := range files {
				if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			prelude := `sudo() {
 local status=0
 "$@" || status=$?
 if [ "$STATE" = interrupted-during-read ] && [ "$1" = cat ] && [ "$2" = "$MANIFEST_DIR/components.json" ]; then
  touch "$MANIFEST_DIR/components.updating"
 fi
 return "$status"
}
`
			cmd := exec.Command("bash", "-c", prelude+strings.NewReplacer("/etc/workbench", dir, "/etc/claude-cage", filepath.Join(dir, "legacy-etc")).Replace(guestConnectionSnapshot))
			cmd.Env = append(os.Environ(), "HOME="+dir, "MANIFEST_DIR="+dir, "STATE="+state)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("snapshot: %v\n%s", err, out)
			}
			_, current, err := parseGuestConnection(out)
			switch state {
			case "current":
				if err != nil || current == nil || !current.Current() {
					t.Fatalf("current guest: %v, %v", current, err)
				}
			case "outdated":
				if !errors.Is(err, errGuestUpdateRequired) {
					t.Fatal("outdated guest did not require an update", err)
				}
			default:
				if !errors.Is(err, errGuestRecoveryRequired) || !guestComponentsUnavailable(err) {
					t.Fatal("interrupted/missing manifest did not enter recovery", err)
				}
			}
		})
	}
}

func grantedToolUpdateServer(t *testing.T) (*Server, *cage.EgressGate) {
	t.Helper()
	s, gate := interfaceMonitorServer(t)
	grantTestGate(t, gate)
	s.ready = true
	required := cage.RequiredGuestManifest()
	s.guestManifest = &required
	s.setJobForTest(Job{ID: "tools", Kind: "environment-tools", Running: true})
	s.publishGate(gate.Status())
	return s, gate
}

func TestGuestConnectionRecoversAfterLegacyUpdateWasInterrupted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the guest update script runs on Linux")
	}
	root := t.TempDir()
	current, legacy := filepath.Join(root, "workbench"), filepath.Join(root, "claude-cage")
	legacyUser := filepath.Join(root, ".config", "claude-cage")
	for _, dir := range []string{legacy, legacyUser} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	manifest := cage.RequiredGuestManifest()
	manifest.Revision = "previous"
	old, _ := json.Marshal(manifest)
	pending := filepath.Join(legacy, "components.updating")
	for path, data := range map[string][]byte{
		filepath.Join(legacy, "components.json"):      old,
		filepath.Join(legacy, "browser-control.json"): []byte(`{"token":"guest-fixture"}`),
		filepath.Join(legacyUser, "browser-password"): []byte("fixture\n"),
		pending: nil,
	} {
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(script string) []byte {
		t.Helper()
		paths := strings.NewReplacer("/etc/workbench", current, "/etc/claude-cage", legacy)
		cmd := exec.Command("bash", "-c", "sudo() { \"$@\"; }\n"+paths.Replace(script))
		cmd.Env = append(os.Environ(), "HOME="+root)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("guest script: %v\n%s", err, out)
		}
		return out
	}
	if _, _, err := parseGuestConnection(run(guestConnectionSnapshot)); !errors.Is(err, errGuestRecoveryRequired) {
		t.Fatalf("legacy marker did not require recovery: %v", err)
	}
	start := cage.DefaultConfig().StartScript()
	const begin = "CAGE_COMPONENT_UPDATE\n(\n"
	const end = "\n)\nsudo python3 - <<'CAGE_COMPONENT_MANIFEST'"
	bodyStart, bodyEnd := strings.Index(start, begin), strings.LastIndex(start, end)
	if bodyStart < 0 || bodyEnd < bodyStart+len(begin) {
		t.Fatal("guest start did not contain the component update")
	}
	// Run the real manifest lifecycle without replacing system services.
	run(start[:bodyStart+len(begin)] + ":" + start[bodyEnd:])
	if _, err := os.Stat(pending); !os.IsNotExist(err) {
		t.Fatal("successful upgrade retained the legacy marker", err)
	}
	for range 2 {
		if _, got, err := parseGuestConnection(run(guestConnectionSnapshot)); err != nil || got == nil || !got.Current() {
			t.Fatalf("startup after successful recovery: manifest=%v, err=%v", got, err)
		}
	}
}

func grantTestGate(t *testing.T, gate *cage.EgressGate) {
	t.Helper()
	state := gate.Status()
	report := cage.SafetyReport{Policy: cage.SafetyPolicyVersion, ID: "tool-update-test", RunID: state.RunID, CheckID: state.CheckID, Configuration: state.Configuration, CreatedAt: time.Now()}
	for _, id := range []string{"egress_policy", "proxy_transport", "dns_transport", "guest_settings", "browser_settings", "filesystem_boundary", "management_boundary", "fail_closed", "udp_policy", "ipv6_policy", "exit_consistency"} {
		report.Checks = append(report.Checks, cage.SafetyCheck{ID: id, Title: id, Critical: true, State: cage.CheckPassed, Evidence: "synthetic isolated fixture", CheckedAt: report.CreatedAt})
	}
	if err := gate.Grant(report); err != nil {
		t.Fatal(err)
	}
}

func TestToolUpdateLeaseHonorsPauseStopAndConfigurationAtRenewal(t *testing.T) {
	for _, jobKind := range []string{"environment-tools", "claude-desktop-install", "claude-desktop-update", "desktop-app-install", "desktop-app-update"} {
		t.Run(jobKind, func(t *testing.T) {
			for _, condition := range []string{"allowed", "paused", "stop", "configuration-changed"} {
				t.Run(condition, func(t *testing.T) {
					s, gate := grantedToolUpdateServer(t)
					s.setJobForTest(Job{ID: "tools", Kind: jobKind, Running: true})
					client, err := s.gateClient()
					if err != nil {
						t.Fatal(err)
					}
					before := gate.Status()
					// Windows can grant and renew within the same wall-clock tick.
					// Advance past the grant tick before requiring a later deadline.
					for !time.Now().Add(cage.GateLease).After(before.Until) {
						time.Sleep(time.Millisecond)
					}
					switch condition {
					case "paused":
						if err := s.pauseNetworkNow("test user pause"); err != nil {
							t.Fatal(err)
						}
					case "stop":
						s.setJobForTest(Job{ID: "stop", Kind: "stop", Running: true})
					case "configuration-changed":
						cfg, err := loadConfig(s.configPath)
						if err != nil {
							t.Fatal(err)
						}
						cfg.Timezone = "Etc/UTC"
						if cfg.Fingerprint() == before.Configuration {
							cfg.Timezone = "Asia/Tokyo"
						}
						if err := writePrivate(s.configPath, cfg); err != nil {
							t.Fatal(err)
						}
					}
					s.finishSafetyMonitor(context.Background(), client, before, "192.0.2.1", "")
					after := gate.Status()
					switch condition {
					case "allowed":
						if after.Mode != cage.GateOpen || !after.Until.After(before.Until) {
							t.Fatal("tool update lease was not renewed")
						}
					case "paused", "configuration-changed":
						if after.Mode != cage.GateClosed {
							t.Fatal("denied network was renewed")
						}
					case "stop":
						if after.Until != before.Until {
							t.Fatal("stopping job allowed a lease renewal")
						}
					}
				})
			}
		})
	}
}

func TestToolUpdateDoesNotRestorePausedOrExpiredNetworking(t *testing.T) {
	for _, paused := range []bool{true, false} {
		s, gate := grantedToolUpdateServer(t)
		if paused {
			if err := s.pauseNetworkNow("manual"); err != nil {
				t.Fatal(err)
			}
		} else {
			gate.Close("expired")
		}
		s.mu.Lock()
		allowed := s.toolsNetworkAllowedLocked()
		s.mu.Unlock()
		if !allowed {
			t.Fatal("business network pause blocked maintenance")
		}
		if gate.Status().Mode != cage.GateClosed {
			t.Fatal("tool update restored closed network")
		}
	}
}

func TestEnvironmentVersionRoutesRequireHostSession(t *testing.T) {
	s := testServer(t)
	for _, path := range []string{"/api/environment/versions", "/api/environment/versions/check", "/api/environment/update", "/api/environment/tools"} {
		method := "POST"
		if strings.HasSuffix(path, "versions") {
			method = "GET"
		}
		if w := request(s, method, path, s.origin, "{}", false); w.Code != 401 {
			t.Fatalf("untrusted version action accepted: %s %d", path, w.Code)
		}
	}
	for _, origin := range []string{"", "https://untrusted.example"} {
		if w := request(s, "POST", "/api/environment/versions/check", origin, "{}", true); w.Code != 403 {
			t.Fatalf("cross-site version check %q accepted: %d", origin, w.Code)
		}
	}
	w := request(s, "GET", "/api/environment/versions", s.origin, "", true)
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, `"status":"stopped"`) || !strings.Contains(body, `"components_status":"stopped"`) || !strings.Contains(body, `"build":{"version":`) {
		t.Fatal(w.Code, body)
	}
}

// isolateUpdateEgress keeps update checks from reaching the network: the host
// route meets a closed proxy and the app profile names no Cage proxy.
func isolateUpdateEgress(t *testing.T, s *Server) {
	t.Helper()
	// Proxy lookup prefers the lowercase name, so isolate both spellings from the host.
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	t.Setenv("https_proxy", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	s.appUpdateConfigPath = filepath.Join(t.TempDir(), "not-configured.json")
}

func TestEnvironmentVersionCheckWhileStoppedKeepsAppResult(t *testing.T) {
	s := testServer(t)
	isolateUpdateEgress(t, s)
	w := request(s, "POST", "/api/environment/versions/check", s.origin, "{}", true)
	var check environmentCheck
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &check) != nil {
		t.Fatal(w.Code, w.Body.String())
	}
	if check.VMRunning || check.ComponentsStatus != "stopped" || check.ToolsStatus != "unknown" || check.ToolsReason != reasonEnvironmentStopped ||
		check.ClaudeDesktopStatus != "unknown" || check.ClaudeDesktop.Reason != reasonEnvironmentStopped || check.CheckedAt == "" {
		t.Fatalf("%s", w.Body.String())
	}
	if check.App.Release.Status != "failed" || check.App.Source.Status != "failed" || check.App.Build.Version != version.Version || check.Build != check.App.Build {
		t.Fatalf("app result not kept: %s", w.Body.String())
	}
	for name, managed := range cage.RequiredToolVersions() {
		if tool := check.Tools[name]; tool.Required != managed || tool.Status != "unknown" || tool.Reason != reasonEnvironmentStopped {
			t.Fatalf("%s: %+v", name, tool)
		}
	}
	if strings.Contains(w.Body.String(), "secret") {
		t.Fatal("credentials leaked")
	}
}

func TestInstalledToolVersionParsing(t *testing.T) {
	for _, test := range []struct{ name, output, want string }{
		{"code_server", "4.145.0 2cb3ad3e258891fbb51001ba465c2348d5021644 with Code 1.145.0", "4.145.0"},
		{"claude", "2.0.50 (Claude Code)", "2.0.50"},
		{"mise", "2026.10.25 linux-x64 (2026-10-25)", "2026.10.25"},
		{"gh", "gh version 2.103.3 (2026-11-20)\nhttps://github.com/cli/cli/releases/tag/v2.103.3", "2.103.3"},
		{"proxy", "v1.19.15", "1.19.15"},
		{"code_server", "4.145.0-rc.1", "4.145.0-rc.1"},
		{"gh", "", ""},
		{"gh", "gh version", ""},
		{"claude", "error: x", ""},
		{"chromium", "Chromium 156.0.8078.129 built on Debian", ""},
	} {
		if got := installedVersion(test.name, test.output); got != test.want {
			t.Errorf("%s %q: got %q, want %q", test.name, test.output, got, test.want)
		}
	}
}

func TestManagedToolStatusComparesNumerically(t *testing.T) {
	managed := cage.RequiredToolVersions()
	for _, test := range []struct{ name, output, managed, status, latest, reason string }{
		{"code_server", "4.99.0 abc with Code 1.99.0", "4.145.0", "update_available", "4.145.0", ""},
		{"proxy", "v2.103.3", "2.103.3", "current", "2.103.3", ""},
		{"gh", "gh version 2.104.0 (2026-12-01)", "2.103.3", "current", "2.103.3", ""},
		{"mise", "2026.10.25 linux-x64 (2026-10-25)", "2026.10.25", "current", "2026.10.25", ""},
		{"code_server", "", "4.145.0", "unknown", "", reasonInstalledUnknown},
		// dpkg orders these as the tools update will: a suffix after "-" is a
		// Debian revision, and 3+9 is not the number 39.
		{"code_server", "4.145.0-rc.1", "4.145.0", "current", "4.145.0", ""},
		{"gh", "gh version 1.2.3+9 (2026-12-01)", "1.2.4", "update_available", "1.2.4", ""},
		{"claude", "2.0.50 (Claude Code)", managed["claude"], "unchecked", "", ""},
		{"chromium", "Chromium 156.0.8078.129", managed["chromium"], "unchecked", "", ""},
	} {
		status, latest, reason := managedToolStatus(test.name, test.output, test.managed)
		if status != test.status || latest != test.latest || reason != test.reason {
			t.Errorf("%s %q vs %q: %q %q %q", test.name, test.output, test.managed, status, latest, reason)
		}
	}
}

// TestToolStatusPredictsTheToolsUpdate runs what guest-tools.sh runs before
// it installs, cage_tool_version and dpkg --compare-versions, on the inputs
// managedToolStatus reads, and requires the same decision.
func TestToolStatusPredictsTheToolsUpdate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("guest-tools.sh runs in the Linux environment")
	}
	dpkg, err := exec.LookPath("dpkg")
	if err != nil {
		t.Skip("dpkg is not installed")
	}
	source, err := os.ReadFile(filepath.Join("..", "cage", "guest-tools.sh"))
	if err != nil {
		t.Fatal(err)
	}
	_, function, ok := strings.Cut(string(source), "\ncage_tool_version() {\n")
	function, _, found := strings.Cut(function, "\n}\n")
	if !ok || !found {
		t.Fatal("cage_tool_version not found in guest-tools.sh")
	}
	function = "cage_tool_version() {\n" + function + "\n}\n"
	for _, test := range []struct{ output, managed string }{
		{"4.145.0-rc.1", "4.145.0"},
		{"1.2.3+9", "1.2.4"},
		{"1.2.3+9", "1.2.3"},
		{"v2.103.3", "2.103.3"},
		{"4.99.0 abc with Code 1.99.0", "4.145.0"},
		{"2026.10.25 linux-x64 (2026-10-25)", "2026.1.1"},
		{"2.0.50 (Claude Code)", "2.1.9"},
		{"2.10.0 (Claude Code)", "2.9.9"},
		{"1.0.0~rc1", "1.0.0"},
		{"not a version", "1.0.0"},
	} {
		cmd := exec.Command("bash", "--noprofile", "--norc", "-c", function+`printf '%s\n' "$1" | cage_tool_version`, "bash", test.output)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("cage_tool_version %q: %v", test.output, err)
		}
		current := strings.TrimPrefix(strings.TrimSpace(string(out)), "v")
		if have := installedVersion("code_server", test.output); have != current {
			t.Fatalf("%q: installedVersion %q, cage_tool_version %q", test.output, have, current)
		}
		status, _, _ := managedToolStatus("code_server", test.output, test.managed)
		skips := current != "" && exec.Command(dpkg, "--compare-versions", current, "ge", test.managed).Run() == nil
		if want := map[bool]string{true: "current", false: "update_available"}[skips]; current != "" && status != want {
			t.Errorf("%q vs %s: status %q, but the tools update would decide %q", test.output, test.managed, status, want)
		}
		if current == "" && status != "unknown" {
			t.Errorf("%q: status %q without a version", test.output, status)
		}
	}
}

func TestToolsSummaryCountsOnlyWhatTheToolsUpdateInstalls(t *testing.T) {
	tools := func(statuses map[string]string) map[string]toolVersion {
		result := map[string]toolVersion{}
		for name := range cage.RequiredToolVersions() {
			result[name] = toolVersion{Status: "current"}
		}
		for name, status := range statuses {
			result[name] = toolVersion{Status: status}
		}
		return result
	}
	for _, test := range []struct {
		name     string
		statuses map[string]string
		status   string
		count    int
	}{
		{"all current", nil, "current", 0},
		{"one update", map[string]string{"gh": "update_available"}, "update_available", 1},
		{"updates and unknown", map[string]string{"gh": "update_available", "mise": "update_available", "code_server": "unknown"}, "update_available", 2},
		{"unknown", map[string]string{"code_server": "unknown"}, "unknown", 0},
		{"awaiting online check", map[string]string{"chromium": "unchecked"}, "", 0},
		{"proxy ships with the app", map[string]string{"proxy": "update_available"}, "current", 0},
	} {
		if status, count := summarizeTools(tools(test.statuses)); status != test.status || count != test.count {
			t.Errorf("%s: %q %d", test.name, status, count)
		}
	}
}

// scriptGuest answers every script with one reply and records what ran.
type scriptGuest struct {
	Guest
	scripts []string
	reply   []byte
	err     error
}

func (g *scriptGuest) Run(_ context.Context, script string) ([]byte, error) {
	g.scripts = append(g.scripts, script)
	return g.reply, g.err
}

func upstreamTestCheck() environmentCheck {
	tools := map[string]toolVersion{}
	for name, managed := range cage.RequiredToolVersions() {
		tools[name] = toolVersion{Required: managed, Status: "unchecked"}
	}
	set := func(name, current, status, latest, reason string) {
		e := tools[name]
		e.Current, e.Status, e.Latest, e.Reason = current, status, latest, reason
		tools[name] = e
	}
	set("code_server", "4.145.0 abc with Code 1.145.0", "current", "4.145.0", "")
	set("mise", "2026.1.1 linux-x64", "update_available", "2026.10.25", "")
	set("gh", "", "unknown", "", reasonInstalledUnknown)
	set("chromium", "Chromium 156.0.8078.79 built on Debian", "unchecked", "", "")
	set("claude", "2.0.50 (Claude Code)", "unchecked", "", "")
	return environmentCheck{environmentVersionView: environmentVersionView{VMRunning: true, ComponentsStatus: "current", Tools: tools}}
}

func TestUpstreamCheckIsolatesEachItem(t *testing.T) {
	s := testServer(t)
	for _, test := range []struct {
		name       string
		running    bool
		components string
		guest      *scriptGuest
		reason     string
		probed     bool
	}{
		{"guest error", true, "current", &scriptGuest{err: errors.New("connection closed")}, reasonGuestUnreadable, true},
		{"invalid reply", true, "current", &scriptGuest{reply: []byte("not json")}, reasonGuestUnreadable, true},
		{"components pending", true, "update_required", &scriptGuest{}, reasonComponentsPending, false},
		{"recovery pending", true, "recovery_required", &scriptGuest{}, reasonComponentsPending, false},
		{"components unreadable", true, "unknown", &scriptGuest{}, reasonGuestUnreadable, false},
		{"stopped", false, "stopped", &scriptGuest{}, reasonEnvironmentStopped, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			check := upstreamTestCheck()
			check.VMRunning, check.ComponentsStatus = test.running, test.components
			s.checkUpstream(context.Background(), test.guest, &check)
			if test.probed != (len(test.guest.scripts) == 1) {
				t.Fatalf("probe ran %d times", len(test.guest.scripts))
			}
			// A failed index read ends the check; npm is never asked.
			if test.probed && test.guest.scripts[0] != guestAPTProbe {
				t.Fatalf("not the index probe: %.60q", test.guest.scripts[0])
			}
			for _, name := range []string{"chromium", "claude"} {
				if e := check.Tools[name]; e.Status != "unknown" || e.Reason != test.reason || e.Latest != "" {
					t.Fatalf("%s: %+v", name, e)
				}
			}
			if e := check.Tools["code_server"]; e.Status != "current" || e.Latest != "4.145.0" {
				t.Fatalf("local answer lost: %+v", e)
			}
			if e := check.Tools["mise"]; e.Status != "update_available" || e.Latest != "2026.10.25" {
				t.Fatalf("local answer lost: %+v", e)
			}
			if e := check.Tools["gh"]; e.Status != "unknown" || e.Reason != reasonInstalledUnknown {
				t.Fatalf("local answer lost: %+v", e)
			}
			if check.ToolsStatus != "update_available" || check.UpdatableCount != 1 || check.ToolsReason != test.reason ||
				check.ClaudeDesktopStatus != "unknown" || check.ClaudeDesktop.Reason != test.reason {
				t.Fatalf("%+v", check)
			}
		})
	}
}

// Real apt-cache policy output, rearranged: the Debian index offers a newer
// Chromium through mirror+file sources, and Claude Desktop is current.
const aptPolicyNewerChromium = `chromium:
  Installed: 156.0.8078.79-1~deb13u1
  Candidate: 156.0.8078.129-1~deb13u1
  Version table:
     156.0.8078.129-1~deb13u1 500
        500 mirror+file:/etc/apt/mirrors/debian-security.list trixie-security/main amd64 Packages
 *** 156.0.8078.79-1~deb13u1 500
        500 mirror+file:/etc/apt/mirrors/debian.list trixie/main amd64 Packages
        100 /var/lib/dpkg/status
claude-desktop:
  Installed: 18.35363.2
  Candidate: 18.35363.2
  Version table:
 *** 18.35363.2 500
        500 https://apt.example.org/claude-desktop stable/main amd64 Packages
        100 /var/lib/dpkg/status
     18.19841.1 500
        500 https://apt.example.org/claude-desktop stable/main amd64 Packages
`

// Only dpkg's status knows Chromium, and Claude Desktop is not a package.
const aptPolicyStatusOnly = `chromium:
  Installed: 156.0.8078.79-1~deb13u1
  Candidate: 156.0.8078.79-1~deb13u1
  Version table:
 *** 156.0.8078.79-1~deb13u1 100
        100 /var/lib/dpkg/status
`

// The index offers Claude Desktop, but it is not installed.
const aptPolicyDesktopAbsent = `chromium:
  Installed: 156.0.8078.129-1~deb13u1
  Candidate: 156.0.8078.129-1~deb13u1
  Version table:
 *** 156.0.8078.129-1~deb13u1 500
        500 mirror+file:/etc/apt/mirrors/debian-security.list trixie-security/main amd64 Packages
        100 /var/lib/dpkg/status
claude-desktop:
  Installed: (none)
  Candidate: 18.35363.2
  Version table:
     18.35363.2 500
        500 https://apt.example.org/claude-desktop stable/main amd64 Packages
`

// The same packages, each with a record per architecture as a multiarch
// environment lists them.
const aptPolicyMultiarch = `chromium:amd64:
  Installed: 156.0.8078.79-1~deb13u1
  Candidate: 156.0.8078.129-1~deb13u1
  Version table:
     156.0.8078.129-1~deb13u1 500
        500 mirror+file:/etc/apt/mirrors/debian-security.list trixie-security/main amd64 Packages
 *** 156.0.8078.79-1~deb13u1 100
        100 /var/lib/dpkg/status
chromium:arm64:
  Installed: (none)
  Candidate: 156.0.8078.129-1~deb13u1
  Version table:
     156.0.8078.129-1~deb13u1 500
        500 mirror+file:/etc/apt/mirrors/debian-security.list trixie-security/main arm64 Packages
claude-desktop:amd64:
  Installed: 18.35363.2
  Candidate: 18.35363.2
  Version table:
 *** 18.35363.2 500
        500 https://apt.example.org/claude-desktop stable/main amd64 Packages
        100 /var/lib/dpkg/status
claude-desktop:arm64:
  Installed: (none)
  Candidate: (none)
  Version table:
`

// reverseParagraphs lists the packages of an apt-cache policy answer in the
// opposite order.
func reverseParagraphs(policy string) string {
	var paragraphs []string
	for _, line := range strings.SplitAfter(policy, "\n") {
		if line != "" && line[0] != ' ' || len(paragraphs) == 0 {
			paragraphs = append(paragraphs, "")
		}
		paragraphs[len(paragraphs)-1] += line
	}
	for i, j := 0, len(paragraphs)-1; i < j; i, j = i+1, j-1 {
		paragraphs[i], paragraphs[j] = paragraphs[j], paragraphs[i]
	}
	return strings.Join(paragraphs, "")
}

func TestGuestAPTProbeReadsTheIndexWithoutChangingIt(t *testing.T) {
	python := testPython3(t)
	for _, script := range []string{guestAPTProbe, guestRegistryScript, guestRegistryStop(strings.Repeat("a", 32))} {
		for _, word := range []string{"sudo", "apt-get", "'install'", "'upgrade'", "/etc/workbench"} {
			if strings.Contains(script, word) {
				t.Fatalf("read-only probe mentions %q", word)
			}
		}
	}
	if strings.Contains(guestAPTProbe, "npm") {
		t.Fatal("the index probe starts npm")
	}
	_, script, _ := strings.Cut(guestAPTProbe, "\n")
	script = strings.TrimSuffix(script, "\nCAGE_APT")
	// Every command the probe starts is recorded; anything but the read-only
	// queries fails the run.
	const harness = `
import atexit,json,os,shutil,subprocess,sys
real_run=subprocess.run
calls=[]
def fake_run(args, **kwargs):
    calls.append(list(args))
    if args==['dpkg','--print-architecture']:
        return subprocess.CompletedProcess(args,0,os.environ['TEST_ARCH']+'\n','')
    if args[:2]==['apt-cache','policy']:
        return subprocess.CompletedProcess(args,0,os.environ['TEST_APT_POLICY'],'')
    if args[:2]==['dpkg','--compare-versions']:
        forced=os.environ.get('TEST_DPKG')
        if forced=='timeout':
            raise subprocess.TimeoutExpired(args,4)
        if forced:
            return subprocess.CompletedProcess(args,int(forced),'','')
        if shutil.which('dpkg'):
            return real_run(args, **kwargs)
        return subprocess.CompletedProcess(args,0 if args[2]!=args[4] else 1,'','')
    raise AssertionError('unexpected command: %r' % (args,))
subprocess.run=fake_run
atexit.register(lambda: sys.stderr.write(json.dumps(calls)))
`
	probe := func(t *testing.T, policy, arch, dpkg string) (environmentCheck, [][]string) {
		t.Helper()
		cmd := exec.Command(python, "-c", harness+script)
		cmd.Env = append(os.Environ(), "TEST_APT_POLICY="+policy, "TEST_ARCH="+arch, "TEST_DPKG="+dpkg)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("probe: %v\n%s", err, stderr.String())
		}
		var calls [][]string
		if err := json.Unmarshal([]byte(stderr.String()), &calls); err != nil {
			t.Fatalf("calls: %v\n%s", err, stderr.String())
		}
		// The real output goes through the same decoding as a guest answer.
		snapshot, err := probeAPT(context.Background(), &scriptGuest{reply: out})
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		check := upstreamTestCheck()
		applyUpstream(&check, snapshot, nil, "")
		return check, calls
	}
	heads := func(calls [][]string) string {
		var result []string
		for _, c := range calls {
			result = append(result, strings.Join(c[:min(2, len(c))], " "))
		}
		return strings.Join(result, ",")
	}

	t.Run("newer candidate", func(t *testing.T) {
		check, calls := probe(t, aptPolicyNewerChromium, "amd64", "")
		if got := heads(calls); got != "dpkg --print-architecture,apt-cache policy,dpkg --compare-versions" {
			t.Fatalf("commands: %s", got)
		}
		if got := strings.Join(calls[1], " "); got != "apt-cache policy chromium claude-desktop" {
			t.Fatal(got)
		}
		if got := strings.Join(calls[2], " "); got != "dpkg --compare-versions 156.0.8078.129-1~deb13u1 gt 156.0.8078.79-1~deb13u1" {
			t.Fatal(got)
		}
		if e := check.Tools["chromium"]; e.Status != "update_available" || e.Latest != "156.0.8078.129-1~deb13u1" || e.Reason != "" {
			t.Fatalf("chromium: %+v", e)
		}
		if check.ClaudeDesktopStatus != "current" || check.ClaudeDesktop.Latest != "18.35363.2" || check.ClaudeDesktop.Reason != "" {
			t.Fatalf("desktop: %+v %+v", check.ClaudeDesktopStatus, check.ClaudeDesktop)
		}
		// npm was not asked here: Claude Code waits for the registry lookup.
		if e := check.Tools["claude"]; e.Status != "unknown" || e.Reason != reasonRegistryClosed {
			t.Fatalf("claude: %+v", e)
		}
	})
	t.Run("status only", func(t *testing.T) {
		check, _ := probe(t, aptPolicyStatusOnly, "amd64", "")
		if e := check.Tools["chromium"]; e.Status != "unknown" || e.Reason != reasonIndexMissing {
			t.Fatalf("chromium: %+v", e)
		}
		if check.ClaudeDesktopStatus != "not_installed" {
			t.Fatalf("desktop: %q", check.ClaudeDesktopStatus)
		}
	})
	t.Run("desktop not installed", func(t *testing.T) {
		check, calls := probe(t, aptPolicyDesktopAbsent, "amd64", "")
		if got := heads(calls); got != "dpkg --print-architecture,apt-cache policy" {
			t.Fatalf("commands: %s", got)
		}
		if e := check.Tools["chromium"]; e.Status != "current" || e.Latest != "156.0.8078.129-1~deb13u1" {
			t.Fatalf("chromium: %+v", e)
		}
		if check.ClaudeDesktopStatus != "not_installed" {
			t.Fatalf("desktop: %q", check.ClaudeDesktopStatus)
		}
	})
	// dpkg answers 0 (newer) or 1 (not newer); anything else, including a
	// timeout, says nothing about the order.
	for _, dpkg := range []string{"2", "255", "timeout"} {
		t.Run("dpkg "+dpkg, func(t *testing.T) {
			check, _ := probe(t, aptPolicyNewerChromium, "amd64", dpkg)
			if e := check.Tools["chromium"]; e.Status != "unknown" || e.Latest != "" || e.Reason != reasonGuestUnreadable {
				t.Fatalf("chromium: %+v", e)
			}
			if check.ToolsStatus == "current" {
				t.Fatal("a failed comparison counted as current")
			}
		})
	}
	t.Run("dpkg not newer", func(t *testing.T) {
		check, _ := probe(t, aptPolicyNewerChromium, "amd64", "1")
		if e := check.Tools["chromium"]; e.Status != "current" {
			t.Fatalf("chromium: %+v", e)
		}
	})
	for _, order := range []string{"listed", "reversed"} {
		policy := aptPolicyMultiarch
		if order == "reversed" {
			policy = reverseParagraphs(policy)
		}
		t.Run("multiarch "+order, func(t *testing.T) {
			check, _ := probe(t, policy, "amd64", "")
			if e := check.Tools["chromium"]; e.Status != "update_available" || e.Latest != "156.0.8078.129-1~deb13u1" {
				t.Fatalf("chromium: %+v", e)
			}
			if check.ClaudeDesktopStatus != "current" || check.ClaudeDesktop.Latest != "18.35363.2" {
				t.Fatalf("desktop: %q %+v", check.ClaudeDesktopStatus, check.ClaudeDesktop)
			}
			// The other architecture's records answer for an arm64 environment.
			check, _ = probe(t, policy, "arm64", "")
			if e := check.Tools["chromium"]; e.Status != "unknown" || e.Reason != reasonInstalledUnknown {
				t.Fatalf("arm64 chromium: %+v", e)
			}
			if check.ClaudeDesktopStatus != "not_installed" {
				t.Fatalf("arm64 desktop: %q", check.ClaudeDesktopStatus)
			}
		})
	}
	if got := reverseParagraphs(aptPolicyMultiarch); !strings.HasPrefix(got, "claude-desktop:arm64:") || len(got) != len(aptPolicyMultiarch) {
		t.Fatalf("reversed: %.40q", got)
	}
}

// registryFixture runs the registry lookup as the environment's Bash would,
// with an npm that records itself and then answers or hangs.
type registryFixture struct {
	t     *testing.T
	home  string
	tmp   string
	state string
	nonce string
}

func newRegistryFixture(t *testing.T) *registryFixture {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the registry lookup runs in the Linux environment")
	}
	python := testPython3(t)
	root := t.TempDir()
	f := &registryFixture{t: t, home: filepath.Join(root, "home"), tmp: filepath.Join(root, "tmp"), state: filepath.Join(root, "state"), nonce: randomToken()[:32]}
	bin := filepath.Join(f.home, ".local", "bin")
	for _, dir := range []string{bin, f.tmp, f.state} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	// A hanging npm keeps its arguments, cache name included, in its command line.
	npm := `#!/bin/sh
printf '%s\n' "$@" > "$TEST_STATE/args.tmp" && mv "$TEST_STATE/args.tmp" "$TEST_STATE/args"
for a; do case "$a" in --cache=*) [ -d "${a#--cache=}" ] && : > "$TEST_STATE/cache-existed";; esac; done
case "$TEST_NPM" in
ok) echo '"2.1.9"' ;;
hang) printf '%s\n' "$$" > "$TEST_STATE/pid"; exec "` + python + `" -c 'import time; time.sleep(60)' "$@" ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "npm"), []byte(npm), 0700); err != nil {
		t.Fatal(err)
	}
	// python3 is what the environment calls.
	if err := os.Symlink(python, filepath.Join(bin, "python3")); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *registryFixture) command(script, npm string) *exec.Cmd {
	cmd := exec.Command("/bin/bash", "--noprofile", "--norc", "-c", script)
	cmd.Env = append(os.Environ(), "HOME="+f.home, "TMPDIR="+f.tmp, "TEST_STATE="+f.state, "TEST_NPM="+npm,
		"PATH="+filepath.Join(f.home, ".local", "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	return cmd
}

func (f *registryFixture) answer(out []byte) registryAnswer {
	f.t.Helper()
	var answer registryAnswer
	if err := json.Unmarshal(out, &answer); err != nil {
		f.t.Fatalf("%v: %q", err, out)
	}
	return answer
}

// npmPID waits for a hanging npm to start.
func (f *registryFixture) npmPID() int {
	f.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if data, err := os.ReadFile(filepath.Join(f.state, "pid")); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(data))); err == nil {
				return pid
			}
		}
	}
	f.t.Fatal("npm did not start")
	return 0
}

// requireEnded checks that npm is gone and no cache is left.
func (f *registryFixture) requireEnded(pid int) {
	f.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		alive := pid != 0 && processAliveForTest(pid)
		caches, _ := filepath.Glob(filepath.Join(f.tmp, "cage-registry-"+f.nonce+"-*"))
		if !alive && len(caches) == 0 {
			return
		}
		if time.Now().After(deadline) {
			f.t.Fatalf("npm alive=%v, caches left=%v", alive, caches)
		}
	}
}

func processAliveForTest(pid int) bool {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		// Without /proc, signal 0 asks whether the process exists.
		p, err := os.FindProcess(pid)
		return err == nil && p.Signal(syscall.Signal(0)) == nil
	}
	// A killed process not yet reaped is a zombie: it no longer runs.
	_, rest, _ := strings.Cut(string(data), ") ")
	return !strings.HasPrefix(rest, "Z")
}

func TestGuestRegistryLookup(t *testing.T) {
	t.Run("answers and removes its cache", func(t *testing.T) {
		f := newRegistryFixture(t)
		stale := filepath.Join(f.tmp, "cage-registry-"+strings.Repeat("0", 32)+"-old")
		fresh := filepath.Join(f.tmp, "cage-registry-"+strings.Repeat("1", 32)+"-running")
		for _, dir := range []string{stale, fresh} {
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
		}
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(stale, old, old); err != nil {
			t.Fatal(err)
		}
		out, err := f.command(guestRegistryProbe(f.nonce, 9*time.Second), "ok").Output()
		if err != nil {
			t.Fatal(err)
		}
		if answer := f.answer(out); !answer.Queried || answer.Latest != "2.1.9" {
			t.Fatalf("%+v", answer)
		}
		args, err := os.ReadFile(filepath.Join(f.state, "args"))
		if err != nil {
			t.Fatal(err)
		}
		for _, option := range []string{"view", "--registry=https://registry.npmjs.org", "--logs-max=0", "--update-notifier=false", "--fetch-retries=0", "--fetch-timeout=8000", "@anthropic-ai/claude-code@latest", "--cache=" + filepath.Join(f.tmp, "cage-registry-"+f.nonce+"-")} {
			if !strings.Contains(string(args), option) {
				t.Fatalf("npm without %s: %s", option, args)
			}
		}
		if _, err := os.Stat(filepath.Join(f.state, "cache-existed")); err != nil {
			t.Fatal("npm had no temporary cache")
		}
		f.requireEnded(0)
		if _, err := os.Stat(stale); !os.IsNotExist(err) {
			t.Fatal("a cache a killed lookup left was kept")
		}
		if _, err := os.Stat(fresh); err != nil {
			t.Fatal("a running lookup's cache was removed")
		}
	})
	t.Run("ends npm at its deadline", func(t *testing.T) {
		f := newRegistryFixture(t)
		started := time.Now()
		out, err := f.command(guestRegistryProbe(f.nonce, 2*time.Second), "hang").Output()
		if err != nil {
			t.Fatal(err)
		}
		if answer := f.answer(out); !answer.Queried || answer.Latest != "" {
			t.Fatalf("%+v", answer)
		}
		if elapsed := time.Since(started); elapsed > 10*time.Second {
			t.Fatalf("lookup outlived its deadline: %v", elapsed)
		}
		f.requireEnded(f.npmPID())
	})
	t.Run("ends npm when its connection closes", func(t *testing.T) {
		f := newRegistryFixture(t)
		cmd := f.command(guestRegistryProbe(f.nonce, 30*time.Second), "hang")
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pid := f.npmPID()
		// The host side of the connection goes away, as when ssh is killed.
		if err := stdout.Close(); err != nil {
			t.Fatal(err)
		}
		f.requireEnded(pid)
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			t.Fatal("lookup kept running without its connection")
		}
	})
	t.Run("guestRegistryStop ends npm", func(t *testing.T) {
		if runtime.GOOS != "linux" {
			t.Skip("guestRegistryStop reads the Linux process table")
		}
		f := newRegistryFixture(t)
		cmd := f.command(guestRegistryProbe(f.nonce, 30*time.Second), "hang")
		var out strings.Builder
		cmd.Stdout = &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pid := f.npmPID()
		// Another lookup's npm is left alone.
		other := newRegistryFixture(t)
		otherCmd := other.command(guestRegistryProbe(other.nonce, 30*time.Second), "hang")
		if err := otherCmd.Start(); err != nil {
			t.Fatal(err)
		}
		otherPID := other.npmPID()
		defer func() {
			if p, err := os.FindProcess(otherPID); err == nil {
				_ = p.Kill()
			}
			_ = otherCmd.Wait()
		}()
		if err := f.command(guestRegistryStop(f.nonce), "").Run(); err != nil {
			t.Fatalf("stop: %v", err)
		}
		f.requireEnded(pid)
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
		if answer := f.answer([]byte(out.String())); !answer.Queried || answer.Latest != "" {
			t.Fatalf("%+v", answer)
		}
		if !processAliveForTest(otherPID) {
			t.Fatal("stopped another lookup's npm")
		}
	})
	t.Run("refuses an invalid lookup", func(t *testing.T) {
		f := newRegistryFixture(t)
		for _, script := range []string{guestRegistryProbe("not-a-nonce", 9*time.Second), guestRegistryProbe(f.nonce, time.Second)} {
			out, err := f.command(script, "ok").Output()
			if err != nil {
				t.Fatal(err)
			}
			if answer := f.answer(out); !answer.Queried || answer.Latest != "" {
				t.Fatalf("%+v", answer)
			}
			if _, err := os.Stat(filepath.Join(f.state, "args")); !os.IsNotExist(err) {
				t.Fatal("npm ran")
			}
		}
	})
}

// upstreamGuest answers the index probe and the registry lookup as a running
// environment would, and records what ran in order.
type upstreamGuest struct {
	Guest
	mu       sync.Mutex
	events   []string
	scripts  []string
	apt      func() ([]byte, error)
	registry func(ctx context.Context) ([]byte, error)
	stop     func()
}

func (g *upstreamGuest) record(event, script string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.events, g.scripts = append(g.events, event), append(g.scripts, script)
}

func (g *upstreamGuest) Run(ctx context.Context, script string) ([]byte, error) {
	switch {
	case script == guestAPTProbe:
		g.record("apt", script)
		return g.apt()
	case strings.Contains(script, "<<'CAGE_REGISTRY_STOP'"):
		g.record("stop", script)
		if g.stop != nil {
			g.stop()
		}
		return nil, nil
	case strings.Contains(script, "<<'CAGE_REGISTRY'"):
		g.record("registry", script)
		return g.registry(ctx)
	}
	g.record("unexpected", script)
	return nil, errors.New("unexpected script")
}

func (g *upstreamGuest) history() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return strings.Join(g.events, ",")
}

const upstreamAPTAnswer = `{"apt_read":true,"apt":{"chromium":{"installed":"156.0.8078.79-1~deb13u1","candidate":"156.0.8078.129-1~deb13u1","remote":true,"order":"newer"}}}`

func TestRegistryLookupNeverOutlivesTheGrant(t *testing.T) {
	aptAnswer := func() ([]byte, error) { return []byte(upstreamAPTAnswer), nil }
	keptIndex := func(t *testing.T, check environmentCheck) {
		t.Helper()
		if e := check.Tools["chromium"]; e.Status != "update_available" || e.Latest != "156.0.8078.129-1~deb13u1" {
			t.Fatalf("index answer lost: %+v", e)
		}
		if check.ClaudeDesktopStatus != "not_installed" || check.ToolsReason != "" {
			t.Fatalf("%q %q", check.ClaudeDesktopStatus, check.ToolsReason)
		}
	}
	t.Run("open network", func(t *testing.T) {
		s, gate := grantedToolUpdateServer(t)
		guest := &upstreamGuest{apt: aptAnswer, registry: func(context.Context) ([]byte, error) {
			return []byte("\n\n\n{\"queried\":true,\"latest\":\"2.1.9\"}\n"), nil
		}}
		check := upstreamTestCheck()
		s.checkUpstream(context.Background(), guest, &check)
		if got := guest.history(); got != "apt,registry" {
			t.Fatal(got)
		}
		seconds, _, _ := strings.Cut(strings.TrimPrefix(guest.scripts[1], "CAGE_REGISTRY_SECONDS="), " ")
		n, err := strconv.Atoi(seconds)
		lease := time.Until(gate.Status().Until)
		if err != nil || n < 1 || n > int(registryQueryLimit/time.Second) || time.Duration(n)*time.Second > lease-registryLeaseMargin {
			t.Fatalf("lookup seconds %q with %v left on the grant", seconds, lease)
		}
		if e := check.Tools["claude"]; e.Status != "update_available" || e.Latest != "2.1.9" {
			t.Fatalf("claude: %+v", e)
		}
		keptIndex(t, check)
		if len(s.registryQueries) != 0 {
			t.Fatal("finished lookup still registered")
		}
	})
	t.Run("never open", func(t *testing.T) {
		s := testServer(t)
		guest := &upstreamGuest{apt: aptAnswer}
		check := upstreamTestCheck()
		s.checkUpstream(context.Background(), guest, &check)
		if got := guest.history(); got != "apt" {
			t.Fatal(got)
		}
		if e := check.Tools["claude"]; e.Status != "unknown" || e.Reason != reasonRegistryClosed {
			t.Fatalf("claude: %+v", e)
		}
		keptIndex(t, check)
	})
	t.Run("closed while the index is read", func(t *testing.T) {
		s, gate := grantedToolUpdateServer(t)
		guest := &upstreamGuest{apt: func() ([]byte, error) {
			if err := s.pauseNetworkNow("test pause"); err != nil {
				t.Error(err)
			}
			return []byte(upstreamAPTAnswer), nil
		}}
		check := upstreamTestCheck()
		s.checkUpstream(context.Background(), guest, &check)
		if got := guest.history(); got != "apt" {
			t.Fatalf("npm asked after the gate closed: %s", got)
		}
		if gate.Status().Mode != cage.GateClosed {
			t.Fatal("pause did not close the gate")
		}
		if e := check.Tools["claude"]; e.Status != "unknown" || e.Reason != reasonRegistryClosed {
			t.Fatalf("claude: %+v", e)
		}
		keptIndex(t, check)
	})
	t.Run("closed during the lookup", func(t *testing.T) {
		s, gate := grantedToolUpdateServer(t)
		started := make(chan struct{})
		var modeAtStop string
		guest := &upstreamGuest{apt: aptAnswer,
			registry: func(ctx context.Context) ([]byte, error) {
				close(started)
				<-ctx.Done()
				return nil, ctx.Err()
			},
			stop: func() { modeAtStop = gate.Status().Mode },
		}
		check := upstreamTestCheck()
		done := make(chan struct{})
		go func() { defer close(done); s.checkUpstream(context.Background(), guest, &check) }()
		<-started
		if err := s.pauseNetworkNow("test pause"); err != nil {
			t.Fatal(err)
		}
		if got := guest.history(); got != "apt,registry,stop" {
			t.Fatalf("lookup not stopped before the gate closed: %s", got)
		}
		if modeAtStop != cage.GateOpen || gate.Status().Mode != cage.GateClosed {
			t.Fatalf("gate %v when npm was stopped, %v after the pause", modeAtStop, gate.Status().Mode)
		}
		<-done
		if !strings.Contains(guest.scripts[2], "CAGE_REGISTRY_NONCE="+registryNonceOf(t, guest.scripts[1])+" ") {
			t.Fatal("stopped another lookup")
		}
		if e := check.Tools["claude"]; e.Status != "unknown" || e.Reason != reasonRegistryFailed {
			t.Fatalf("claude: %+v", e)
		}
		keptIndex(t, check)
	})
	t.Run("request ends during the lookup", func(t *testing.T) {
		s, gate := grantedToolUpdateServer(t)
		ctx, cancel := context.WithCancel(context.Background())
		guest := &upstreamGuest{apt: aptAnswer, registry: func(ctx context.Context) ([]byte, error) {
			cancel()
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		check := upstreamTestCheck()
		s.checkUpstream(ctx, guest, &check)
		if got := guest.history(); got != "apt,registry,stop" {
			t.Fatalf("lookup not stopped in the environment: %s", got)
		}
		if gate.Status().Mode != cage.GateOpen {
			t.Fatal("a disconnected request changed the gate")
		}
		if e := check.Tools["claude"]; e.Status != "unknown" || e.Reason != reasonRegistryFailed {
			t.Fatalf("claude: %+v", e)
		}
		keptIndex(t, check)
	})
}

func registryNonceOf(t *testing.T, script string) string {
	t.Helper()
	_, rest, ok := strings.Cut(script, "CAGE_REGISTRY_NONCE=")
	nonce, _, _ := strings.Cut(rest, " ")
	if !ok || !registryNonce.MatchString(nonce) {
		t.Fatalf("no nonce: %.80q", script)
	}
	return nonce
}

// environmentCheckFixtures are the states the Environment page tells apart,
// built by applyUpstream as the check handler builds them.
func environmentCheckFixtures() map[string]environmentCheck {
	build := version.Build{Version: "0.2.5", Commit: strings.Repeat("a", 40)}
	// Fixed managed versions keep the fixture independent of tool bumps.
	required := map[string]string{"chromium": "Debian security repository", "code_server": "4.145.0", "mise": "2026.10.25", "gh": "2.103.3", "claude": "官方最新版（下载时解析）"}
	running := func(tools map[string]string, snapshot upstreamSnapshot) environmentCheck {
		check := upstreamTestCheck()
		for name, current := range tools {
			e := check.Tools[name]
			e.Current, e.Required = current, required[name]
			e.Status, e.Latest, e.Reason = managedToolStatus(name, current, e.Required)
			check.Tools[name] = e
		}
		check.Build, check.ToolsUpdateAllowed, check.CheckedAt = build, true, "2026-12-01T00:00:00Z"
		check.Controller = ControllerIdentity{Version: "0.2.5"}
		check.Components = componentVersions{Status: "current", Required: cage.GuestManifest{}}
		applyUpstream(&check, snapshot, nil, "")
		return check
	}
	current := map[string]string{
		"chromium":    "Chromium 156.0.8078.129 built on Debian",
		"code_server": "4.145.0 abc with Code 1.145.0",
		"mise":        "2026.10.25 linux-x64",
		"gh":          "gh version 2.103.3 (2026-12-01)",
		"claude":      "2.1.9 (Claude Code)",
	}
	desktop := func(installed, candidate, order string) aptCandidate {
		return aptCandidate{Installed: installed, Candidate: candidate, Remote: true, Order: order}
	}
	allCurrent := running(current, upstreamSnapshot{APTRead: true, Claude: registryAnswer{Queried: true, Latest: "2.1.9"}, APT: map[string]aptCandidate{
		"chromium":       desktop("156.0.8078.129-1~deb13u1", "156.0.8078.129-1~deb13u1", "not_newer"),
		"claude-desktop": desktop("18.35363.2", "18.35363.2", "not_newer"),
	}})
	allCurrent.App = appupdate.AboutCheck{Build: build, CheckedAt: allCurrent.CheckedAt,
		Source:  appupdate.CheckItem{Status: "current", Commit: build.Commit},
		Release: appupdate.CheckItem{Status: "current", Version: "0.2.5", Commit: build.Commit}}
	outdated := map[string]string{}
	for name, output := range current {
		outdated[name] = output
	}
	outdated["chromium"], outdated["mise"], outdated["claude"] = "Chromium 156.0.8078.79 built on Debian", "2026.1.1 linux-x64", "2.0.50 (Claude Code)"
	updates := running(outdated, upstreamSnapshot{APTRead: true, Claude: registryAnswer{Queried: true, Latest: "2.1.9"}, APT: map[string]aptCandidate{
		"chromium":       desktop("156.0.8078.79-1~deb13u1", "156.0.8078.129-1~deb13u1", "newer"),
		"claude-desktop": desktop("18.35363.2", "18.36000.1", "newer"),
	}})
	updates.App = appupdate.AboutCheck{Build: build, CheckedAt: updates.CheckedAt,
		Source:  appupdate.CheckItem{Status: "available", Commit: strings.Repeat("c", 40), AheadBy: 4},
		Release: appupdate.CheckItem{Status: "rebuild_available", Version: "0.2.5", Commit: strings.Repeat("b", 40), ReleaseName: "Cage 0.2.5", AheadBy: 2}}
	// A Claude Desktop row in the table whose comparison failed reads unknown.
	unconfirmed := running(current, upstreamSnapshot{APTRead: true, APT: map[string]aptCandidate{
		"chromium":       desktop("156.0.8078.79-1~deb13u1", "156.0.8078.129-1~deb13u1", "failed"),
		"claude-desktop": desktop("18.35363.2", "18.36000.1", "failed"),
	}})
	unconfirmed.App = appupdate.AboutCheck{Build: build, CheckedAt: unconfirmed.CheckedAt,
		Source:  appupdate.CheckItem{Status: "failed", Error: "更新源暂时限制了请求，请稍后重试", RetryAt: "2026-12-01T00:10:00Z"},
		Release: appupdate.CheckItem{Status: "failed", Error: "更新源暂时限制了请求，请稍后重试", RetryAt: "2026-12-01T00:15:00Z"}}
	stopped := upstreamTestCheck()
	stopped.VMRunning, stopped.ComponentsStatus, stopped.Build, stopped.CheckedAt = false, "stopped", build, "2026-12-01T00:00:00Z"
	stopped.Components = componentVersions{Status: "stopped", Required: cage.GuestManifest{}}
	stopped.Controller = ControllerIdentity{Version: "0.2.5"}
	for name, e := range stopped.Tools {
		e.Current, e.Required, e.Status, e.Latest, e.Reason = "", required[name], "unchecked", "", ""
		stopped.Tools[name] = e
	}
	applyUpstream(&stopped, upstreamSnapshot{}, nil, reasonEnvironmentStopped)
	stopped.App = appupdate.AboutCheck{Build: build, CheckedAt: stopped.CheckedAt,
		Source:  appupdate.CheckItem{Status: "current", Commit: build.Commit},
		Release: appupdate.CheckItem{Status: "current", Version: "0.2.5", Commit: build.Commit}}
	return map[string]environmentCheck{"all_current": allCurrent, "updates": updates, "unconfirmed": unconfirmed, "stopped": stopped}
}

// TestEnvironmentCheckFixtureMatchesTheUI keeps ui/src/testdata in step with
// what the handler serializes; the UI tests drive their text and buttons from
// it. CAGE_UPDATE_FIXTURES=1 rewrites it.
func TestEnvironmentCheckFixtureMatchesTheUI(t *testing.T) {
	data, err := json.MarshalIndent(environmentCheckFixtures(), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, '\n')
	path := filepath.Join("..", "..", "ui", "src", "testdata", "environment-check.json")
	if os.Getenv("CAGE_UPDATE_FIXTURES") == "1" {
		if err := os.WriteFile(path, data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ReplaceAll(string(want), "\r\n", "\n") != string(data) {
		t.Fatalf("%s is out of date; rerun with CAGE_UPDATE_FIXTURES=1:\n%s", path, data)
	}
}

func TestEnvironmentCheckReasonsAreTranslatable(t *testing.T) {
	catalogs, err := filepath.Glob(filepath.Join("..", "..", "ui", "src", "locales", "*.json"))
	if err != nil || len(catalogs) != 14 {
		t.Fatalf("catalogs: %v %v", catalogs, err)
	}
	for _, path := range catalogs {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var catalog map[string]string
		if err := json.Unmarshal(data, &catalog); err != nil {
			t.Fatal(path, err)
		}
		for _, reason := range []string{reasonEnvironmentStopped, reasonComponentsPending, reasonGuestUnreadable, reasonIndexMissing, reasonRegistryClosed, reasonRegistryFailed, reasonInstalledUnknown} {
			if strings.TrimSpace(catalog[reason]) == "" {
				t.Errorf("%s does not translate %q", filepath.Base(path), reason)
			}
		}
	}
}

func TestVersionQueryPublishesUpdateOnlyWithoutNewerDecision(t *testing.T) {
	s := testServer(t)
	status := func() (bool, string) {
		var v struct {
			Required bool   `json:"environment_update_required"`
			Error    string `json:"environment_update_error"`
		}
		w := request(s, "GET", "/api/status", s.origin, "", true)
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
			t.Fatal(w.Code, err)
		}
		return v.Required, v.Error
	}
	begin := func() uint64 {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.guestUpdateGeneration
	}

	// A query that found a stale manifest is published to status.
	s.noteGuestUpdateRequired(begin())
	if required, message := status(); !required || message != errGuestUpdateRequired.Error() {
		t.Fatalf("stale manifest not published: %v %q", required, message)
	}

	// An attach after the query began (here: update finished) wins.
	s.mu.Lock()
	s.setGuestUpdateLocked(false, "")
	s.mu.Unlock()
	stale := begin()
	s.mu.Lock()
	s.setGuestUpdateLocked(true, "环境组件更新尚未完成，请等待结果；失败时可以重试。")
	s.setGuestUpdateLocked(false, "")
	s.mu.Unlock()
	s.noteGuestUpdateRequired(stale)
	if required, _ := status(); required {
		t.Fatal("a query started before the update overwrote its result")
	}

	// Never while a maintenance job runs.
	release := make(chan struct{})
	if _, err := s.jobs.submit(&sync.Mutex{}, "environment-update", 0, nil, nil, func() error { <-release; return nil }); err != nil {
		t.Fatal(err)
	}
	s.noteGuestUpdateRequired(begin())
	close(release)
	if required, _ := status(); required {
		t.Fatal("a query during maintenance published its result")
	}
}

func TestMissingOrTruncatedManifestFailClosesAndRecoversOnReattach(t *testing.T) {
	if _, err := os.Stat(sshExecutable()); err != nil {
		t.Skip("OpenSSH unavailable")
	}
	for _, corrupt := range []string{"null", `{"protocol":`} {
		t.Run("manifest-"+corrupt, func(t *testing.T) {
			s := transferMountServer(t, true, "current")
			cfg, err := loadConfig(s.configPath)
			if err != nil {
				t.Fatal(err)
			}
			gate, err := cage.NewEgressGate(cfg)
			if err != nil {
				t.Fatal(err)
			}
			stopGate, err := cage.StartGateControl(s.configPath, s.instanceDir(), gate)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(stopGate)
			if err := gate.BeginCheck(); err != nil {
				t.Fatal(err)
			}
			grantTestGate(t, gate)
			s.publishGate(gate.Status())

			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = listener.Close() })
			_, key, err := ed25519.GenerateKey(rand.Reader)
			if err != nil {
				t.Fatal(err)
			}
			signer, err := ssh.NewSignerFromKey(key)
			if err != nil {
				t.Fatal(err)
			}
			sshConfig := &ssh.ServerConfig{NoClientAuth: true}
			sshConfig.AddHostKey(signer)
			var mu sync.Mutex
			manifestPayload := corrupt
			go func() {
				for {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					go func() {
						server, channels, requests, err := ssh.NewServerConn(conn, sshConfig)
						if err != nil {
							_ = conn.Close()
							return
						}
						go ssh.DiscardRequests(requests)
						for incoming := range channels {
							ch, reqs, err := incoming.Accept()
							if err != nil {
								break
							}
							for req := range reqs {
								if req.Type != "exec" {
									_ = req.Reply(false, nil)
									continue
								}
								_ = req.Reply(true, nil)
								mu.Lock()
								payload := manifestPayload
								mu.Unlock()
								_, _ = ch.Write([]byte("{\"token\":\"guest-token\"}\nvnc-secret\n" + payload + "\n"))
								_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
								break
							}
							_ = ch.Close()
						}
						_ = server.Close()
					}()
				}
			}()
			clientConfig := fmt.Sprintf("Host *\n HostName 127.0.0.1\n Port %d\n User cage\n StrictHostKeyChecking no\n UserKnownHostsFile %s\n", listener.Addr().(*net.TCPAddr).Port, os.DevNull)
			if err := os.WriteFile(filepath.Join(s.instanceDir(), "ssh.config"), []byte(clientConfig), 0600); err != nil {
				t.Fatal(err)
			}

			// First attach sees missing/truncated manifest from interrupted boot:
			// must fail-closed (close proxy gate) and flag environment_update_required.
			if err := s.attach(); !guestComponentsUnavailable(err) {
				t.Fatalf("attach with %q: got %v, want components unavailable", corrupt, err)
			}
			if gate.Status().Mode != cage.GateClosed {
				t.Fatalf("proxy gate stayed open despite %q manifest", corrupt)
			}
			s.mu.Lock()
			needsUpdate := s.guestUpdateRequired
			ready := s.ready
			s.mu.Unlock()
			if !needsUpdate || ready {
				t.Fatalf("state after %q manifest: needsUpdate=%v ready=%v", corrupt, needsUpdate, ready)
			}

			// Once retry republishes the current manifest, parseGuestConnection accepts it.
			required, _ := json.Marshal(cage.RequiredGuestManifest())
			mu.Lock()
			manifestPayload = string(required)
			mu.Unlock()
			creds, parsed, err := parseGuestConnection([]byte("{\"token\":\"guest-token\"}\nvnc-secret\n" + string(required)))
			if err != nil || parsed == nil || !parsed.Current() || creds.Token != "guest-token" {
				t.Fatalf("republished manifest not accepted: creds=%+v parsed=%+v err=%v", creds, parsed, err)
			}
		})
	}
}
