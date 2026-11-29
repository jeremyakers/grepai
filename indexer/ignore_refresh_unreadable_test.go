package indexer

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestRefreshSkipsUnreadableDirectory(t *testing.T) {
	// Given a refresh walk that encounters a directory it cannot read.
	root := t.TempDir()
	writeIgnoreTestFile(t, root, filepath.Join("readable", ".gitignore"), "ignored.go\n")
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	m, err := NewIgnoreMatcher(root, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	m.walkIgnoreFiles = func(path string, fn filepath.WalkFunc) error {
		return filepath.Walk(path, func(p string, info os.FileInfo, err error) error {
			if err == nil && p == locked {
				return fn(p, info, &os.PathError{Op: "open", Path: p, Err: syscall.EACCES})
			}
			return fn(p, info, err)
		})
	}

	// When the policy is refreshed.
	err = m.Refresh()

	// Then the unreadable directory is skipped and readable rules still load.
	if err != nil {
		t.Fatalf("Refresh() error = %v, want unreadable directory skipped", err)
	}
	if !m.ShouldIgnore(filepath.Join("readable", "ignored.go")) {
		t.Fatal("readable nested rule was not loaded")
	}
}
