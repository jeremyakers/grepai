package watcher

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/fsnotify/fsnotify"
)

func (w *Watcher) processEvents(ctx context.Context) {
	defer close(w.processingDone)
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.done:
			return
		case event, ok := <-w.backendEvents:
			if !ok {
				if ctx.Err() == nil && !w.stopped() {
					w.publishFatal(&FatalError{Operation: "filesystem event channel closed", Path: w.root, Cause: errBackendClosed})
				}
				return
			}
			if err := w.handleEvent(event); err != nil {
				w.publishFatal(err)
				return
			}
		case err, ok := <-w.backendErrors:
			if !ok {
				if ctx.Err() == nil && !w.stopped() {
					w.publishFatal(&FatalError{Operation: "filesystem error channel closed", Path: w.root, Cause: errBackendClosed})
				}
				return
			}
			if errors.Is(err, fsnotify.ErrEventOverflow) {
				if err := w.recoverFromOverflow(); err != nil {
					w.publishFatal(err)
					return
				}
				continue
			}
			w.publishFatal(&FatalError{Operation: "process filesystem events", Path: w.root, Cause: err})
			return
		}
	}
}

// recoverFromOverflow handles a kernel event-queue overflow. Some events were
// lost, so directories created during the gap are registered again and the
// whole project is reconciled in place; the process keeps running.
func (w *Watcher) recoverFromOverflow() error {
	log.Printf("Filesystem event queue overflowed for %s; reconciling project", w.root)
	// Lost events may include ignore-file edits, so reload policy first.
	if err := w.refreshIgnore("."); err != nil {
		return &FatalError{Operation: "refresh ignore policy after event overflow", Path: w.root, Cause: err}
	}
	// The root removal itself may have been lost; require it so that case
	// still fails instead of running with no watches.
	if err := w.addRecursive(w.root, true); err != nil {
		return &FatalError{Operation: "re-register after event overflow", Path: w.root, Cause: err}
	}
	w.pruneVanishedDirectories()
	w.debounceEvent(FileEvent{Type: EventReconcile, Path: ".", IsDir: true})
	return nil
}

// pruneVanishedDirectories drops tracked directories whose removal events
// were lost, so their identity is not retained for reused paths.
func (w *Watcher) pruneVanishedDirectories() {
	w.directoriesMu.Lock()
	defer w.directoriesMu.Unlock()
	for path := range w.directories {
		if _, err := os.Lstat(path); os.IsNotExist(err) {
			delete(w.directories, path)
			delete(w.registered, path)
			delete(w.unreadable, path)
		}
	}
}

func (w *Watcher) publishFatal(err error) {
	w.fatalOnce.Do(func() {
		w.stateMu.Lock()
		if w.ownerStopped {
			w.stateMu.Unlock()
			return
		}
		w.fatalErr = err
		select {
		case w.errors <- err:
		default:
		}
		w.stateMu.Unlock()
		w.Abort()
	})
}

func (w *Watcher) handleEvent(event fsnotify.Event) error {
	relPath, err := w.relPath(w.root, event.Name)
	if err != nil {
		return &FatalError{Operation: "resolve filesystem event path", Path: event.Name, Cause: err}
	}
	if relPath == "." && (event.Has(fsnotify.Remove) || event.Has(fsnotify.Rename)) {
		return &FatalError{Operation: "watch root", Path: w.root, Cause: errWatchRootLost}
	}

	base := filepath.Base(relPath)
	if base == ".gitignore" || base == ".grepaiignore" {
		scope := filepath.Dir(relPath)
		if err := w.refreshIgnore(scope); err != nil {
			return &FatalError{Operation: "refresh ignore policy", Path: relPath, Cause: err}
		}
		root := w.root
		if scope != "." {
			root = filepath.Join(w.root, scope)
		}
		if err := w.addRecursive(root, false); err != nil {
			return &FatalError{Operation: "register refreshed ignore scope", Path: root, Cause: err}
		}
		w.debounceEvent(FileEvent{Type: EventReconcile, Path: scope, IsDir: true})
		return nil
	}

	if event.Has(fsnotify.Chmod) && w.takeUnreadable(event.Name) {
		// A directory skipped for permissions became accessible; no Create
		// will follow, so register it now.
		if err := w.addRecursiveWithFiles(event.Name, false, true); err != nil {
			return &FatalError{Operation: "register recovered directory", Path: event.Name, Cause: err}
		}
		// Files deleted while it was unreadable still need forgetting.
		if info, err := w.statPath(event.Name); err == nil && info.IsDir() {
			w.debounceEvent(FileEvent{Type: EventReconcile, Path: relPath, IsDir: true})
		}
		return nil
	}

	if event.Has(fsnotify.Create) {
		if w.ignore.CanSkipDirWithoutRefresh(relPath) {
			return nil
		}
		info, err := w.statPath(event.Name)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			if os.IsPermission(err) {
				log.Printf("Skipping unreadable path %s: %v", event.Name, err)
				w.markUnreadable(event.Name)
				return nil
			}
			return &FatalError{Operation: "stat created path", Path: event.Name, Cause: err}
		}
		if info.IsDir() {
			if err := w.addRecursiveWithFiles(event.Name, false, true); err != nil {
				return &FatalError{Operation: "register new directory", Path: event.Name, Cause: err}
			}
			return nil
		}
	}

	if event.Has(fsnotify.Remove) || event.Has(fsnotify.Rename) {
		isDir, err := w.releaseDirectory(event.Name)
		if isDir {
			eventType := EventDelete
			if event.Has(fsnotify.Rename) {
				eventType = EventRename
			}
			w.debounceEvent(FileEvent{Type: eventType, Path: relPath, IsDir: true})
			if err != nil {
				return &FatalError{Operation: "release directory watches", Path: event.Name, Cause: err}
			}
			return nil
		}
		if err != nil {
			return &FatalError{Operation: "release directory watches", Path: event.Name, Cause: err}
		}
	}

	if strings.HasPrefix(base, ".") || w.ignore.ShouldIgnore(relPath) || !w.supportsFile(event.Name) {
		return nil
	}

	var eventType EventType
	switch {
	case event.Has(fsnotify.Create):
		eventType = EventCreate
	case event.Has(fsnotify.Write):
		eventType = EventModify
	case event.Has(fsnotify.Remove):
		eventType = EventDelete
	case event.Has(fsnotify.Rename):
		eventType = EventRename
	default:
		return nil
	}
	w.debounceEvent(FileEvent{Type: eventType, Path: relPath})
	return nil
}

func (e EventType) String() string {
	switch e {
	case EventCreate:
		return "CREATE"
	case EventModify:
		return "MODIFY"
	case EventDelete:
		return "DELETE"
	case EventRename:
		return "RENAME"
	case EventReconcile:
		return "RECONCILE"
	default:
		return fmt.Sprintf("EventType(%d)", int(e))
	}
}
