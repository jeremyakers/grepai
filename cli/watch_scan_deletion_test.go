package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yoanbernabeu/grepai/config"
	"github.com/yoanbernabeu/grepai/indexer"
)

// A file indexed by the initial scan and deleted before the watcher registers
// produces no filesystem event; startup must still forget it.
func TestWatchForgetsFileDeletedBeforeWatcherRegistration(t *testing.T) {
	root := canonicalPath(t.TempDir())
	cfg := config.DefaultConfig()
	cfg.Store.Backend = "gob"
	cfg.RPG.Enabled = false
	cfg.Watch.DebounceMs = 10
	if err := cfg.Save(root); err != nil {
		t.Fatalf("save config: %v", err)
	}
	for _, name := range []string{"kept.go", "gone.go"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("package main\n\nfunc "+name[:4]+"() {}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	removed := make(chan string, 4)
	ready := make(chan struct{})
	wiring := watchProjectStartupWiring{beforeWatcherRegistration: func(context.Context) {
		if err := os.Remove(filepath.Join(root, "gone.go")); err != nil {
			t.Errorf("remove scanned file: %v", err)
		}
	}}
	onActivity := func(op, path string) {
		if op == "removing" {
			removed <- path
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- watchProjectWithEventObserverAndFence(ctx, root, &noOpEmbedder{}, true, func() { close(ready) }, nil,
			func(int, int, string) {}, func(indexer.BatchProgressInfo) {}, nil, onActivity, nil, nil, newWatchMutationFence(), wiring)
	}()
	awaitWatchTestSignal(t, ready, "watcher readiness")

	select {
	case path := <-removed:
		if path != "gone.go" {
			t.Fatalf("removed %q, want gone.go", path)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("file deleted before watcher registration was never removed from the index")
	}
	cancel()
	if err := awaitWatchTestValue(t, result, "watch return"); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("watch returned %v", err)
	}
}

func TestQueueFilesRemovedDuringScanQueuesOnlyMissingPaths(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "kept.go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	files := []indexer.FileMeta{{Path: filepath.Join("sub", "kept.go")}, {Path: filepath.Join("sub", "gone.go")}, {Path: filepath.Join("missing-dir", "gone.go")}}
	var queued []string
	queueFilesRemovedDuringScan(root, files, func(path string) { queued = append(queued, path) })
	want := []string{filepath.Join("sub", "gone.go"), filepath.Join("missing-dir", "gone.go")}
	if len(queued) != len(want) || queued[0] != want[0] || queued[1] != want[1] {
		t.Fatalf("queued %v, want %v", queued, want)
	}
}
