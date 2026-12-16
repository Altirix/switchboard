package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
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
	} {
		if ValidName(name) != want {
			t.Errorf("ValidName(%q) = %v", name, !want)
		}
	}
	for tag, want := range map[string]bool{
		"firmware": true, "no-download": true, "a_1": true, strings.Repeat("a", 40): true,
		"": false, "Upper": false, "a b": false, strings.Repeat("a", 41): false,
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
	if _, _, err := s.Put("app", "big", "", strings.NewReader("12345")); !errors.Is(err, ErrTooLarge) {
		t.Errorf("too large: %v", err)
	}
	if _, _, err := s.Put("app", "four", "", strings.NewReader("1234")); err != nil {
		t.Errorf("exactly the limit: %v", err)
	}
	if _, _, err := s.Put("app", "two", "", strings.NewReader("ab")); err != nil {
		t.Errorf("exactly the quota: %v", err)
	}
	if _, _, err := s.Put("app", "one", "", strings.NewReader("c")); !errors.Is(err, ErrQuota) {
		t.Errorf("over the quota: %v", err)
	}
	// A copy of a sample takes no more space.
	if _, _, err := s.Put("app", "four-again", "", strings.NewReader("1234")); err != nil {
		t.Errorf("a copy: %v", err)
	}
	if _, _, err := s.Put("app", ".x", "", strings.NewReader("")); !errors.Is(err, ErrName) {
		t.Errorf("a bad name: %v", err)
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
	if _, err := s.List("app"); err == nil {
		t.Error("List")
	}
	if _, err := s.Used("app"); err == nil {
		t.Error("Used")
	}
	if _, err := s.Hashes("app"); err == nil {
		t.Error("Hashes")
	}
	if _, _, err := s.Put("app", "x", "", strings.NewReader("x")); err == nil {
		t.Error("Put")
	}
	if _, err := s.Update("app", "x", nil, nil); err == nil {
		t.Error("Update")
	}
	if err := s.Delete("app", "x"); err == nil {
		t.Error("Delete")
	}
	if _, err := s.Get("app", "x"); err == nil {
		t.Error("Get")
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

func TestTagEdges(t *testing.T) {
	t.Parallel()
	for tag, want := range map[string]bool{
		"a": true, "z": true, "0": true, "9": true, "-": true, "_": true, "a0-_z9": true,
		"`": false, "{": false, "/": false, ":": false, "A": false, " ": false, "": false,
		strings.Repeat("a", 40): true, strings.Repeat("a", 41): false,
	} {
		if got := validTag(tag); got != want {
			t.Errorf("validTag(%q) = %v, want %v", tag, got, want)
		}
	}
}
