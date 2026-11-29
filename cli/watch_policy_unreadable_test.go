package cli

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/yoanbernabeu/grepai/watcher"
)

func TestHandleFileEventRootReconcileToleratesUnreadableSubtree(t *testing.T) {
	// Given an indexed file inside a directory that later becomes unreadable,
	// and a new file elsewhere whose create event was lost.
	ctx := context.Background()
	h := newAtomicWriteHarness(t)
	lockedPath := filepath.Join("locked", "kept.go")
	indexDirectoryHarnessFile(t, h, lockedPath, "package locked\nfunc LockedKept() {}\n")
	locked := filepath.Join(h.projectRoot, "locked")
	if err := os.Chmod(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	newPath := filepath.Join("fresh", "added.go")
	if err := os.MkdirAll(filepath.Join(h.projectRoot, "fresh"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.projectRoot, newPath), []byte("package fresh\nfunc FreshAdded() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// When the whole project is reconciled.
	h.dispatch(ctx, watcher.FileEvent{Type: watcher.EventReconcile, Path: ".", IsDir: true})

	// Then readable changes are applied and the unreadable subtree is preserved.
	if doc, err := h.vecStore.GetDocument(ctx, newPath); err != nil || doc == nil {
		t.Fatalf("new readable document = %#v, err=%v, want indexed", doc, err)
	}
	if doc, err := h.vecStore.GetDocument(ctx, lockedPath); err != nil || doc == nil {
		t.Fatalf("unreadable document = %#v, err=%v, want preserved", doc, err)
	}
}
