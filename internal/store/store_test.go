package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	s := Open(t.TempDir())
	s.now = func() time.Time { return time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC) }
	return s
}

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func TestOpenIsShared(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a, b := Open(dir), Open(dir+"/")
	if a != b || a.MaxFile != DefaultMaxFile || a.Quota != DefaultQuota {
		t.Errorf("Open: %p %p, %d %d", a, b, a.MaxFile, a.Quota)
	}
	if DefaultMaxFile != 1<<30 || DefaultQuota != 50<<30 {
		t.Error("the defaults are 1 GiB and 50 GiB")
	}
}

func TestValidName(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]bool{
		"fw.bin": true, "a b (1).bin": true, "ünïcode": true, strings.Repeat("a", 200): true,
		"": false, ".hidden": false, "..": false, "a/b": false, "a\\b": false, "a\nb": false, "a\x7fb": false,
		strings.Repeat("a", 201): false, "\xff": false,
		"x y": true, "invoice\u202efdp.exe": false, "a\u0085b": false, "a\u200bb": false, "a\ufeffb": false,
		"-rf": false, "--help.bin": false, "a-b": true, " ": false, " \t ": false, "\u00a0\u3000": false,
	} {
		if ValidName(name) != want {
			t.Errorf("ValidName(%q) = %v", name, !want)
		}
	}
	for tag, want := range map[string]bool{
		"firmware": true, "no-download": true, "a_1": true, strings.Repeat("a", 40): true,
		"": false, "Upper": false, "a b": false, strings.Repeat("a", 41): false,
		"a": true, "z": true, "0": true, "9": true, "-": true, "_": true, "a0-_z9": true,
		"`": false, "{": false, "/": false, ":": false, "A": false, " ": false,
	} {
		if validTag(tag) != want {
			t.Errorf("validTag(%q) = %v", tag, !want)
		}
	}
}

func TestPutListAndDelete(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	x, same, err := s.Put("app", "fw.bin", "owner", strings.NewReader("firmware"))
	if err != nil || len(same) != 0 {
		t.Fatalf("Put = %+v, %v, %v", x, same, err)
	}
	if x.SHA256 != sum("firmware") || x.Size != 8 || x.UploadedBy != "owner" || !x.Uploaded.Equal(s.now()) {
		t.Errorf("sample = %+v", x)
	}
	b, err := os.ReadFile(x.Path)
	if err != nil || string(b) != "firmware" {
		t.Errorf("the view = %q, %v", b, err)
	}
	info, err := os.Stat(x.Path)
	if err != nil || info.Mode().Perm() != 0o444 || links(info) != 2 {
		t.Errorf("the view is a read-only hardlink: %v, %v", info.Mode(), err)
	}
	// The same content again under the same name changes nothing.
	again, _, err := s.Put("app", "fw.bin", "other", strings.NewReader("firmware"))
	if err != nil || again.UploadedBy != "owner" || again.Path != x.Path {
		t.Errorf("a second upload = %+v, %v", again, err)
	}
	// Other content under the same name is refused.
	if _, _, err := s.Put("app", "fw.bin", "owner", strings.NewReader("other")); !errors.Is(err, ErrExists) {
		t.Errorf("other content: %v", err)
	}
	// The same content under another name is one blob.
	copyOf, same, err := s.Put("app", "copy.bin", "owner", strings.NewReader("firmware"))
	if err != nil || len(same) != 1 || same[0] != "fw.bin" {
		t.Errorf("a copy = %+v, %v, %v", copyOf, same, err)
	}
	// Another project gets the same blob.
	if _, _, err := s.Put("lib", "fw.bin", "owner", strings.NewReader("firmware")); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(s.blobPath(x.SHA256)); links(info) != 4 {
		t.Errorf("links = %d", links(info))
	}
	checkTwoSamples(t, s, x.SHA256)
	deleteAll(t, s, x.SHA256)
}

func checkTwoSamples(t *testing.T, s *Store, sha string) {
	t.Helper()
	list, err := s.List("app")
	if err != nil || len(list) != 2 || list[0].Name != "copy.bin" || list[1].Name != "fw.bin" {
		t.Errorf("List = %+v, %v", list, err)
	}
	if n, err := s.Used("app"); err != nil || n != 8 {
		t.Errorf("Used = %d, %v", n, err)
	}
	if h, err := s.Hashes("app"); err != nil || len(h) != 1 || h[0] != sha {
		t.Errorf("Hashes = %v, %v", h, err)
	}
	if ok, err := s.Verify("app", "fw.bin"); !ok || err != nil {
		t.Errorf("Verify = %v, %v", ok, err)
	}
	f, got, err := s.Open("app", "fw.bin")
	if err != nil || got.Name != "fw.bin" {
		t.Fatalf("Open = %+v, %v", got, err)
	}
	if b, _ := io.ReadAll(f); string(b) != "firmware" {
		t.Errorf("read %q", b)
	}
	_ = f.Close()
}

func deleteAll(t *testing.T, s *Store, sha string) {
	t.Helper()
	for _, name := range []string{"fw.bin", "copy.bin"} {
		if err := s.Delete("app", name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(s.blobPath(sha)); err != nil {
		t.Error("another project still uses the blob")
	}
	if err := s.Delete("lib", "fw.bin"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s.blobPath(sha)); err == nil {
		t.Error("an unused blob goes to the trash")
	}
	trash, _ := os.ReadDir(filepath.Join(s.root, "trash"))
	if len(trash) != 1 || trash[0].Name() != sha+"-20261215T100000Z" {
		t.Errorf("trash = %v", trash)
	}
	if err := s.Delete("app", "fw.bin"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a second delete: %v", err)
	}
	if _, err := s.Get("app", "fw.bin"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get: %v", err)
	}
	if _, err := s.Verify("app", "fw.bin"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Verify: %v", err)
	}
	if _, _, err := s.Open("app", "fw.bin"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Open: %v", err)
	}
	if list, err := s.List("none"); err != nil || len(list) != 0 {
		t.Errorf("an empty project: %v, %v", list, err)
	}
}

func TestLimits(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	s.MaxFile, s.Quota = 4, 6
	for _, c := range []struct {
		name, content string
		want          error
	}{
		{"big", "12345", ErrTooLarge},
		{"four", "1234", nil}, // Exactly the limit.
		{"two", "ab", nil},    // Exactly the quota.
		{"one", "c", ErrQuota},
		{"four-again", "1234", nil}, // A copy of a sample takes no more space.
		{".x", "", ErrName},
	} {
		if _, _, err := s.Put("app", c.name, "", strings.NewReader(c.content)); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
	tmp, _ := os.ReadDir(filepath.Join(s.root, "store", "tmp"))
	if len(tmp) != 0 {
		t.Errorf("temporary files are left: %v", tmp)
	}
}

func TestUpdate(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	if _, _, err := s.Put("app", "fw.bin", "", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	notes := "from the vendor"
	x, err := s.Update("app", "fw.bin", []string{"firmware", "dump", "firmware"}, &notes)
	if err != nil || strings.Join(x.Tags, ",") != "dump,firmware" || x.Notes != notes || x.Path == "" {
		t.Errorf("Update = %+v, %v", x, err)
	}
	x, err = s.Update("app", "fw.bin", nil, nil)
	if err != nil || len(x.Tags) != 2 || x.Notes != notes {
		t.Errorf("a nil update keeps the values: %+v, %v", x, err)
	}
	x, err = s.Update("app", "fw.bin", []string{}, nil)
	if err != nil || len(x.Tags) != 0 {
		t.Errorf("no tags: %+v, %v", x, err)
	}
	if _, err := s.Update("app", "fw.bin", []string{"Bad Tag"}, nil); !errors.Is(err, ErrBadTags) {
		t.Errorf("a bad tag: %v", err)
	}
	long := strings.Repeat("é", 4001)
	if _, err := s.Update("app", "fw.bin", nil, &long); !errors.Is(err, ErrNotesSize) {
		t.Errorf("long notes: %v", err)
	}
	long = long[2:]
	if _, err := s.Update("app", "fw.bin", nil, &long); err != nil {
		t.Errorf("4000 characters of notes: %v", err)
	}
	if _, err := s.Update("app", "missing", nil, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("a missing sample: %v", err)
	}
}

func TestVerifyFindsAChangedFile(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	x, _, err := s.Put("app", "fw.bin", "", strings.NewReader("good"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(x.Path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(x.Path, []byte("evil"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.Verify("app", "fw.bin"); ok || err != nil {
		t.Errorf("Verify = %v, %v", ok, err)
	}
	if err := os.Remove(x.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Verify("app", "fw.bin"); err == nil {
		t.Error("a missing file must fail")
	}
}

func TestABrokenList(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	if err := os.MkdirAll(filepath.Dir(s.listPath("app")), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.listPath("app"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, call := range map[string]func() error{
		"List":   func() error { _, err := s.List("app"); return err },
		"Used":   func() error { _, err := s.Used("app"); return err },
		"Hashes": func() error { _, err := s.Hashes("app"); return err },
		"Put":    func() error { _, _, err := s.Put("app", "x", "", strings.NewReader("x")); return err },
		"Update": func() error { _, err := s.Update("app", "x", nil, nil); return err },
		"Delete": func() error { return s.Delete("app", "x") },
		"Get":    func() error { _, err := s.Get("app", "x"); return err },
	} {
		if call() == nil {
			t.Error(name + " must fail on a broken list")
		}
	}
}

// A session's server runs as the gateway's user today, so it can rewrite samples.json and the links. The store
// drops entries that could reach a path outside the project's folder, and does not follow a link out of it.
func TestAListFromASessionStaysInItsFolder(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	var log strings.Builder
	s.Log = slog.New(slog.NewTextHandler(&log, nil))
	x, _, err := s.Put("app", "fw.bin", "", strings.NewReader("good"))
	if err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(s.root, "db-secret")
	if err := os.WriteFile(secret, []byte("gateway secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	list := `[{"name":"fw.bin","sha256":"` + x.SHA256 + `","size":4},
		{"name":"../../../db-secret","sha256":"` + x.SHA256 + `","size":1},
		{"name":"bad.bin","sha256":"../../../db-secret","size":1},
		{"name":"short.bin","sha256":"00","size":1}]`
	if err := os.WriteFile(s.listPath("app"), []byte(list), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := s.List("app"); err != nil || len(got) != 1 || got[0].Name != "fw.bin" {
		t.Errorf("List = %+v, %v", got, err)
	}
	if strings.Count(log.String(), "dropped a bad entry") != 3 {
		t.Errorf("log = %s", log.String())
	}
	if _, _, err := s.Open("app", "../../../db-secret"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Open of a bad name = %v", err)
	}
	if err := s.Delete("app", "short.bin"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Delete of a bad sum = %v", err)
	}
	if _, err := os.Stat(secret); err != nil {
		t.Errorf("the secret must stay: %v", err)
	}
	if err := os.Remove(x.Path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, x.Path); err != nil {
		t.Fatal(err)
	}
	if f, _, err := s.Open("app", "fw.bin"); err == nil {
		_ = f.Close()
		t.Error("Open must not follow a link out of the project's folder")
	}
}

// An entry of samples.json from a session with a negative size is dropped: it would lower the project's use, so an
// upload could pass the quota.
func TestAListEntryWithANegativeSizeDoesNotLowerTheUse(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	s.Quota = 10
	x, _, err := s.Put("app", "a.bin", "", strings.NewReader("12345"))
	if err != nil {
		t.Fatal(err)
	}
	list := `[{"name":"a.bin","sha256":"` + x.SHA256 + `","size":5},
		{"name":"neg.bin","sha256":"` + strings.Repeat("0", 64) + `","size":-1000}]`
	if err := os.WriteFile(s.listPath("app"), []byte(list), 0o600); err != nil {
		t.Fatal(err)
	}

	_, _, err = s.Put("app", "b.bin", "", strings.NewReader("12345678"))

	if !errors.Is(err, ErrQuota) {
		t.Errorf("Put over the quota = %v, want ErrQuota", err)
	}
}

func TestRemoveProject(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	// Two blobs that only app links, so that the test sees each one go, whatever the order of the list.
	for _, put := range [][3]string{
		{"app", "fw.bin", "shared"},
		{"app", "copy.bin", "shared"},
		{"lib", "fw.bin", "shared"},
		{"app", "own.bin", "only app"},
		{"app", "own2.bin", "only app too"},
	} {
		if _, _, err := s.Put(put[0], put[1], "", strings.NewReader(put[2])); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RemoveProject("app"); err != nil {
		t.Fatal(err)
	}
	if list, err := s.List("app"); err != nil || len(list) != 0 {
		t.Errorf("app after remove = %+v, %v", list, err)
	}
	if _, err := os.Stat(s.Dir("app")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the samples folder must go: %v", err)
	}
	if ok, err := s.Verify("lib", "fw.bin"); !ok || err != nil {
		t.Errorf("lib keeps its sample: %v, %v", ok, err)
	}
	for _, content := range []string{"only app", "only app too"} {
		if _, err := os.Stat(s.blobPath(sum(content))); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the unused blob of %q goes to the trash", content)
		}
	}
	if err := s.RemoveProject("none"); err != nil {
		t.Errorf("a project without samples: %v", err)
	}
	if err := os.WriteFile(s.listPath("lib"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveProject("lib"); err != nil {
		t.Errorf("a broken list: %v", err)
	}
	if _, err := os.Stat(s.listPath("lib")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a broken list must go: %v", err)
	}
}

type failReader struct{}

func (failReader) Read([]byte) (int, error) { return 0, errors.New("the client went away") }

func TestAFailedUploadLeavesNothing(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	if _, _, err := s.Put("app", "x", "", failReader{}); err == nil {
		t.Error("a failed read must fail")
	}
	if list, _ := s.List("app"); len(list) != 0 {
		t.Errorf("list = %v", list)
	}
	tmp, _ := os.ReadDir(filepath.Join(s.root, "store", "tmp"))
	if len(tmp) != 0 {
		t.Errorf("temporary files are left: %v", tmp)
	}
}

func TestConcurrentPuts(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			name := []string{"a", "b"}[i%2]
			if _, _, err := s.Put("app", name, "", strings.NewReader("same")); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if list, _ := s.List("app"); len(list) != 2 {
		t.Errorf("list = %v", list)
	}
}

// A sha256 in a list is 64 lower-case hex digits. Any other value could reach a path outside the blobs.
func TestValidSum(t *testing.T) {
	t.Parallel()
	hex := strings.Repeat("0123456789abcdef", 4)
	for sum, want := range map[string]bool{
		hex:                     true,
		hex[:63]:                false,
		hex + "0":               false,
		strings.Repeat("g", 64): false,
		strings.Repeat("A", 64): false,
		strings.Repeat("/", 64): false,
		strings.Repeat(":", 64): false,
		hex[:63] + "G":          false,
	} {
		if got := validSum(sum); got != want {
			t.Errorf("validSum(%q) = %v, want %v", sum, got, want)
		}
	}
}

// A sample whose file is gone from the project's folder cannot be verified.
func TestVerifyFailsWhenTheFileIsGone(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	x, _, err := s.Put("app", "fw.bin", "", strings.NewReader("good"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(x.Path); err != nil {
		t.Fatal(err)
	}

	ok, err := s.Verify("app", "fw.bin")

	if ok || !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Verify = %v, %v", ok, err)
	}
}

// A project whose blob is already gone from the store is removed, and nothing goes to the trash.
func TestRemoveProjectWithAMissingBlob(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	x, _, err := s.Put("app", "fw.bin", "", strings.NewReader("good"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{x.Path, s.blobPath(x.SHA256)} {
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}

	err = s.RemoveProject("app")

	if _, statErr := os.Stat(filepath.Join(s.root, "trash")); err != nil || !os.IsNotExist(statErr) {
		t.Errorf("RemoveProject = %v, trash: %v", err, statErr)
	}
}
