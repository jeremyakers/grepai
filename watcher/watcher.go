package watcher

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/yoanbernabeu/grepai/indexer"
)

type EventType int

const (
	EventCreate EventType = iota
	EventModify
	EventDelete
	EventRename
	EventReconcile
)

type FileEvent struct {
	Type  EventType
	Path  string
	IsDir bool
}

type Watcher struct {
	root          string
	watcher       *fsnotify.Watcher
	backendEvents <-chan fsnotify.Event
	backendErrors <-chan error
	addWatch      func(string) error
	removeWatch   func(string) error
	statPath      func(string) (fs.FileInfo, error)
	relPath       func(string, string) (string, error)
	ignore        *indexer.IgnoreMatcher
	refreshIgnore func(string) error
	supportsFile  func(string) bool
	debounceMs    int
	events        chan FileEvent
	errors        chan error
	done          chan struct{}

	directories   map[string]struct{}
	registered    map[string]struct{}
	unreadable    map[string]struct{} // directories skipped for permissions
	directoriesMu sync.Mutex

	pending          map[string]FileEvent
	reconcilePending map[string]FileEvent
	pendingMu        sync.Mutex
	timer            *time.Timer
	flushReady       chan struct{}

	stopOnce       sync.Once
	closeOnce      sync.Once
	closeErr       error
	outputsOnce    sync.Once
	workers        sync.WaitGroup
	eventSenders   sync.WaitGroup
	processingDone chan struct{}

	stateMu      sync.Mutex
	ownerStopped bool
	fatalErr     error
	fatalOnce    sync.Once
}

type Option func(*Watcher)

func WithFileFilter(filter func(string) bool) Option {
	return func(w *Watcher) {
		if filter != nil {
			w.supportsFile = filter
		}
	}
}

func NewWatcher(root string, ignore *indexer.IgnoreMatcher, debounceMs int, opts ...Option) (*Watcher, error) {
	fsw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, &RegistrationError{Operation: "create filesystem watcher", Path: root, Cause: err}
	}
	w := &Watcher{
		root: root, watcher: fsw, ignore: ignore,
		supportsFile: func(path string) bool {
			return indexer.SupportedExtensions[strings.ToLower(filepath.Ext(path))]
		},
		debounceMs: debounceMs,
		events:     make(chan FileEvent, 100), errors: make(chan error, 1), done: make(chan struct{}),
		pending: make(map[string]FileEvent), reconcilePending: make(map[string]FileEvent),
		directories: make(map[string]struct{}), registered: make(map[string]struct{}), unreadable: make(map[string]struct{}), flushReady: make(chan struct{}, 1),
	}
	for _, opt := range opts {
		opt(w)
	}
	w.addWatch = fsw.Add
	w.removeWatch = fsw.Remove
	w.statPath = os.Stat
	w.relPath = filepath.Rel
	w.backendEvents = fsw.Events
	w.backendErrors = fsw.Errors
	w.refreshIgnore = func(scope string) error {
		if scope == "." {
			return ignore.Refresh()
		}
		return ignore.RefreshSubtree(scope)
	}
	return w, nil
}

func (w *Watcher) Start(ctx context.Context) error {
	if err := w.addRecursive(w.root, true); err != nil {
		w.Abort()
		return err
	}
	w.processingDone = make(chan struct{})
	w.workers.Add(2)
	go func() {
		defer w.workers.Done()
		w.processEvents(ctx)
	}()
	go func() {
		defer w.workers.Done()
		w.processDelivery(ctx)
	}()
	go func() {
		w.workers.Wait()
		w.eventSenders.Wait()
		w.closeOutputs()
	}()
	return nil
}

// QueueDelete reports path (relative to the root) as deleted, for removals
// that happened before the watcher was registered.
func (w *Watcher) QueueDelete(path string) {
	w.debounceEvent(FileEvent{Type: EventDelete, Path: path})
}

func (w *Watcher) Events() <-chan FileEvent { return w.events }
func (w *Watcher) Errors() <-chan error     { return w.errors }

func (w *Watcher) Ready(publish func() error) error {
	w.stateMu.Lock()
	defer w.stateMu.Unlock()
	if w.fatalErr != nil {
		return w.fatalErr
	}
	if w.ownerStopped {
		return errWatcherStopped
	}
	if publish == nil {
		return nil
	}
	return publish()
}

func (w *Watcher) Close() error {
	w.closeOnce.Do(func() {
		w.Abort()
		w.closeErr = w.watcher.Close()
		w.workers.Wait()
		w.eventSenders.Wait()
		w.closeOutputs()
	})
	return w.closeErr
}

// Abort stops event ownership promptly. It deliberately does not wait for a
// blocked backend Close; callers that require descriptor release may call Close.
func (w *Watcher) Abort() {
	w.stateMu.Lock()
	w.ownerStopped = true
	w.stateMu.Unlock()
	w.stop()
	w.pendingMu.Lock()
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	w.pendingMu.Unlock()
}

func (w *Watcher) stop() { w.stopOnce.Do(func() { close(w.done) }) }

func (w *Watcher) stopped() bool {
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

func (w *Watcher) closeOutputs() {
	w.outputsOnce.Do(func() {
		w.stateMu.Lock()
		defer w.stateMu.Unlock()
		close(w.events)
		close(w.errors)
	})
}
