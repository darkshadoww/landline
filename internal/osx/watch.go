package osx

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"
)

// OpenRO opens another app's SQLite database read-only. Landline never writes to Apple's databases.
func OpenRO(path string) (*sql.DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", "file:"+strings.ReplaceAll(path, " ", "%20")+"?mode=ro&_pragma=busy_timeout(3000)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_master").Scan(&n); err != nil {
		db.Close()
		if strings.Contains(err.Error(), "authorization denied") || strings.Contains(err.Error(), "not permitted") || strings.Contains(err.Error(), "unable to open") {
			return nil, fmt.Errorf("macOS blocked the read (Full Disk Access is not granted)")
		}
		return nil, err
	}
	return db, nil
}

// Watch signals when any of the files is written. Directory watchers miss writes to a WAL file, so this
// watches the files themselves with kqueue and re-registers after a rotation. It also ticks every `every`
// as a safety net: the caller always reconciles from its cursor.
func Watch(paths []string, every time.Duration, stop <-chan struct{}) <-chan struct{} {
	out := make(chan struct{}, 1)
	ping := func() {
		select {
		case out <- struct{}{}:
		default:
		}
	}
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				ping()
			}
		}
	}()
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			kq, err := syscall.Kqueue()
			if err != nil {
				return // the ticker still runs
			}
			fds := []int{}
			changes := []syscall.Kevent_t{}
			for _, p := range paths {
				fd, err := syscall.Open(p, 0x8000 /* O_EVTONLY */, 0)
				if err != nil {
					continue
				}
				fds = append(fds, fd)
				changes = append(changes, syscall.Kevent_t{Ident: uint64(fd), Filter: syscall.EVFILT_VNODE, Flags: syscall.EV_ADD | syscall.EV_CLEAR,
					Fflags: syscall.NOTE_WRITE | syscall.NOTE_EXTEND | syscall.NOTE_DELETE | syscall.NOTE_RENAME | syscall.NOTE_ATTRIB})
			}
			rotated := len(fds) < len(paths) // a missing file: register again soon
			if len(changes) > 0 {
				syscall.Kevent(kq, changes, nil, nil)
			}
			deadline := time.Now().Add(30 * time.Second)
			for !rotated || time.Now().Before(deadline) {
				select {
				case <-stop:
					syscall.Close(kq)
					for _, fd := range fds {
						syscall.Close(fd)
					}
					return
				default:
				}
				ev := make([]syscall.Kevent_t, 4)
				n, _ := syscall.Kevent(kq, nil, ev, &syscall.Timespec{Sec: 1})
				if n > 0 {
					ping()
					for i := 0; i < n; i++ {
						if ev[i].Fflags&(syscall.NOTE_DELETE|syscall.NOTE_RENAME) != 0 {
							rotated = true
							deadline = time.Now()
						}
					}
				}
				if rotated && !time.Now().Before(deadline) {
					break
				}
			}
			syscall.Close(kq)
			for _, fd := range fds {
				syscall.Close(fd)
			}
			time.Sleep(500 * time.Millisecond)
		}
	}()
	return out
}

// DefaultPhoneCountry returns the default E.164 country calling code used for 10-digit local numbers.
// Set LANDLINE_COUNTRY_CODE (e.g. "+44" or "44") to override the default "+1".
func DefaultPhoneCountry() string {
	if v := strings.TrimSpace(os.Getenv("LANDLINE_COUNTRY_CODE")); v != "" {
		digits := strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, v)
		if digits != "" {
			return "+" + digits
		}
	}
	return "+1"
}

// Phone normalizes a phone number to E.164 where it can. Other handles (email) are lowercased.
func Phone(h string) string {
	h = strings.TrimSpace(h)
	if strings.Contains(h, "@") {
		return strings.ToLower(h)
	}
	d := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, h)
	cc := DefaultPhoneCountry()
	ccDigits := strings.TrimPrefix(cc, "+")
	switch {
	case d == "":
		return h
	case strings.HasPrefix(h, "+"):
		return "+" + d
	case len(d) == 10:
		return cc + d
	case len(d) == 10+len(ccDigits) && strings.HasPrefix(d, ccDigits):
		return "+" + d
	}
	return d
}

// HandleKey is the match key for a handle: the last 10 digits of a phone number, or the lowercased email.
func HandleKey(h string) string {
	p := Phone(h)
	if strings.Contains(p, "@") {
		return p
	}
	d := strings.TrimPrefix(p, "+")
	if len(d) > 10 {
		d = d[len(d)-10:]
	}
	return d
}

// Dialog shows a native prompt and returns the button the user chose ("" on timeout or cancel).
// Consent for agents and for sends happens here, on the Mac, never only in a browser.
func Dialog(title, text string, buttons []string, timeout time.Duration) string {
	if v := os.Getenv("LANDLINE_TEST_CONSENT"); v != "" && os.Getenv("LANDLINE_HOME") != "" {
		if v == "hang" { // a dialog that nobody answers
			time.Sleep(min(timeout, 20*time.Second))
			return ""
		}
		for _, b := range buttons { // test instances only: a clean-slate run cannot click a dialog
			if strings.Contains(","+v+",", ","+b+",") {
				return b
			}
		}
		return ""
	}
	q := func(s string) string { return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"` }
	bs := []string{}
	for _, b := range buttons {
		bs = append(bs, q(b))
	}
	script := fmt.Sprintf(`display dialog %s with title %s buttons {%s} default button 1 with icon caution giving up after %d
return button returned of result`, q(text), q(title), strings.Join(bs, ","), int(timeout.Seconds()))
	ctx, cancel := context.WithTimeout(context.Background(), timeout+10*time.Second)
	defer cancel()
	cmd := Command(ctx, "/usr/bin/osascript", "-")
	cmd.Stdin = strings.NewReader(script)
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
