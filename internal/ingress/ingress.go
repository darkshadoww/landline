// Package ingress supervises the tunnel that gives cloud agents a public address. Local-only is the default.
// Supported: Tailscale Funnel, Cloudflare Tunnel (named, or a quick tunnel for a trial), ngrok, or a URL the
// user manages. The daemon stays on loopback; the tunnel is the only public path.
package ingress

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/delty/landline/internal/osx"
	"github.com/delty/landline/internal/store"
)

type Config struct {
	Provider string `json:"provider"` // off | cloudflare-quick | cloudflare | tailscale | ngrok | manual
	Hostname string `json:"hostname,omitempty"`
}

// "tailscale-private" serves Landline inside the user's tailnet only (tailscale serve): devices in the tailnet
// reach it over HTTPS and nothing is on the public internet. "tailscale" is the public form (Funnel).
var Providers = []string{"off", "tailscale", "tailscale-private", "cloudflare", "cloudflare-quick", "ngrok", "manual"}

// Timings and seams. They are variables so the tests can run a fake tunnel program in seconds; production
// code never changes them.
var (
	pollEvery    = 2 * time.Second  // how often Run looks for a changed config
	announceWait = 3 * time.Second  // time a provider gets to print a refusal before the first check
	verifyTries  = 20               // checks of the public address before health says error
	verifyWait   = 3 * time.Second  // pause between two checks
	backoffStart = 2 * time.Second  // first restart delay; it doubles up to two minutes
	killGrace    = 3 * time.Second  // time the tunnel gets to stop after the interrupt, before the group is killed
	manualEvery  = 60 * time.Second // re-check of a URL the user manages
	// verifyURL maps the public address to the address the verifier calls. Tests point it at a local server.
	verifyURL = func(public string) string { return public }
)

// find returns the path of a provider's program, or "". Tests replace it to run a fake tunnel program.
var find = func(name string) string {
	dirs := []string{"/opt/homebrew/bin/" + name, "/usr/local/bin/" + name}
	if name == "tailscale" {
		dirs = append(dirs, "/Applications/Tailscale.app/Contents/MacOS/Tailscale")
	}
	for _, p := range dirs {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}

// Detect reports which providers can work on this Mac, with the reason when one cannot.
func Detect() map[string]string {
	out := map[string]string{}
	if p := find("cloudflared"); p != "" {
		out["cloudflare"], out["cloudflare-quick"] = "installed", "installed"
	} else {
		out["cloudflare"], out["cloudflare-quick"] = "not installed (brew install cloudflared)", "not installed (brew install cloudflared)"
	}
	if p := find("ngrok"); p != "" {
		out["ngrok"] = "installed"
	} else {
		out["ngrok"] = "not installed (brew install ngrok)"
	}
	if p := find("tailscale"); p != "" {
		b, err := osx.Quick(8*time.Second, "", p, "status", "--json")
		var st struct {
			BackendState string
			Self         struct {
				DNSName      string
				CapMap       map[string]any
				Capabilities []string
			}
		}
		switch {
		case err != nil || json.Unmarshal(b, &st) != nil:
			out["tailscale"] = "installed, but not running"
		case st.BackendState != "Running":
			out["tailscale"] = "installed, signed out"
		default:
			funnel := false
			for k := range st.Self.CapMap {
				funnel = funnel || strings.Contains(k, "funnel")
			}
			for _, k := range st.Self.Capabilities {
				funnel = funnel || strings.Contains(k, "funnel")
			}
			if funnel {
				out["tailscale"] = "ready: " + strings.TrimSuffix(st.Self.DNSName, ".")
				out["tailscale-private"] = "ready, tailnet only: " + strings.TrimSuffix(st.Self.DNSName, ".")
			} else {
				out["tailscale"] = "signed in, but Funnel is not enabled for this tailnet (enable it in the Tailscale admin console)"
				out["tailscale-private"] = "ready, tailnet only: " + strings.TrimSuffix(st.Self.DNSName, ".")
			}
		}
	} else {
		out["tailscale"] = "not installed"
	}
	return out
}

type Supervisor struct {
	S    *store.Store
	Addr string
	mu   sync.Mutex
	stop context.CancelFunc
	cur  string
	gen  atomic.Uint64
	wg   sync.WaitGroup
}

func (v *Supervisor) setURL(gen uint64, url string) {
	if v.gen.Load() != gen {
		return
	}
	v.S.Set("ingress.url", url)
}

func (v *Supervisor) setPID(gen uint64, pid string) {
	if v.gen.Load() != gen {
		return
	}
	v.S.Set("ingress.pid", pid)
}

func (v *Supervisor) healthGen(gen uint64, state, detail string) {
	if v.gen.Load() != gen {
		return
	}
	v.S.SetJSON("ingress.health", map[string]string{"state": state, "detail": detail, "at": store.Now()})
}

// Run applies the saved config and follows changes to it. It returns when stop closes.
func (v *Supervisor) Run(stop <-chan struct{}) {
	t := time.NewTicker(pollEvery)
	defer t.Stop()
	for {
		raw := v.S.Get("ingress.config")
		if raw != v.cur {
			v.cur = raw
			v.apply(raw)
		}
		select {
		case <-stop:
			v.halt()
			return
		case <-t.C:
		}
	}
}

func (v *Supervisor) halt() {
	v.mu.Lock()
	v.gen.Add(1)
	if v.stop != nil {
		v.stop()
		v.stop = nil
	}
	v.mu.Unlock()
	done := make(chan struct{})
	go func() { v.wg.Wait(); close(done) }()
	select { // give the tunnel process time to exit, so none is left behind
	case <-done:
	case <-time.After(6 * time.Second):
	}
}

func (v *Supervisor) apply(raw string) {
	v.halt()
	gen := v.gen.Add(1)
	var cfg Config
	json.Unmarshal([]byte(raw), &cfg)
	if cfg.Provider == "" || cfg.Provider == "off" {
		v.setURL(gen, "")
		v.healthGen(gen, "off", "local only")
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	v.mu.Lock()
	v.stop = cancel
	v.mu.Unlock()
	v.wg.Add(1)
	go func() { defer v.wg.Done(); v.supervise(ctx, gen, cfg) }()
}

var reQuick = regexp.MustCompile(`https://[a-z0-9-]+\.trycloudflare\.com`)
var reNgrok = regexp.MustCompile(`url=(https://[^\s"]+)`)
var reEnable = regexp.MustCompile(`https://login\.tailscale\.com/f/\S+`)

func tailscaleURL(ts string) string {
	b, err := osx.Quick(8*time.Second, "", ts, "status", "--json")
	if err != nil {
		return ""
	}
	var st struct{ Self struct{ DNSName string } }
	if json.Unmarshal(b, &st) != nil {
		return ""
	}
	dns := strings.TrimSuffix(strings.TrimSpace(st.Self.DNSName), ".")
	if dns == "" {
		return ""
	}
	return "https://" + dns
}

// readLineCapped reads one line from rd regardless of length (never returning bufio.ErrTooLong),
// keeping at most maxLen bytes in memory while still draining the rest of the line so a child's
// stdout pipe never deadlocks.
func readLineCapped(rd *bufio.Reader, maxLen int) (string, error) {
	var buf []byte
	for {
		frag, isPrefix, err := rd.ReadLine()
		if len(frag) > 0 && len(buf) < maxLen {
			take := maxLen - len(buf)
			if len(frag) < take {
				take = len(frag)
			}
			buf = append(buf, frag[:take]...)
		}
		if !isPrefix || err != nil {
			return string(buf), err
		}
	}
}

// supervise keeps the tunnel process alive and checks that the public address really reaches this daemon.
func (v *Supervisor) supervise(ctx context.Context, gen uint64, cfg Config) {
	_, port, _ := net.SplitHostPort(v.Addr)
	backoff := backoffStart
	for ctx.Err() == nil && v.gen.Load() == gen {
		var cmd *exec.Cmd
		url := ""
		if cfg.Hostname != "" {
			url = "https://" + strings.TrimPrefix(strings.TrimPrefix(cfg.Hostname, "https://"), "http://")
		}
		switch cfg.Provider {
		case "manual":
			v.setURL(gen, url)
			v.verify(ctx, gen, url)
			select {
			case <-ctx.Done():
			case <-time.After(manualEvery):
			}
			continue
		case "cloudflare-quick":
			cmd = exec.CommandContext(ctx, find("cloudflared"), "tunnel", "--no-autoupdate", "--url", "http://"+v.Addr)
			url = ""
		case "cloudflare":
			token, err := osx.GetSecret("ingress:cloudflare")
			if err != nil || url == "" {
				v.healthGen(gen, "error", "Cloudflare needs a tunnel token and a hostname. Run: landline ingress cloudflare --hostname <name> --token-file <file>")
				return
			}
			cmd = exec.CommandContext(ctx, find("cloudflared"), "tunnel", "--no-autoupdate", "run")
			cmd.Env = append(os.Environ(), "TUNNEL_TOKEN="+token) // never in the argument list
		case "tailscale", "tailscale-private":
			ts := find("tailscale")
			if ts == "" {
				v.healthGen(gen, "error", cfg.Provider+" is not installed")
				return
			}
			url = tailscaleURL(ts)
			if url == "" || url == "https://" {
				v.healthGen(gen, "starting", "waiting for tailscale address")
				select {
				case <-ctx.Done():
					return
				case <-time.After(backoff):
				}
				if backoff < 2*time.Minute {
					backoff *= 2
				}
				continue
			}
			verb := "funnel"
			if cfg.Provider == "tailscale-private" {
				verb = "serve"
			}
			cmd = exec.CommandContext(ctx, ts, verb, port)
		case "ngrok":
			args := []string{"http", "http://" + v.Addr, "--log", "stdout", "--log-format", "logfmt", "--inspect=false"}
			if url != "" {
				args = append(args, "--url", url)
			}
			cmd = exec.CommandContext(ctx, find("ngrok"), args...)
		default:
			v.healthGen(gen, "error", "unknown provider "+cfg.Provider)
			return
		}
		if cmd.Path == "" {
			v.healthGen(gen, "error", cfg.Provider+" is not installed")
			return
		}
		v.healthGen(gen, "starting", "starting "+cfg.Provider)
		pr, pw := io.Pipe()
		cmd.Stdout, cmd.Stderr = pw, pw
		cmd.WaitDelay = 5 * time.Second
		v.reapStale()
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.Cancel = func() error { // interrupt the whole group, so no helper process is left
			if cmd.Process == nil {
				return nil
			}
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGINT)
		}
		if err := cmd.Start(); err != nil {
			pr.Close()
			pw.Close()
			v.healthGen(gen, "error", err.Error())
			return
		}
		pid := cmd.Process.Pid
		v.setPID(gen, fmt.Sprint(pid))
		// The interrupt is a request. A helper that ignores it, or that outlives the tunnel program, would stay
		// as an orphan with the public address still open, so the whole group is killed after a short grace.
		waited := make(chan struct{})
		go func() {
			select {
			case <-waited:
				return
			case <-ctx.Done():
			}
			select {
			case <-waited:
			case <-time.After(killGrace):
				syscall.Kill(-pid, syscall.SIGKILL)
			}
		}()
		lastLine := make(chan string, 1)
		go func() {
			rd := bufio.NewReaderSize(pr, 64<<10)
			last, announced := "", url != "" && url != "https://"
			var blocked atomic.Value // written by this reader, read by the verifier
			blocked.Store("")
			if announced {
				v.setURL(gen, url)
				v.wg.Add(1)
				go func() { // give the provider a moment to print a refusal before the first check
					defer v.wg.Done()
					select {
					case <-ctx.Done():
						return
					case <-time.After(announceWait):
					}
					v.verifyUnless(ctx, gen, url, &blocked)
				}()
			}
			for {
				line, err := readLineCapped(rd, 64<<10)
				if len(line) > 0 {
					if strings.TrimSpace(line) != "" {
						last = line
					}
					if m := reEnable.FindString(line); m != "" && cfg.Provider == "tailscale" {
						// Tailscale waits here until an admin turns Funnel on. Say so now, with the exact link.
						msg := "Funnel is not enabled for this tailnet. A tailnet admin must open " + m + " once. Landline continues by itself after that"
						blocked.Store(msg)
						v.healthGen(gen, "error", msg)
					}
					if !announced {
						found := reQuick.FindString(line)
						if m := reNgrok.FindStringSubmatch(line); cfg.Provider == "ngrok" && m != nil {
							found = m[1]
						}
						if found != "" {
							announced = true
							v.setURL(gen, found)
							v.wg.Add(1)
							go func() { defer v.wg.Done(); v.verify(ctx, gen, found) }()
						}
					}
				}
				if err != nil {
					break
				}
			}
			lastLine <- last
		}()
		start := time.Now()
		err := cmd.Wait()
		close(waited)
		syscall.Kill(-pid, syscall.SIGKILL) // whatever is left of the group after the tunnel program ended
		pw.Close()
		last := <-lastLine
		if ctx.Err() != nil || v.gen.Load() != gen {
			return
		}
		if len(last) > 240 {
			last = last[:240]
		}
		v.healthGen(gen, "error", fmt.Sprintf("%s stopped (%v): %s", cfg.Provider, err, last))
		v.S.Log("error", "ingress", cfg.Provider+" stopped", map[string]any{"error": fmt.Sprint(err), "last": last})
		if time.Since(start) > time.Minute {
			backoff = backoffStart
		} else if backoff < 2*time.Minute {
			backoff *= 2
		}
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
	}
}

// private reports whether the current provider serves the tailnet only.
func (v *Supervisor) private() bool {
	var cfg Config
	json.Unmarshal([]byte(v.S.Get("ingress.config")), &cfg)
	return cfg.Provider == "tailscale-private"
}

// reapStale stops a tunnel process (and its process group) left behind when the daemon was killed.
// Without this, each crash would leave one more tunnel running.
func (v *Supervisor) reapStale() {
	var pid int
	fmt.Sscan(v.S.Get("ingress.pid"), &pid)
	if pid <= 1 {
		v.S.Set("ingress.pid", "")
		return
	}
	out, err := osx.Quick(5*time.Second, "", "/bin/ps", "-p", fmt.Sprint(pid), "-o", "command=")
	if err != nil {
		v.S.Set("ingress.pid", "")
		return
	}
	c := string(out)
	if strings.Contains(c, "cloudflared") || strings.Contains(c, "ngrok") || (strings.Contains(strings.ToLower(c), "tailscale") && (strings.Contains(c, "funnel") || strings.Contains(c, " serve "))) {
		target := pid
		if pgid, err := syscall.Getpgid(pid); err == nil && pgid == pid && pgid != syscall.Getpgrp() {
			target = -pid // signal the whole tunnel process group, never our own group
		}
		_ = syscall.Kill(target, syscall.SIGINT)
		deadline := time.Now().Add(1500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			_ = syscall.Kill(target, syscall.SIGKILL)
		}
		v.S.Log("warn", "ingress", "stopped a tunnel process left by an earlier run", map[string]any{"pid": pid})
	}
	v.S.Set("ingress.pid", "")
}

var cfResolver = &net.Resolver{
	PreferGo: true,
	Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, network, "1.1.1.1:53")
	},
}

func resolvePublicHost(ctx context.Context, primary, fallback *net.Resolver, host string) ([]string, error) {
	if net.ParseIP(host) != nil {
		return []string{host}, nil
	}
	dnsCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	addrs, err := primary.LookupHost(dnsCtx, host)
	cancel()
	if err == nil && len(addrs) > 0 {
		return addrs, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return fallback.LookupHost(ctx, host)
}

func publicDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
	}
	addrs, err := resolvePublicHost(ctx, cfResolver, net.DefaultResolver, host)
	if err != nil {
		return nil, err
	}
	d := &net.Dialer{Timeout: 5 * time.Second}
	var lastErr error
	for _, ip := range addrs {
		c, err := d.DialContext(ctx, network, net.JoinHostPort(ip, port))
		if err == nil {
			return c, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

// publicClient resolves names at a public DNS server (1.1.1.1:53), falling back to the system
// resolver if 1.1.1.1 is unreachable. A tunnel name that is seconds old is often cached as "not found"
// by the Mac's own resolver, which would make a working tunnel look broken.
var publicClient = &http.Client{Timeout: 8 * time.Second, Transport: &http.Transport{
	DialContext:         publicDialContext,
	TLSHandshakeTimeout: 5 * time.Second,
}}

// verifyUnless verifies the address, but keeps a provider's own refusal message when verification fails.
func (v *Supervisor) verifyUnless(ctx context.Context, gen uint64, url string, blocked *atomic.Value) {
	v.verify(ctx, gen, url)
	h := map[string]string{}
	if msg, _ := blocked.Load().(string); msg != "" && ctx.Err() == nil && v.gen.Load() == gen {
		if v.S.GetJSON("ingress.health", &h); h["state"] == "error" {
			v.healthGen(gen, "error", msg)
		}
	}
}

// verify calls the public address and checks that this daemon answers. A tunnel that is up is not proof.
func (v *Supervisor) verify(ctx context.Context, gen uint64, url string) {
	if url == "" {
		v.healthGen(gen, "error", "no public address")
		return
	}
	var lastErr string
	for i := 0; i < verifyTries && ctx.Err() == nil && v.gen.Load() == gen; i++ {
		req, _ := http.NewRequestWithContext(ctx, "GET", verifyURL(url)+"/healthz", nil)
		req.Header.Set("ngrok-skip-browser-warning", "1")
		client := publicClient
		if v.private() { // a tailnet-only address is not in public DNS and is reachable only from inside the tailnet
			client = &http.Client{Timeout: 8 * time.Second}
		}
		resp, err := client.Do(req)
		if err == nil {
			var h struct{ Service string }
			json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&h)
			resp.Body.Close()
			if ctx.Err() != nil || v.gen.Load() != gen { // stopped meanwhile: the health belongs to the new state
				return
			}
			if h.Service == "landline" {
				v.healthGen(gen, "ok", "reachable at "+url)
				v.S.Log("info", "ingress", "public address verified", map[string]any{"url": url})
				return
			}
			lastErr = "the address answers, but not from Landline (" + resp.Status + ")"
		} else {
			lastErr = err.Error()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(verifyWait):
		}
	}
	if ctx.Err() != nil || v.gen.Load() != gen {
		return
	}
	v.healthGen(gen, "error", "the public address does not reach Landline: "+lastErr)
}
