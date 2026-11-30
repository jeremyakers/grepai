package watcher

import (
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
)

// addRecursive walks the tree rooted at root and registers an fsnotify watch
// on every directory that cannot be skipped. It uses filepath.WalkDir so large
// repositories do not incur an extra Lstat syscall per file during startup.
func (w *Watcher) addRecursive(root string, required ...bool) error {
	rootRequired := len(required) > 0 && required[0]
	return w.addRecursiveWithFiles(root, rootRequired, false)
}

func (w *Watcher) addRecursiveWithFiles(root string, rootRequired, emitFiles bool) error {
	if emitFiles {
		// A moved-in tree may bring nested ignore files. Load all of them before
		// considering descendants because ScanFile does not reapply ignores.
		relRoot, err := filepath.Rel(w.root, root)
		if err != nil {
			return fmt.Errorf("resolve ignore refresh subtree: %w", err)
		}
		if err := w.ignore.RefreshSubtree(relRoot); err != nil {
			return fmt.Errorf("refresh ignore files: %w", err)
		}
	}
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) && (!rootRequired || filepath.Clean(path) != filepath.Clean(root)) {
				return nil
			}
			if os.IsPermission(err) && filepath.Clean(path) != filepath.Clean(w.root) {
				return w.skipUnreadable(path, d, err)
			}
			return &RegistrationError{Operation: "walk watch tree", Path: path, Cause: err}
		}

		relPath, err := w.relPath(w.root, path)
		if err != nil {
			return &RegistrationError{Operation: "resolve watch path", Path: path, Cause: err}
		}
		if d.IsDir() {
			if w.ignore.ShouldSkipDir(relPath) {
				return filepath.SkipDir
			}
			// An ignored directory may contain a negated child, so every directory
			// that must be traversed also needs a watch.
			addErr := w.addWatch(path)
			w.directoriesMu.Lock()
			// A failed child Add still has directory identity from this walk and
			// may later be reported removed by its watched parent. Keep failed root
			// registration behavior unchanged; it has no watched parent.
			if addErr == nil || filepath.Clean(path) != filepath.Clean(w.root) {
				w.directories[path] = struct{}{}
			}
			if addErr == nil {
				w.registered[path] = struct{}{}
			}
			w.directoriesMu.Unlock()
			if addErr != nil {
				if os.IsNotExist(addErr) && (!rootRequired || filepath.Clean(path) != filepath.Clean(root)) {
					return nil
				}
				if os.IsPermission(addErr) && filepath.Clean(path) != filepath.Clean(w.root) {
					return w.skipUnreadable(path, d, addErr)
				}
				return &RegistrationError{Operation: "add watch", Path: path, Cause: addErr}
			}
			return nil
		}

		if w.ignore.ShouldIgnore(relPath) {
			return nil
		}
		if emitFiles && w.supportsFile(path) {
			w.debounceEvent(FileEvent{Type: EventCreate, Path: relPath})
		}
		return nil
	})
}

// skipUnreadable leaves a path the watcher cannot read out of coverage. The
// scanner cannot index beneath it either, so stopping the whole watcher would
// only trade one unreadable path for a full restart and rescan.
func (w *Watcher) skipUnreadable(path string, d fs.DirEntry, err error) error {
	log.Printf("Skipping unreadable path %s: %v", path, err)
	if d != nil && d.IsDir() {
		w.markUnreadable(path)
		return filepath.SkipDir
	}
	return nil
}

// markUnreadable remembers a path skipped for permissions so a later Chmod
// can register it.
func (w *Watcher) markUnreadable(path string) {
	w.directoriesMu.Lock()
	w.unreadable[filepath.Clean(path)] = struct{}{}
	w.directoriesMu.Unlock()
}

// takeUnreadable reports whether path was skipped as unreadable and forgets
// it, so a permission change triggers exactly one registration attempt.
func (w *Watcher) takeUnreadable(path string) bool {
	path = filepath.Clean(path)
	w.directoriesMu.Lock()
	defer w.directoriesMu.Unlock()
	if _, ok := w.unreadable[path]; !ok {
		return false
	}
	delete(w.unreadable, path)
	return true
}
