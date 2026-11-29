package indexer

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	ignore "github.com/sabhiram/go-gitignore"
)

// RefreshSubtree replaces ignore rules sourced from relRoot without walking
// unrelated project directories. Rules inherited from ancestors are retained.
func (m *IgnoreMatcher) RefreshSubtree(relRoot string) error {
	relRoot = filepath.Clean(relRoot)
	if relRoot == "." || relRoot == "" {
		return m.Refresh()
	}
	separator := string(filepath.Separator)
	if filepath.IsAbs(relRoot) || relRoot == ".." || strings.HasPrefix(relRoot, ".."+separator) {
		return fmt.Errorf("ignore refresh subtree escapes project root: %s", relRoot)
	}

	m.mu.RLock()
	root := m.projectRoot
	extraDirs := append([]string(nil), m.extraDirs...)
	walk := m.walkIgnoreFiles
	read := m.readIgnoreFile
	m.mu.RUnlock()
	gitMatchers, grepaiMatchers, unreadable, err := loadScopedIgnoreMatchers(root, filepath.Join(root, relRoot), extraDirs, walk, read)
	if err != nil {
		return err
	}

	m.mu.Lock()
	gitMatchers = append(gitMatchers, retainedNestedMatchers(m.nestedMatchers, unreadable)...)
	grepaiMatchers = append(grepaiMatchers, retainedGrepaiMatchers(m.grepaiMatchers, unreadable)...)
	m.nestedMatchers = replaceNestedMatchers(m.nestedMatchers, relRoot, gitMatchers)
	m.grepaiMatchers = replaceGrepaiMatchers(m.grepaiMatchers, relRoot, grepaiMatchers)
	m.mu.Unlock()
	return nil
}

// Refresh transactionally reloads all ignore policy. Collection errors leave
// the previous policy intact.
func (m *IgnoreMatcher) Refresh() error {
	m.mu.RLock()
	root := m.projectRoot
	externalGitignore := m.externalGitignore
	extraDirs := append([]string(nil), m.extraDirs...)
	walk := m.walkIgnoreFiles
	read := m.readIgnoreFile
	m.mu.RUnlock()

	gitMatchers, grepaiMatchers, unreadable, err := loadScopedIgnoreMatchers(root, root, extraDirs, walk, read)
	if err != nil {
		return err
	}
	if externalGitignore != "" {
		path := expandTilde(externalGitignore)
		content, err := read(path)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("read external gitignore %s: %w", path, err)
		}
		if err == nil {
			matcher := ignore.CompileIgnoreLines(strings.Split(string(content), "\n")...)
			gitMatchers = append([]nestedMatcher{{matcher: matcher}}, gitMatchers...)
		}
	}
	if len(extraDirs) > 0 {
		gitMatchers = append(gitMatchers, nestedMatcher{
			matcher: ignore.CompileIgnoreLines(extraDirs...),
		})
	}

	m.mu.Lock()
	m.nestedMatchers = append(gitMatchers, retainedNestedMatchers(m.nestedMatchers, unreadable)...)
	m.grepaiMatchers = append(grepaiMatchers, retainedGrepaiMatchers(m.grepaiMatchers, unreadable)...)
	m.mu.Unlock()
	return nil
}

// loadScopedIgnoreMatchers collects ignore files under scanRoot. It also
// returns the project-relative directories it could not read; their
// previously loaded rules must be kept rather than treated as removed.
func loadScopedIgnoreMatchers(projectRoot, scanRoot string, extraDirs []string, walk func(string, filepath.WalkFunc) error, read func(string) ([]byte, error)) ([]nestedMatcher, []grepaiMatcher, []string, error) {
	var gitMatchers []nestedMatcher
	var grepaiMatchers []grepaiMatcher
	var unreadable []string
	err := walk(scanRoot, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			// An unreadable directory can contribute no readable ignore
			// files, and the scanner cannot index beneath it either.
			if os.IsPermission(err) && info != nil && info.IsDir() {
				if rel, relErr := filepath.Rel(projectRoot, path); relErr == nil {
					unreadable = append(unreadable, rel)
				}
				return filepath.SkipDir
			}
			return err
		}
		if info.IsDir() {
			if matchesExactConfiguredDir(path, extraDirs) {
				return filepath.SkipDir
			}
			return nil
		}

		baseDir, err := filepath.Rel(projectRoot, filepath.Dir(path))
		if err != nil {
			return nil
		}
		if baseDir == "." {
			baseDir = ""
		}
		switch filepath.Base(path) {
		case ".gitignore":
			content, err := read(path)
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return fmt.Errorf("read gitignore %s: %w", path, err)
			}
			matcher := ignore.CompileIgnoreLines(strings.Split(string(content), "\n")...)
			gitMatchers = append(gitMatchers, nestedMatcher{matcher: matcher, baseDir: baseDir})
		case ".grepaiignore":
			content, err := read(path)
			if err != nil {
				if os.IsNotExist(err) {
					return nil
				}
				return fmt.Errorf("read grepaiignore %s: %w", path, err)
			}
			matcher, _, err := compileGrepaiIgnoreContent(content)
			if err != nil {
				return fmt.Errorf("parse grepaiignore %s: %w", path, err)
			}
			matcher.baseDir = baseDir
			grepaiMatchers = append(grepaiMatchers, matcher)
		}
		return nil
	})
	return gitMatchers, grepaiMatchers, unreadable, err
}

func retainedNestedMatchers(current []nestedMatcher, unreadable []string) []nestedMatcher {
	var kept []nestedMatcher
	for _, matcher := range current {
		if inAnyIgnoreSubtree(matcher.baseDir, unreadable) {
			kept = append(kept, matcher)
		}
	}
	return kept
}

func retainedGrepaiMatchers(current []grepaiMatcher, unreadable []string) []grepaiMatcher {
	var kept []grepaiMatcher
	for _, matcher := range current {
		if inAnyIgnoreSubtree(matcher.baseDir, unreadable) {
			kept = append(kept, matcher)
		}
	}
	return kept
}

func inAnyIgnoreSubtree(baseDir string, roots []string) bool {
	for _, root := range roots {
		if inIgnoreSubtree(baseDir, root) {
			return true
		}
	}
	return false
}

func replaceNestedMatchers(current []nestedMatcher, relRoot string, replacements []nestedMatcher) []nestedMatcher {
	kept := current[:0]
	for _, matcher := range current {
		if !inIgnoreSubtree(matcher.baseDir, relRoot) {
			kept = append(kept, matcher)
		}
	}
	return append(kept, replacements...)
}

func replaceGrepaiMatchers(current []grepaiMatcher, relRoot string, replacements []grepaiMatcher) []grepaiMatcher {
	kept := current[:0]
	for _, matcher := range current {
		if !inIgnoreSubtree(matcher.baseDir, relRoot) {
			kept = append(kept, matcher)
		}
	}
	return append(kept, replacements...)
}

func inIgnoreSubtree(baseDir, relRoot string) bool {
	return baseDir == relRoot || strings.HasPrefix(baseDir, relRoot+string(filepath.Separator))
}
