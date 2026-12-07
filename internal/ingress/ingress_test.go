package ingress

// These tests run the real supervisor with a real store, real processes and real HTTP servers on loopback.
// No real tunnel provider is started: `find` returns a small shell script that the test writes. The script
// behaves like a tunnel program: it prints the lines a provider prints, starts a child process and sleeps.
// The verifier never leaves this Mac: verifyURL sends every check to a local server (or to a closed port).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/delty/landline/internal/store"
)

const closedPort = "http://127.0.0.1:1" // nothing listens here: a check fails at once

var fake struct {
	sync.Mutex
	path map[string]string
}
var target atomic.Value // where the verifier really goes

func TestMain(m *testing.M) {
	pollEvery, announceWait, verifyTries, verifyWait = 50*time.Millisecond, 150*time.Millisecond, 3, 100*time.Millisecond
	backoffStart, killGrace, manualEvery = 100*time.Millisecond, 500*time.Millisecond, 200*time.Millisecond
	target.Store(closedPort)
	find = func(name string) string { fake.Lock(); defer fake.Unlock(); return fake.path[name] }
	verifyURL = func(string) string { return target.Load().(string) }
	os.Exit(m.Run())
}

// program writes a fake tunnel program and makes `find(name)` return it. body is the shell text that runs
// after the child has started; when it ends, the program sleeps like a tunnel that stays up.
func program(t *testing.T, name string, child bool, body string) (dir string) {
	t.Helper()
	dir = t.TempDir()
	script := "#!/bin/sh\nD='" + dir + "'\n" +
		`if [ "$1" = status ]; then echo '{"BackendState":"Running","Self":{"DNSName":"mac.fake-tailnet.ts.net.","CapMap":{"https://tailscale.com/cap/funnel":null}}}'; exit 0; fi` + "\n" +
		`/usr/bin/perl -MTime::HiRes -e 'printf "%.3f\n", Time::HiRes::time' >> "$D/runs"` + "\n" +
		`echo "$@" > "$D/args"` + "\n"
	if child {
		script += "sleep 300 &\necho $! > \"$D/child.pid\"\n"
	}
	script += "echo $$ > \"$D/shell.pid\"\n" + body + "\nsleep 300\n"
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	fake.Lock()
	if fake.path == nil {
		fake.path = map[string]string{}
	}
	fake.path[name] = path
	fake.Unlock()
	t.Cleanup(func() {
		fake.Lock()
		delete(fake.path, name)
		fake.Unlock()
		for _, f := range []string{"shell.pid", "child.pid"} { // a failed test must not leave a process
			if b, err := os.ReadFile(filepath.Join(dir, f)); err == nil {
				if pid, _ := strconv.Atoi(strings.TrimSpace(string(b))); pid > 1 {
					syscall.Kill(pid, syscall.SIGKILL)
				}
			}
		}
	})
	return dir
}

type sup struct {
	t    *testing.T
	s    *store.Store
	v    *Supervisor
	stop func()
}

// start runs a supervisor on a clean home. stop ends it as the daemon does, and waits for Run to return.
func start(t *testing.T) *sup {
	t.Helper()
	t.Setenv("LANDLINE_HOME", t.TempDir())
	t.Setenv("LANDLINE_KEYCHAIN", "landline-gotest-ingress")
	target.Store(closedPort)
	s, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.DB.Close() })
	x := &sup{t: t, s: s, v: &Supervisor{S: s, Addr: "127.0.0.1:47999"}}
	stopCh, done := make(chan struct{}), make(chan struct{})
	go func() { x.v.Run(stopCh); close(done) }()
	var once sync.Once
	x.stop = func() {
		once.Do(func() {
			close(stopCh)
			select {
			case <-done:
			case <-time.After(15 * time.Second):
				t.Error("Run did not return within 15 s of the stop")
			}
		})
	}
	t.Cleanup(x.stop)
	return x
}

func (x *sup) config(c Config) { x.s.SetJSON("ingress.config", c) }
func (x *sup) url() string     { return x.s.Get("ingress.url") }
func (x *sup) health() (state, detail string) {
	h := map[string]string{}
	x.s.GetJSON("ingress.health", &h)
	return h["state"], h["detail"]
}

func (x *sup) waitFor(what string, max time.Duration, cond func() bool) {
	x.t.Helper()
	deadline := time.Now().Add(max)
	for !cond() {
		if time.Now().After(deadline) {
			st, d := x.health()
			x.t.Fatalf("timeout: %s (url %q, health %s: %s)", what, x.url(), st, d)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (x *sup) waitHealth(state, part string) string {
	x.t.Helper()
	x.waitFor("health "+state+" with "+part, 10*time.Second, func() bool {
		st, d := x.health()
		return st == state && strings.Contains(d, part)
	})
	_, d := x.health()
	return d
}

func gone(pid int) bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }

func pidIn(t *testing.T, dir, file string) int {
	t.Helper()
	for i := 0; i < 100; i++ {
		if b, err := os.ReadFile(filepath.Join(dir, file)); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && pid > 1 {
				return pid
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("no pid in %s/%s", dir, file)
	return 0
}

func waitGone(t *testing.T, max time.Duration, what string, pids ...int) {
	t.Helper()
	deadline := time.Now().Add(max)
	for _, pid := range pids {
		for !gone(pid) {
			if time.Now().After(deadline) {
				t.Errorf("%s: pid %d is still alive after %v", what, pid, max)
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
}

func runs(dir string) []float64 {
	b, _ := os.ReadFile(filepath.Join(dir, "runs"))
	out := []float64{}
	for _, l := range strings.Fields(string(b)) {
		f, _ := strconv.ParseFloat(l, 64)
		out = append(out, f)
	}
	return out
}

// landline is a local server that answers /healthz. service is what it says it is.
func healthz(t *testing.T, tls bool, service string) (*httptest.Server, *atomic.Int64) {
	hits := &atomic.Int64{}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			w.WriteHeader(404)
			return
		}
		hits.Add(1)
		json.NewEncoder(w).Encode(map[string]string{"service": service})
	})
	var srv *httptest.Server
	if tls {
		srv = httptest.NewTLSServer(h)
	} else {
		srv = httptest.NewServer(h)
	}
	t.Cleanup(srv.Close)
	return srv, hits
}

const quickLine = `echo "2026-11-25T10:00:00Z INF |  https://gotest-abc-123.trycloudflare.com                                     |"`

func TestQuickTunnelURLIsDetectedStoredAndVerifiedOverHTTPS(t *testing.T) {
	srv, hits := healthz(t, true, "landline")
	old := publicClient
	publicClient = srv.Client() // trusts the certificate of the local HTTPS server
	t.Cleanup(func() { publicClient = old })
	dir := program(t, "cloudflared", true, `echo "INF Requesting new quick Tunnel on trycloudflare.com..."`+"\n"+quickLine)
	x := start(t)
	target.Store(srv.URL)
	x.config(Config{Provider: "cloudflare-quick"})

	x.waitFor("the public URL in kv ingress.url", 10*time.Second, func() bool { return x.url() == "https://gotest-abc-123.trycloudflare.com" })
	if d := x.waitHealth("ok", "reachable"); d != "reachable at https://gotest-abc-123.trycloudflare.com" {
		t.Errorf("health detail %q", d)
	}
	if hits.Load() == 0 {
		t.Error("the verifier never called /healthz")
	}
	if args, _ := os.ReadFile(filepath.Join(dir, "args")); strings.TrimSpace(string(args)) != "tunnel --no-autoupdate --url http://127.0.0.1:47999" {
		t.Errorf("tunnel arguments %q", args)
	}
	if pid := pidIn(t, dir, "shell.pid"); x.s.Get("ingress.pid") != fmt.Sprint(pid) {
		t.Errorf("kv ingress.pid %q, tunnel pid %d", x.s.Get("ingress.pid"), pid)
	}
	if n := len(runs(dir)); n != 1 {
		t.Errorf("the tunnel was started %d times", n)
	}
}

func TestVerifySaysErrorWhenAnotherServiceAnswersOrNothingDoes(t *testing.T) {
	srv, hits := healthz(t, false, "something-else")
	program(t, "cloudflared", false, quickLine)
	x := start(t)
	target.Store(srv.URL)
	x.config(Config{Provider: "cloudflare-quick"})
	d := x.waitHealth("error", "does not reach Landline")
	if !strings.Contains(d, "the address answers, but not from Landline (200 OK)") {
		t.Errorf("health detail %q", d)
	}
	if int(hits.Load()) != verifyTries {
		t.Errorf("%d checks, want %d", hits.Load(), verifyTries)
	}
	if x.url() == "" {
		t.Error("the URL was dropped")
	}

	// A manual URL: nothing answers, then Landline answers.
	target.Store(closedPort)
	x.config(Config{Provider: "manual", Hostname: "https://me.example.com"})
	x.waitFor("the manual URL", 5*time.Second, func() bool { return x.url() == "https://me.example.com" })
	x.waitHealth("error", "does not reach Landline: ")
	x.waitHealth("error", "connection refused")
	good, _ := healthz(t, false, "landline")
	target.Store(good.URL)
	x.waitHealth("ok", "reachable at https://me.example.com")
}

func TestSwitchStopsTheOldTunnelAndOffClearsTheURL(t *testing.T) {
	cf := program(t, "cloudflared", true, quickLine)
	ng := program(t, "ngrok", true, `echo 't=2026-11-25T10:00:00-0800 lvl=info msg="started tunnel" obj=tunnels name=command_line addr=http://127.0.0.1:47999 url=https://gotest-1a2b.ngrok.app'`)
	good, _ := healthz(t, false, "landline")
	x := start(t)
	target.Store(good.URL)

	x.config(Config{Provider: "cloudflare-quick"})
	x.waitHealth("ok", "trycloudflare.com")
	oldShell, oldChild := pidIn(t, cf, "shell.pid"), pidIn(t, cf, "child.pid")
	if gone(oldShell) || gone(oldChild) {
		t.Fatal("the first tunnel is not running")
	}

	x.config(Config{Provider: "ngrok"})
	x.waitFor("the ngrok URL", 10*time.Second, func() bool { return x.url() == "https://gotest-1a2b.ngrok.app" })
	waitGone(t, 5*time.Second, "old tunnel after the switch", oldShell, oldChild)
	x.waitHealth("ok", "reachable at https://gotest-1a2b.ngrok.app")
	if args, _ := os.ReadFile(filepath.Join(ng, "args")); !strings.HasPrefix(string(args), "http http://127.0.0.1:47999 --log stdout") {
		t.Errorf("ngrok arguments %q", args)
	}
	shell, child := pidIn(t, ng, "shell.pid"), pidIn(t, ng, "child.pid")

	x.config(Config{Provider: "off"})
	x.waitHealth("off", "local only")
	if x.url() != "" {
		t.Errorf("provider off left the URL %q", x.url())
	}
	waitGone(t, 5*time.Second, "tunnel after provider off", shell, child)
	time.Sleep(500 * time.Millisecond) // no late check may change the state
	if st, d := x.health(); st != "off" || x.url() != "" {
		t.Errorf("after off: health %s (%s), url %q", st, d, x.url())
	}
	if len(runs(cf)) != 1 || len(runs(ng)) != 1 {
		t.Errorf("starts: cloudflared %d, ngrok %d; want 1 and 1", len(runs(cf)), len(runs(ng)))
	}
}

func TestHaltKillsTheTunnelAndItsChild(t *testing.T) {
	dir := program(t, "cloudflared", true, quickLine)
	x := start(t)
	x.config(Config{Provider: "cloudflare-quick"})
	x.waitFor("the public URL", 10*time.Second, func() bool { return x.url() != "" })
	shell, child := pidIn(t, dir, "shell.pid"), pidIn(t, dir, "child.pid")
	if pgid, err := syscall.Getpgid(child); err != nil || pgid != shell {
		t.Errorf("the child is in group %d (%v), want the tunnel's group %d", pgid, err, shell)
	}
	begin := time.Now()
	x.stop() // the daemon stops: Run calls halt
	if took := time.Since(begin); took > 7*time.Second {
		t.Errorf("the stop took %v", took)
	}
	// The child is a background job of /bin/sh, so it ignores the interrupt. Only the group kill ends it.
	waitGone(t, 5*time.Second, "after halt", shell, child)
}

func TestTunnelThatExitsIsRestartedWithBackoff(t *testing.T) {
	dir := program(t, "cloudflared", false, `echo "INF starting"; echo "ERR  boom: the tunnel was refused"; echo; exit 7`)
	x := start(t)
	x.config(Config{Provider: "cloudflare-quick"})
	x.waitFor("three starts", 15*time.Second, func() bool { return len(runs(dir)) >= 3 })
	d := x.waitHealth("error", "cloudflare-quick stopped")
	if d != "cloudflare-quick stopped (exit status 7): ERR  boom: the tunnel was refused" {
		t.Errorf("health detail %q", d)
	}
	r := runs(dir)
	g1, g2 := r[1]-r[0], r[2]-r[1]
	if g1 < 0.15 || g2 < 0.35 || g2 <= g1 {
		t.Errorf("restart delays %.3f s then %.3f s: want a delay that grows (0.2 s, then 0.4 s)", g1, g2)
	}
	logged := false
	for _, l := range x.s.Logs(0, 100, "error") {
		logged = logged || (l.Area == "ingress" && l.Msg == "cloudflare-quick stopped" && strings.Contains(l.Data, "boom"))
	}
	if !logged {
		t.Error("the stop is not in the log")
	}
	x.stop()
	n := len(runs(dir))
	time.Sleep(time.Second)
	if len(runs(dir)) != n {
		t.Error("the tunnel was started again after the stop")
	}
}

func TestTunnelThatCrashesLeavesNoHelper(t *testing.T) {
	dir := program(t, "cloudflared", true, `echo "ERR crashed"; exit 1`)
	x := start(t)
	x.config(Config{Provider: "cloudflare-quick"})
	child := pidIn(t, dir, "child.pid")
	x.waitHealth("error", "cloudflare-quick stopped (exit status 1): ERR crashed")
	waitGone(t, 3*time.Second, "helper of a crashed tunnel", child)
}

func TestTailscaleEnableFunnelLinkBecomesTheHealthMessage(t *testing.T) {
	link := "https://login.tailscale.com/f/funnel?node=nGOTESTCNTRL"
	// The provider prints the link many times while the verifier runs: the reader writes the blocked message
	// and the verifier reads it at the same time. The race detector watches this.
	dir := program(t, "tailscale", true, `i=0; while [ $i -lt 30 ]; do echo "Funnel is not enabled on your tailnet."; echo "To enable, visit:"; echo "         `+link+`"; i=$((i+1)); sleep 0.02; done`)
	x := start(t)
	x.config(Config{Provider: "tailscale"})
	x.waitFor("the tailnet URL", 10*time.Second, func() bool { return x.url() == "https://mac.fake-tailnet.ts.net" })
	want := "Funnel is not enabled for this tailnet. A tailnet admin must open " + link + " once. Landline continues by itself after that"
	x.waitHealth("error", link)
	time.Sleep(announceWait + time.Duration(verifyTries)*verifyWait + 700*time.Millisecond) // the failed check is over
	if st, d := x.health(); st != "error" || d != want {
		t.Errorf("after the check, health is %s: %q\nwant the provider's own message: %q", st, d, want)
	}
	if args, _ := os.ReadFile(filepath.Join(dir, "args")); strings.TrimSpace(string(args)) != "funnel 47999" {
		t.Errorf("tailscale arguments %q", args)
	}
	shell, child := pidIn(t, dir, "shell.pid"), pidIn(t, dir, "child.pid")
	x.stop()
	waitGone(t, 5*time.Second, "after halt", shell, child)
}

func TestMissingAndUnknownProviders(t *testing.T) {
	x := start(t)
	x.config(Config{Provider: "ngrok"}) // no program for it
	x.waitHealth("error", "ngrok is not installed")
	x.config(Config{Provider: "carrier-pigeon"})
	x.waitHealth("error", "unknown provider carrier-pigeon")
	if x.url() != "" {
		t.Errorf("url %q", x.url())
	}
}

func TestDetectWithFakePrograms(t *testing.T) {
	program(t, "tailscale", false, "")
	program(t, "ngrok", false, "")
	d := Detect()
	if d["tailscale"] != "ready: mac.fake-tailnet.ts.net" || d["ngrok"] != "installed" || !strings.HasPrefix(d["cloudflare"], "not installed") || !strings.HasPrefix(d["cloudflare-quick"], "not installed") {
		t.Errorf("Detect: %v", d)
	}
}

// stale starts a process that stays, with the given words on its command line.
func stale(t *testing.T, words ...string) int {
	t.Helper()
	cmd := exec.Command("/usr/bin/perl", append([]string{"-e", "sleep 300"}, words...)...)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go cmd.Wait() // reap it, so a stopped process does not stay as a zombie
	pid := cmd.Process.Pid
	t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
	time.Sleep(200 * time.Millisecond)
	return pid
}

func TestReapStaleStopsOnlyATunnelProcess(t *testing.T) {
	t.Setenv("LANDLINE_HOME", t.TempDir())
	s, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.DB.Close() })
	v := &Supervisor{S: s, Addr: "127.0.0.1:47999"}
	for _, c := range []struct {
		words []string
		reap  bool
	}{
		{[]string{"/opt/homebrew/bin/cloudflared", "tunnel", "--url", "http://127.0.0.1:47999"}, true},
		{[]string{"ngrok", "http", "47999"}, true},
		{[]string{"/Applications/Tailscale.app/Contents/MacOS/Tailscale", "funnel", "47999"}, true},
		{[]string{"tailscale", "status"}, false}, // Tailscale, but not a Funnel
		{[]string{"some-other-program", "serve"}, false},
	} {
		pid := stale(t, c.words...)
		s.Set("ingress.pid", fmt.Sprint(pid))
		v.reapStale()
		if s.Get("ingress.pid") != "" {
			t.Errorf("%v: the recorded pid was not cleared", c.words)
		}
		if c.reap {
			waitGone(t, 3*time.Second, strings.Join(c.words, " "), pid)
		} else {
			time.Sleep(400 * time.Millisecond)
			if gone(pid) {
				t.Errorf("%v: a process that is not a tunnel was stopped", c.words)
			}
		}
	}
	for _, raw := range []string{"", "0", "1", "-5", "not a pid"} { // never signal pid 1, a group or garbage
		s.Set("ingress.pid", raw)
		v.reapStale()
	}
}

func TestGenerationPreventsStaleWrites(t *testing.T) {
	t.Setenv("LANDLINE_HOME", t.TempDir())
	s, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.DB.Close() })
	v := &Supervisor{S: s, Addr: "127.0.0.1:47999"}
	g1 := v.gen.Add(1)
	v.setURL(g1, "https://gen1.example.com")
	v.healthGen(g1, "ok", "gen1")

	g2 := v.gen.Add(1)
	v.setURL(g2, "https://gen2.example.com")
	v.healthGen(g2, "off", "gen2")

	// Stale generation writes must be silently dropped.
	v.setURL(g1, "https://stale.example.com")
	v.healthGen(g1, "error", "stale")
	if got := s.Get("ingress.url"); got != "https://gen2.example.com" {
		t.Fatalf("stale generation overwrote ingress.url to %q", got)
	}
	h := map[string]string{}
	s.GetJSON("ingress.health", &h)
	if h["state"] != "off" || h["detail"] != "gen2" {
		t.Fatalf("stale generation overwrote ingress.health to %+v", h)
	}
}

func TestTailscaleRetriesWhenDNSNameInitiallyEmpty(t *testing.T) {
	good, _ := healthz(t, false, "landline")
	dir := t.TempDir()
	// First 2 calls to `status --json` return empty DNSName; 3rd returns real DNSName.
	script := "#!/bin/sh\nD='" + dir + "'\n" +
		`if [ "$1" = status ]; then
  n=$(cat "$D/status_n" 2>/dev/null || echo 0)
  n=$((n+1))
  echo "$n" > "$D/status_n"
  if [ "$n" -lt 3 ]; then
    echo '{"BackendState":"Starting","Self":{"DNSName":""}}'
  else
    echo '{"BackendState":"Running","Self":{"DNSName":"mac.retry-tailnet.ts.net."}}'
  fi
  exit 0
fi
echo $$ > "$D/shell.pid"
sleep 300
`
	path := filepath.Join(dir, "tailscale")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	fake.Lock()
	if fake.path == nil {
		fake.path = map[string]string{}
	}
	fake.path["tailscale"] = path
	fake.Unlock()
	t.Cleanup(func() {
		fake.Lock()
		delete(fake.path, "tailscale")
		fake.Unlock()
	})

	x := start(t)
	target.Store(good.URL)
	x.config(Config{Provider: "tailscale"})
	x.waitFor("retry tailscale URL", 10*time.Second, func() bool {
		if u := x.url(); u == "https://" {
			t.Errorf("ingress.url was set to bare https://")
		}
		return x.url() == "https://mac.retry-tailnet.ts.net"
	})
	x.waitHealth("ok", "reachable at https://mac.retry-tailnet.ts.net")
}

func TestStdoutDrainsLinesLargerThan1MB(t *testing.T) {
	good, _ := healthz(t, false, "landline")
	// Emit a 1.5MB single line before the trycloudflare URL line: old bufio.Scanner failed at 1MB.
	big := `/usr/bin/perl -e 'print "X" x (1536*1024), "\n"'` + "\n" + quickLine
	program(t, "cloudflared", false, big)
	x := start(t)
	target.Store(good.URL)
	x.config(Config{Provider: "cloudflare-quick"})
	x.waitFor("URL after >1MB line", 10*time.Second, func() bool {
		return x.url() == "https://gotest-abc-123.trycloudflare.com"
	})
	x.waitHealth("ok", "reachable at https://gotest-abc-123.trycloudflare.com")
}

func TestReapStaleKillsWholeProcessGroup(t *testing.T) {
	t.Setenv("LANDLINE_HOME", t.TempDir())
	s, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.DB.Close() })
	dir := t.TempDir()
	childFile := filepath.Join(dir, "child.pid")
	// Start a process group leader whose command line matches cloudflared and spawns a child that ignores SIGINT.
	cmd := exec.Command("/bin/sh", "-c", "sleep 300 & echo $! > '"+childFile+"'; exec /usr/bin/perl -e '$SIG{INT}=\"IGNORE\"; sleep 300' /opt/homebrew/bin/cloudflared tunnel")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go cmd.Wait()
	pid := cmd.Process.Pid
	t.Cleanup(func() { syscall.Kill(-pid, syscall.SIGKILL) })
	child := pidIn(t, dir, "child.pid")
	time.Sleep(150 * time.Millisecond)

	s.Set("ingress.pid", fmt.Sprint(pid))
	v := &Supervisor{S: s, Addr: "127.0.0.1:47999"}
	v.reapStale()
	waitGone(t, 3*time.Second, "stale group parent and child", pid, child)
}

func TestResolvePublicHostFallsBackToDefaultResolver(t *testing.T) {
	badPrimary := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return nil, errors.New("1.1.1.1 unreachable")
		},
	}
	addrs, err := resolvePublicHost(context.Background(), badPrimary, net.DefaultResolver, "localhost")
	if err != nil || len(addrs) == 0 {
		t.Fatalf("expected fallback resolution of localhost, got addrs=%v err=%v", addrs, err)
	}
}
