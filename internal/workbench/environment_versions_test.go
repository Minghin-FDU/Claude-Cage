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
	"strings"
	"sync"
	"testing"
	"time"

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
		{"claude", "2.0.50 (Claude Code)", managed["claude"], "unchecked", "", ""},
		{"chromium", "Chromium 156.0.8078.129", managed["chromium"], "unchecked", "", ""},
	} {
		status, latest, reason := managedToolStatus(test.name, test.output, test.managed)
		if status != test.status || latest != test.latest || reason != test.reason {
			t.Errorf("%s %q vs %q: %q %q %q", test.name, test.output, test.managed, status, latest, reason)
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
			// The test server's business network is closed: npm is never asked.
			if test.probed && !strings.HasPrefix(test.guest.scripts[0], "CAGE_QUERY_REGISTRY=0 ") {
				t.Fatalf("registry query with a closed network: %.60q", test.guest.scripts[0])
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

func TestGuestUpstreamProbeReadsTheAPTIndexWithoutChangingIt(t *testing.T) {
	python := testPython3(t)
	for _, word := range []string{"sudo", "apt-get", "'install'", "'upgrade'", "/etc/workbench"} {
		if strings.Contains(guestUpstreamScript, word) {
			t.Fatalf("read-only probe mentions %q", word)
		}
	}
	if !strings.HasPrefix(guestUpstreamProbe(true), "CAGE_QUERY_REGISTRY=1 ") || !strings.HasPrefix(guestUpstreamProbe(false), "CAGE_QUERY_REGISTRY=0 ") {
		t.Fatal("registry flag missing")
	}
	_, script, _ := strings.Cut(guestUpstreamScript, "\n")
	script = strings.TrimSuffix(script, "\nCAGE_UPSTREAM")
	// Every command the probe starts is recorded; anything but the three
	// read-only queries fails the run.
	const harness = `
import atexit,json,os,shutil,subprocess,sys
real_run=subprocess.run
calls=[]
def fake_run(args, **kwargs):
    call={'args':list(args)}
    calls.append(call)
    if args[:2]==['apt-cache','policy']:
        return subprocess.CompletedProcess(args,0,os.environ['TEST_APT_POLICY'],'')
    if args[:2]==['dpkg','--compare-versions']:
        if shutil.which('dpkg'):
            return real_run(args, **kwargs)
        return subprocess.CompletedProcess(args,0 if args[2]!=args[4] else 1,'','')
    if args[:2]==['npm','view']:
        call['cache']=next(a[len('--cache='):] for a in args if a.startswith('--cache='))
        call['cache_existed']=os.path.isdir(call['cache'])
        return subprocess.CompletedProcess(args,0,'"2.1.9"\n','')
    raise AssertionError('unexpected command: %r' % (args,))
subprocess.run=fake_run
def report():
    for call in calls:
        if 'cache' in call: call['cache_removed']=not os.path.exists(call['cache'])
    sys.stderr.write(json.dumps(calls))
atexit.register(report)
`
	type call struct {
		Args         []string `json:"args"`
		CacheExisted bool     `json:"cache_existed"`
		CacheRemoved bool     `json:"cache_removed"`
	}
	probe := func(t *testing.T, policy string, registry bool) (environmentCheck, []call) {
		t.Helper()
		cmd := exec.Command(python, "-c", harness+script)
		flag := "0"
		if registry {
			flag = "1"
		}
		cmd.Env = append(os.Environ(), "TEST_APT_POLICY="+policy, "CAGE_QUERY_REGISTRY="+flag)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("probe: %v\n%s", err, stderr.String())
		}
		var calls []call
		if err := json.Unmarshal([]byte(stderr.String()), &calls); err != nil {
			t.Fatalf("calls: %v\n%s", err, stderr.String())
		}
		// The real output goes through the same decoding as a guest answer.
		snapshot, err := probeUpstream(context.Background(), &scriptGuest{reply: out}, registry)
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		check := upstreamTestCheck()
		applyUpstream(&check, snapshot, nil, "")
		return check, calls
	}
	heads := func(calls []call) []string {
		var result []string
		for _, c := range calls {
			result = append(result, strings.Join(c.Args[:min(2, len(c.Args))], " "))
		}
		return result
	}

	t.Run("network open", func(t *testing.T) {
		check, calls := probe(t, aptPolicyNewerChromium, true)
		if got := strings.Join(heads(calls), ","); got != "apt-cache policy,dpkg --compare-versions,npm view" {
			t.Fatalf("commands: %s", got)
		}
		if got := strings.Join(calls[0].Args, " "); got != "apt-cache policy chromium claude-desktop" {
			t.Fatal(got)
		}
		if got := strings.Join(calls[1].Args, " "); got != "dpkg --compare-versions 156.0.8078.129-1~deb13u1 gt 156.0.8078.79-1~deb13u1" {
			t.Fatal(got)
		}
		npm := strings.Join(calls[2].Args, " ")
		for _, option := range []string{"--registry=https://registry.npmjs.org", "--logs-max=0", "--update-notifier=false", "--fetch-retries=0", "@anthropic-ai/claude-code@latest"} {
			if !strings.Contains(npm, option) {
				t.Fatalf("npm without %s: %s", option, npm)
			}
		}
		if !calls[2].CacheExisted || !calls[2].CacheRemoved {
			t.Fatalf("npm cache was not a removed temporary directory: %+v", calls[2])
		}
		if e := check.Tools["chromium"]; e.Status != "update_available" || e.Latest != "156.0.8078.129-1~deb13u1" || e.Reason != "" {
			t.Fatalf("chromium: %+v", e)
		}
		if e := check.Tools["claude"]; e.Status != "update_available" || e.Latest != "2.1.9" {
			t.Fatalf("claude: %+v", e)
		}
		if check.ClaudeDesktopStatus != "current" || check.ClaudeDesktop.Latest != "18.35363.2" || check.ClaudeDesktop.Reason != "" {
			t.Fatalf("desktop: %+v %+v", check.ClaudeDesktopStatus, check.ClaudeDesktop)
		}
		if check.ToolsStatus != "update_available" || check.UpdatableCount != 3 || check.ToolsReason != "" {
			t.Fatalf("summary: %q %d %q", check.ToolsStatus, check.UpdatableCount, check.ToolsReason)
		}
	})
	t.Run("network closed", func(t *testing.T) {
		check, calls := probe(t, aptPolicyNewerChromium, false)
		if got := strings.Join(heads(calls), ","); got != "apt-cache policy,dpkg --compare-versions" {
			t.Fatalf("commands: %s", got)
		}
		if e := check.Tools["claude"]; e.Status != "unknown" || e.Reason != reasonRegistryClosed {
			t.Fatalf("claude: %+v", e)
		}
		if e := check.Tools["chromium"]; e.Status != "update_available" {
			t.Fatalf("chromium: %+v", e)
		}
	})
	t.Run("status only", func(t *testing.T) {
		check, _ := probe(t, aptPolicyStatusOnly, false)
		if e := check.Tools["chromium"]; e.Status != "unknown" || e.Reason != reasonIndexMissing {
			t.Fatalf("chromium: %+v", e)
		}
		if check.ClaudeDesktopStatus != "not_installed" {
			t.Fatalf("desktop: %q", check.ClaudeDesktopStatus)
		}
	})
	t.Run("desktop not installed", func(t *testing.T) {
		check, calls := probe(t, aptPolicyDesktopAbsent, false)
		if len(calls) != 1 {
			t.Fatalf("commands: %v", heads(calls))
		}
		if e := check.Tools["chromium"]; e.Status != "current" || e.Latest != "156.0.8078.129-1~deb13u1" {
			t.Fatalf("chromium: %+v", e)
		}
		if check.ClaudeDesktopStatus != "not_installed" {
			t.Fatalf("desktop: %q", check.ClaudeDesktopStatus)
		}
	})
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
