// Package store is the sample store (docs/design.md, section 10). Each blob is kept once, by its sha256, under
// <state>/store/sha256/<aa>/<hash>. A project sees its samples as hardlinks in <state>/projects/<p>/samples, and its
// list with tags and notes is <state>/projects/<p>/samples.json. Only the gateway writes here; agents read.
package store

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Altirix/switchboard/internal/logtext"
)

// The default limits (docs/design.md, section 17, question 13).
const (
	DefaultMaxFile = 1 << 30
	DefaultQuota   = 50 << 30
)

// readOnly is the mode of a blob: sessions read samples, and nobody writes them.
const readOnly fs.FileMode = 0o444

// Errors that the portal maps to HTTP status codes.
var (
	ErrNotFound  = errors.New("no such sample")
	ErrExists    = errors.New("a sample with this name has other content")
	ErrTooLarge  = errors.New("the sample is larger than the limit for one file")
	ErrQuota     = errors.New("the sample does not fit in the project's quota")
	ErrName      = errors.New("a sample name is 1 to 200 characters, not only spaces, with no /, \\, control or format characters, and does not start with a dot")
	ErrBadTags   = errors.New("a tag is 1 to 40 characters of a-z, 0-9, - and _")
	ErrNotesSize = errors.New("notes are at most 4000 characters")
)

// Sample is one sample of a project.
type Sample struct {
	Name       string    `json:"name"`
	SHA256     string    `json:"sha256"`
	Size       int64     `json:"size"`
	Tags       []string  `json:"tags,omitempty"`
	Notes      string    `json:"notes,omitempty"`
	UploadedBy string    `json:"uploadedBy,omitempty"`
	Uploaded   time.Time `json:"uploaded"`
	// Path is the project's read-only view of the sample. It is not saved.
	Path string `json:"path,omitempty"`
}

// Store is the sample store under one state folder. One Store serves the whole gateway: use Open.
type Store struct {
	root    string
	MaxFile int64
	Quota   int64
	// Log gets a warning for each entry of samples.json that the store drops.
	Log *slog.Logger
	mu  sync.Mutex
	now func() time.Time
}

var (
	openMu sync.Mutex
	opened = map[string]*Store{}
)

// Open gives the store of a state folder. Every caller with the same folder gets the same Store, so its lock covers
// the portal and the capabilities.
func Open(stateDir string) *Store {
	openMu.Lock()
	defer openMu.Unlock()
	root := filepath.Clean(stateDir)
	if s, ok := opened[root]; ok {
		return s
	}
	s := &Store{root: root, MaxFile: DefaultMaxFile, Quota: DefaultQuota, Log: slog.New(slog.DiscardHandler), now: time.Now}
	opened[root] = s
	return s
}

// ValidName reports whether name may name a sample: one plain file name that is safe in a path and in a header.
// It refuses control characters (C0 and C1) and format characters, such as bidi and zero-width marks, which make a
// name show as another. It also refuses a name of only spaces, and a name that starts with "-", which a cache command
// could read as an option.
func ValidName(name string) bool {
	if strings.TrimSpace(name) == "" || len(name) > 200 || !utf8.ValidString(name) || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "-") {
		return false
	}
	return !strings.ContainsFunc(name, func(r rune) bool {
		return r == '/' || r == '\\' || unicode.IsControl(r) || unicode.Is(unicode.Cf, r)
	})
}

// validSum reports whether sum is a sha256 in lower-case hex, so that it is safe in a blob's path.
func validSum(sum string) bool {
	return len(sum) == sha256.Size*2 && !strings.ContainsFunc(sum, func(r rune) bool { return (r < '0' || r > '9') && (r < 'a' || r > 'f') })
}

func validTag(t string) bool {
	if t == "" || len(t) > 40 {
		return false
	}
	return !strings.ContainsFunc(t, func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '_'
	})
}

func (s *Store) blobPath(sum string) string {
	return filepath.Join(s.root, "store", "sha256", sum[:2], sum)
}

// Dir is the project's read-only folder of samples.
func (s *Store) Dir(project string) string {
	return filepath.Join(s.root, "projects", project, "samples")
}

func (s *Store) listPath(project string) string {
	return filepath.Join(s.root, "projects", project, "samples.json")
}

func (s *Store) load(project string) (map[string]Sample, error) {
	b, err := os.ReadFile(s.listPath(project))
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]Sample{}, nil
	}
	if err != nil {
		return nil, err
	}
	var list []Sample
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("%s: %w", s.listPath(project), err)
	}
	out := make(map[string]Sample, len(list))
	for _, x := range list {
		// Today a session's server runs as the gateway's user, so it can write this file (docs/design.md, section
		// 10.2). An entry with a bad name or sum could reach a path outside the project's folder, and one with a
		// negative size could lower the project's use under its quota.
		if !ValidName(x.Name) || !validSum(x.SHA256) || x.Size < 0 {
			s.Log.Warn("dropped a bad entry of samples.json", "project", logtext.Clean(project), "name", logtext.Clean(x.Name), "sha256", logtext.Clean(x.SHA256))
			continue
		}
		out[x.Name] = x
	}
	return out, nil
}

// byName gives the samples sorted by name.
func byName(m map[string]Sample) []Sample {
	return slices.SortedFunc(maps.Values(m), func(a, b Sample) int { return cmp.Compare(a.Name, b.Name) })
}

func (s *Store) save(project string, m map[string]Sample) error {
	list := byName(m)
	for i := range list {
		list[i].Path = ""
	}
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(s.listPath(project), append(b, '\n'))
}

func writeAtomic(path string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	_, err = f.Write(b)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// List gives the project's samples, sorted by name.
func (s *Store) List(project string) ([]Sample, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.load(project)
	if err != nil {
		return nil, err
	}
	out := byName(m)
	for i := range out {
		out[i].Path = filepath.Join(s.Dir(project), out[i].Name)
	}
	return out, nil
}

// Get gives one sample.
func (s *Store) Get(project, name string) (Sample, error) {
	list, err := s.List(project)
	if err != nil {
		return Sample{}, err
	}
	i := slices.IndexFunc(list, func(x Sample) bool { return x.Name == name })
	if i < 0 {
		return Sample{}, ErrNotFound
	}
	return list[i], nil
}

// Used gives the bytes that the project's samples take, each blob counted once.
func (s *Store) Used(project string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.load(project)
	if err != nil {
		return 0, err
	}
	return used(m), nil
}

func used(m map[string]Sample) int64 {
	seen := map[string]bool{}
	var n int64
	for _, x := range m {
		if !seen[x.SHA256] {
			seen[x.SHA256] = true
			n += x.Size
		}
	}
	return n
}

// Hashes gives the sha256 sums of the project's samples, for the gate (docs/design.md, section 13.4).
func (s *Store) Hashes(project string) ([]string, error) {
	list, err := s.List(project)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(list))
	for _, x := range list {
		out = append(out, x.SHA256)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// Put streams r into the store as the project's sample name. The data goes to a temporary file in the store while
// its sha256 is computed; nothing is held in memory. A second upload of the same content under the same name
// changes nothing. It gives the sample, and the names of the project's other samples with the same content.
func (s *Store) Put(project, name, by string, r io.Reader) (Sample, []string, error) {
	if !ValidName(name) {
		return Sample{}, nil, ErrName
	}
	tmp, sum, n, err := s.spool(r)
	if tmp != "" {
		defer func() { _ = os.Remove(tmp) }()
	}
	if err != nil {
		return Sample{}, nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.load(project)
	if err != nil {
		return Sample{}, nil, err
	}
	if old, ok := m[name]; ok {
		if old.SHA256 != sum {
			return Sample{}, nil, ErrExists
		}
		old.Path = filepath.Join(s.Dir(project), name)
		return old, nil, nil
	}
	var same []string
	for _, x := range m {
		if x.SHA256 == sum {
			same = append(same, x.Name)
		}
	}
	slices.Sort(same)
	if len(same) == 0 && used(m)+n > s.Quota {
		return Sample{}, nil, ErrQuota
	}
	link, err := s.link(project, name, tmp, sum)
	if err != nil {
		return Sample{}, nil, err
	}
	x := Sample{Name: name, SHA256: sum, Size: n, UploadedBy: by, Uploaded: s.now().UTC().Truncate(time.Second)}
	m[name] = x
	if err := s.save(project, m); err != nil {
		_ = os.Remove(link)
		return Sample{}, nil, err
	}
	x.Path = link
	return x, same, nil
}

// spool copies r to a temporary file in the store and hashes it. The caller removes the file.
func (s *Store) spool(r io.Reader) (path, sum string, n int64, err error) {
	tmpDir := filepath.Join(s.root, "store", "tmp")
	if err := os.MkdirAll(tmpDir, 0o750); err != nil {
		return "", "", 0, err
	}
	f, err := os.CreateTemp(tmpDir, "upload-*")
	if err != nil {
		return "", "", 0, err
	}
	h := sha256.New()
	n, err = io.Copy(io.MultiWriter(f, h), io.LimitReader(r, s.MaxFile+1))
	err = errors.Join(err, f.Sync(), f.Close())
	if err == nil && n > s.MaxFile {
		err = ErrTooLarge
	}
	return f.Name(), hex.EncodeToString(h.Sum(nil)), n, err
}

// link moves the spooled file to its blob, unless the blob is there, and links the project's view to it.
func (s *Store) link(project, name, tmp, sum string) (string, error) {
	blob := s.blobPath(sum)
	_, err := os.Stat(blob)
	if errors.Is(err, fs.ErrNotExist) {
		err = os.MkdirAll(filepath.Dir(blob), 0o750)
		if err == nil {
			err = os.Chmod(tmp, readOnly) //nolint:gosec // Sessions read samples through the hardlink.
		}
		if err == nil {
			err = os.Rename(tmp, blob)
		}
	}
	if err != nil {
		return "", err
	}
	link := filepath.Join(s.Dir(project), name)
	if err := os.MkdirAll(s.Dir(project), 0o755); err != nil { //nolint:gosec // Sessions read the samples.
		return "", err
	}
	_ = os.Remove(link)
	return link, os.Link(blob, link)
}

// Update sets the tags and notes of a sample. A nil value keeps what is there.
func (s *Store) Update(project, name string, tags []string, notes *string) (Sample, error) {
	if slices.ContainsFunc(tags, func(t string) bool { return !validTag(t) }) {
		return Sample{}, ErrBadTags
	}
	if notes != nil && utf8.RuneCountInString(*notes) > 4000 {
		return Sample{}, ErrNotesSize
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.load(project)
	if err != nil {
		return Sample{}, err
	}
	x, ok := m[name]
	if !ok {
		return Sample{}, ErrNotFound
	}
	if tags != nil {
		x.Tags = slices.Compact(slices.Sorted(slices.Values(tags)))
	}
	if notes != nil {
		x.Notes = *notes
	}
	m[name] = x
	if err := s.save(project, m); err != nil {
		return Sample{}, err
	}
	x.Path = filepath.Join(s.Dir(project), name)
	return x, nil
}

// Delete removes the project's link to a sample. When no project links the blob any more, the blob moves to
// <state>/trash, which the owner empties (docs/design.md, section 10.2).
func (s *Store) Delete(project, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.load(project)
	if err != nil {
		return err
	}
	x, ok := m[name]
	if !ok {
		return ErrNotFound
	}
	delete(m, name)
	if err := s.save(project, m); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(s.Dir(project), name)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return s.trashIfUnused(x.SHA256)
}

// RemoveProject removes every sample of a project that the owner removed, so that a new project with the same name
// starts empty. Each blob that no project links any more moves to the trash, as Delete does. A broken list goes
// too; its blobs stay in the store.
func (s *Store) RemoveProject(project string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, _ := s.load(project)
	if err := os.RemoveAll(s.Dir(project)); err != nil {
		return err
	}
	if err := os.Remove(s.listPath(project)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	for _, x := range m {
		if err := s.trashIfUnused(x.SHA256); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) trashIfUnused(sum string) error {
	blob := s.blobPath(sum)
	info, err := os.Stat(blob)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if links(info) > 1 {
		return nil
	}
	trash := filepath.Join(s.root, "trash")
	if err := os.MkdirAll(trash, 0o750); err != nil {
		return err
	}
	return os.Rename(blob, filepath.Join(trash, sum+"-"+s.now().UTC().Format("20060102T150405Z")))
}

// Verify hashes the project's view of a sample again and reports whether it still matches (docs/design.md,
// section 10.3).
func (s *Store) Verify(project, name string) (bool, error) {
	f, x, err := s.Open(project, name)
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return false, err
	}
	return hex.EncodeToString(h.Sum(nil)) == x.SHA256, nil
}

// Open opens the project's view of a sample for reading. It does not follow a link out of the project's folder.
func (s *Store) Open(project, name string) (*os.File, Sample, error) {
	x, err := s.Get(project, name)
	if err != nil {
		return nil, Sample{}, err
	}
	f, err := os.OpenInRoot(s.Dir(project), x.Name)
	return f, x, err
}
