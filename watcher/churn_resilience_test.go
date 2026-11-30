package watcher

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

func TestBackendOverflowReconcilesRootWithoutFatal(t *testing.T) {
	// Given a running watcher whose kernel event queue overflows.
	root := t.TempDir()
	w := newTestWatcher(t, root)
	defer w.Close()
	events, backendErrors := make(chan fsnotify.Event), make(chan error)
	w.backendEvents, w.backendErrors = events, backendErrors
	if err := w.Start(context.Background()); err != nil {
		t.Fatal(err)
	}

	// When the backend reports overflow.
	backendErrors <- fsnotify.ErrEventOverflow

	// Then the project root is reconciled instead of stopping the watcher.
	event := receiveChurnEvent(t, w)
	if event.Type != EventReconcile || event.Path != "." || !event.IsDir {
		t.Fatalf("event = %#v, want root reconcile", event)
	}
	select {
	case err := <-w.Errors():
		t.Fatalf("overflow published fatal error: %v", err)
	default:
	}
	path := filepath.Join(root, "after.go")
	if err := os.WriteFile(path, []byte("package after"), 0o644); err != nil {
		t.Fatal(err)
	}
	events <- fsnotify.Event{Name: path, Op: fsnotify.Create}
	if next := receiveChurnEvent(t, w); next.Path != "after.go" {
		t.Fatalf("event after overflow = %#v, want after.go", next)
	}
}

func TestBackendOverflowRegistersDirectoriesCreatedDuringGap(t *testing.T) {
	// Given a directory created while the kernel queue was overflowing, so
	// its create event was lost and it has no watch yet.
	root := t.TempDir()
	w := newTestWatcher(t, root)
	defer w.Close()
	backendErrors := make(chan error)
	w.backendEvents, w.backendErrors = make(chan fsnotify.Event), backendErrors
	if err := w.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	gap := filepath.Join(root, "created-during-gap")
	if err := os.Mkdir(gap, 0o755); err != nil {
		t.Fatal(err)
	}

	// When the backend reports overflow.
	backendErrors <- fsnotify.ErrEventOverflow
	receiveChurnEvent(t, w)

	// Then the missed directory is registered for future events.
	w.directoriesMu.Lock()
	_, registered := w.registered[gap]
	w.directoriesMu.Unlock()
	if !registered {
		t.Fatal("directory created during overflow gap was not registered")
	}
}

func TestCreateStatPermissionDeniedIsSkipped(t *testing.T) {
	// Given a created path the watcher cannot stat.
	root := t.TempDir()
	w := newTestWatcher(t, root)
	defer w.Close()
	w.statPath = func(string) (fs.FileInfo, error) {
		return nil, &os.PathError{Op: "stat", Path: "private", Err: syscall.EACCES}
	}

	// When the create event is handled.
	err := w.handleEvent(fsnotify.Event{Name: filepath.Join(root, "private"), Op: fsnotify.Create})

	// Then it is skipped rather than treated as fatal.
	if err != nil {
		t.Fatalf("handleEvent() error = %v, want unreadable create skipped", err)
	}
}

func TestCreatedDirectorySkipsUnreadableSubtree(t *testing.T) {
	// Given a new directory tree with one subtree that cannot be watched.
	root := t.TempDir()
	w := newTestWatcher(t, root)
	defer w.Close()
	created := filepath.Join(root, "incoming")
	locked := filepath.Join(created, "locked")
	open := filepath.Join(created, "open")
	for _, dir := range []string{locked, open} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	added := map[string]bool{}
	w.addWatch = func(path string) error {
		if path == locked {
			return syscall.EACCES
		}
		added[path] = true
		return nil
	}

	// When the directory creation is handled.
	err := w.handleEvent(fsnotify.Event{Name: created, Op: fsnotify.Create})

	// Then the readable siblings are still registered.
	if err != nil {
		t.Fatalf("handleEvent() error = %v, want unreadable subtree skipped", err)
	}
	if !added[created] || !added[open] {
		t.Fatalf("registered = %#v, want incoming and incoming/open", added)
	}
}

func TestUnreadableWatchRootStillFailsStartup(t *testing.T) {
	// Given a project root that cannot be watched.
	root := t.TempDir()
	w := newTestWatcher(t, root)
	w.addWatch = func(path string) error {
		if path == root {
			return syscall.EACCES
		}
		return nil
	}

	// When the watcher starts.
	err := w.Start(context.Background())

	// Then startup still fails loudly.
	if !errors.Is(err, syscall.EACCES) {
		t.Fatalf("Start() error = %v, want EACCES", err)
	}
}

func receiveChurnEvent(t *testing.T, w *Watcher) FileEvent {
	t.Helper()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	select {
	case event := <-w.Events():
		return event
	case err := <-w.Errors():
		t.Fatalf("watcher failed: %v", err)
	case <-timer.C:
		t.Fatal("timed out waiting for watcher event")
	}
	return FileEvent{}
}
