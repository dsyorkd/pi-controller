// Package fsutil holds the small file helpers every part of Pi Controller shares.
// Nodes run from SD cards and lose power without warning, so a file that matters
// must be written the same careful way everywhere: this is that one way.
package fsutil

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// SyncDir flushes a folder, so a rename or a new file in it survives a power cut.
func SyncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // a folder the caller already chose
	if err != nil {
		return err
	}
	defer d.Close()
	// Some mounts (certain network and FUSE file systems) cannot flush a folder and
	// answer EINVAL; the data was flushed already, so that is not a failure.
	if err := d.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) {
		return err
	}
	return nil
}

// tempName is the name pattern of the temporary files WriteFileAtomic and
// CopyFileAtomic leave beside path while they work.
func tempName(path string) string { return "." + filepath.Base(path) + ".tmp-*" }

// RemoveStaleTemps deletes temporary files an interrupted WriteFileAtomic or
// CopyFileAtomic of path left behind (a crash or a power cut between creating
// the temporary file and renaming it). They can hold a secret, so a file that
// is written with a restrictive mode should call this before it is read.
func RemoveStaleTemps(path string) {
	dir, prefix := filepath.Dir(path), "."+filepath.Base(path)+".tmp-"
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range ents {
		if !e.IsDir() && strings.HasPrefix(e.Name(), prefix) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// WriteFileAtomic writes data to a temporary file beside path, flushes it, renames
// it over path and flushes the folder. A crash or a power cut leaves the old file
// or the new one, never half of one. perm is set on the result even when path
// already existed with a wider mode (os.WriteFile would keep that wider mode).
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	return writeTemp(path, perm, func(f *os.File) error {
		_, err := f.Write(data)
		return err
	})
}

// CopyFileAtomic copies src to dst the same careful way as WriteFileAtomic, without
// reading all of src into memory.
func CopyFileAtomic(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src) //nolint:gosec // the caller names both files
	if err != nil {
		return err
	}
	defer in.Close()
	return writeTemp(dst, perm, func(f *os.File) error {
		_, err := io.Copy(f, in)
		return err
	})
}

func writeTemp(path string, perm os.FileMode, fill func(*os.File) error) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, tempName(path))
	if err != nil {
		return err
	}
	tmp := f.Name()
	fail := func(err error) error {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := fill(f); err != nil {
		return fail(err)
	}
	if err := f.Chmod(perm); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return SyncDir(dir)
}
