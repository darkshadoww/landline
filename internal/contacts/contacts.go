// Package contacts reads the Mac's address book (read-only) so every other source can show names.
package contacts

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/delty/landline/internal/osx"
)

type Contact struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Org    string   `json:"organization,omitempty"`
	Phones []string `json:"phones,omitempty"`
	Emails []string `json:"emails,omitempty"`
	// Sources lists the address-book accounts (folder ids under Sources, or "local") that hold this contact.
	Sources []string `json:"sources,omitempty"`
	// Match says why a Search result matched: "name", "phone", "email" or "organization".
	Match string `json:"match,omitempty"`
}

type Book struct {
	mu      sync.RWMutex
	byKey   map[string]*Contact
	all     []*Contact
	sig     string
	checked time.Time
	err     error
}

// root is the address book folder. LANDLINE_ADDRESSBOOK_DIR overrides it in a test instance (LANDLINE_HOME set).
func root() string {
	if p := os.Getenv("LANDLINE_ADDRESSBOOK_DIR"); p != "" && os.Getenv("LANDLINE_HOME") != "" {
		return p
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Application Support", "AddressBook")
}

// fixture reports whether this instance reads a fixture address book. Such an instance never calls the Contacts app.
func fixture() bool {
	return os.Getenv("LANDLINE_ADDRESSBOOK_DIR") != "" && os.Getenv("LANDLINE_HOME") != ""
}

func files() []string {
	out, _ := filepath.Glob(filepath.Join(root(), "Sources", "*", "AddressBook-v22.abcddb"))
	return append(out, filepath.Join(root(), "AddressBook-v22.abcddb"))
}

// sourceID is the account folder id of an address book file, or "local" for the file outside Sources.
func sourceID(file string) string {
	if dir := filepath.Dir(file); filepath.Base(filepath.Dir(dir)) == "Sources" {
		return filepath.Base(dir)
	}
	return "local"
}

// samePerson decides whether two records with the same name are one person: they share a phone number or an
// email address, or neither has any. The same name alone is not enough: two people can share a name.
func samePerson(a, b *Contact) bool {
	if len(a.Phones)+len(a.Emails) == 0 || len(b.Phones)+len(b.Emails) == 0 {
		return len(a.Phones)+len(a.Emails) == 0 && len(b.Phones)+len(b.Emails) == 0
	}
	keys := map[string]bool{}
	for _, h := range append(append([]string{}, a.Phones...), a.Emails...) {
		keys[osx.HandleKey(h)] = true
	}
	for _, h := range append(append([]string{}, b.Phones...), b.Emails...) {
		if keys[osx.HandleKey(h)] {
			return true
		}
	}
	return false
}

func signature() string {
	s := ""
	for _, f := range files() {
		for _, p := range []string{f, f + "-wal"} {
			if st, err := os.Stat(p); err == nil {
				s += fmt.Sprintf("%s:%d:%d;", p, st.Size(), st.ModTime().UnixNano())
			}
		}
	}
	return s
}

func Open() *Book { b := &Book{}; b.load(); return b }

func (b *Book) load() {
	byKey, merged := map[string]*Contact{}, map[string][]*Contact{}
	var firstErr error
	read := 0
	for _, f := range files() {
		db, err := osx.OpenRO(f)
		if err != nil {
			if firstErr == nil && !os.IsNotExist(err) {
				firstErr = err
			}
			continue
		}
		read++
		recs := map[int64]*Contact{}
		rows, err := db.Query(`SELECT Z_PK, COALESCE(ZFIRSTNAME,''), COALESCE(ZLASTNAME,''), COALESCE(ZNICKNAME,''), COALESCE(ZORGANIZATION,''), COALESCE(ZUNIQUEID,'') FROM ZABCDRECORD`)
		if err == nil {
			for rows.Next() {
				var pk int64
				var first, last, nick, org, uid string
				rows.Scan(&pk, &first, &last, &nick, &org, &uid)
				name := strings.TrimSpace(first + " " + last)
				if name == "" {
					name = firstNonEmpty(nick, org)
				}
				if name == "" {
					continue
				}
				recs[pk] = &Contact{ID: strings.TrimSuffix(uid, ":ABPerson"), Name: name, Org: org, Sources: []string{sourceID(f)}}
			}
			rows.Close()
		}
		if rows, err := db.Query(`SELECT ZOWNER, COALESCE(ZFULLNUMBER,'') FROM ZABCDPHONENUMBER`); err == nil {
			for rows.Next() {
				var owner int64
				var n string
				rows.Scan(&owner, &n)
				if c := recs[owner]; c != nil && n != "" {
					c.Phones = append(c.Phones, osx.Phone(n))
				}
			}
			rows.Close()
		}
		if rows, err := db.Query(`SELECT ZOWNER, COALESCE(ZADDRESS,'') FROM ZABCDEMAILADDRESS`); err == nil {
			for rows.Next() {
				var owner int64
				var a string
				rows.Scan(&owner, &a)
				if c := recs[owner]; c != nil && a != "" {
					c.Emails = append(c.Emails, strings.ToLower(a))
				}
			}
			rows.Close()
		}
		db.Close()
		pks := make([]int64, 0, len(recs))
		for pk := range recs {
			pks = append(pks, pk)
		}
		sort.Slice(pks, func(i, j int) bool { return pks[i] < pks[j] })
		for _, pk := range pks { // the same person exists in several accounts: merge by name AND a shared handle
			c := recs[pk]
			c.Phones, c.Emails = uniq(c.Phones), uniq(c.Emails)
			k := strings.ToLower(c.Name)
			var into *Contact
			kept := merged[k][:0]
			for _, m := range merged[k] {
				switch {
				case !samePerson(m, c):
					kept = append(kept, m)
				case into == nil:
					into = m
					kept = append(kept, m)
					absorb(into, c)
				default: // c links two records that were apart until now
					absorb(into, m)
				}
			}
			if into == nil {
				kept = append(kept, c)
			}
			merged[k] = kept
		}
	}
	all := []*Contact{}
	for _, list := range merged {
		all = append(all, list...)
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Name != all[j].Name {
			return all[i].Name < all[j].Name
		}
		return all[i].ID < all[j].ID
	})
	for _, c := range all {
		for _, h := range append(append([]string{}, c.Phones...), c.Emails...) {
			if k := osx.HandleKey(h); byKey[k] == nil { // two people can share a handle (a home phone): the first by name wins
				byKey[k] = c
			}
		}
	}
	b.mu.Lock()
	b.byKey, b.all, b.sig, b.checked = byKey, all, signature(), time.Now()
	b.err = nil
	if read == 0 {
		b.err = firstNonNil(firstErr, fmt.Errorf("no address book found"))
	}
	b.mu.Unlock()
}

// Reload forces an immediate fresh read of the address book files (used after macOS permissions change).
func (b *Book) Reload() { b.load() }

// fresh reloads when the address book files changed, or immediately when a previous read failed.
func (b *Book) fresh() {
	b.mu.RLock()
	hadErr := b.err != nil
	stale := time.Since(b.checked) > 20*time.Second
	sig := b.sig
	b.mu.RUnlock()
	if hadErr {
		b.load()
		return
	}
	if !stale {
		return
	}
	if signature() != sig {
		b.load()
		return
	}
	b.mu.Lock()
	b.checked = time.Now()
	b.mu.Unlock()
}

// Lookup finds the contact for a phone number or email address. Sources says which address-book accounts hold it.
func (b *Book) Lookup(handle string) *Contact {
	if handle == "" {
		return nil
	}
	b.fresh()
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.byKey[osx.HandleKey(handle)]
}

func (b *Book) Name(handle string) string {
	if c := b.Lookup(handle); c != nil {
		return c.Name
	}
	return ""
}

// Search finds contacts by name, organization, phone number or email address. Match says why each one matched.
func (b *Book) Search(q string, limit int) []Contact {
	b.fresh()
	q = strings.ToLower(strings.TrimSpace(q))
	key := osx.HandleKey(q)
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := []Contact{}
	if q == "" {
		return out
	}
	in := func(hs []string) bool {
		for _, h := range hs {
			if strings.Contains(h, q) || (len(key) >= 4 && strings.Contains(osx.HandleKey(h), key)) {
				return true
			}
		}
		return false
	}
	for _, c := range b.all {
		match := ""
		switch {
		case strings.Contains(strings.ToLower(c.Name), q):
			match = "name"
		case in(c.Phones):
			match = "phone"
		case in(c.Emails):
			match = "email"
		case strings.Contains(strings.ToLower(c.Org), q):
			match = "organization"
		}
		if match != "" {
			cc := *c
			cc.Match = match
			out = append(out, cc)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

func (b *Book) Get(id string) *Contact {
	b.fresh()
	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, c := range b.all {
		if c.ID == id || strings.EqualFold(c.Name, id) {
			cc := *c
			return &cc
		}
	}
	return nil
}

func (b *Book) Count() int { b.mu.RLock(); defer b.mu.RUnlock(); return len(b.all) }
func (b *Book) Err() error { b.mu.RLock(); defer b.mu.RUnlock(); return b.err }

// absorb adds the handles and sources of c to m.
func absorb(m, c *Contact) {
	m.Phones, m.Emails, m.Sources = uniq(append(m.Phones, c.Phones...)), uniq(append(m.Emails, c.Emails...)), uniq(append(m.Sources, c.Sources...))
	if m.Org == "" {
		m.Org = c.Org
	}
}

func uniq(xs []string) []string {
	seen, out := map[string]bool{}, []string{}
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}
func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
func firstNonNil(a, b error) error {
	if a != nil {
		return a
	}
	return b
}
