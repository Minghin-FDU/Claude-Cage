package workbench

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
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
// current. The package index is read first, on a connection of its own, so
// its answer survives whatever happens to the registry lookup after it.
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
		aptCtx, cancel := context.WithTimeout(ctx, aptProbeTimeout)
		snapshot, err = probeAPT(aptCtx, guest)
		cancel()
		if err == nil {
			snapshot.Claude = s.queryRegistry(ctx, guest)
		}
	}
	applyUpstream(check, snapshot, err, skipped)
}

const (
	// aptProbeTimeout leaves the registry lookup most of environmentQueryTimeout.
	aptProbeTimeout = 10 * time.Second
	// registryQueryLimit bounds npm; registryLeaseMargin ends it this long
	// before the grant it relies on expires.
	registryQueryLimit  = 12 * time.Second
	registryLeaseMargin = 3 * time.Second
	// registryStopWait bounds how long a gate change waits for the
	// environment to confirm a lookup has stopped.
	registryStopWait = 3 * time.Second
)

// registryQuery is an npm registry lookup that relies on the business
// network grant in force when it began.
type registryQuery struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// beginRegistryQuery admits a lookup only while the business network is open.
// It checks under the gate operation lock, so a gate change either published
// its state before the check or finds the lookup registered and ends it
// first: see endRegistryQueries. The lookup's deadline never passes the
// current grant's.
func (s *Server) beginRegistryQuery(parent context.Context) (context.Context, time.Duration, func(), bool) {
	s.safetyOp.Lock()
	defer s.safetyOp.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if !s.networkOpenLocked(now) {
		return nil, 0, nil, false
	}
	until := s.safety.Gate.Until.Add(-registryLeaseMargin)
	if limit := now.Add(registryQueryLimit); limit.Before(until) {
		until = limit
	}
	if deadline, ok := parent.Deadline(); ok && deadline.Before(until) {
		until = deadline
	}
	if until.Sub(now) < 2*time.Second {
		return nil, 0, nil, false
	}
	ctx, cancel := context.WithDeadline(parent, until)
	q := &registryQuery{cancel: cancel, done: make(chan struct{})}
	if s.registryQueries == nil {
		s.registryQueries = map[*registryQuery]struct{}{}
	}
	s.registryQueries[q] = struct{}{}
	finish := func() {
		cancel()
		s.mu.Lock()
		delete(s.registryQueries, q)
		s.mu.Unlock()
		close(q.done)
	}
	return ctx, until.Sub(now), finish, true
}

// endRegistryQueries runs, under the gate operation lock, before any change
// that can end the open grant. It cancels every lookup and waits, at most
// registryStopWait, for the environment to confirm each has stopped. Closing
// the gate never waits longer than that.
func (s *Server) endRegistryQueries() {
	s.mu.Lock()
	queries := make([]*registryQuery, 0, len(s.registryQueries))
	for q := range s.registryQueries {
		q.cancel()
		queries = append(queries, q)
	}
	s.mu.Unlock()
	if len(queries) == 0 {
		return
	}
	timeout := time.NewTimer(registryStopWait)
	defer timeout.Stop()
	for _, q := range queries {
		select {
		case <-q.done:
		case <-timeout.C:
			return
		}
	}
}

// queryRegistry asks npm for the latest Claude Code only under an admitted
// grant. A lookup that ends early, for a gate change, a disconnected request
// or its deadline, is stopped in the environment before it counts as ended.
func (s *Server) queryRegistry(ctx context.Context, guest Guest) registryAnswer {
	queryCtx, remaining, finish, ok := s.beginRegistryQuery(ctx)
	if !ok {
		return registryAnswer{}
	}
	defer finish()
	nonce := randomToken()[:32]
	data, err := guest.Run(queryCtx, guestRegistryProbe(nonce, remaining))
	if err != nil {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), registryStopWait)
		_, _ = guest.Run(stopCtx, guestRegistryStop(nonce))
		cancel()
		return registryAnswer{Queried: true}
	}
	var answer registryAnswer
	if json.Unmarshal(data, &answer) != nil || !answer.Queried {
		return registryAnswer{Queried: true}
	}
	return answer
}

type aptCandidate struct {
	Installed string `json:"installed"`
	Candidate string `json:"candidate"`
	Remote    bool   `json:"remote"` // a repository index offers the candidate
	// Order is how dpkg places the candidate after the installed version:
	// newer, not_newer, or failed when dpkg gave no answer.
	Order string `json:"order"`
}

type registryAnswer struct {
	Queried bool   `json:"queried"`
	Latest  string `json:"latest"`
}

type upstreamSnapshot struct {
	APTRead bool                    `json:"apt_read"`
	APT     map[string]aptCandidate `json:"apt"`
	Claude  registryAnswer          `json:"-"`
}

// guestAPTProbe runs as the login user, never through sudo. apt-cache policy
// and dpkg only read the index the last package refresh left and dpkg's
// status, so no index, package or configuration changes, and nothing leaves
// the environment. Each package keeps its own record per architecture; the
// one for the environment's architecture answers.
const guestAPTProbe = `LC_ALL=C python3 - <<'CAGE_APT'
import json,os,re,subprocess
env={**os.environ,'LC_ALL':'C'}
def run(args,timeout):
 try:
  result=subprocess.run(args,env=env,capture_output=True,text=True,timeout=timeout,stdin=subprocess.DEVNULL)
  return result.returncode,result.stdout
 except (OSError,subprocess.TimeoutExpired): return None,''
names=('chromium','claude-desktop')
code,arch=run(['dpkg','--print-architecture'],4)
arch=arch.strip() if code==0 else ''
records={}
apt_code,out=run(['apt-cache','policy',*names],8)
record=version=None
for line in (out.splitlines() if apt_code==0 else []):
 if line and not line[0].isspace() and line.endswith(':'):
  record,version={'installed':'','candidate':'','remote':False,'order':''},None
  records[line[:-1]]=record
  continue
 if record is None: continue
 text=line.strip()
 if text.startswith(('Installed:','Candidate:')):
  key,value=text.split(':',1)
  record[key.lower()]='' if value.strip()=='(none)' else value.strip()
  continue
 parts=text.split()
 if parts[:1]==['***']: parts=parts[1:]
 # "<priority> <source> <suite> <arch> Packages" is a repository index, whatever
 # its method (https:, mirror+file:); dpkg's status is "<priority> /var/lib/dpkg/status".
 if len(parts)>=3 and re.fullmatch(r'-?\d+',parts[0]):
  record['remote']=record['remote'] or version==record['candidate']
 elif len(parts)==2 and re.fullmatch(r'-?\d+',parts[1]):
  version=parts[0]
apt={}
for name in names:
 keys=[name]+([name+':'+arch] if arch else [])+[name+':all']
 item=next((records[key] for key in keys if key in records),None)
 if item is None: continue
 if item['installed'] and item['candidate']:
  if item['candidate']==item['installed']: item['order']='not_newer'
  else: item['order']={0:'newer',1:'not_newer'}.get(run(['dpkg','--compare-versions',item['candidate'],'gt',item['installed']],4)[0],'failed')
 apt[name]=item
print(json.dumps({'apt_read':apt_code==0,'apt':apt}))
CAGE_APT`

// guestRegistryScript asks npm for the latest Claude Code. npm runs in a
// session of its own with a temporary cache whose name carries the lookup's
// nonce. The script ends npm and removes the cache at its deadline, as soon
// as the connection that started it is gone, or when guestRegistryStop ends
// npm; a cache a killed script left is removed by the next lookup. The
// newlines it writes while waiting are how it notices a closed connection:
// they are whitespace to the JSON reader.
const guestRegistryScript = `LC_ALL=C python3 - <<'CAGE_REGISTRY'
import glob,json,os,re,shutil,signal,subprocess,sys,tempfile,time
from pathlib import Path
env={**os.environ,'LC_ALL':'C','PATH':str(Path.home()/'.local/bin')+':'+os.environ.get('PATH','')}
seconds=int(os.environ.get('CAGE_REGISTRY_SECONDS','0') or 0)
nonce=os.environ.get('CAGE_REGISTRY_NONCE','')
deadline=time.monotonic()+seconds
root=tempfile.gettempdir()
for old in glob.glob(os.path.join(root,'cage-registry-*')):
 try:
  if time.time()-os.lstat(old).st_mtime>600: shutil.rmtree(old,ignore_errors=True)
 except OSError: pass
latest=''
if seconds>0 and re.fullmatch(r'[0-9a-f]{32}',nonce):
 cache=tempfile.mkdtemp(prefix='cage-registry-'+nonce+'-',dir=root)
 process=None
 try:
  process=subprocess.Popen(['npm','view','--registry=https://registry.npmjs.org','--cache='+cache,'--logs-max=0','--update-notifier=false','--fetch-retries=0','--fetch-timeout='+str(seconds*1000),'@anthropic-ai/claude-code@latest','version','--json'],env=env,stdin=subprocess.DEVNULL,stdout=subprocess.PIPE,stderr=subprocess.DEVNULL,start_new_session=True)
  while process.poll() is None and time.monotonic()<deadline:
   sys.stdout.write('\n'); sys.stdout.flush()
   time.sleep(0.1)
  if process.poll()==0:
   value=json.loads(process.stdout.read() or '""')
   if isinstance(value,str) and re.fullmatch(r'[0-9]+\.[0-9]+\.[0-9]+',value): latest=value
 except (OSError,ValueError): pass
 finally:
  if process is not None and process.poll() is None:
   try: os.killpg(process.pid,signal.SIGKILL)
   except OSError: pass
   process.wait()
  shutil.rmtree(cache,ignore_errors=True)
try: print(json.dumps({'queried':True,'latest':latest}))
except OSError: pass
CAGE_REGISTRY`

// registryNonce is the only form guestRegistryProbe and guestRegistryStop accept.
var registryNonce = regexp.MustCompile(`^[0-9a-f]{32}$`)

func guestRegistryProbe(nonce string, remaining time.Duration) string {
	seconds := int((remaining - time.Second) / time.Second)
	if !registryNonce.MatchString(nonce) || seconds < 1 {
		seconds = 0
	}
	return "CAGE_REGISTRY_SECONDS=" + strconv.Itoa(seconds) + " CAGE_REGISTRY_NONCE=" + nonce + " " + guestRegistryScript
}

// guestRegistryStop kills the npm of one lookup and succeeds once none is
// left. It builds the name it looks for at run time, so its own command line
// never matches.
func guestRegistryStop(nonce string) string {
	if !registryNonce.MatchString(nonce) {
		nonce = "invalid"
	}
	return "CAGE_REGISTRY_NONCE=" + nonce + ` python3 - <<'CAGE_REGISTRY_STOP'
import os,signal,sys,time
needle=('cage-registry-'+os.environ['CAGE_REGISTRY_NONCE']+'-').encode()
skip={os.getpid(),os.getppid()}
for _ in range(40):
 found=False
 for pid in filter(str.isdigit,os.listdir('/proc')):
  if int(pid) in skip: continue
  try:
   with open('/proc/'+pid+'/cmdline','rb') as f: cmdline=f.read()
  except OSError: continue
  if needle in cmdline:
   found=True
   try: os.kill(int(pid),signal.SIGKILL)
   except OSError: pass
 if not found: sys.exit(0)
 time.sleep(0.05)
sys.exit(1)
CAGE_REGISTRY_STOP`
}

// probeAPT runs on a connection of its own, bound to ctx.
func probeAPT(ctx context.Context, guest Guest) (upstreamSnapshot, error) {
	var snapshot upstreamSnapshot
	data, err := guest.Run(ctx, guestAPTProbe)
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

// aptStatus trusts only a candidate a repository index offers and an order
// dpkg gave; a candidate known only from dpkg's status says nothing about
// what is available, and a comparison that failed says nothing either way.
func aptStatus(snapshot upstreamSnapshot, name string) (string, string, string) {
	item := snapshot.APT[name]
	switch {
	case !snapshot.APTRead:
		return "unknown", "", reasonGuestUnreadable
	case item.Installed == "":
		return "unknown", "", reasonInstalledUnknown
	case !item.Remote:
		return "unknown", "", reasonIndexMissing
	case item.Order == "newer":
		return "update_available", item.Candidate, ""
	case item.Order == "not_newer":
		return "current", item.Candidate, ""
	}
	return "unknown", "", reasonGuestUnreadable
}

// registryStatus orders versions as the tools update does before it installs:
// see managedToolStatus.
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
	case version.CompareDebian(have, answer.Latest) >= 0:
		return "current", answer.Latest, ""
	}
	return "update_available", answer.Latest, ""
}
