// Package fsutil holds the small file helpers every part of Pi Controller shares.
// Nodes run from SD cards and lose power without warning, so a file that matters
// must be written the same careful way everywhere: this is that one way.
package fsutil

import (
	"io"
	"os"
	"path/filepath"
)

// SyncDir flushes a folder, so a rename or a new file in it survives a power cut.
func SyncDir(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // a folder the caller already chose
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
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
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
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
