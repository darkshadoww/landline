package agents

// Some agent programs have no command that changes their MCP list: they read a JSON file (Antigravity reads
// ~/.gemini/config/mcp_config.json). For those, Landline edits the file itself, with these rules:
// every other key and entry stays byte for byte and in its place; the file as it was before Landline's first
// change is saved once next to it; the new file replaces the old one in a single rename; a file that is not
// valid JSON is never touched.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// EntryName is the key of Landline's entry under mcpServers.
const EntryName = "landline"

// BackupSuffix is added to the config file's name for the copy made before Landline's first change.
const BackupSuffix = ".before-landline"

// object is a JSON object that keeps the order of its keys and the exact bytes of its values.
type object struct {
	keys []string
	vals map[string]json.RawMessage
}

func parseObject(b []byte) (*object, error) {
	o := &object{vals: map[string]json.RawMessage{}}
	if len(bytes.TrimSpace(b)) == 0 {
		return o, nil
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, fmt.Errorf("not a JSON object")
	}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		k, ok := t.(string)
		if !ok {
			return nil, fmt.Errorf("not a JSON object")
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		if _, seen := o.vals[k]; !seen {
			o.keys = append(o.keys, k)
		}
		o.vals[k] = v
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF { // anything after the closing brace
		return nil, fmt.Errorf("text after the JSON object")
	}
	return o, nil
}

func (o *object) set(k string, v json.RawMessage) {
	if _, seen := o.vals[k]; !seen {
		o.keys = append(o.keys, k)
	}
	o.vals[k] = v
}

func (o *object) del(k string) {
	if _, seen := o.vals[k]; !seen {
		return
	}
	delete(o.vals, k)
	for i, x := range o.keys {
		if x == k {
			o.keys = append(o.keys[:i], o.keys[i+1:]...)
			break
		}
	}
}

func (o *object) raw() json.RawMessage {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range o.keys {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		b.Write(kb)
		b.WriteByte(':')
		b.Write(o.vals[k])
	}
	b.WriteByte('}')
	return b.Bytes()
}

type mcpFile struct {
	path     string // the real file (a link is followed, so the link itself stays)
	original []byte
	exists   bool
	mode     os.FileMode
	top      *object
	servers  *object
}

func readMCPFile(path string) (*mcpFile, error) {
	f := &mcpFile{path: path, mode: 0o600}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		f.path = real
	}
	b, err := os.ReadFile(f.path)
	switch {
	case os.IsNotExist(err):
		b = nil
	case err != nil:
		return nil, fmt.Errorf("cannot read %s: %v", path, err)
	default:
		f.exists, f.original = true, b
		if st, err := os.Stat(f.path); err == nil {
			f.mode = st.Mode().Perm()
		}
	}
	refuse := fmt.Errorf("%s is not valid JSON; Landline did not change it. Fix or move the file, then run the command again", path)
	if f.top, err = parseObject(b); err != nil {
		return nil, refuse
	}
	f.servers = &object{vals: map[string]json.RawMessage{}}
	if v, ok := f.top.vals["mcpServers"]; ok && string(bytes.TrimSpace(v)) != "null" {
		if f.servers, err = parseObject(v); err != nil {
			return nil, fmt.Errorf("%s has an mcpServers value that is not an object; Landline did not change it. Fix the file, then run the command again", path)
		}
	}
	return f, nil
}

// write saves the earlier file once, then replaces the config through a temp file and a rename.
func (f *mcpFile) write() error {
	f.top.set("mcpServers", f.servers.raw())
	var out bytes.Buffer
	if err := json.Indent(&out, f.top.raw(), "", "  "); err != nil {
		return err
	}
	out.WriteByte('\n')
	dir := filepath.Dir(f.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if f.exists {
		if _, err := os.Lstat(f.path + BackupSuffix); os.IsNotExist(err) {
			if err := os.WriteFile(f.path+BackupSuffix, f.original, 0o600); err != nil {
				return fmt.Errorf("cannot save the earlier file: %v", err)
			}
		}
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(f.path)+".landline-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no effect after a successful rename
	if _, err = tmp.Write(out.Bytes()); err == nil {
		err = tmp.Chmod(f.mode)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), f.path)
}

func sameJSON(a, b []byte) bool {
	var ca, cb bytes.Buffer
	if json.Compact(&ca, a) != nil || json.Compact(&cb, b) != nil {
		return false
	}
	return bytes.Equal(ca.Bytes(), cb.Bytes())
}

// SetMCPEntry adds or replaces Landline's entry in an mcpServers JSON file. It reports whether the file changed.
func SetMCPEntry(path, command string, args []string) (changed bool, err error) {
	f, err := readMCPFile(path)
	if err != nil {
		return false, err
	}
	entry, _ := json.Marshal(struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
	}{command, args})
	if cur, ok := f.servers.vals[EntryName]; ok && sameJSON(cur, entry) {
		return false, nil
	}
	f.servers.set(EntryName, entry)
	return true, f.write()
}

// RemoveMCPEntry deletes Landline's entry and nothing else. A file without the entry is left as it is.
func RemoveMCPEntry(path string) (changed bool, err error) {
	f, err := readMCPFile(path)
	if err != nil {
		return false, err
	}
	if _, ok := f.servers.vals[EntryName]; !ok {
		return false, nil
	}
	f.servers.del(EntryName)
	return true, f.write()
}

// HasMCPEntry reads the file again and reports whether it lists Landline. This is the check after a change.
func HasMCPEntry(path string) bool {
	f, err := readMCPFile(path)
	if err != nil {
		return false
	}
	_, ok := f.servers.vals[EntryName]
	return ok
}
