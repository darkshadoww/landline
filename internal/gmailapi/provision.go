package gmailapi

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// GmailPublisher is the Google service account that writes Gmail notifications to a topic.
const GmailPublisher = "gmail-api-push@system.gserviceaccount.com"

const invokerID = "landline-push" // the service account that signs push requests

// ProvisionOptions says what to set up in Google Cloud for one mailbox.
type ProvisionOptions struct {
	Email         string
	Project       string // project id; with CreateProject it is the wanted id (empty: landline-<random>)
	CreateProject bool   // create the project when it does not exist
	PushBase      string // public https base address; empty means pull mode
	PushSA        string // push mode: an existing service account email to sign the requests (empty: landline-push@<project>)
	// The dashboard does the setup in two parts, because it learns the mailbox from the Google sign-in:
	ProjectOnly bool // only what all mailboxes share: project, billing, APIs, topic. Email is not needed
	MailboxOnly bool // only this mailbox's subscription; the project part was done before
	// OwnProject says that Landline made this project (now or before). Only then may Landline change the
	// project's organization policies to let Gmail and the mailbox owner in. A project the user named is not changed.
	OwnProject bool
	// OnStep, when set, gets each step at the moment it ends, so a caller can show progress during the minutes
	// that Google needs for a new project and for a policy change.
	OnStep func(Step)
}

var reProjectID = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)

func randSuffix(n int) string {
	const digits = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, n)
	rand.Read(b)
	for i := range b {
		b[i] = digits[int(b[i])%len(digits)]
	}
	return string(b)
}

// gcloudProblem recognizes the errors that have one known fix, whatever command hit them.
func gcloudProblem(stderr string) (detail, fix string, ok bool) {
	low := strings.ToLower(stderr)
	switch {
	case strings.Contains(low, "you do not currently have an active account") || strings.Contains(low, "no credentialed accounts") ||
		strings.Contains(low, "reauthentication") || strings.Contains(low, "gcloud auth login") || strings.Contains(low, "invalid_grant"):
		return "gcloud is not signed in (or its sign-in has expired)", "Run: gcloud auth login   Then run this command again. Landline never signs in to gcloud for you.", true
	case strings.Contains(low, "resourcelocations") || strings.Contains(low, "recently created"):
		return "Google Cloud did not finish the start of the new project yet (the location policy is not ready)", "Wait some minutes, then start the setup again. It continues with the same project.", true
	case strings.Contains(low, "iam.allowedpolicymemberdomains") || strings.Contains(low, "permitted customer") || strings.Contains(low, "permitted organization") ||
		strings.Contains(low, "organization policy") || strings.Contains(low, "org policy"):
		return "an organization policy (Domain restricted sharing, constraints/iam.allowedPolicyMemberDomains) blocks " + GmailPublisher,
			"Use a project outside the organization (for example: landline email gmail-setup --create-project with a personal Google account in gcloud), or ask the Workspace admin to allow " + GmailPublisher + " on this project (Org policies → Domain restricted sharing → Allow all, on the project).", true
	case strings.Contains(low, "billing"):
		return lastLine(stderr, nil), "The project needs a billing account for this step: https://console.cloud.google.com/billing/projects", true
	case strings.Contains(low, "terms of service"):
		return "the Google Cloud terms of service are not accepted for this account", "Open https://console.cloud.google.com once with this account, accept the terms, then run this command again.", true
	}
	return "", "", false
}

func alreadyExists(stderr string) bool {
	low := strings.ToLower(stderr)
	return strings.Contains(low, "already_exists") || strings.Contains(low, "already exists")
}

// Provision does the Google Cloud side of setup for one mailbox with gcloud: optional project creation, the
// Gmail and Pub/Sub APIs, the topic, Gmail's right to publish to it, and one subscription for this mailbox
// (pull, or push to PushBase/webhooks/gmail/<hash> signed by a service account).
//
// Idempotent: "already exists" is success. Each step carries its real result, and a failed step has a Fix.
// Every command names the project with --project; the user's gcloud configuration is never changed.
// Provision stops at the first failed step; cfg is complete only when every step is OK.
func Provision(o ProvisionOptions) (cfg Config, steps []Step) {
	add := func(st Step) bool {
		steps = append(steps, st)
		if o.OnStep != nil {
			o.OnStep(st)
		}
		return st.OK
	}
	failed := func(name, stderr string, err error, fix string) bool {
		st := Step{Name: name, Detail: lastLine(stderr, err), Fix: fix}
		if d, f, ok := gcloudProblem(stderr); ok {
			st.Detail, st.Fix = d, f
		}
		return add(st)
	}
	var endpoint string
	if o.PushBase != "" && !o.ProjectOnly { // checked first: nothing is created for an address Pub/Sub cannot reach
		base, err := url.Parse(strings.TrimRight(o.PushBase, "/"))
		if err != nil || base.Scheme != "https" || base.Host == "" || base.Path != "" || base.RawQuery != "" {
			add(Step{Name: "push address", Detail: "not a public https address: " + o.PushBase, Fix: "Turn on a public address first: landline ingress   (Pub/Sub delivers only to https)"})
			return
		}
		endpoint = base.String() + PushPath + AccountHash(o.Email)
	}
	// 1. gcloud must be signed in. This is a read.
	acct, errOut, err := "", "", error(nil)
	if o.MailboxOnly {
		acct = "-"
	} else {
		acct, errOut, err = gcloud("auth", "list", "--filter=status:ACTIVE", "--format=value(account)")
	}
	switch {
	case err != nil && gcloudPath() == "":
		add(Step{Name: "gcloud", Detail: "not installed", Fix: "brew install --cask google-cloud-sdk   Then: gcloud auth login"})
		return
	case err != nil:
		failed("gcloud sign-in", errOut, err, "Run: gcloud auth login")
		return
	case strings.TrimSpace(acct) == "":
		add(Step{Name: "gcloud sign-in", Detail: "no account is signed in", Fix: "Run: gcloud auth login   Then run this command again. Landline never signs in to gcloud for you."})
		return
	}
	if !o.MailboxOnly {
		add(Step{OK: true, Name: "gcloud sign-in", Detail: strings.Fields(acct)[0]})
	}

	// 2. The project.
	project := strings.TrimSpace(o.Project)
	if o.OwnProject && !o.CreateProject && project != "" && !o.MailboxOnly {
		// Landline's own project from an earlier setup. When gcloud is now signed in to another Google account
		// (found live: a Workspace account made it, then the user signed in with a personal one to get past the
		// organization's policy), that account cannot open it and every later step fails. Make a new one.
		if _, errOut, err := gcloud("projects", "describe", project, "--format=value(projectId)"); err != nil && noProjectAccess(errOut) {
			add(Step{OK: true, Name: "project " + project, Detail: "the signed-in account cannot open it (it was made with another Google account): Landline makes a new project"})
			project, o.CreateProject = "", true
		}
	}
	if o.CreateProject {
		var ok bool
		if project, ok = createProject(project, add, failed); !ok {
			return
		}
	}
	if project == "" {
		add(Step{Name: "project", Detail: "no project was given", Fix: "Pass --project <id>, or --create-project to let Landline create one."})
		return
	}
	hash := AccountHash(o.Email)
	cfg = Config{Email: o.Email, Project: project, Topic: "projects/" + project + "/topics/" + topicID}
	billingTried := false
	own := o.CreateProject || o.OwnProject
	policyFixed := map[string]bool{}
	run := func(name, fix string, args ...string) (string, bool) {
		for waits := 0; ; {
			out, errOut, err := gcloud(append(args, "--project", project, "--quiet")...)
			low := strings.ToLower(errOut)
			switch {
			case err == nil:
				return out, add(Step{OK: true, Name: name, Detail: "done"})
			case alreadyExists(errOut):
				return out, add(Step{OK: true, Name: name, Detail: "already exists"})
			case !billingTried && strings.Contains(low, "billing"):
				billingTried = true
				if linkBilling(project, add) { // the step needs a billing account: link the user's one, then try once more
					continue
				}
			case strings.Contains(low, "recently created") && waits < 12:
				// A new project in an organization is not ready for Pub/Sub at once. (Found live: ready after 20 seconds.)
				waits++
				time.Sleep(provisionWait)
				continue
			case domainPolicy(low) && own:
				// The organization allows only its own members. Let this one member in, in this project only,
				// then wait for Google to apply it. (Found live: about 75 seconds.)
				member := memberArg(args)
				if member != "" && !policyFixed[member] {
					policyFixed[member] = true
					if !allowPolicyMember(project, member, add) {
						return out, failed(name, errOut, err, fix)
					}
				}
				if member != "" && waits < 12 {
					waits++
					time.Sleep(provisionWait)
					continue
				}
			}
			return out, failed(name, errOut, err, fix)
		}
	}
	owner := "You need the Owner or Pub/Sub Admin role on " + project + ". Check: gcloud projects get-iam-policy " + project
	apis := []string{"gmail.googleapis.com", "pubsub.googleapis.com"}
	if o.PushBase != "" {
		apis = append(apis, "iam.googleapis.com")
	}
	if !o.MailboxOnly {
		checkBilling(project, add)
		if _, ok := run("enable the Gmail and Pub/Sub APIs", "Check that you own project "+project+": gcloud projects describe "+project,
			append([]string{"services", "enable"}, apis...)...); !ok {
			return
		}
		if _, ok := run("create topic "+topicID, owner, "pubsub", "topics", "create", topicID); !ok {
			return
		}
		if _, ok := run("let Gmail publish to the topic", "Gmail cannot send notifications without this. "+owner,
			"pubsub", "topics", "add-iam-policy-binding", topicID, "--member", "serviceAccount:"+GmailPublisher, "--role", "roles/pubsub.publisher"); !ok {
			return
		}
	} else if o.PushBase != "" {
		if _, ok := run("enable the IAM API", "Check that you own project "+project+": gcloud projects describe "+project,
			"services", "enable", "iam.googleapis.com"); !ok {
			return
		}
	}
	if o.ProjectOnly {
		return
	}
	if o.PushBase == "" {
		sub := "landline-gmail-pull-" + hash
		cfg.Subscription = "projects/" + project + "/subscriptions/" + sub
		if _, ok := run("create pull subscription "+sub, owner,
			"pubsub", "subscriptions", "create", sub, "--topic", topicID, "--ack-deadline", "60", "--expiration-period", "never"); !ok {
			return
		}
		// Landline pulls with the mailbox owner's own Google sign-in. That account needs the right to read this one
		// subscription; it has it already only when it also owns the project. (Found live: a 403 on the first pull.)
		if _, ok := run("let "+o.Email+" read the subscription", owner,
			"pubsub", "subscriptions", "add-iam-policy-binding", sub, "--member", "user:"+o.Email, "--role", "roles/pubsub.subscriber"); ok {
			removeSuperseded(project, "push", "landline-gmail-push-"+hash, add)
		}
		return
	}

	// 3. Push mode.
	sa := strings.TrimSpace(o.PushSA)
	if sa == "" {
		sa = invokerID + "@" + project + ".iam.gserviceaccount.com"
		if _, ok := run("create service account "+invokerID, "You need the Owner or Service Account Admin role on "+project+".",
			"iam", "service-accounts", "create", invokerID, "--display-name", "Landline push sender"); !ok {
			return
		}
	} else {
		add(Step{OK: true, Name: "service account", Detail: "using " + sa})
	}
	// Projects made before 8 April 2021 need this grant for signed pushes; newer ones have it built in.
	// A failure here is therefore reported, but it does not stop setup.
	num, _, err := gcloud("projects", "describe", project, "--format=value(projectNumber)")
	if num = strings.TrimSpace(num); err == nil && num != "" {
		agent := "serviceAccount:service-" + num + "@gcp-sa-pubsub.iam.gserviceaccount.com"
		_, errOut, err := gcloud("iam", "service-accounts", "add-iam-policy-binding", sa, "--member", agent,
			"--role", "roles/iam.serviceAccountTokenCreator", "--project", project, "--quiet")
		st := Step{OK: true, Name: "let Pub/Sub sign requests as the service account", Detail: "done"}
		if err != nil {
			st.Detail = "not applied (" + lastLine(errOut, err) + "); Google needs it only for projects made before April 2021"
		}
		add(st)
	}
	sub := "landline-gmail-push-" + hash
	cfg.Subscription = "projects/" + project + "/subscriptions/" + sub
	pushArgs := []string{"--push-endpoint", endpoint, "--push-auth-service-account", sa, "--push-auth-token-audience", endpoint}
	subFix := owner + " You also need the Service Account User role on " + sa + "."
	_, errOut, err = gcloud(append(append([]string{"pubsub", "subscriptions", "create", sub, "--topic", topicID, "--ack-deadline", "60", "--expiration-period", "never"},
		pushArgs...), "--project", project, "--quiet")...)
	switch {
	case err == nil:
		add(Step{OK: true, Name: "create push subscription " + sub, Detail: endpoint})
	case alreadyExists(errOut): // the public address can change: point the existing subscription at the current one
		if _, ok := run("update push subscription "+sub, subFix, append([]string{"pubsub", "subscriptions", "modify-push-config", sub}, pushArgs...)...); !ok {
			return
		}
	default:
		failed("create push subscription "+sub, errOut, err, subFix)
		return
	}
	cfg.PushEndpoint, cfg.PushSA = endpoint, sa
	removeSuperseded(project, "pull", "landline-gmail-pull-"+hash, add)
	return
}

// provisionWait is the pause before a step is tried again while Google applies a change. A test shortens it.
var provisionWait = 15 * time.Second

func domainPolicy(lowStderr string) bool {
	return strings.Contains(lowStderr, "allowedpolicymemberdomains") || strings.Contains(lowStderr, "allowedpolicymembers") ||
		strings.Contains(lowStderr, "permitted organization") || strings.Contains(lowStderr, "permitted customer")
}

func memberArg(args []string) string {
	for i, a := range args {
		if a == "--member" && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// allowPolicyMember lets one member from outside the organization hold a role in this project, and nowhere
// else. It is what the organization's "Domain restricted sharing" needs for Gmail's publisher and for a
// mailbox owner outside the organization:
//  1. the managed constraint iam.managed.allowedPolicyMembers on this project: the organization's own members
//     plus the exact members Landline needs. The project stays closed to everyone else;
//  2. the legacy constraint iam.allowedPolicyMemberDomains is reset for this project, because it cannot name
//     a single service account.
//
// The signed-in account needs the Organization Policy Administrator role. Without it the step fails with its fix.
func allowPolicyMember(project, member string, add func(Step) bool) bool {
	name := "let " + strings.TrimPrefix(strings.TrimPrefix(member, "serviceAccount:"), "user:") + " in (organization policy, this project only)"
	fix := "Ask the Workspace admin for the Organization Policy Administrator role, or use a project outside the organization (sign in to Google Cloud with a personal Google account)."
	bad := func(what, errOut string, err error) bool {
		return add(Step{Name: name, Detail: what + ": " + lastLine(errOut, err), Fix: fix})
	}
	out, errOut, err := gcloud("projects", "describe", project, "--format=value(parent.type,parent.id)")
	f := strings.Fields(out)
	if err != nil || len(f) != 2 || f[0] != "organization" {
		return bad("the project has no organization to read the policy from", errOut, firstErr(err, errors.New(out)))
	}
	org := f[1]
	if _, errOut, err = gcloud("services", "enable", "orgpolicy.googleapis.com", "--project", project, "--quiet"); err != nil {
		return bad("could not turn on the Organization Policy API", errOut, err)
	}
	members := []string{"serviceAccount:" + GmailPublisher}
	if out, _, err := gcloud("org-policies", "describe", "iam.managed.allowedPolicyMembers", "--project", project, "--billing-project", project, "--format=json"); err == nil {
		var pol struct {
			Spec struct {
				Rules []struct {
					Parameters struct {
						AllowedMemberSubjects []string `json:"allowedMemberSubjects"`
					} `json:"parameters"`
				} `json:"rules"`
			} `json:"spec"`
		}
		if json.Unmarshal([]byte(out), &pol) == nil {
			for _, r := range pol.Spec.Rules {
				members = append(members, r.Parameters.AllowedMemberSubjects...)
			}
		}
	}
	members = append(members, member)
	seen, yaml := map[string]bool{}, "name: projects/"+project+"/policies/iam.managed.allowedPolicyMembers\nspec:\n  rules:\n  - enforce: true\n    parameters:\n      allowedMemberSubjects:\n"
	for _, m := range members {
		if !seen[m] && !strings.ContainsAny(m, "\n\"'") {
			seen[m] = true
			yaml += "      - " + m + "\n"
		}
	}
	yaml += "      allowedPrincipalSets:\n      - //cloudresourcemanager.googleapis.com/organizations/" + org + "\n"
	file, err := os.CreateTemp("", "landline-policy-*.yaml")
	if err != nil {
		return bad("could not write the policy file", "", err)
	}
	defer os.Remove(file.Name())
	file.WriteString(yaml)
	file.Close()
	for try := 0; ; try++ { // the API that was just turned on answers "not used before" for some seconds
		if _, errOut, err = gcloud("org-policies", "set-policy", file.Name(), "--billing-project", project); err == nil {
			break
		}
		if try >= 8 || !strings.Contains(strings.ToLower(errOut), "has not been used") {
			if f := policyAdminFix(project, org, errOut); f != "" {
				fix = f
			}
			return bad("could not set the member policy", errOut, err)
		}
		time.Sleep(provisionWait)
	}
	if _, errOut, err = gcloud("org-policies", "reset", "iam.allowedPolicyMemberDomains", "--project", project, "--billing-project", project); err != nil {
		if f := policyAdminFix(project, org, errOut); f != "" {
			fix = f
		}
		return bad("could not reset the domain policy for this project", errOut, err)
	}
	return add(Step{OK: true, Name: name, Detail: "done: the project allows the organization's members and " + fmt.Sprint(len(seen)) + " named member(s); Google applies it in about a minute"})
}

// orgIAMAdminRoles are the predefined roles that can change the organization's IAM policy, and so can grant
// the Organization Policy Administrator role. (Found live: a Workspace admin with Organization Administrator,
// who still could not set an organization policy.)
var orgIAMAdminRoles = []string{"roles/resourcemanager.organizationAdmin", "roles/iam.securityAdmin"}

// policyAdminFix is the exact fix when an org-policies command failed because the signed-in account lacks the
// orgpolicy.policies permissions, or "" for any other failure. Only an organization-level grant of
// roles/orgpolicy.policyAdmin gives them: being Owner of the project, or even Organization Administrator, does not.
// When the account itself can change the organization's IAM policy, the fix is the one command it can run;
// otherwise it is the same command for an administrator. Landline never grants an organization role by itself.
func policyAdminFix(project, org, errOut string) string {
	low := strings.ToLower(errOut)
	if !strings.Contains(low, "orgpolicy.policies.") {
		return ""
	}
	acct, _, err := gcloud("auth", "list", "--filter=status:ACTIVE", "--format=value(account)")
	if f := strings.Fields(acct); err == nil && len(f) > 0 {
		acct = f[0]
	} else {
		acct = "<your-account>"
	}
	conf, login := "", GcloudLogin
	if name := gcloudConfigName(); name != "" && os.Getenv("LANDLINE_GCLOUD") == "" {
		conf = " --configuration " + name                   // the user's default configuration may have no account (found live)
		login = "gcloud auth login --configuration " + name // the configuration exists already: creating it again fails
	}
	grant := "gcloud organizations add-iam-policy-binding " + org + " --member=user:" + acct + " --role=roles/orgpolicy.policyAdmin" + conf
	again := "   Then wait a minute and start the setup again; it continues with project " + project + "."
	other := " Or use a project outside the organization: sign in to Google Cloud with a personal Google account (" + login + ") and set up with a new project."
	roles, _, err := gcloud("organizations", "get-iam-policy", org, "--flatten=bindings", "--filter=bindings.members:user:"+acct, "--format=value(bindings.role)", "--project", project)
	if err == nil {
		for _, r := range strings.Fields(roles) {
			for _, admin := range orgIAMAdminRoles {
				if r == admin {
					return acct + " is an administrator of organization " + org + " but lacks the Organization Policy Administrator role, which only an organization-level grant gives. Give it to yourself: " + grant + again + other
				}
			}
		}
	}
	return "The Organization Policy Administrator role is missing for " + acct + " (only an organization-level grant gives it). Ask an organization administrator to run: " + grant + again + other
}

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

// checkBilling reports whether the project has a billing account, and links the user's one when it has none.
// It never fails the setup: Google asks for billing only at the step that needs it, and that step has its fix.
func checkBilling(project string, add func(Step) bool) {
	out, errOut, err := gcloud("billing", "projects", "describe", project, "--format=value(billingEnabled)", "--project", project)
	switch {
	case err != nil:
		add(Step{OK: true, Name: "billing", Detail: "could not read the billing state (" + lastLine(errOut, err) + ")"})
	case strings.EqualFold(strings.TrimSpace(out), "true"):
		add(Step{OK: true, Name: "billing", Detail: "the project has a billing account"})
	default:
		if !linkBilling(project, add) {
			add(Step{OK: true, Name: "billing", Detail: "the project has no billing account. The setup continues; Google asks for one only if a step needs it"})
		}
	}
}

// linkBilling links the project to the user's billing account when the user has exactly one open account.
// With none, or with several, it changes nothing: the choice of who pays is the user's.
func linkBilling(project string, add func(Step) bool) bool {
	out, errOut, err := gcloud("billing", "accounts", "list", "--filter=open=true", "--format=value(name)", "--project", project)
	if err != nil {
		add(Step{OK: true, Name: "billing account", Detail: "could not list billing accounts (" + lastLine(errOut, err) + ")"})
		return false
	}
	ids := strings.Fields(out)
	if len(ids) != 1 {
		add(Step{OK: true, Name: "billing account", Detail: fmt.Sprintf("%d open billing accounts: none was linked automatically", len(ids))})
		return false
	}
	id := strings.TrimPrefix(ids[0], "billingAccounts/")
	if _, errOut, err = gcloud("billing", "projects", "link", project, "--billing-account", id, "--project", project, "--quiet"); err != nil {
		add(Step{OK: true, Name: "billing account", Detail: "could not link " + id + " (" + lastLine(errOut, err) + ")"})
		return false
	}
	return add(Step{OK: true, Name: "link billing account " + id, Detail: "done"})
}

// removeSuperseded deletes this mailbox's subscription of the other mode, after the new one exists. A mailbox
// that changed mode would otherwise keep a subscription that nobody reads, and Pub/Sub would store its messages.
// sub always carries this mailbox's hash: another mailbox's subscription and the shared topic are never touched.
// "Not found" is the usual case and is silent. A failed delete is reported, but it does not fail setup.
func removeSuperseded(project, mode, sub string, add func(Step) bool) {
	_, errOut, err := gcloud("pubsub", "subscriptions", "delete", sub, "--project", project, "--quiet")
	switch {
	case err == nil:
		add(Step{OK: true, Name: "removed the old " + mode + " subscription " + sub, Detail: "this mailbox changed mode; the old subscription is deleted"})
	case subNotFound(errOut):
	default:
		add(Step{OK: true, Name: "old " + mode + " subscription " + sub, Detail: "not removed (" + lastLine(errOut, err) + "). Delete it by hand: gcloud pubsub subscriptions delete " + sub + " --project " + project})
	}
}

// noProjectAccess is true when gcloud says the signed-in account cannot open the project, or that it does not
// exist. gcloud gives one message for both. Any other error (no network, an expired sign-in) is false.
func noProjectAccess(stderr string) bool {
	low := strings.ToLower(stderr)
	return strings.Contains(low, "does not have permission to access projects instance") ||
		strings.Contains(low, "permission_denied") || strings.Contains(stderr, "NOT_FOUND")
}

func subNotFound(stderr string) bool {
	return strings.Contains(stderr, "NOT_FOUND") || strings.Contains(strings.ToLower(stderr), "not found")
}

// createProject returns the id of a project that exists: the wanted one when gcloud can already read it, or a
// newly created one. When the id is taken by someone else, it tries again with a random suffix.
func createProject(want string, add func(Step) bool, failed func(name, stderr string, err error, fix string) bool) (string, bool) {
	if want != "" {
		if !reProjectID.MatchString(want) {
			return "", add(Step{Name: "create project", Detail: "not a valid project id: " + want, Fix: "Use 6 to 30 lowercase letters, digits or hyphens, starting with a letter. Or leave --project out: Landline picks an id."})
		}
		if _, _, err := gcloud("projects", "describe", want, "--format=value(projectId)"); err == nil {
			return want, add(Step{OK: true, Name: "project " + want, Detail: "already exists"})
		}
	}
	id := want
	if id == "" {
		id = "landline-" + randSuffix(8)
	}
	for try := 0; ; try++ {
		_, errOut, err := gcloud("projects", "create", id, "--name=Landline", "--quiet")
		if err == nil {
			return id, add(Step{OK: true, Name: "create project " + id, Detail: "done"})
		}
		low := strings.ToLower(errOut)
		taken := strings.Contains(low, "already in use") || alreadyExists(errOut)
		if _, _, known := gcloudProblem(errOut); !taken || known || try >= 3 {
			return "", failed("create project "+id, errOut, err, "Create a project yourself at https://console.cloud.google.com/projectcreate and pass it with --project. A Workspace account can need the Project Creator role from its admin.")
		}
		base := firstNonEmpty(want, "landline")
		if len(base) > 23 {
			base = base[:23]
		}
		id = fmt.Sprintf("%s-%s", strings.TrimRight(base, "-"), randSuffix(6))
	}
}

// ConsoleSteps returns the two manual steps that have no API.
func ConsoleSteps(project string) []Step {
	q := "?project=" + url.QueryEscape(project)
	return []Step{
		{Name: "OAuth consent screen", Detail: "https://console.cloud.google.com/auth/overview" + q,
			Fix: "Click Get started. App name: Landline. Audience: Internal for a Workspace account, or External for gmail.com. For External, open Audience and click Publish app: an app left in Testing loses its sign-in after 7 days. " +
				"Before Publish app works, the Branding page (https://console.cloud.google.com/auth/branding" + q + ") needs an application home page URL and a privacy policy URL (and a verified authorized domain for them)."},
		{Name: "Desktop OAuth client", Detail: "https://console.cloud.google.com/auth/clients/create" + q,
			Fix: "Application type: Desktop app. Name: Landline. Click Create, then download the JSON. Pass the file with --client-json; Landline reads the client ID and the secret from it."},
	}
}
