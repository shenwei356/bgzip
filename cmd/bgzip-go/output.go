package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// entryPath resolves the parent directory but preserves the last component,
// which is the directory entry replaced by Rename.
func entryPath(name string) (string, error) {
	dir, base := filepath.Split(name)
	if dir == "" {
		dir = "."
	}
	parent, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	return filepath.Abs(filepath.Join(parent, base))
}

// checkOutputIndex protects the index used by default for random reads.
func (o options) checkOutputIndex() error {
	if o.output == "" || o.decompress {
		return nil
	}
	index := o.output + ".gzi"
	if o.indexName == index {
		return nil
	}
	if _, err := os.Lstat(index); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if o.index {
		def, err := entryPath(index)
		if err != nil {
			return err
		}
		named, err := entryPath(o.indexName)
		if err != nil {
			return err
		}
		if rel, err := filepath.Rel(def, named); err == nil && rel == "." {
			return nil
		}
	}
	return fmt.Errorf("%s already exists (use -fi with the default index to replace both files)", index)
}

// distinctPaths checks existing inode identities and resolves parents so that
// two proposed output files cannot name the same as-yet nonexistent file.
func distinctPaths(stdin, stdout *os.File, paths ...string) error {
	type identity struct {
		name string
		info os.FileInfo
	}
	var seen []identity
	for _, f := range []*os.File{stdin, stdout} {
		if f == nil {
			continue
		}
		info, err := f.Stat()
		if err != nil {
			return err
		}
		if info.Mode().IsRegular() {
			if len(seen) != 0 && os.SameFile(seen[0].info, info) {
				return errors.New("stdin and stdout refer to the same regular file")
			}
			seen = append(seen, identity{f.Name(), info})
		}
	}
	for _, path := range paths {
		if path == "" {
			continue
		}
		full, err := entryPath(path)
		if err != nil {
			return err
		}
		info, err := os.Stat(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for _, prev := range seen {
			if full == prev.name || info != nil && prev.info != nil && os.SameFile(info, prev.info) {
				return fmt.Errorf("%q aliases another input or output", path)
			}
		}
		seen = append(seen, identity{full, info})
	}
	return nil
}

// stagedFile keeps the old and new output on the destination filesystem until
// the codec and every output file have closed successfully.
type stagedFile struct {
	name     string
	file     *os.File
	original os.FileInfo
	backup   string
}

func stage(name string, force bool) (*stagedFile, error) {
	info, err := os.Lstat(name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if info != nil {
		if !force {
			return nil, fmt.Errorf("%s already exists (use --force to replace it)", name)
		}
		target, err := os.Stat(name)
		if err != nil {
			return nil, err
		}
		if !target.Mode().IsRegular() {
			return nil, fmt.Errorf("%s is not a regular file", name)
		}
	}
	f, err := os.CreateTemp(filepath.Dir(name), ".bgzip-go-*")
	if err != nil {
		return nil, err
	}
	return &stagedFile{name: name, file: f, original: info}, nil
}

func (f *stagedFile) cleanup() {
	f.file.Close()
	os.Remove(f.file.Name())
}

// publish installs outputs only after all files are ready. Hard links keep the
// old data available for rollback and make first publication no-clobber.
func publish(files []*stagedFile) (err error) {
	for _, f := range files {
		// Keep temporary files private until all data has been written.
		if f.original != nil && f.original.Mode().IsRegular() {
			if err := f.file.Chmod(f.original.Mode().Perm()); err != nil {
				return err
			}
		}
		if err := f.file.Close(); err != nil {
			return err
		}
	}
	var installed []*stagedFile
	defer func() {
		if err != nil {
			for i := len(installed) - 1; i >= 0; i-- {
				f := installed[i]
				var rollback error
				if f.backup != "" {
					rollback = os.Rename(f.backup, f.name)
					if rollback != nil {
						// Keep the only copy of the previous data accessible.
						err = errors.Join(err, fmt.Errorf("restore %s manually from %s: %w", f.name, f.backup, rollback))
						f.backup = ""
					}
				} else {
					rollback = os.Remove(f.name)
					err = errors.Join(err, rollback)
				}
			}
		}
		for _, f := range files {
			if f.backup != "" {
				os.Remove(f.backup)
			}
		}
	}()
	for _, f := range files {
		if f.original == nil {
			err = os.Link(f.file.Name(), f.name)
		} else {
			now, statErr := os.Lstat(f.name)
			if statErr != nil {
				return statErr
			}
			if !os.SameFile(now, f.original) {
				return fmt.Errorf("output %s changed during processing", f.name)
			}
			if len(files) > 1 {
				backup := f.file.Name() + ".old"
				if err := os.Link(f.name, backup); err != nil {
					return err
				}
				f.backup = backup
			}
			err = os.Rename(f.file.Name(), f.name)
		}
		if err != nil {
			return err
		}
		installed = append(installed, f)
	}
	return nil
}
