package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
)

func browserGateCmd(args []string) {
	if err := startDaemon(); err != nil {
		say("%v", err)
		os.Exit(4)
	}
	sub := "status"
	if len(args) > 0 {
		sub = args[0]
		args = args[1:]
	}
	switch sub {
	case "status":
		var out map[string]any
		if err := call("GET", "/v1/browser-gate/config", nil, &out); err != nil {
			say("%v", err)
			os.Exit(1)
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
	case "enable", "disable":
		en := sub == "enable"
		var out map[string]any
		if err := call("PUT", "/v1/browser-gate/config", map[string]any{"enabled": en}, &out); err != nil {
			say("%v", err)
			os.Exit(1)
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
	case "sessions", "list":
		var out map[string]any
		if err := call("GET", "/v1/browser-gate/sessions", nil, &out); err != nil {
			say("%v", err)
			os.Exit(1)
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
	case "open":
		fs := flag.NewFlagSet("browser-gate open", flag.ExitOnError)
		pageID := fs.Int("page-id", 0, "Chrome tab pageId")
		title := fs.String("title", "Browser Verification", "Short challenge label")
		selector := fs.String("selector", "", "Optional CSS selector")
		doneSelector := fs.String("done-selector", "", "Optional solved CSS selector")
		doneOnNav := fs.Bool("done-on-navigate", false, "Auto-close on URL navigation")
		keyboard := fs.String("keyboard", "auto", "Keyboard mode: auto|numeric|text")
		ttl := fs.Int("ttl", 0, "TTL seconds (60..900)")
		harness := fs.String("harness", "", "Callback harness")
		threadID := fs.String("thread-id", "", "Callback thread UUID")
		notify := fs.Bool("notify", true, "Send Landline deep-link notification")
		notifyMsg := fs.String("notify-message", "", "Optional sanitized notification text")
		_ = fs.Parse(args)
		if *pageID <= 0 {
			say("usage: landline browser-gate open --page-id <N> [--title <T>] [--selector <CSS>] [--keyboard auto|numeric|text] [--ttl <60..900>] [--harness <H> --thread-id <UUID>] [--notify]")
			os.Exit(2)
		}
		payload := map[string]any{
			"page_id":          *pageID,
			"title":            *title,
			"selector":         *selector,
			"done_selector":    *doneSelector,
			"done_on_navigate": *doneOnNav,
			"keyboard_mode":    *keyboard,
			"ttl_seconds":      *ttl,
			"notify":           *notify,
			"notify_message":   *notifyMsg,
		}
		if *harness != "" && *threadID != "" {
			payload["callback"] = map[string]any{"harness": *harness, "thread_id": *threadID}
		}
		var out map[string]any
		if err := call("POST", "/v1/browser-gate/sessions", payload, &out); err != nil {
			say("%v", err)
			os.Exit(1)
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
	case "close", "revoke":
		if len(args) == 0 {
			say("usage: landline browser-gate close <session-id>")
			os.Exit(2)
		}
		var out map[string]any
		if err := call("DELETE", "/v1/browser-gate/sessions/"+args[0], nil, &out); err != nil {
			say("%v", err)
			os.Exit(1)
		}
		b, _ := json.MarshalIndent(out, "", "  ")
		fmt.Println(string(b))
	default:
		say("usage: landline browser-gate <status|enable|disable|sessions|open|close>")
		os.Exit(2)
	}
}
