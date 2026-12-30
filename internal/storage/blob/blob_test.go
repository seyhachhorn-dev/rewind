package blob

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s, dir
}

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestPutAndRead(t *testing.T) {
	s, dir := newStore(t)

	ref, err := s.Put(strings.NewReader("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if ref.Hash != hashOf("hello") || ref.Size != 5 || !ref.New {
		t.Errorf("ref = %+v", ref)
	}
	data, err := s.ReadAll(ref.Hash)
	if err != nil || string(data) != "hello" {
		t.Errorf("ReadAll = %q, %v", data, err)
	}

	p := filepath.Join(dir, "blobs", ref.Hash[:2], ref.Hash)
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o400 {
		t.Errorf("blob perm = %#o, want 0400", fi.Mode().Perm())
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "temporary")); len(entries) != 0 {
		t.Errorf("temporary dir not cleaned: %v", entries)
	}
}

func TestPutDeduplicates(t *testing.T) {
	s, _ := newStore(t)
	first, err := s.Put(strings.NewReader("same"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Put(strings.NewReader("same"))
	if err != nil {
		t.Fatal(err)
	}
	if !first.New || second.New || first.Hash != second.Hash {
		t.Errorf("first=%+v second=%+v", first, second)
	}
}

func TestPutEmpty(t *testing.T) {
	s, _ := newStore(t)
	ref, err := s.Put(strings.NewReader(""))
	if err != nil {
		t.Fatal(err)
	}
	if ref.Hash != hashOf("") || ref.Size != 0 {
		t.Errorf("ref = %+v", ref)
	}
}

func TestHas(t *testing.T) {
	s, _ := newStore(t)
	ref, _ := s.Put(strings.NewReader("x"))
	if ok, err := s.Has(ref.Hash); !ok || err != nil {
		t.Errorf("Has(existing) = %v, %v", ok, err)
	}
	if ok, err := s.Has(hashOf("missing")); ok || err != nil {
		t.Errorf("Has(missing) = %v, %v", ok, err)
	}
}

func TestInvalidHashesAreRejected(t *testing.T) {
	s, _ := newStore(t)
	for _, h := range []string{"", "abc", "../../../../etc/passwd", strings.Repeat("A", 64), strings.Repeat("g", 64)} {
		if _, err := s.Has(h); err == nil {
			t.Errorf("Has(%q) accepted invalid hash", h)
		}
		if _, err := s.Open(h); err == nil {
			t.Errorf("Open(%q) accepted invalid hash", h)
		}
	}
}

func TestOpenMissing(t *testing.T) {
	s, _ := newStore(t)
	if _, err := s.Open(hashOf("nope")); !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound", err)
	}
	if err := s.Verify(hashOf("nope")); !errors.Is(err, ErrNotFound) {
		t.Errorf("Verify err = %v, want ErrNotFound", err)
	}
}

func TestVerifyDetectsCorruption(t *testing.T) {
	s, dir := newStore(t)
	ref, _ := s.Put(strings.NewReader("original"))
	if err := s.Verify(ref.Hash); err != nil {
		t.Fatalf("Verify(good) = %v", err)
	}

	p := filepath.Join(dir, "blobs", ref.Hash[:2], ref.Hash)
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("tampered"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Verify(ref.Hash); !errors.Is(err, ErrCorrupt) {
		t.Errorf("Verify(tampered) = %v, want ErrCorrupt", err)
	}
	if _, err := s.ReadAll(ref.Hash); !errors.Is(err, ErrCorrupt) {
		t.Errorf("ReadAll(tampered) = %v, want ErrCorrupt", err)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("disk on fire") }

func TestPutReaderErrorLeavesNoBlob(t *testing.T) {
	s, dir := newStore(t)
	if _, err := s.Put(io.MultiReader(strings.NewReader("partial"), failingReader{})); err == nil {
		t.Fatal("expected error")
	}
	shards, _ := os.ReadDir(filepath.Join(dir, "blobs"))
	tmp, _ := os.ReadDir(filepath.Join(dir, "temporary"))
	if len(shards) != 0 || len(tmp) != 0 {
		t.Errorf("leftovers: blobs=%v temporary=%v", shards, tmp)
	}
}
