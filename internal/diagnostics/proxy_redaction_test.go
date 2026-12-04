package diagnostics

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const proxyFailure = `time="2026-11-14T10:20:30+08:00" level=warning msg="[TCP] dial CAGE (match Match/) 192.0.2.8:63839 --> api.github.com:443 error: static.example-provider.io:1337 connect error: dns resolve failed: context deadline exceeded"`

func TestRedactBacktickQuotedLimaSocketPaths(t *testing.T) {
	const prefix = "Error: instance name `base-building` too long: `"
	const suffix = "` must be less than UNIX_PATH_MAX=108 characters, but is 175"
	for _, path := range []string{
		`C:\Users\Test User\Cage\state\lima\base-building\ssh.sock.1234`,
		`C:/Users/Test User/Cage/state/lima/base-building/ssh.sock.1234`,
		`\\example\share\Test User\Cage\state\lima\base-building\ssh.sock.1234`,
		"/Users/alice/Cage Data/state/lima/base-building/ssh.sock.1234",
		"/home/alice/Cage Data/state/lima/base-building/ssh.sock.1234",
		"/data/alice's Cage:work/state/lima/base-building/ssh.sock.1234",
	} {
		got := Redact(prefix + path + suffix)
		if want := prefix + "[home path]" + suffix; got != want || Redact(got) != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}

func TestRedactMultipleWindowsPathsOnOneLine(t *testing.T) {
	qemuLine := `{"level":"debug","msg":"qemu-system-x86_64.exe: [-L D:\\Cage\\resources\\runtime\\qemu\\share\\qemu -drive file=C:\\Users\\alice\\.claude-cage\\state\\lima\\inst\\diffdisk,if=virtio -drive file=C:\\Users\\alice\\.claude-cage\\state\\lima\\inst\\cidata.iso,format=raw -chardev socket,id=char-serial,path=C:\\Users\\alice\\.claude-cage\\state\\lima\\inst\\serial.sock,server=on,wait=off,logfile=C:\\Users\\alice\\.claude-cage\\state\\lima\\inst\\serial.log -serial chardev:char-serial]","time":"2026-12-04T17:11:24+08:00"}`
	got := Redact(qemuLine)
	for _, secret := range []string{"alice", ".claude-cage", "cidata.iso", "serial.log", "Cage"} {
		if strings.Contains(got, secret) {
			t.Errorf("leaked %q in %s", secret, got)
		}
	}
	for _, keep := range []string{`"level":"debug"`, ":char-serial]", `"time":"2026-12-04T17:11:24+08:00"`} {
		if !strings.Contains(got, keep) {
			t.Errorf("lost diagnostic context %q in %s", keep, got)
		}
	}
	if Redact(got) != got {
		t.Fatalf("repeated redaction changed output: %q -> %q", got, Redact(got))
	}

	for _, tc := range []struct {
		name  string
		input string
		want  string
	}{
		{
			name:  "single path keeps error after colon",
			input: `open C:\Users\Test User\config.json: access is denied`,
			want:  `open [home path]: access is denied`,
		},
		{
			name:  "two bare paths with spaces before error colon",
			input: `rename C:\Users\Test User\a.tmp D:\Users\Bob Smith\b.json: access is denied`,
			want:  `rename [home path]: access is denied`,
		},
		{
			name:  "two forward-slash windows paths in comma options",
			input: `path=C:/Users/alice/a.sock,server=on,logfile=D:/Work/bob/b.log`,
			want:  `path=[home path]`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Redact(tc.input)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			if Redact(got) != got {
				t.Fatalf("repeated redaction changed output: %q -> %q", got, Redact(got))
			}
		})
	}
}

func TestExportRedactsLegacyTruncatedWindowsPaths(t *testing.T) {
	store := New(t.TempDir())
	const legacyTime = "2026-12-04T09:11:24Z"
	fixedNow, err := time.Parse(time.RFC3339, legacyTime)
	if err != nil {
		t.Fatal(err)
	}
	store.now = func() time.Time { return fixedNow.Add(time.Hour) }
	if err := store.Clean(); err != nil {
		t.Fatal(err)
	}
	legacyMsg := `{"level":"debug","msg":"[host]: [-drive file=[home path]:\\Users\\alice\\.claude-cage\\state\\lima\\inst\\[host] -chardev socket,id=char-serial,path=[home path]:\\Users\\bob\\.claude-cage\\state\\lima\\inst\\[host] -serial chardev:char-serial]"}`
	var legacy bytes.Buffer
	if err := json.NewEncoder(&legacy).Encode(Event{Time: legacyTime, Level: "debug", Source: "vm-hostagent", Message: legacyMsg}); err != nil {
		t.Fatal(err)
	}
	writeRecord(t, filepath.Join(store.dir, "events.jsonl"), legacy.Bytes())
	var bundle bytes.Buffer
	if err := store.Export(&bundle, "test", nil, "offline"); err != nil {
		t.Fatal(err)
	}
	archive, err := zip.NewReader(bytes.NewReader(bundle.Bytes()), int64(bundle.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var exported string
	for _, file := range archive.File {
		if file.Name != "logs/events.jsonl" {
			continue
		}
		r, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		exported = string(data)
	}
	for _, secret := range []string{"alice", "bob", ".claude-cage"} {
		if strings.Contains(exported, secret) {
			t.Errorf("export leaked %q: %s", secret, exported)
		}
	}
	if !strings.Contains(exported, ":char-serial]") {
		t.Fatalf("export lost diagnostic context: %s", exported)
	}
}

const setupHint = "run 'cage agent call network.check --wait 5m' Locale=en_US.UTF-8"

func TestRedactProxyAddresses(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{setupHint, setupHint},
		{"cannot change locale (zh_CN.UTF-8)", "cannot change locale (zh_CN.UTF-8)"},
		{"LANG=C.UTF-8 LC_ALL=C.UTF-8", "LANG=C.UTF-8 LC_ALL=C.UTF-8"},
		{"LANG=C.UTF-8:443 LC_ALL=C.UTF-8.example dial C.UTF-8", "LANG=[host] LC_ALL=[host] dial [host]"},
		{"call settings.probe then proxy.select", "call settings.probe then proxy.select"},
		{"writing lima.yaml and setup.sh", "writing lima.yaml and setup.sh"},
		{"panic at main.go:699", "panic at main.go:699"},
		{"dial setup.sh and main.go:699", "dial [host] and [host]"},
		{"cage agent call network.check.example:80 then proxy.select:443", "cage agent call [host] then [host]"},
		{"worker.network.check en_US.UTF-8:443 en_US.UTF-8.example", "[host] [host] [host]"},
		{"writing setup.sh.example at https://lima.yaml/secret", "writing [host] at [url]"},
		{"static.example-provider.io:1337 api.github.com", "[host] [host]"},
		{"STATIC.EXAMPLE-PROVIDER.IO:1337 xn--bcher-kva.example.", "[host] [host]"},
		{"edge.xn--p1ai:443 _gateway.example:1337", "[host] [host]"},
		{"192.0.2.8:63839", "[ip]"},
		{"[ip]:63839 --> static.example-provider.io:1337", "[ip] --> [host]"},
		{"[2001:db8::1]:443 [fe80::1%en0]:53", "[ip] [ip]"},
		{"2001:db8:1234:5678:90ab:cdef:1234:5678 2001:db8::1 ::1 ::", "[ip] [ip] [ip] [ip]"},
		{"[::ffff:192.0.2.8]:443 ::ffff:192.0.2.8", "[ip] [ip]"},
		{"proxy 0123456789abcdef01234567 uuid=12345678-1234-1234-1234-123456789abc", "proxy [redacted id] uuid=[redacted id]"},
		{"https://sub.example-provider.io/sub?token=private-subscription token=private-token", "[url] token=[redacted]"},
		{"Could not connect to 10.0.2.2:7890 (10.0.2.2). - connect (110: Connection timed out)", "Could not connect to [ip] ([ip]). - connect (110: Connection timed out)"},
		{"Err:1 https://deb.debian.org/debian trixie InRelease", "Err:1 [url] trixie InRelease"},
		{"E: Unable to locate package ripgrep", "E: Unable to locate package ripgrep"},
		{"Login browser open failed (stage=create-target): Browser command timed out: Target/createTarget", "Login browser open failed (stage=create-target): Browser command timed out: Target/createTarget"},
		{"Login browser open failed (stage=navigate): Browser command timed out: Page/navigate at api.example.com", "Login browser open failed (stage=navigate): Browser command timed out: Page/navigate at [host]"},
		{"2026-11-14T10:20:30+08:00 v0.1.7 HTTP 502 dns resolve failed: context deadline exceeded", "2026-11-14T10:20:30+08:00 v0.1.7 HTTP 502 dns resolve failed: context deadline exceeded"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got := Redact(tc.input)
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
			if Redact(got) != got {
				t.Fatal("repeated redaction changed the output")
			}
		})
	}
}

func assertProxyFailureRedacted(t *testing.T, text string) {
	t.Helper()
	for _, secret := range []string{"192.0.2.8", "63839", "api.github.com", "static.example-provider.io", "1337"} {
		if strings.Contains(text, secret) {
			t.Errorf("leaked %q: %s", secret, text)
		}
	}
	for _, evidence := range []string{"2026-11-14T10:20:30+08:00", "warning", "[TCP]", "dns resolve failed: context deadline exceeded"} {
		if !strings.Contains(text, evidence) {
			t.Errorf("lost diagnostic evidence %q: %s", evidence, text)
		}
	}
}

func TestProxyStreamsRedactBeforeStorageAndSink(t *testing.T) {
	for _, source := range []string{"proxy", "proxy-validation"} {
		t.Run(source, func(t *testing.T) {
			store := New(t.TempDir())
			var sink strings.Builder
			stream := NewStream(store, source, "error", func(line string) { sink.WriteString(line) })
			// Producers can split hostnames and credentials between writes.
			for _, b := range []byte(proxyFailure + "\n") {
				if _, err := stream.Write([]byte{b}); err != nil {
					t.Fatal(err)
				}
			}
			if err := stream.Close(); err != nil {
				t.Fatal(err)
			}
			assertProxyFailureRedacted(t, sink.String())
			events := readEvents(t, store)
			if len(events) != 1 || events[0].Source != source || events[0].Level != "warn" {
				t.Fatalf("unexpected records: %+v", events)
			}
			assertProxyFailureRedacted(t, events[0].Message)
		})
	}
}

func TestStreamConsumerKeepsStoredRecordsRedacted(t *testing.T) {
	store := New(t.TempDir())
	var sink, consumed strings.Builder
	stream := NewStreamWithConsumer(store, "task/setup", "info", func(line string) { sink.WriteString(line) }, func(line string) bool {
		consumed.WriteString(line)
		return true
	})
	if _, err := stream.Write([]byte(proxyFailure + "\n")); err != nil {
		t.Fatal(err)
	}
	if err := stream.Close(); err != nil {
		t.Fatal(err)
	}
	if consumed.String() != proxyFailure || sink.Len() != 0 {
		t.Fatal("internal consumer did not receive the original complete line or failed to suppress display")
	}
	events := readEvents(t, store)
	if len(events) != 1 {
		t.Fatalf("consumed line was lost from diagnostic storage: %+v", events)
	}
	assertProxyFailureRedacted(t, events[0].Message)
}

func TestExportRedactsLegacyProxyMessages(t *testing.T) {
	store := New(t.TempDir())
	// A fixed clock keeps the legacy timestamp within the retention window and
	// prevents the whole-file leak check from matching digits of the current
	// clock, such as "1337" in a nanosecond fraction.
	const legacyTime = "2026-11-14T02:20:30Z"
	fixedNow, err := time.Parse(time.RFC3339, legacyTime)
	if err != nil {
		t.Fatal(err)
	}
	store.now = func() time.Time { return fixedNow.Add(time.Hour) }
	if err := store.Clean(); err != nil {
		t.Fatal(err)
	}
	var legacy bytes.Buffer
	for _, source := range []string{"proxy", "proxy-validation"} {
		message := strings.Replace(proxyFailure, "192.0.2.8", "[ip]", 1)
		if err := json.NewEncoder(&legacy).Encode(Event{Time: legacyTime, Level: "warn", Source: source, Message: message}); err != nil {
			t.Fatal(err)
		}
	}
	// Simulate a log retained from a version with incomplete redaction.
	writeRecord(t, filepath.Join(store.dir, "events.jsonl"), legacy.Bytes())
	var bundle bytes.Buffer
	if err := store.Export(&bundle, "test", []byte(proxyFailure), "collected"); err != nil {
		t.Fatal(err)
	}
	archive, err := zip.NewReader(bytes.NewReader(bundle.Bytes()), int64(bundle.Len()))
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, file := range archive.File {
		if file.Name != "logs/events.jsonl" && file.Name != "guest/services.log" {
			continue
		}
		r, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		assertProxyFailureRedacted(t, string(data))
		checked++
	}
	if checked != 2 {
		t.Fatal("export omitted diagnostic logs")
	}
}

func TestGuestRunnerRedactsProxyAddresses(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("guest runner executes on Linux; POSIX shell fixture")
	}
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv unavailable")
	}
	t.Setenv("UV_CACHE_DIR", t.TempDir())
	script := filepath.Join(t.TempDir(), "runner.py")
	if err := os.WriteFile(script, []byte(GuestRunner()), 0600); err != nil {
		t.Fatal(err)
	}
	input := setupHint + "\nLANG=C.UTF-8 LC_ALL=C.UTF-8.example\n" + proxyFailure + "\n[::ffff:192.0.2.8]:443 fe80::1%en0 0123456789abcdef01234567 token=private-token" +
		"\nError: socket path `/Users/alice/deep folder/state/ssh.sock.1234` is too long: >= UNIX_PATH_MAX=104"
	cmd := exec.Command("uv", "run", "--no-project", "python", script, "/bin/sh", "-c", `printf '%s\n' "$1"`, "sh", input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("guest runner failed: %s: %v", stderr.String(), err)
	}
	assertProxyFailureRedacted(t, string(out))
	if want := Redact(input) + "\n"; string(out) != want {
		t.Fatalf("host and guest redaction differ: got %q, want %q", out, want)
	}
}
