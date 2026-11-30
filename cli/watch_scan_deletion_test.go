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

type watchActivity struct{ op, path string }

// runWatchWithChangeBeforeRegistration indexes kept.go and gone.go, applies
// change after the initial scan but before the watcher registers, and returns
// the first activity reported for gone.go within wait.
func runWatchWithChangeBeforeRegistration(t *testing.T, wait time.Duration, change func(gone string) error) watchActivity {
	t.Helper()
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

	activity := make(chan watchActivity, 8)
	ready := make(chan struct{})
	wiring := watchProjectStartupWiring{beforeWatcherRegistration: func(context.Context) {
		if err := change(filepath.Join(root, "gone.go")); err != nil {
			t.Errorf("change scanned file: %v", err)
		}
	}}
	onActivity := func(op, path string) {
		if path == "gone.go" {
			activity <- watchActivity{op, path}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		result <- watchProjectWithEventObserverAndFence(ctx, root, &noOpEmbedder{}, true, func() { close(ready) }, nil,
			func(int, int, string) {}, func(indexer.BatchProgressInfo) {}, nil, onActivity, nil, nil, newWatchMutationFence(), wiring)
	}()
	defer func() {
		cancel()
		if err := awaitWatchTestValue(t, result, "watch return"); err != nil && !errors.Is(err, context.Canceled) {
			t.Fatalf("watch returned %v", err)
		}
	}()
	awaitWatchTestSignal(t, ready, "watcher readiness")
	select {
	case got := <-activity:
		return got
	case <-time.After(wait):
		return watchActivity{}
	}
}

// A file indexed by the initial scan and deleted before the watcher registers
// produces no filesystem event; startup must still forget it.
func TestWatchForgetsFileDeletedBeforeWatcherRegistration(t *testing.T) {
	got := runWatchWithChangeBeforeRegistration(t, 5*time.Second, os.Remove)
	if got.op != "removing" {
		t.Fatalf("activity for deleted gone.go = %+v, want removing", got)
	}
}

// A file deleted and recreated before registration still exists, so startup
// must not forget it.
func TestWatchKeepsFileRecreatedBeforeWatcherRegistration(t *testing.T) {
	got := runWatchWithChangeBeforeRegistration(t, 500*time.Millisecond, func(gone string) error {
		if err := os.Remove(gone); err != nil {
			return err
		}
		return os.WriteFile(gone, []byte("package main\n\nfunc back() {}\n"), 0o600)
	})
	if got.op == "removing" {
		t.Fatalf("recreated gone.go was removed from the index")
	}
}

func TestQueueFilesRemovedDuringScanQueuesOnlyMissingPaths(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"sub", filepath.Join("now-dir.go", "child")} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range []string{filepath.Join("sub", "kept.go"), "now-file"} {
		if err := os.WriteFile(filepath.Join(root, file), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	files := []indexer.FileMeta{
		{Path: filepath.Join("sub", "kept.go")},
		{Path: filepath.Join("sub", "gone.go")},
		{Path: filepath.Join("missing-dir", "gone.go")},
		{Path: filepath.Join("now-file", "gone.go")}, // parent replaced by a file: ENOTDIR
		{Path: "now-dir.go"},                         // file replaced by a directory
	}
	var queued []string
	queueFilesRemovedDuringScan(root, files, func(path string) { queued = append(queued, path) })
	want := []string{files[1].Path, files[2].Path, files[3].Path, files[4].Path}
	if len(queued) != len(want) {
		t.Fatalf("queued %v, want %v", queued, want)
	}
	for i := range want {
		if queued[i] != want[i] {
			t.Fatalf("queued %v, want %v", queued, want)
		}
	}
}
