package threads

import (
	"context"
	"errors"
	"testing"
)

func TestCleanShortTTY(t *testing.T) {
	valid := map[string]string{
		"/dev/ttys004": "ttys004",
		"ttys004":      "ttys004",
		"/dev/tty001":  "tty001",
	}
	for in, want := range valid {
		if got := cleanShortTTY(in); got != want {
			t.Errorf("cleanShortTTY(%q) = %q, want %q", in, got, want)
		}
	}
	for _, bad := range []string{"", "??", "?", "-", "-ax", "/dev/ttys001;id", "../ttys001", "ttys001 ttys002"} {
		if got := cleanShortTTY(bad); got != "" {
			t.Errorf("cleanShortTTY(%q) = %q, want empty", bad, got)
		}
	}
}

func TestPSOutputHasClaudeForeground(t *testing.T) {
	cases := []struct {
		name string
		out  string
		want bool
	}{
		{
			name: "claude binary in foreground with background zsh",
			out:  "Ss -zsh\nS+ /usr/local/bin/claude --resume 12345678-1234-1234-1234-1234567890ab\n",
			want: true,
		},
		{
			name: "node running claude binary in foreground",
			out:  "Ss /bin/zsh\nS+ node /opt/homebrew/bin/claude --resume abc\n",
			want: true,
		},
		{
			name: "node running claude-code cli.js in foreground",
			out:  "Ss -bash\nS+ /opt/homebrew/bin/node /opt/homebrew/lib/node_modules/@anthropic-ai/claude-code/cli.js\n",
			want: true,
		},
		{
			name: "claude exited leaving bare zsh foreground",
			out:  "Ss+ -zsh\n",
			want: false,
		},
		{
			name: "bare bash prompt in foreground",
			out:  "Ss+ /bin/bash\n",
			want: false,
		},
		{
			name: "bare sh prompt in foreground",
			out:  "S+ sh\n",
			want: false,
		},
		{
			name: "claude backgrounded while zsh is foreground",
			out:  "Ss+ -zsh\nS /usr/local/bin/claude --resume abc\n",
			want: false,
		},
		{
			name: "shell and claude both marked foreground rejects safely",
			out:  "S+ /bin/zsh\nS+ /usr/local/bin/claude\n",
			want: false,
		},
		{
			name: "unrelated script mentioning claude in filename",
			out:  "S+ python3 claude_helper.py\n",
			want: false,
		},
		{
			name: "empty output",
			out:  "",
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := psOutputHasClaudeForeground(tc.out); got != tc.want {
				t.Fatalf("psOutputHasClaudeForeground(%q) = %v, want %v", tc.out, got, tc.want)
			}
		})
	}
}

func TestTTYInjectionAbortsWhenClaudeNotForeground(t *testing.T) {
	orig := queryTTYForegroundPS
	t.Cleanup(func() { queryTTYForegroundPS = orig })

	// Bare zsh in foreground -> all TTY senders must refuse before calling osascript/tmux.
	queryTTYForegroundPS = func(shortTTY string) (string, error) {
		return "Ss+ -zsh\n", nil
	}
	if isClaudeForegroundOnTTY("/dev/ttys099") {
		t.Fatal("expected isClaudeForegroundOnTTY=false when zsh is foreground")
	}
	if resp, ok := sendToITerm2TTY(context.Background(), "/dev/ttys099", "echo pwned"); ok || resp != "" {
		t.Fatalf("sendToITerm2TTY should abort on bare shell, got resp=%q ok=%v", resp, ok)
	}
	if resp, ok := sendToTerminalAppTTY(context.Background(), "/dev/ttys099", "echo pwned"); ok || resp != "" {
		t.Fatalf("sendToTerminalAppTTY should abort on bare shell, got resp=%q ok=%v", resp, ok)
	}
	if resp, ok := sendToTmuxTTY(context.Background(), "/dev/ttys099", "echo pwned"); ok || resp != "" {
		t.Fatalf("sendToTmuxTTY should abort on bare shell, got resp=%q ok=%v", resp, ok)
	}

	// ps lookup error -> fail closed.
	queryTTYForegroundPS = func(shortTTY string) (string, error) {
		return "", errors.New("ps failed")
	}
	if isClaudeForegroundOnTTY("/dev/ttys099") {
		t.Fatal("expected isClaudeForegroundOnTTY=false on ps error")
	}

	// Active claude foreground -> helper returns true.
	queryTTYForegroundPS = func(shortTTY string) (string, error) {
		if shortTTY != "ttys099" {
			t.Errorf("unexpected shortTTY %q", shortTTY)
		}
		return "Ss -zsh\nS+ /usr/local/bin/claude --resume test\n", nil
	}
	if !isClaudeForegroundOnTTY("/dev/ttys099") {
		t.Fatal("expected isClaudeForegroundOnTTY=true when claude is foreground")
	}
}
