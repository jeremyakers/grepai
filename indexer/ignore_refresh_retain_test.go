package indexer

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestRefreshRetainsRulesFromUnreadableDirectory(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refresh func(*IgnoreMatcher) error
	}{
		{"root", func(m *IgnoreMatcher) error { return m.Refresh() }},
		{"subtree", func(m *IgnoreMatcher) error { return m.RefreshSubtree("tree") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Given a nested ignore rule loaded while its directory was readable.
			root := t.TempDir()
			writeIgnoreTestFile(t, root, filepath.Join("tree", "sub", ".gitignore"), "secret.go\n")
			m, err := NewIgnoreMatcher(root, nil, "")
			if err != nil {
				t.Fatal(err)
			}
			locked := filepath.Join(root, "tree", "sub")
			m.walkIgnoreFiles = func(path string, fn filepath.WalkFunc) error {
				return filepath.Walk(path, func(p string, info os.FileInfo, err error) error {
					if err == nil && p == locked {
						return fn(p, info, &os.PathError{Op: "open", Path: p, Err: syscall.EACCES})
					}
					return fn(p, info, err)
				})
			}

			// When the directory is unreadable during a later refresh.
			if err := tc.refresh(m); err != nil {
				t.Fatalf("refresh error = %v", err)
			}

			// Then its previously loaded rule still applies.
			if !m.ShouldIgnore(filepath.Join("tree", "sub", "secret.go")) {
				t.Fatal("rule from unreadable directory was dropped")
			}
		})
	}
}
