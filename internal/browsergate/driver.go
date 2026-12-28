package browsergate

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// Permissions reports live macOS Screen Recording and Accessibility readiness.
type Permissions struct {
	DriverFound     bool   `json:"driver_found"`
	DriverPath      string `json:"driver_path,omitempty"`
	ScreenRecording bool   `json:"screen_recording"`
	Accessibility   bool   `json:"accessibility"`
}

// Driver abstracts the native ScreenCaptureKit + CGEvent driver subprocess.
type Driver interface {
	Send(cmd map[string]any) error
	Stop() error
	SetHandlers(onFrame func([]byte), onEvent func(map[string]any))
	Permissions(ctx context.Context) Permissions
	RequestPermission(ctx context.Context, perm string) (granted bool, requested bool, err error)
}

// FindDriverBinary locates the bundled landline-gate-driver binary.
func FindDriverBinary() string {
	if env := os.Getenv("LANDLINE_GATE_DRIVER"); env != "" {
		if st, err := os.Stat(env); err == nil && !st.IsDir() {
			return env
		}
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		for _, cand := range []string{
			filepath.Join(dir, "landline-gate-driver"),
			filepath.Join(dir, "..", "MacOS", "landline-gate-driver"),
		} {
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				return cand
			}
		}
	}
	for _, cand := range []string{
		"/Applications/Landline.app/Contents/MacOS/landline-gate-driver",
		"bin/landline-gate-driver",
		"dist/Landline.app/Contents/MacOS/landline-gate-driver",
	} {
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			return cand
		}
	}
	return ""
}

// SubprocessDriver manages a lazy landline-gate-driver process with binary stdout framing.
type SubprocessDriver struct {
	binPath string

	mu      sync.Mutex
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	onFrame func([]byte)
	onEvent func(map[string]any)
}

func NewSubprocessDriver(binPath string) *SubprocessDriver {
	return &SubprocessDriver{binPath: binPath}
}

func (d *SubprocessDriver) resolveBin() string {
	if d.binPath != "" {
		return d.binPath
	}
	return FindDriverBinary()
}

func (d *SubprocessDriver) SetHandlers(onFrame func([]byte), onEvent func(map[string]any)) {
	d.mu.Lock()
	d.onFrame = onFrame
	d.onEvent = onEvent
	d.mu.Unlock()
}

func (d *SubprocessDriver) Permissions(ctx context.Context) Permissions {
	bin := d.resolveBin()
	if bin == "" {
		return Permissions{DriverFound: false}
	}
	p := Permissions{DriverFound: true, DriverPath: bin}
	cctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, bin, "--check-permissions").Output()
	if err != nil {
		return p
	}
	var parsed struct {
		ScreenRecording bool `json:"screen_recording"`
		Accessibility   bool `json:"accessibility"`
	}
	if json.Unmarshal(out, &parsed) == nil {
		p.ScreenRecording = parsed.ScreenRecording
		p.Accessibility = parsed.Accessibility
	}
	return p
}

func (d *SubprocessDriver) RequestPermission(ctx context.Context, perm string) (bool, bool, error) {
	flag := ""
	switch perm {
	case "accessibility":
		flag = "--request-accessibility"
	case "screen_recording":
		flag = "--request-screen-recording"
	default:
		return false, false, fmt.Errorf("unsupported permission %q", perm)
	}
	bin := d.resolveBin()
	if bin == "" {
		return false, false, errors.New("landline-gate-driver binary not found")
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, bin, flag).Output()
	if err != nil {
		return false, true, fmt.Errorf("driver %s failed: %w", flag, err)
	}
	var parsed struct {
		ScreenRecording bool `json:"screen_recording"`
		Accessibility   bool `json:"accessibility"`
		Requested       bool `json:"requested"`
	}
	if json.Unmarshal(out, &parsed) != nil {
		return false, true, nil
	}
	if perm == "accessibility" {
		return parsed.Accessibility, parsed.Requested, nil
	}
	return parsed.ScreenRecording, parsed.Requested, nil
}

func (d *SubprocessDriver) ensureRunningLocked() error {
	if d.cmd != nil && d.cmd.Process != nil && d.stdin != nil {
		return nil
	}
	bin := d.resolveBin()
	if bin == "" {
		return errors.New("landline-gate-driver binary not found; rebuild Landline.app")
	}
	cmd := exec.Command(bin)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		stdin.Close()
		return err
	}
	d.cmd = cmd
	d.stdin = stdin
	go d.readLoop(cmd, stdout)
	return nil
}

func (d *SubprocessDriver) readLoop(cmd *exec.Cmd, r io.Reader) {
	br := bufio.NewReaderSize(r, 256<<10)
	hdr := make([]byte, 8)
	for {
		if _, err := io.ReadFull(br, hdr); err != nil {
			break
		}
		tag := string(hdr[:4])
		size := binary.BigEndian.Uint32(hdr[4:8])
		if size > 16<<20 {
			break
		}
		payload := make([]byte, size)
		if size > 0 {
			if _, err := io.ReadFull(br, payload); err != nil {
				break
			}
		}
		d.mu.Lock()
		onFrame := d.onFrame
		onEvent := d.onEvent
		d.mu.Unlock()
		switch tag {
		case "FRAM":
			if onFrame != nil {
				onFrame(payload)
			}
		case "JSON":
			if onEvent != nil {
				var msg map[string]any
				if json.Unmarshal(payload, &msg) == nil {
					onEvent(msg)
				}
			}
		}
	}
	_ = cmd.Wait()
	d.mu.Lock()
	if d.cmd == cmd {
		d.cmd = nil
		if d.stdin != nil {
			_ = d.stdin.Close()
			d.stdin = nil
		}
	}
	d.mu.Unlock()
}

func (d *SubprocessDriver) Send(cmd map[string]any) error {
	b, err := json.Marshal(cmd)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.ensureRunningLocked(); err != nil {
		return err
	}
	if _, err := d.stdin.Write(b); err != nil {
		_ = d.stopLocked()
		return fmt.Errorf("driver write: %w", err)
	}
	return nil
}

func (d *SubprocessDriver) stopLocked() error {
	if d.stdin != nil {
		_, _ = d.stdin.Write([]byte("{\"op\":\"stop\"}\n"))
		_ = d.stdin.Close()
		d.stdin = nil
	}
	if d.cmd != nil && d.cmd.Process != nil {
		_ = d.cmd.Process.Kill()
	}
	d.cmd = nil
	return nil
}

func (d *SubprocessDriver) Stop() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stopLocked()
}
