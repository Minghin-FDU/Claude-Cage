package workbench

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/Lee-xeo/Claude-Cage/internal/appupdate"
	"github.com/Lee-xeo/Claude-Cage/internal/cage"
	"github.com/Lee-xeo/Claude-Cage/internal/version"
)

// environmentCheck answers 检查最新: the local view, the Cage release check and
// what the environment's package sources offer, each failing on its own.
type environmentCheck struct {
	environmentVersionView
	App                 appupdate.AboutCheck `json:"app"`
	ToolsReason         string               `json:"tools_reason,omitempty"`
	ClaudeDesktopStatus string               `json:"claude_desktop_status"`
	ClaudeDesktop       desktopCheck         `json:"claude_desktop"`
	CheckedAt           string               `json:"checked_at"`
}

type desktopCheck struct {
	Latest string `json:"latest,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// checkEnvironmentVersions runs only when the user asks. Every part is bound
// to the request and to environmentQueryTimeout.
func (s *Server) checkEnvironmentVersions(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), environmentQueryTimeout)
	defer cancel()
	app := make(chan appupdate.AboutCheck, 1)
	go func() { app <- appupdate.CheckAbout(ctx, s.appUpdateConfig()) }()
	check := environmentCheck{environmentVersionView: s.environmentVersionView(ctx)}
	s.checkUpstream(ctx, s.link(), &check)
	check.App = <-app
	check.CheckedAt = time.Now().UTC().Format(time.RFC3339)
	jsonReply(w, check)
}

// checkUpstream probes only a running environment whose components are
// current. The npm registry is asked only while the business network is
// already open: the probe never opens, allows or restores it, and with a
// closed gate makes no connection that would move the counters the safety
// check reads.
func (s *Server) checkUpstream(ctx context.Context, guest Guest, check *environmentCheck) {
	skipped := ""
	switch {
	case !check.VMRunning:
		skipped = reasonEnvironmentStopped
	case check.ComponentsStatus == "unknown":
		skipped = reasonGuestUnreadable
	case check.ComponentsStatus != "current":
		skipped = reasonComponentsPending
	}
	var snapshot upstreamSnapshot
	var err error
	if skipped == "" {
		s.mu.Lock()
		open := s.networkOpenLocked(time.Now())
		s.mu.Unlock()
		snapshot, err = probeUpstream(ctx, guest, open)
	}
	applyUpstream(check, snapshot, err, skipped)
}

type aptCandidate struct {
	Installed string `json:"installed"`
	Candidate string `json:"candidate"`
	Remote    bool   `json:"remote"` // a repository index offers the candidate
	Newer     bool   `json:"newer"`  // dpkg orders the candidate after the installed version
}

type registryAnswer struct {
	Queried bool   `json:"queried"`
	Latest  string `json:"latest"`
}

type upstreamSnapshot struct {
	APTRead bool                    `json:"apt_read"`
	APT     map[string]aptCandidate `json:"apt"`
	Claude  registryAnswer          `json:"claude"`
}

// guestUpstreamScript runs as the login user, never through sudo. apt-cache
// policy and dpkg --compare-versions only read the index the last package
// refresh left and dpkg's status, so no index, package or configuration
// changes. npm runs only with CAGE_QUERY_REGISTRY=1 and keeps its cache in a
// temporary directory removed on exit, writing no logs.
const guestUpstreamScript = `LC_ALL=C python3 - <<'CAGE_UPSTREAM'
import json,os,re,subprocess,tempfile
from pathlib import Path
env={**os.environ,'LC_ALL':'C','PATH':str(Path.home()/'.local/bin')+':'+os.environ.get('PATH','')}
def run(args,timeout):
 try:
  result=subprocess.run(args,env=env,capture_output=True,text=True,timeout=timeout,stdin=subprocess.DEVNULL)
  return result.returncode,result.stdout
 except (OSError,subprocess.TimeoutExpired): return None,''
apt={}
apt_code,out=run(['apt-cache','policy','chromium','claude-desktop'],8)
package=version=None
for line in (out.splitlines() if apt_code==0 else []):
 if line and not line[0].isspace() and line.endswith(':'):
  package,version=line[:-1].split(':')[0],None
  apt[package]={'installed':'','candidate':'','remote':False,'newer':False}
  continue
 if package is None: continue
 item,text=apt[package],line.strip()
 if text.startswith(('Installed:','Candidate:')):
  key,value=text.split(':',1)
  item[key.lower()]='' if value.strip()=='(none)' else value.strip()
  continue
 parts=text.split()
 if parts[:1]==['***']: parts=parts[1:]
 # "<priority> <source> <suite> <arch> Packages" is a repository index, whatever
 # its method (https:, mirror+file:); dpkg's status is "<priority> /var/lib/dpkg/status".
 if len(parts)>=3 and re.fullmatch(r'-?\d+',parts[0]):
  item['remote']=item['remote'] or version==item['candidate']
 elif len(parts)==2 and re.fullmatch(r'-?\d+',parts[1]):
  version=parts[0]
for item in apt.values():
 if item['installed'] and item['candidate'] and item['candidate']!=item['installed']:
  item['newer']=run(['dpkg','--compare-versions',item['candidate'],'gt',item['installed']],4)[0]==0
claude={'queried':os.environ.get('CAGE_QUERY_REGISTRY')=='1','latest':''}
if claude['queried']:
 with tempfile.TemporaryDirectory() as cache:
  code,out=run(['npm','view','--registry=https://registry.npmjs.org','--cache='+cache,'--logs-max=0','--update-notifier=false','--fetch-retries=0','--fetch-timeout=10000','@anthropic-ai/claude-code@latest','version','--json'],15)
 try: latest=json.loads(out) if code==0 else ''
 except ValueError: latest=''
 if isinstance(latest,str) and re.fullmatch(r'[0-9]+\.[0-9]+\.[0-9]+',latest): claude['latest']=latest
print(json.dumps({'apt_read':apt_code==0,'apt':apt,'claude':claude}))
CAGE_UPSTREAM`

func guestUpstreamProbe(queryRegistry bool) string {
	flag := "0"
	if queryRegistry {
		flag = "1"
	}
	return "CAGE_QUERY_REGISTRY=" + flag + " " + guestUpstreamScript
}

// probeUpstream runs on a connection of its own, bound to ctx.
func probeUpstream(ctx context.Context, guest Guest, queryRegistry bool) (upstreamSnapshot, error) {
	var snapshot upstreamSnapshot
	data, err := guest.Run(ctx, guestUpstreamProbe(queryRegistry))
	if err == nil {
		err = json.Unmarshal(data, &snapshot)
	}
	return snapshot, err
}

// applyUpstream completes the managed tools and Claude Desktop. An item the
// probe could not answer becomes unknown with its reason; local answers stay.
func applyUpstream(check *environmentCheck, snapshot upstreamSnapshot, err error, skipped string) {
	reason := skipped
	if reason == "" && err != nil {
		reason = reasonGuestUnreadable
	}
	check.ToolsReason = reason
	if check.Tools == nil {
		check.Tools = map[string]toolVersion{}
	}
	for name := range cage.RequiredToolVersions() {
		e := check.Tools[name]
		switch {
		case e.Status == "current" || e.Status == "update_available" || e.Status == "unknown":
		case reason != "":
			e.Status, e.Latest, e.Reason = "unknown", "", reason
		case name == "chromium":
			e.Status, e.Latest, e.Reason = aptStatus(snapshot, "chromium")
		case name == "claude":
			e.Status, e.Latest, e.Reason = registryStatus(e.Current, snapshot.Claude)
		default:
			e.Status, e.Latest, e.Reason = "unknown", "", reasonGuestUnreadable
		}
		check.Tools[name] = e
	}
	check.ToolsStatus, check.UpdatableCount = summarizeTools(check.Tools)
	item, ok := snapshot.APT["claude-desktop"]
	switch {
	case reason != "":
		check.ClaudeDesktopStatus, check.ClaudeDesktop = "unknown", desktopCheck{Reason: reason}
	case !snapshot.APTRead:
		check.ClaudeDesktopStatus, check.ClaudeDesktop = "unknown", desktopCheck{Reason: reasonGuestUnreadable}
	case !ok || item.Installed == "":
		check.ClaudeDesktopStatus = "not_installed"
	default:
		status, latest, why := aptStatus(snapshot, "claude-desktop")
		check.ClaudeDesktopStatus, check.ClaudeDesktop = status, desktopCheck{Latest: latest, Reason: why}
	}
}

// aptStatus trusts only a candidate a repository index offers; a candidate
// known only from dpkg's status says nothing about what is available.
func aptStatus(snapshot upstreamSnapshot, name string) (string, string, string) {
	item := snapshot.APT[name]
	switch {
	case !snapshot.APTRead:
		return "unknown", "", reasonGuestUnreadable
	case item.Installed == "":
		return "unknown", "", reasonInstalledUnknown
	case !item.Remote:
		return "unknown", "", reasonIndexMissing
	case item.Newer:
		return "update_available", item.Candidate, ""
	}
	return "current", item.Candidate, ""
}

func registryStatus(output string, answer registryAnswer) (string, string, string) {
	switch {
	case !answer.Queried:
		return "unknown", "", reasonRegistryClosed
	case answer.Latest == "":
		return "unknown", "", reasonRegistryFailed
	}
	have := installedVersion("claude", output)
	switch {
	case have == "":
		return "unknown", answer.Latest, reasonInstalledUnknown
	case version.AtLeast(have, answer.Latest):
		return "current", answer.Latest, ""
	}
	return "update_available", answer.Latest, ""
}
