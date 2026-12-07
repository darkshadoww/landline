package contacts

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/delty/landline/internal/osx"
)

// ErrDuplicate means a contact with the same phone number or email address already exists.
var ErrDuplicate = errors.New("a contact with this phone number or email address already exists")

// ErrFixture means this test instance reads a fixture address book, so the Contacts app was not called.
var ErrFixture = errors.New("this test instance reads a fixture address book; it does not create contacts. Fix: unset LANDLINE_ADDRESSBOOK_DIR")

// The values arrive via child environment variables (never argv or script interpolation), so contact data
// neither appears in process listings nor can inject AppleScript.
const createScript = `set firstName to system attribute "LANDLINE_CONTACT_FIRST"
set lastName to system attribute "LANDLINE_CONTACT_LAST"
set nPhones to (system attribute "LANDLINE_CONTACT_PHONES_N") as integer
set nEmails to (system attribute "LANDLINE_CONTACT_EMAILS_N") as integer
tell application "Contacts"
	set p to make new person with properties {first name:firstName, last name:lastName}
	repeat with i from 1 to nPhones
		set ph to system attribute ("LANDLINE_CONTACT_PHONE_" & i)
		make new phone at end of phones of p with properties {label:"mobile", value:ph}
	end repeat
	repeat with i from 1 to nEmails
		set em to system attribute ("LANDLINE_CONTACT_EMAIL_" & i)
		make new email at end of emails of p with properties {label:"home", value:em}
	end repeat
	save
	return id of p
end tell`

func clean(kind, v string, max int) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", fmt.Errorf("the %s is empty. Fix: give a value", kind)
	}
	if len(v) > max {
		return "", fmt.Errorf("the %s is longer than %d characters. Fix: shorten it", kind, max)
	}
	if strings.IndexFunc(v, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("the %s has a line break or a control character. Fix: remove it", kind)
	}
	return v, nil
}

// validate checks and normalizes the input of Create.
func validate(name string, phones, emails []string) (string, []string, []string, error) {
	name, err := clean("name", name, 200)
	if err != nil {
		return "", nil, nil, err
	}
	ps, es := []string{}, []string{}
	for _, p := range phones {
		if p, err = clean("phone number", p, 40); err != nil {
			return "", nil, nil, err
		}
		n := osx.Phone(p)
		if d := len(strings.TrimPrefix(n, "+")); strings.Trim(p, "+0123456789 ()-.") != "" || d < 7 || d > 15 {
			return "", nil, nil, fmt.Errorf("%q is not a phone number. Fix: use the international format, for example +16505550100", p)
		}
		ps = append(ps, n)
	}
	for _, e := range emails {
		if e, err = clean("email address", e, 254); err != nil {
			return "", nil, nil, err
		}
		at := strings.LastIndex(e, "@")
		if at <= 0 || strings.Count(e, "@") != 1 || strings.ContainsAny(e, " \t") || !strings.Contains(e[at+1:], ".") || strings.HasSuffix(e, ".") {
			return "", nil, nil, fmt.Errorf("%q is not an email address. Fix: correct it", e)
		}
		es = append(es, strings.ToLower(e))
	}
	ps, es = uniq(ps), uniq(es)
	if len(ps)+len(es) == 0 {
		return "", nil, nil, errors.New("a contact needs at least one phone number or email address. Fix: add one")
	}
	return name, ps, es, nil
}

// Create makes a contact in the Contacts app (which syncs it to the user's accounts) and returns its id.
// It refuses with ErrDuplicate when any phone number or email address already belongs to a contact.
func Create(ctx context.Context, name string, phones, emails []string) (id string, err error) {
	return Open().Create(ctx, name, phones, emails)
}

// Create is the package function on a book that is already open.
func (b *Book) Create(ctx context.Context, name string, phones, emails []string) (id string, err error) {
	name, phones, emails, err = validate(name, phones, emails)
	if err != nil {
		return "", err
	}
	if err := b.Err(); err != nil { // without a readable address book a duplicate cannot be ruled out
		return "", fmt.Errorf("cannot read the address book to check for a duplicate: %v. Fix: give Landline Full Disk Access", err)
	}
	b.mu.Lock()
	b.checked = time.Time{} // force a fresh look at the files before the duplicate check
	b.mu.Unlock()
	for _, h := range append(append([]string{}, phones...), emails...) {
		if c := b.Lookup(h); c != nil {
			return c.ID, fmt.Errorf("%w: %s. Fix: update that contact", ErrDuplicate, c.Name)
		}
	}
	if fixture() {
		return "", ErrFixture
	}
	first, last := name, ""
	if i := strings.LastIndex(name, " "); i > 0 {
		first, last = strings.TrimSpace(name[:i]), name[i+1:]
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	env := append(os.Environ(),
		"LANDLINE_CONTACT_FIRST="+first,
		"LANDLINE_CONTACT_LAST="+last,
		fmt.Sprintf("LANDLINE_CONTACT_PHONES_N=%d", len(phones)),
		fmt.Sprintf("LANDLINE_CONTACT_EMAILS_N=%d", len(emails)),
	)
	for i, ph := range phones {
		env = append(env, fmt.Sprintf("LANDLINE_CONTACT_PHONE_%d=%s", i+1, ph))
	}
	for i, em := range emails {
		env = append(env, fmt.Sprintf("LANDLINE_CONTACT_EMAIL_%d=%s", i+1, em))
	}
	cmd := osx.Command(ctx, "/usr/bin/osascript", "-")
	cmd.Env = env
	cmd.Stdin = strings.NewReader(createScript)
	out, err := cmd.CombinedOutput()
	msg := strings.TrimSpace(string(out))
	if err != nil {
		if strings.Contains(msg, "-1743") || strings.Contains(strings.ToLower(msg), "not authorized") {
			return "", errors.New("macOS blocked the request: allow Landline to control Contacts in System Settings → Privacy & Security → Automation")
		}
		return "", fmt.Errorf("Contacts did not create the contact: %s. Fix: open the Contacts app once, then try again", msg)
	}
	b.load()
	return strings.TrimSuffix(msg, ":ABPerson"), nil
}
