package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// store keeps one copy of every distinct file. Saves contain hard links to
// it, so a file that did not change between saves takes no extra space.
//
//	objects/<aa>/<sha256>  file contents
//	urls/<aa>/<sha256>     what a page file's address returned last time
//	media/<aa>/<sha256>    which file a gallery-dl item ID belongs to
//	lossless/<aa>/<sha256> which file a downloaded one was converted to
type store struct{ dir string }

func hashString(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func (s *store) object(sha string) string {
	return filepath.Join(s.dir, "objects", sha[:2], sha)
}

// place moves tmp to dest, or links dest to an identical stored file.
func (s *store) place(tmp, sha, dest string) (reused bool, err error) {
	if s.link(sha, dest, fileSize(tmp)) {
		return true, os.Remove(tmp)
	}
	if err := os.Rename(tmp, dest); err != nil {
		return false, err
	}
	s.add(dest, sha)
	return false, nil
}

// link creates dest from a stored file. A size of -1 accepts any size.
func (s *store) link(sha, dest string, size int64) bool {
	if len(sha) != 64 {
		return false
	}
	obj := s.object(sha)
	have := fileSize(obj)
	if have < 0 || (size >= 0 && have != size) {
		return false
	}
	return os.Link(obj, dest) == nil
}

// add makes an existing file available for reuse. File systems without hard
// links simply keep separate copies.
func (s *store) add(path, sha string) {
	obj := s.object(sha)
	if os.MkdirAll(filepath.Dir(obj), 0o755) != nil {
		return
	}
	if os.Link(path, obj) == nil && runtime.GOOS != "windows" {
		// the same data is shared by several saves
		os.Chmod(obj, 0o444)
	}
}

// ingest hashes a finished file and deduplicates it in place.
func (s *store) ingest(path string) (sha string, size int64, reused bool, err error) {
	sha, size, err = hashFile(path)
	if err != nil {
		return
	}
	obj, err1 := os.Stat(s.object(sha))
	if err1 != nil || obj.Size() != size {
		s.add(path, sha)
		return
	}
	if own, err := os.Stat(path); err == nil && os.SameFile(obj, own) {
		return sha, size, true, nil
	}
	tmp := path + ".gdla-tmp"
	if os.Link(s.object(sha), tmp) == nil {
		if os.Rename(tmp, path) == nil {
			reused = true
		} else {
			os.Remove(tmp)
		}
	}
	return
}

type urlEntry struct {
	SHA256   string    `json:"sha256"`
	Type     string    `json:"type,omitempty"`
	ETag     string    `json:"etag,omitempty"`
	Modified string    `json:"modified,omitempty"`
	Fresh    time.Time `json:"fresh_until"`
}

func (s *store) record(kind, key string) string {
	h := hashString(key)
	return filepath.Join(s.dir, kind, h[:2], h)
}

func (s *store) urlEntry(url string) *urlEntry {
	var e urlEntry
	if readJSON(s.record("urls", url), &e) != nil || len(e.SHA256) != 64 || fileSize(s.object(e.SHA256)) < 0 {
		return nil
	}
	return &e
}

func (s *store) setURL(url string, e *urlEntry) { writeJSON(s.record("urls", url), e, 0o644) }

func (s *store) setMedia(key, sha string) {
	writeJSON(s.record("media", key), map[string]string{"sha256": sha}, 0o644)
}

// prune deletes stored files that no save refers to any more.
func (s *store) prune() (count int, freed int64) {
	keep := s.originals()
	filepath.Walk(filepath.Join(s.dir, "objects"), func(p string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode().IsRegular() && linkCount(p, fi) == 1 && !keep[fi.Name()] && os.Remove(p) == nil {
			count++
			freed += fi.Size()
		}
		return nil
	})
	return
}

func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.CopyBuffer(struct{ io.Writer }{h}, struct{ io.Reader }{f}, make([]byte, 256<<10))
	return hex.EncodeToString(h.Sum(nil)), n, err
}

func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return -1
	}
	return fi.Size()
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// writeJSON replaces path atomically.
func writeJSON(path string, v any, mode os.FileMode) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, append(b, '\n'), mode)
}

func writeFile(path string, b []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".gdla-*")
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err1 := f.Chmod(mode); err == nil && runtime.GOOS != "windows" {
		err = err1
	}
	if err1 := f.Close(); err == nil {
		err = err1
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		os.Remove(f.Name())
	}
	return err
}
