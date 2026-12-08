package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestForcePreservesPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix permission bits")
	}
	out := filepath.Join(t.TempDir(), "reads.bgz")
	modes := map[string]os.FileMode{out: 0640, out + ".gzi": 0644}
	for name, mode := range modes {
		if err := os.WriteFile(name, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(name, mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := run([]string{"-fi", "-o", out}, bytes.NewReader([]byte("reads")), io.Discard); err != nil {
		t.Fatal(err)
	}
	for name, mode := range modes {
		info, err := os.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode().Perm(); got != mode {
			t.Errorf("%s has mode %o, want %o", name, got, mode)
		}
	}
}
