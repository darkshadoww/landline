package browsergate

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Rect represents a rectangle in window-local or screen points.
type Rect struct {
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Width  float64 `json:"width"`
	Height float64 `json:"height"`
}

// ActiveInputInfo describes the currently focused DOM element in Chrome.
type ActiveInputInfo struct {
	IsInput bool   `json:"isInput"`
	Mode    string `json:"mode"` // "numeric" | "text"
}

// PageInfo is returned by Inspector.InspectPage for a Chrome tab.
type PageInfo struct {
	ScreenX            float64         `json:"screenX"`
	ScreenY            float64         `json:"screenY"`
	OuterWidth         float64         `json:"outerWidth"`
	OuterHeight        float64         `json:"outerHeight"`
	InnerWidth         float64         `json:"innerWidth"`
	InnerHeight        float64         `json:"innerHeight"`
	DPR                float64         `json:"dpr"`
	Title              string          `json:"title"`
	URL                string          `json:"url"`
	MatchedBy          string          `json:"matchedBy"`
	Rect               Rect            `json:"rect"`
	ActiveInput        ActiveInputInfo `json:"activeInput"`
	PagePrefersNumeric bool            `json:"pagePrefersNumeric"`
	Solved             bool            `json:"solved"`
	Hidden             bool            `json:"hidden"`
	HasFocus           bool            `json:"hasFocus"`
}

// Inspector abstracts Chrome tab activation and DOM challenge inspection.
type Inspector interface {
	SelectPage(ctx context.Context, pageID int) error
	InspectPage(ctx context.Context, pageID int, selector string, padding int, doneSelector string) (*PageInfo, error)
	DetectActiveInput(ctx context.Context, pageID int) (*ActiveInputInfo, error)
}

// TabFocuser is an optional Inspector capability that asks the OS/browser UI directly
// to switch the active tab and raise its window when CDP select_page alone leaves the tab hidden.
type TabFocuser interface {
	FocusTab(ctx context.Context, targetURL, targetTitle string) error
}

// MCPInspector talks to a local chrome-devtools-mcp Streamable HTTP endpoint (e.g. 127.0.0.1:9225/mcp).
type MCPInspector struct {
	URL         string
	BearerToken string
	Client      *http.Client

	mu        sync.Mutex
	sessionID string
	inited    bool
	seq       atomic.Int64
}

func defaultCDPMuxToken() string {
	if tok := strings.TrimSpace(os.Getenv("LANDLINE_CDP_MUX_TOKEN")); tok != "" {
		return tok
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if b, err := os.ReadFile(filepath.Join(home, ".gemini", "config", "chrome-devtools-mux", "token")); err == nil {
			if tok := strings.TrimSpace(string(b)); tok != "" {
				return tok
			}
		}
	}
	return ""
}

func NewMCPInspector(url string) *MCPInspector {
	return &MCPInspector{
		URL:         strings.TrimSpace(url),
		BearerToken: defaultCDPMuxToken(),
		Client:      &http.Client{Timeout: 12 * time.Second},
	}
}

func (m *MCPInspector) rpc(ctx context.Context, method string, params any) (json.RawMessage, error) {
	u := m.URL
	if u == "" {
		u = DefaultCDPMuxURL
	}
	id := m.seq.Add(1)
	payload, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := strings.TrimSpace(m.BearerToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	m.mu.Lock()
	sid := m.sessionID
	m.mu.Unlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}

	resp, err := m.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if got := resp.Header.Get("Mcp-Session-Id"); got != "" {
		m.mu.Lock()
		m.sessionID = got
		m.mu.Unlock()
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	var env struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("mcp parse error: %w", err)
	}
	if env.Error != nil {
		return nil, fmt.Errorf("mcp %s: %s", method, env.Error.Message)
	}
	return env.Result, nil
}

func (m *MCPInspector) ensureInit(ctx context.Context) error {
	m.mu.Lock()
	done := m.inited
	m.mu.Unlock()
	if done {
		return nil
	}
	_, err := m.rpc(ctx, "initialize", map[string]any{
		"protocolVersion": "2025-03-26",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "landline-browser-gate", "version": "1.0.0"},
	})
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.inited = true
	m.mu.Unlock()
	return nil
}

func (m *MCPInspector) callTool(ctx context.Context, name string, args map[string]any) (string, error) {
	if err := m.ensureInit(ctx); err != nil {
		return "", err
	}
	raw, err := m.rpc(ctx, "tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return "", err
	}
	var res struct {
		IsError bool `json:"isError"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", err
	}
	var parts []string
	for _, c := range res.Content {
		if c.Type == "text" {
			parts = append(parts, c.Text)
		}
	}
	txt := strings.Join(parts, "\n")
	if res.IsError {
		return "", fmt.Errorf("chrome-devtools %s failed: %s", name, txt)
	}
	return txt, nil
}

var jsonFenceRe = regexp.MustCompile("(?s)```json\\s*(.*?)\\s*```")

func extractEvalJSON(txt string, dst any) error {
	raw := strings.TrimSpace(txt)
	if m := jsonFenceRe.FindStringSubmatch(txt); len(m) == 2 {
		raw = strings.TrimSpace(m[1])
	}
	return json.Unmarshal([]byte(raw), dst)
}

func (m *MCPInspector) SelectPage(ctx context.Context, pageID int) error {
	_, err := m.callTool(ctx, "select_page", map[string]any{
		"pageId":       pageID,
		"bringToFront": true,
	})
	return err
}

// FocusTab activates the matching Google Chrome tab and raises its window on macOS.
// Arguments are passed via argv so untrusted page titles or URLs are never interpolated into AppleScript.
func (m *MCPInspector) FocusTab(ctx context.Context, targetURL, targetTitle string) error {
	if runtime.GOOS != "darwin" {
		return nil
	}
	targetURL = strings.TrimSpace(targetURL)
	targetTitle = strings.TrimSpace(targetTitle)
	if targetURL == "" && targetTitle == "" {
		return nil
	}
	const script = `on run argv
	set targetURL to item 1 of argv
	set targetTitle to item 2 of argv
	tell application "Google Chrome"
		repeat with w in every window
			set ti to 1
			repeat with t in every tab of w
				set u to ""
				try
					set u to URL of t
				end try
				if targetURL is not "" and u is targetURL then
					set active tab index of w to ti
					set index of w to 1
					activate
					return "url"
				end if
				set ti to ti + 1
			end repeat
		end repeat
		if targetTitle is not "" then
			repeat with w in every window
				set ti to 1
				repeat with t in every tab of w
					set tt to ""
					try
						set tt to title of t
					end try
					if tt contains targetTitle or targetTitle contains tt then
						if tt is not "" then
							set active tab index of w to ti
							set index of w to 1
							activate
							return "title"
						end if
					end if
					set ti to ti + 1
				end repeat
			end repeat
		end if
	end tell
	return "not_found"
end run`
	fctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(fctx, "osascript", "-e", script, "--", targetURL, targetTitle)
	return cmd.Run()
}

func (m *MCPInspector) InspectPage(ctx context.Context, pageID int, selector string, padding int, doneSelector string) (*PageInfo, error) {
	if padding <= 0 {
		padding = 28
	}
	selJSON, _ := json.Marshal(selector)
	doneJSON, _ := json.Marshal(doneSelector)
	fn := fmt.Sprintf(`() => {
		const sel = %s || null;
		const doneSel = %s || null;
		const pad = %d;
		const isVisible = (el) => {
			if (!el) return false;
			const r = el.getBoundingClientRect();
			if (r.width < 20 || r.height < 20) return false;
			const st = getComputedStyle(el);
			return st.display !== 'none' && st.visibility !== 'hidden' && Number(st.opacity) > 0.05;
		};
		const classifyInput = (el) => {
			if (!el) return { isInput: false, mode: 'text' };
			let node = el;
			if (node.tagName === 'IFRAME') {
				try { node = node.contentDocument?.activeElement || node; } catch {}
			}
			const tag = (node.tagName || '').toUpperCase();
			const editable = tag === 'INPUT' || tag === 'TEXTAREA' || node.isContentEditable;
			if (!editable) return { isInput: false, mode: 'text' };
			const type = (node.getAttribute?.('type') || '').toLowerCase();
			if (['button', 'submit', 'checkbox', 'radio', 'file', 'hidden', 'range'].includes(type)) {
				return { isInput: false, mode: 'text' };
			}
			const im = (node.getAttribute?.('inputmode') || node.inputMode || '').toLowerCase();
			const ac = (node.getAttribute?.('autocomplete') || '').toLowerCase();
			const pat = node.getAttribute?.('pattern') || '';
			const meta = [
				node.name || '',
				node.id || '',
				node.getAttribute?.('placeholder') || '',
				node.getAttribute?.('aria-label') || '',
				node.className || ''
			].join(' ');
			const numeric =
				im === 'numeric' || im === 'decimal' || im === 'tel' ||
				ac === 'one-time-code' ||
				type === 'tel' || type === 'number' ||
				/\[0-9\]|\\d/.test(pat) ||
				/\b(otp|2fa|totp|pin|passcode|mfa|sms.?code|verification.?code|security.?code|auth.?code)\b/i.test(meta);
			return { isInput: true, mode: numeric ? 'numeric' : 'text' };
		};

		let target = null;
		let matchedBy = 'fallback';
		const extOverlays = Array.from(document.querySelectorAll('iframe[src^="chrome-extension://"], com-1password-notification, [data-onepassword-extension]')).filter((el) => {
			if (!isVisible(el)) return false;
			const r = el.getBoundingClientRect();
			return r.width >= 240 && r.height >= 160 && r.width <= 620 && r.height <= 680;
		});
		if (extOverlays.length) {
			target = extOverlays[0];
			matchedBy = 'extension-overlay';
		}
		if (!target && sel) {
			const el = document.querySelector(sel);
			if (isVisible(el)) { target = el; matchedBy = 'selector'; }
		}
		if (!target) {
			const priority = [
				'iframe[title*="recaptcha challenge" i]',
				'iframe[src*="hcaptcha.com/captcha"]',
				'[data-captcha-modal="true"]',
				'[data-captcha-target="true"]',
				'.cf-turnstile',
				'iframe[src*="challenges.cloudflare.com"]',
				'#challenge-stage',
				'.g-recaptcha',
				'iframe[src*="recaptcha/api2/anchor"]',
				'.h-captcha',
				'#px-captcha',
				'[data-captcha]',
				'[id*="captcha" i]',
				'[class*="captcha" i]'
			];
			for (const s of priority) {
				const els = Array.from(document.querySelectorAll(s)).filter(isVisible);
				if (els.length) {
					els.sort((a, b) => (b.getBoundingClientRect().width * b.getBoundingClientRect().height) - (a.getBoundingClientRect().width * a.getBoundingClientRect().height));
					target = els.find(e => { const r = e.getBoundingClientRect(); return r.width <= 780 && r.height <= 780; }) || els[0];
					matchedBy = s;
					break;
				}
			}
		}
		if (!target) {
			const otp = document.querySelector('input[autocomplete="one-time-code"], input[inputmode="numeric"], input[name*="otp" i], input[name*="2fa" i], input[name*="totp" i], input[name*="pin" i], input[name*="code" i]');
			if (isVisible(otp)) {
				let box = otp.closest('form, [role="dialog"], section, .card, [class*="card" i]') || otp.parentElement;
				while (box && box.parentElement) {
					const r = box.getBoundingClientRect();
					if (r.width >= 260 && r.height >= 160) break;
					box = box.parentElement;
				}
				target = box || otp;
				matchedBy = 'otp';
			}
		}
		let rect;
		if (target) {
			const r0 = target.getBoundingClientRect();
			if (matchedBy !== 'extension-overlay' && (r0.top < 0 || r0.bottom > window.innerHeight || r0.left < 0 || r0.right > window.innerWidth)) {
				target.scrollIntoView({ block: 'center', inline: 'center', behavior: 'instant' });
			}
			const r = target.getBoundingClientRect();
			rect = {
				x: Math.max(0, r.left - pad),
				y: Math.max(0, r.top - pad),
				width: Math.min(window.innerWidth, r.width + pad * 2),
				height: Math.min(window.innerHeight, r.height + pad * 2),
			};
			if (rect.x + rect.width > window.innerWidth) rect.x = Math.max(0, window.innerWidth - rect.width);
			if (rect.y + rect.height > window.innerHeight) rect.y = Math.max(0, window.innerHeight - rect.height);
		} else {
			const w = Math.min(540, Math.round(window.innerWidth * 0.65));
			const h = Math.min(540, Math.round(window.innerHeight * 0.65));
			rect = { x: Math.round((window.innerWidth - w) / 2), y: Math.round((window.innerHeight - h) / 2), width: w, height: h };
		}
		const activeInput = classifyInput(document.activeElement);
		let pagePrefersNumeric = activeInput.mode === 'numeric';
		if (!pagePrefersNumeric && target) {
			const nf = target.querySelector('input[autocomplete="one-time-code"], input[inputmode="numeric"], input[type="tel"], input[name*="otp" i], input[name*="pin" i], input[name*="code" i]');
			if (isVisible(nf)) pagePrefersNumeric = true;
		}
		let solved = false;
		if (doneSel) solved = Boolean(document.querySelector(doneSel));
		else if (document.querySelector('[data-captcha-solved="true"]')) solved = true;
		return {
			screenX: window.screenX,
			screenY: window.screenY,
			outerWidth: window.outerWidth,
			outerHeight: window.outerHeight,
			innerWidth: window.innerWidth,
			innerHeight: window.innerHeight,
			dpr: window.devicePixelRatio || 1,
			title: document.title || '',
			url: location.href,
			matchedBy,
			rect,
			activeInput,
			pagePrefersNumeric,
			solved,
			hidden: document.visibilityState !== 'visible',
			hasFocus: typeof document.hasFocus === 'function' ? document.hasFocus() : false
		};
	}`, string(selJSON), string(doneJSON), padding)

	out, err := m.callTool(ctx, "evaluate_script", map[string]any{
		"pageId":           pageID,
		"function":         fn,
		"waitForStableDom": false,
	})
	if err != nil {
		return nil, err
	}
	var info PageInfo
	if err := extractEvalJSON(out, &info); err != nil {
		return nil, fmt.Errorf("inspect_page decode: %w", err)
	}
	return &info, nil
}

func (m *MCPInspector) DetectActiveInput(ctx context.Context, pageID int) (*ActiveInputInfo, error) {
	fn := `() => {
		let node = document.activeElement;
		if (node && node.tagName === 'IFRAME') {
			try { node = node.contentDocument?.activeElement || node; } catch {}
		}
		if (!node) return { isInput: false, mode: 'text' };
		const tag = (node.tagName || '').toUpperCase();
		const editable = tag === 'INPUT' || tag === 'TEXTAREA' || node.isContentEditable;
		if (!editable) return { isInput: false, mode: 'text' };
		const type = (node.getAttribute?.('type') || '').toLowerCase();
		if (['button', 'submit', 'checkbox', 'radio', 'file', 'hidden', 'range'].includes(type)) {
			return { isInput: false, mode: 'text' };
		}
		const im = (node.getAttribute?.('inputmode') || node.inputMode || '').toLowerCase();
		const ac = (node.getAttribute?.('autocomplete') || '').toLowerCase();
		const pat = node.getAttribute?.('pattern') || '';
		const meta = [node.name || '', node.id || '', node.getAttribute?.('placeholder') || '', node.getAttribute?.('aria-label') || '', node.className || ''].join(' ');
		const numeric =
			im === 'numeric' || im === 'decimal' || im === 'tel' ||
			ac === 'one-time-code' || type === 'tel' || type === 'number' ||
			/\[0-9\]|\\d/.test(pat) ||
			/\b(otp|2fa|totp|pin|passcode|mfa|sms.?code|verification.?code|security.?code|auth.?code)\b/i.test(meta);
		return { isInput: true, mode: numeric ? 'numeric' : 'text' };
	}`
	out, err := m.callTool(ctx, "evaluate_script", map[string]any{
		"pageId":           pageID,
		"function":         fn,
		"waitForStableDom": false,
	})
	if err != nil {
		return nil, err
	}
	var info ActiveInputInfo
	if err := extractEvalJSON(out, &info); err != nil {
		return nil, err
	}
	return &info, nil
}
