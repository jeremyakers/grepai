package cli

import (
	"errors"
	"io/fs"
	"log"
	"os"
	"path/filepath"

	"github.com/yoanbernabeu/grepai/indexer"
)

// queueFilesRemovedDuringScan queues a delete for every scanned file that no
// longer exists. The initial scan runs before the watcher registers, so a file
// deleted after the scan passed it raises no event; calling this once the
// watcher is registered closes that gap. Later deletions are reported by the
// watcher itself, and the delete handler re-checks the path, so a file that
// reappears is reindexed rather than dropped.
func queueFilesRemovedDuringScan(root string, files []indexer.FileMeta, queue func(string)) {
	missing := 0
	for _, file := range files {
		if _, err := os.Lstat(filepath.Join(root, file.Path)); errors.Is(err, fs.ErrNotExist) {
			queue(file.Path)
			missing++
		}
	}
	if missing > 0 {
		log.Printf("Forgetting %d files removed from %s during the initial scan", missing, root)
	}
}
