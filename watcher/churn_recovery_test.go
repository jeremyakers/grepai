package watcher

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

func startOverflowWatcher(t *testing.T, root string) (*Watcher, chan fsnotify.Event, chan error) {
	t.Helper()
	w := newTestWatcher(t, root)
	t.Cleanup(func() { _ = w.Close() })
	events, backendErrors := make(chan fsnotify.Event), make(chan error)
	w.backendEvents, w.backendErrors = events, backendErrors
	if err := w.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return w, events, backendErrors
}

func TestOverflowRefreshesRootIgnorePolicyBeforeReconcile(t *testing.T) {
	// Given a running watcher.
	w, _, backendErrors := startOverflowWatcher(t, t.TempDir())
	refreshed := make(chan string, 1)
	w.refreshIgnore = func(scope string) error { refreshed <- scope; return nil }

	// When the backend overflows.
	backendErrors <- fsnotify.ErrEventOverflow
	receiveChurnEvent(t, w)

	// Then the root ignore policy was refreshed.
	select {
	case scope := <-refreshed:
		if scope != "." {
			t.Fatalf("refresh scope = %q, want root", scope)
		}
	default:
		t.Fatal("ignore policy was not refreshed during overflow recovery")
	}
}

func TestOverflowWithMissingRootIsFatal(t *testing.T) {
	// Given a watched root that disappears while events are lost.
	root := t.TempDir()
	w, _, backendErrors := startOverflowWatcher(t, root)
	w.addWatch = func(path string) error {
		if path == root {
			return syscall.ENOENT
		}
		return nil
	}

	// When the backend overflows.
	backendErrors <- fsnotify.ErrEventOverflow

	// Then the watcher fails instead of running without watches.
	select {
	case err := <-w.Errors():
		if !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("Errors() = %v, want ENOENT", err)
		}
	case event := <-w.Events():
		t.Fatalf("recovery continued with missing root, emitted %#v", event)
	case <-time.After(2 * time.Second):
		t.Fatal("recovery neither failed nor emitted an event")
	}
}

func TestOverflowPrunesDirectoriesRemovedDuringGap(t *testing.T) {
	// Given a registered directory deleted while its events were lost.
	root := t.TempDir()
	gone := filepath.Join(root, "gone")
	if err := os.Mkdir(gone, 0o755); err != nil {
		t.Fatal(err)
	}
	w, _, backendErrors := startOverflowWatcher(t, root)
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}

	// When the backend overflows.
	backendErrors <- fsnotify.ErrEventOverflow
	receiveChurnEvent(t, w)

	// Then the stale directory identity is dropped.
	w.directoriesMu.Lock()
	_, tracked := w.directories[gone]
	_, registered := w.registered[gone]
	w.directoriesMu.Unlock()
	if tracked || registered {
		t.Fatalf("tracked=%v registered=%v, want stale directory pruned", tracked, registered)
	}
}

func TestChmodRegistersDirectoryAfterPermissionRecovers(t *testing.T) {
	// Given a directory skipped because it could not be watched.
	root := t.TempDir()
	w := newTestWatcher(t, root)
	defer w.Close()
	created := filepath.Join(root, "incoming")
	locked := filepath.Join(created, "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	denied := true
	added := map[string]bool{}
	w.addWatch = func(path string) error {
		if path == locked && denied {
			return syscall.EACCES
		}
		added[path] = true
		return nil
	}
	if err := w.handleEvent(fsnotify.Event{Name: created, Op: fsnotify.Create}); err != nil {
		t.Fatal(err)
	}

	// When its permissions are restored.
	denied = false
	err := w.handleEvent(fsnotify.Event{Name: locked, Op: fsnotify.Chmod})

	// Then it is registered for future events.
	if err != nil {
		t.Fatalf("handleEvent(chmod) error = %v", err)
	}
	if !added[locked] {
		t.Fatal("recovered directory was not registered")
	}
	// And it is reconciled so files removed while it was unreadable are forgotten.
	w.flush()
	select {
	case event := <-w.Events():
		if event.Type != EventReconcile || event.Path != filepath.Join("incoming", "locked") || !event.IsDir {
			t.Fatalf("event = %#v, want reconcile of recovered directory", event)
		}
	default:
		t.Fatal("recovered directory was not reconciled")
	}
}

func TestChmodRegistersPathWhoseCreateStatWasDenied(t *testing.T) {
	// Given a created directory whose stat was denied.
	root := t.TempDir()
	w := newTestWatcher(t, root)
	defer w.Close()
	created := filepath.Join(root, "acl-protected")
	if err := os.Mkdir(created, 0o755); err != nil {
		t.Fatal(err)
	}
	w.statPath = func(string) (os.FileInfo, error) {
		return nil, &os.PathError{Op: "stat", Path: created, Err: syscall.EACCES}
	}
	added := map[string]bool{}
	w.addWatch = func(path string) error { added[path] = true; return nil }
	if err := w.handleEvent(fsnotify.Event{Name: created, Op: fsnotify.Create}); err != nil {
		t.Fatal(err)
	}

	// When access is granted.
	w.statPath = os.Stat
	err := w.handleEvent(fsnotify.Event{Name: created, Op: fsnotify.Chmod})

	// Then the directory is registered.
	if err != nil {
		t.Fatalf("handleEvent(chmod) error = %v", err)
	}
	if !added[created] {
		t.Fatal("stat-denied directory was not registered after access was granted")
	}
}
