package main

import (
	"flag"
	"fmt"
	"strings"
)

// ---- landline permissions ----

const permissionsCmdUsage = "usage: landline permissions [open full_disk_access|contacts|automation] [reset full_disk_access|contacts|automation]"

type macPermRow struct {
	Granted bool   `json:"granted"`
	Detail  string `json:"detail"`
}

func permissionsCmd(args []string) {
	needDaemon()
	if len(args) >= 1 && (args[0] == "open" || args[0] == "reset") {
		if len(args) != 2 {
			die(fmt.Errorf("%s", permissionsCmdUsage))
		}
		if args[0] == "open" {
			var res struct {
				URL    string `json:"url"`
				Opened bool   `json:"opened"`
			}
			if err := call("POST", "/v1/permissions/open", map[string]string{"pane": args[1]}, &res); err != nil {
				die(err)
			}
			if res.Opened {
				ok("System Settings is open. Turn on Landline there")
			} else {
				ok("test instance: nothing was opened. The address is %s", res.URL)
			}
			return
		}
		var res struct {
			Ran     bool `json:"ran"`
			Results []struct {
				Command string `json:"command"`
				OK      bool   `json:"ok"`
				Detail  string `json:"detail"`
			} `json:"results"`
		}
		if err := call("POST", "/v1/permissions/reset", map[string]string{"service": args[1]}, &res); err != nil {
			die(err)
		}
		for _, r := range res.Results {
			switch {
			case !res.Ran:
				say("  would run: %s", r.Command)
			case r.OK:
				ok("%s", r.Command)
			default: // macOS answers with an error when it never saw this bundle id: nothing to reset
				say("  nothing to reset: %s  %s", r.Command, oneLine(r.Detail, 80))
			}
		}
		if res.Ran {
			say("  Next: landline permissions open %s, turn on Landline, then restart Landline", args[1])
		}
		return
	}
	if len(args) > 0 {
		die(fmt.Errorf("%s", permissionsCmdUsage))
	}
	var res struct {
		FullDiskAccess macPermRow `json:"full_disk_access"`
		Contacts       macPermRow `json:"contacts"`
		Automation     macPermRow `json:"automation"`
		StartAtLogin   struct {
			On bool `json:"on"`
		} `json:"start_at_login"`
		App struct {
			Path           string `json:"path"`
			InApplications bool   `json:"in_applications"`
			BundleID       string `json:"bundle_id"`
		} `json:"app"`
	}
	if err := call("GET", "/v1/permissions", nil, &res); err != nil {
		die(err)
	}
	row := func(name, pane string, p macPermRow, optional bool) {
		switch {
		case p.Granted:
			ok("%-17s %s", name, p.Detail)
		case optional:
			say("  --    %-17s %s", name, p.Detail)
		default:
			warn("%-17s %s", name, p.Detail)
			fix("landline permissions open %s", pane)
		}
	}
	row("Full Disk Access", "full_disk_access", res.FullDiskAccess, false)
	row("Contacts", "contacts", res.Contacts, false)
	row("Automation", "automation", res.Automation, true)
	if res.StartAtLogin.On {
		ok("%-17s on", "Start at login")
	} else {
		say("  --    %-17s off. Turn on: landline setup --start-at-login", "Start at login")
	}
	say("\n  Program: %s (%s)", res.App.Path, res.App.BundleID)
	if strings.HasSuffix(res.App.Path, ".app") && !res.App.InApplications {
		warn("Landline.app is not in /Applications. Move it there so macOS keeps the permissions after an update")
	}
}

// ---- landline retention ----

func retentionCmd(args []string) {
	fs := flag.NewFlagSet("retention", flag.ExitOnError)
	days := fs.Int("days", -1, "days to keep events, finished batches and finished sends; 0 keeps everything")
	fs.Parse(args)
	needDaemon()
	var res struct {
		Days    int   `json:"days"`
		DBBytes int64 `json:"db_bytes"`
	}
	method, body := "GET", any(nil)
	if *days >= 0 {
		method, body = "POST", map[string]int{"days": *days}
	}
	if err := call(method, "/v1/retention", body, &res); err != nil {
		die(err)
	}
	if method == "POST" {
		ok("saved")
	}
	if res.Days == 0 {
		say("  Retention: nothing is deleted")
	} else {
		say("  Retention: events, finished batches and finished sends are deleted after %d days", res.Days)
	}
	say("  Database: %.1f MB", float64(res.DBBytes)/(1<<20))
	if method == "GET" {
		say("  Change: landline retention --days 30   (0 keeps everything)")
	}
}
