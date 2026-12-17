// Package secret keeps passwords for data sources in the workspace file
// secrets.json, encrypted for the current user where the system can do that
// without cgo: DPAPI on Windows, a key in the login Keychain on macOS. On
// Linux and other systems the values are stored as they are, in a file only
// the owner may read.
//
// metis run and metis serve decrypt the values and give them to the engine
// as environment variables, which sources.sql reads with getenv(). A value
// never goes on a command line, into a log or into an error message.
package secret

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/monyskow/metis/internal/engine"
)

// FileName is the secrets file in the workspace root.
const FileName = "secrets.json"

// fileVersion is the version of the file format.
const fileVersion = 1

// MaxValue is the longest value accepted, in bytes. Windows allows no
// longer environment variable.
const MaxValue = 32767

// Schemes, as the file names them.
const (
	SchemeDPAPI    = "dpapi"              // Windows, current user
	SchemeKeychain = "keychain-aes256gcm" // macOS, key in the login Keychain
	SchemePlain    = "plain"              // anything else: base64, no encryption
)

// Scheme is the scheme this build stores new values with.
const Scheme = scheme

// Encrypted reports whether values are encrypted on this system.
const Encrypted = Scheme != SchemePlain

// Describe says in a few words how values are stored on this system.
func Describe() string {
	switch Scheme {
	case SchemeDPAPI:
		return "encrypted with DPAPI for the current Windows user"
	case SchemeKeychain:
		return "encrypted with a key in the login Keychain"
	}
	return "stored without encryption, file mode 0600"
}

// file is the JSON form of secrets.json.
type file struct {
	Version int               `json:"version"`
	Scheme  string            `json:"scheme"`
	Entries map[string]string `json:"entries"` // name -> base64 of the stored bytes
}

// Store is the content of a workspace's secrets file.
type Store struct {
	path    string
	scheme  string
	entries map[string][]byte
}

// Path returns the secrets file of the workspace in root.
func Path(root string) string { return filepath.Join(root, FileName) }

// Load reads the secrets file of the workspace in root. A missing file is
// an empty store.
func Load(root string) (*Store, error) {
	s := &Store{path: Path(root), scheme: Scheme, entries: map[string][]byte{}}
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var f file
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("%s: %w", FileName, err)
	}
	if f.Version != fileVersion {
		return nil, fmt.Errorf("%s: version %d, this metis reads version %d", FileName, f.Version, fileVersion)
	}
	if f.Scheme == "" {
		return nil, fmt.Errorf("%s: no scheme", FileName)
	}
	s.scheme = f.Scheme
	for name, v := range f.Entries {
		if err := ValidName(name); err != nil {
			return nil, fmt.Errorf("%s: %w", FileName, err)
		}
		raw, err := base64.StdEncoding.DecodeString(v)
		if err != nil {
			return nil, fmt.Errorf("%s: entry %s is not base64", FileName, name)
		}
		s.entries[name] = raw
	}
	return s, nil
}

// Scheme returns the scheme the stored values use. It differs from the
// package Scheme for a file written on another system.
func (s *Store) Scheme() string { return s.scheme }

// Foreign reports whether the file was written on another kind of system,
// so none of its values can be decrypted here.
func (s *Store) Foreign() bool { return s.scheme != Scheme }

// Names returns the stored names, sorted.
func (s *Store) Names() []string {
	names := make([]string, 0, len(s.entries))
	for n := range s.entries {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// Len returns how many values are stored.
func (s *Store) Len() int { return len(s.entries) }

// Has reports whether name is stored.
func (s *Store) Has(name string) bool {
	_, ok := s.entries[name]
	return ok
}

// Set encrypts value and stores it under name; Save writes the file. When
// the file came from another kind of system (Foreign), its values cannot
// be decrypted here and are dropped: dropped lists their names.
func (s *Store) Set(name, value string) (dropped []string, err error) {
	if err := ValidName(name); err != nil {
		return nil, err
	}
	if err := ValidValue(value); err != nil {
		return nil, err
	}
	c, err := newCipher(true)
	if err != nil {
		return nil, err
	}
	blob, err := c.seal(name, []byte(value))
	if err != nil {
		return nil, fmt.Errorf("encrypt %s: %w", name, err)
	}
	if s.Foreign() {
		for _, n := range s.Names() {
			if n != name {
				dropped = append(dropped, n)
			}
		}
		s.entries, s.scheme = map[string][]byte{}, Scheme
	}
	s.entries[name] = blob
	return dropped, nil
}

// Remove deletes name and reports whether it was stored.
func (s *Store) Remove(name string) bool {
	_, ok := s.entries[name]
	delete(s.entries, name)
	return ok
}

// Save writes the file atomically (a temporary file renamed over it), with
// mode 0600.
func (s *Store) Save() error {
	f := file{Version: fileVersion, Scheme: s.scheme, Entries: map[string]string{}}
	for n, b := range s.entries {
		f.Entries[n] = base64.StdEncoding.EncodeToString(b)
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	// Named secrets.json.*.tmp, so the .gitignore line of metis init
	// (secrets.json*) covers one a killed metis leaves behind.
	tmp, err := os.CreateTemp(filepath.Dir(s.path), FileName+".*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if err := tmp.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), s.path)
}

// Problem is a value that cannot be used. It names the secret and the
// reason, never the value.
type Problem struct {
	Name   string
	Reason string
	// Store is set when the system store failed (for example a locked
	// Keychain), not the value: setting it again would not help.
	Store bool
}

func (p Problem) Error() string {
	return "secret " + p.Name + " cannot be decrypted: " + p.Reason
}

// foreignReason, wrongKeyReason and damagedReason are what a user is told
// about a value that cannot be decrypted.
const (
	damagedReason  = "the stored entry is damaged; run `metis secret set %s` again"
	wrongKeyReason = "it was set by another user or on another machine; run `metis secret set %s`"
	foreignReason  = "the file was written on another system (scheme %s); run `metis secret set %s`"
)

// Decrypt returns the stored values by name. skip, when not nil, leaves
// out the names it returns true for (for example names the environment
// already sets), so nothing is asked of the system for them. A value that
// cannot be decrypted is a Problem instead.
func (s *Store) Decrypt(skip func(name string) bool) (map[string]string, []Problem) {
	var names []string
	for _, n := range s.Names() {
		if skip == nil || !skip(n) {
			names = append(names, n)
		}
	}
	vals := map[string]string{}
	if len(names) == 0 {
		return vals, nil
	}
	var probs []Problem
	if s.Foreign() {
		for _, n := range names {
			probs = append(probs, Problem{Name: n, Reason: fmt.Sprintf(foreignReason, s.scheme, n)})
		}
		return vals, probs
	}
	c, err := newCipher(false)
	if err != nil {
		for _, n := range names {
			p := Problem{Name: n, Reason: fmt.Sprintf(wrongKeyReason, n)}
			if !errors.Is(err, errNoKey) {
				p.Reason, p.Store = err.Error(), true
			}
			probs = append(probs, p)
		}
		return vals, probs
	}
	for _, n := range names {
		v, err := c.open(n, s.entries[n])
		switch {
		case err != nil && !errors.Is(err, errDamaged):
			// Encrypted for another key, or damaged in a way the cipher
			// cannot tell from that (AES-GCM on macOS cannot; DPAPI can).
			probs = append(probs, Problem{Name: n, Reason: fmt.Sprintf(wrongKeyReason, n)})
		case err != nil || ValidValue(string(v)) != nil:
			probs = append(probs, Problem{Name: n, Reason: fmt.Sprintf(damagedReason, n)})
		default:
			vals[n] = string(v)
		}
	}
	return vals, probs
}

// errDamaged is what a cipher returns for an entry that cannot be a value
// it sealed (too short, for example).
var errDamaged = errors.New("damaged entry")

var nameRE = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)

// ValidName checks a secret's name: an environment variable name in upper
// case that neither the engine nor metis reads itself.
func ValidName(name string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("bad secret name %q: use A-Z, 0-9 and _, not starting with a digit", name)
	}
	if strings.HasPrefix(name, "METIS_") || name == engine.HomeEnv {
		return fmt.Errorf("bad secret name %q: METIS_* names are for metis itself", name)
	}
	if slices.ContainsFunc(engine.EngineEnv, func(v string) bool { return strings.EqualFold(v, name) }) {
		return fmt.Errorf("bad secret name %q: metis takes this variable away from the engine", name)
	}
	return nil
}

// ValidValue checks a value: not empty, not longer than MaxValue, no NUL
// byte (an environment variable cannot hold one).
func ValidValue(v string) error {
	switch {
	case v == "":
		return errors.New("empty value")
	case len(v) > MaxValue:
		return fmt.Errorf("value longer than %d bytes", MaxValue)
	case strings.IndexByte(v, 0) >= 0:
		return errors.New("value holds a NUL byte")
	}
	return nil
}

// InEnv reports whether env (KEY=value entries) sets name to a value that
// is not empty. An empty variable (`export ERP_PASS=`) counts as unset, so
// the stored value is used: an empty password is never what is meant.
// Names are compared without case on Windows, as Windows does.
func InEnv(env []string, name string) bool {
	return lookup(env, name) != ""
}

// lookup returns the value of name in env, the last one when it is there
// more than once (as exec uses it).
func lookup(env []string, name string) string {
	val := ""
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if k == name || runtime.GOOS == "windows" && strings.EqualFold(k, name) {
			val = v
		}
	}
	return val
}

// Environ returns the NAME=value entries to add to base for vals: only the
// names base does not set already (see InEnv), as a variable in the
// environment wins over the stored value. An entry for a name base sets
// empty comes after it and wins in exec. They come sorted by name.
func Environ(base []string, vals map[string]string) []string {
	var out []string
	for n, v := range vals {
		if !InEnv(base, n) {
			out = append(out, n+"="+v)
		}
	}
	slices.Sort(out)
	return out
}

// sealer seals and opens values for one name. The name is bound into the
// result, so a stored value cannot be moved to another name.
type sealer interface {
	seal(name string, value []byte) ([]byte, error)
	open(name string, blob []byte) ([]byte, error)
}

// errNoKey means this user has no key to decrypt with (macOS: no key in
// the Keychain yet).
var errNoKey = errors.New("no key")
