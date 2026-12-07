package contacts

// The tests build address-book database files with the real SQLite driver, with the table and column names the
// production queries read, in the folder layout of the real address book (one file per account under Sources).
// The real address book is never opened and the Contacts app is never called.

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

const bookSchema = `
CREATE TABLE ZABCDRECORD(Z_PK INTEGER PRIMARY KEY AUTOINCREMENT, ZFIRSTNAME TEXT, ZLASTNAME TEXT, ZNICKNAME TEXT, ZORGANIZATION TEXT, ZUNIQUEID TEXT);
CREATE TABLE ZABCDPHONENUMBER(Z_PK INTEGER PRIMARY KEY AUTOINCREMENT, ZOWNER INTEGER, ZFULLNUMBER TEXT);
CREATE TABLE ZABCDEMAILADDRESS(Z_PK INTEGER PRIMARY KEY AUTOINCREMENT, ZOWNER INTEGER, ZADDRESS TEXT);`

type person struct {
	first, last, org string
	phones, emails   []string
}

// account writes one account's database. id "" is the file outside Sources.
func account(t *testing.T, root, id string, people ...person) {
	t.Helper()
	dir := root
	if id != "" {
		dir = filepath.Join(root, "Sources", id)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "AddressBook-v22.abcddb"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(bookSchema); err != nil {
		t.Fatal(err)
	}
	for i, p := range people {
		res, err := db.Exec("INSERT INTO ZABCDRECORD(ZFIRSTNAME,ZLASTNAME,ZORGANIZATION,ZUNIQUEID) VALUES(?,?,?,?)", p.first, p.last, p.org, strings.ToUpper(id)+"-"+string(rune('A'+i))+":ABPerson")
		if err != nil {
			t.Fatal(err)
		}
		pk, _ := res.LastInsertId()
		for _, n := range p.phones {
			db.Exec("INSERT INTO ZABCDPHONENUMBER(ZOWNER,ZFULLNUMBER) VALUES(?,?)", pk, n)
		}
		for _, a := range p.emails {
			db.Exec("INSERT INTO ZABCDEMAILADDRESS(ZOWNER,ZADDRESS) VALUES(?,?)", pk, a)
		}
	}
}

func bookRoot(t *testing.T) string {
	root := t.TempDir()
	t.Setenv("LANDLINE_HOME", t.TempDir())
	t.Setenv("LANDLINE_ADDRESSBOOK_DIR", root)
	return root
}

func named(b *Book, name string) []Contact {
	out := []Contact{}
	for _, c := range b.Search(name, 50) {
		if c.Name == name {
			out = append(out, c)
		}
	}
	return out
}

func TestOverrideNeedsLandlineHome(t *testing.T) {
	dir := bookRoot(t)
	t.Setenv("LANDLINE_HOME", "")
	if root() == dir || fixture() {
		t.Fatal("LANDLINE_ADDRESSBOOK_DIR was honored without LANDLINE_HOME")
	}
}

func TestSameNameDifferentNumbersStayTwoContacts(t *testing.T) {
	root := bookRoot(t)
	account(t, root, "icloud", person{first: "John", last: "Smith", phones: []string{"(650) 555-0101"}},
		person{first: "John", last: "Smith", phones: []string{"+1 415 555 0102"}, emails: []string{"john.other@example.com"}}) // same account, another person
	account(t, root, "google", person{first: "John", last: "Smith", phones: []string{"+1 212 555 0103"}, org: "Acme"})
	b := Open()
	if err := b.Err(); err != nil {
		t.Fatal(err)
	}
	if b.Count() != 3 {
		t.Fatalf("three people share a name and no handle: want 3 contacts, got %d", b.Count())
	}
	a, c, g := b.Lookup("+16505550101"), b.Lookup("4155550102"), b.Lookup("+12125550103")
	if a == nil || c == nil || g == nil || a == c || a == g || c == g {
		t.Fatalf("lookups must give three different people: %+v %+v %+v", a, c, g)
	}
	if len(a.Phones) != 1 || len(c.Phones) != 1 || len(g.Phones) != 1 || c.Emails[0] != "john.other@example.com" || g.Org != "Acme" || a.Org != "" {
		t.Fatalf("handles leaked between people: %+v %+v %+v", a, c, g)
	}
	if strings.Join(a.Sources, ",") != "icloud" || strings.Join(g.Sources, ",") != "google" {
		t.Fatalf("sources: %v %v", a.Sources, g.Sources)
	}
	if b.Name("john.other@example.com") != "John Smith" || b.Lookup("+19995550000") != nil || b.Lookup("") != nil {
		t.Fatal("Name or Lookup is wrong")
	}
}

func TestSamePersonInTwoAccountsWithASharedNumberMerges(t *testing.T) {
	root := bookRoot(t)
	account(t, root, "icloud", person{first: "Ann", last: "Lee", phones: []string{"(650) 555-0101"}, emails: []string{"ann@example.com"}},
		person{first: "No", last: "Handles"})
	account(t, root, "google", person{first: "ann", last: "lee", phones: []string{"+16505550101", "+14155550199"}, org: "Acme"},
		person{first: "No", last: "Handles"},
		person{first: "Bo", last: "Chen", emails: []string{"BO@example.com"}})
	account(t, root, "", person{first: "Bo", last: "Chen", emails: []string{"bo@example.com"}, phones: []string{"+16505550150"}})
	b := Open()
	if b.Count() != 3 {
		t.Fatalf("want 3 contacts (Ann, Bo, No Handles), got %d: %+v", b.Count(), b.Search("e", 50))
	}
	ann := b.Lookup("+14155550199")
	if ann == nil || ann != b.Lookup("ann@example.com") || len(ann.Phones) != 2 || len(ann.Emails) != 1 || ann.Org != "Acme" {
		t.Fatalf("Ann must be one contact with both numbers: %+v", ann)
	}
	if strings.Join(ann.Sources, ",") != "google,icloud" {
		t.Fatalf("Ann's sources: %v", ann.Sources)
	}
	bo := b.Lookup("bo@example.com")
	if bo == nil || strings.Join(bo.Sources, ",") != "google,local" || len(bo.Phones) != 1 {
		t.Fatalf("Bo merges by a shared email address: %+v", bo)
	}
	if got := named(b, "No Handles"); len(got) != 1 || len(got[0].Sources) != 2 {
		t.Fatalf("two records without any handle and the same name are one contact: %+v", got)
	}
	if c := b.Get(ann.ID); c == nil || c.Name != ann.Name {
		t.Fatalf("Get by id: %+v", c)
	}
}

// A record that carries both numbers joins two records that had nothing in common until it was read.
func TestALinkingRecordJoinsTwoRecords(t *testing.T) {
	root := bookRoot(t)
	account(t, root, "a", person{first: "Cy", last: "Diaz", phones: []string{"+16505550111"}})
	account(t, root, "b", person{first: "Cy", last: "Diaz", phones: []string{"+16505550122"}})
	account(t, root, "c", person{first: "Cy", last: "Diaz", phones: []string{"+16505550111", "+16505550122"}})
	b := Open()
	if b.Count() != 1 || len(b.Lookup("+16505550122").Phones) != 2 || len(b.Lookup("+16505550111").Sources) != 3 {
		t.Fatalf("want one contact from three accounts: %+v", b.Search("cy", 10))
	}
}

func TestSearchSaysWhyItMatched(t *testing.T) {
	root := bookRoot(t)
	account(t, root, "icloud", person{first: "Ann", last: "Lee", phones: []string{"(650) 555-0101"}, emails: []string{"ann@harbor.example"}, org: "Acme Dental"},
		person{first: "Bo", last: "Chen", phones: []string{"+14155550102"}, emails: []string{"bo@example.com"}, org: "Harbor Cafe"})
	b := Open()
	for q, want := range map[string]string{"ann l": "Ann Lee:name", "650-555-0101": "Ann Lee:phone", "5550102": "Bo Chen:phone", "bo@example": "Bo Chen:email", "dental": "Ann Lee:organization"} {
		got := b.Search(q, 10)
		if len(got) != 1 || got[0].Name+":"+got[0].Match != want || len(got[0].Sources) != 1 {
			t.Fatalf("Search(%q): want %s, got %+v", q, want, got)
		}
	}
	both := b.Search("harbor", 10) // an email address for one person, the organization for the other
	if len(both) != 2 || both[0].Match != "email" || both[1].Match != "organization" {
		t.Fatalf("Search(harbor): %+v", both)
	}
	if got := b.Search("", 10); len(got) != 0 {
		t.Fatalf("an empty query matches nothing: %+v", got)
	}
	if c := b.Lookup("+16505550101"); c.Match != "" {
		t.Fatal("Search must not write its match reason into the shared contact")
	}
}

func TestCreateValidation(t *testing.T) {
	root := bookRoot(t)
	account(t, root, "icloud", person{first: "Ann", last: "Lee", phones: []string{"(650) 555-0101"}})
	ctx := context.Background()
	bad := []struct {
		name           string
		phones, emails []string
	}{
		{"", []string{"+16505550199"}, nil},
		{"   ", []string{"+16505550199"}, nil},
		{"Eve\nAdams", []string{"+16505550199"}, nil},
		{"Eve\rAdams", []string{"+16505550199"}, nil},
		{"Eve Adams", nil, nil},
		{"Eve Adams", []string{}, []string{}},
		{"Eve Adams", []string{"+1650555\n0199"}, nil},
		{"Eve Adams", []string{"call me"}, nil},
		{"Eve Adams", []string{"12345"}, nil},
		{"Eve Adams", []string{""}, nil},
		{"Eve Adams", nil, []string{"eve@example.com\n" + "bcc@example.com"}},
		{"Eve Adams", nil, []string{"not-an-address"}},
		{"Eve Adams", nil, []string{"eve@nodot"}},
		{"Eve Adams", nil, []string{"eve @example.com"}},
		{strings.Repeat("x", 300), []string{"+16505550199"}, nil},
	}
	for _, c := range bad {
		id, err := Create(ctx, c.name, c.phones, c.emails)
		if err == nil || id != "" || errors.Is(err, ErrFixture) || errors.Is(err, ErrDuplicate) || !strings.Contains(err.Error(), "Fix:") {
			t.Fatalf("Create(%q, %q, %q) = %q, %v", c.name, c.phones, c.emails, id, err)
		}
	}
	// Valid input for a new person passes every check. On a fixture address book the Contacts app is not called.
	if id, err := Create(ctx, "Eve Adams", []string{"(650) 555-0199"}, []string{"Eve@Example.com"}); !errors.Is(err, ErrFixture) || id != "" {
		t.Fatalf("valid input on a fixture: %q %v", id, err)
	}
}

func TestCreateRefusesADuplicate(t *testing.T) {
	root := bookRoot(t)
	account(t, root, "icloud", person{first: "Ann", last: "Lee", phones: []string{"(650) 555-0101"}, emails: []string{"ann@example.com"}})
	ctx := context.Background()
	ann := Open().Lookup("ann@example.com")
	for _, c := range [][2][]string{
		{{"+1 650 555 0101"}, nil},                            // the same number in another format
		{{"+14155550188"}, {"ANN@example.com"}},               // a new number, a known address
		{{"+14155550188", "6505550101"}, {"new@example.com"}}, // one known handle among new ones
	} {
		id, err := Create(ctx, "Ann L.", c[0], c[1])
		if !errors.Is(err, ErrDuplicate) || id != ann.ID || !strings.Contains(err.Error(), "Ann Lee") {
			t.Fatalf("Create(%q, %q) = %q, %v", c[0], c[1], id, err)
		}
	}
	// The same name with other handles is another person, not a duplicate.
	if _, err := Create(ctx, "Ann Lee", []string{"+14155550188"}, nil); !errors.Is(err, ErrFixture) {
		t.Fatalf("a namesake must pass the duplicate check: %v", err)
	}
	// A contact added while the book is open is seen by the duplicate check.
	b := Open()
	account(t, root, "google", person{first: "Late", last: "Arrival", phones: []string{"+14155550177"}})
	if _, err := b.Create(ctx, "Someone Else", []string{"+14155550177"}, nil); !errors.Is(err, ErrDuplicate) {
		t.Fatalf("a contact added after Open must be found: %v", err)
	}
	// Without a readable address book a duplicate cannot be ruled out: refuse.
	t.Setenv("LANDLINE_ADDRESSBOOK_DIR", t.TempDir())
	if _, err := Create(ctx, "Eve Adams", []string{"+16505550199"}, nil); err == nil || errors.Is(err, ErrFixture) {
		t.Fatalf("Create without an address book: %v", err)
	}
}

func TestZeroContactsThrottleAndCreateScriptUsesEnv(t *testing.T) {
	t.Setenv("LANDLINE_HOME", t.TempDir())
	root := t.TempDir()
	t.Setenv("LANDLINE_ADDRESSBOOK_DIR", root)
	account(t, root, "empty") // valid address book DB with 0 contacts
	b := Open()
	if b.Err() != nil || b.Count() != 0 {
		t.Fatalf("expected 0 contacts without error: err=%v count=%d", b.Err(), b.Count())
	}
	b.mu.RLock()
	checkedBefore := b.checked
	b.mu.RUnlock()
	time.Sleep(10 * time.Millisecond)
	// Lookup on a 0-contact Mac must honor the 20s throttle and NOT hot-reload immediately.
	b.Lookup("+16505550101")
	b.mu.RLock()
	checkedAfter := b.checked
	b.mu.RUnlock()
	if !checkedAfter.Equal(checkedBefore) {
		t.Errorf("0-contact book hot-reloaded without honoring 20s throttle")
	}
	if strings.Contains(createScript, "on run argv") || !strings.Contains(createScript, `system attribute "LANDLINE_CONTACT_FIRST"`) {
		t.Errorf("createScript must pass fields via env, not argv")
	}
}
