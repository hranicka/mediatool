// Package ignore loads and matches the dot ignore files guarding the media
// library: one plain substring per line, matched case-insensitively against
// the full path (directories and file names both count), mediatool
// semantics.
package ignore

import (
	"bufio"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// sharedFiles are read for every subcommand.
var sharedFiles = []string{".mediatool-ignore"}

// commandFiles are the per-command ignore lists: a path can be excluded
// from one command (e.g. "not to clean") while still being processed by
// the others (e.g. re-encode). dup and dedup have no per-command file;
// only the shared file and -i apply.
var commandFiles = map[string]string{
	"convert": ".mediatool-convert-ignore",
	"clean":   ".mediatool-clean-ignore",
	"ac3":     ".mediatool-ac3-ignore",
	"enhance": ".mediatool-enhance-ignore",
	"align":   ".mediatool-align-ignore",
}

// legacyCommandFiles are the retired pre-2.0 per-command names, kept for
// back compatibility; every hit produces a rename warning.
var legacyCommandFiles = map[string]string{
	"convert": ".hevcconverter-ignore",
	"clean":   ".cleaner-ignore",
	"ac3":     ".ac3converter-ignore",
	"enhance": ".enhance-ignore",
}

type nameKind struct {
	name   string
	legacy bool
}

// scope lazily loads ignore files found in directories below the target
// directory during a directory walk, so an ignore file in any media folder
// governs the files beneath it (flat hierarchy, like gitignore).
type scope struct {
	root  string
	names []nameKind
	mu    sync.Mutex
	dirs  map[string][]string
}

// List is a set of substring entries matched literally (case-insensitively)
// against full paths.
type List struct {
	entries []string
	scopes  []*scope
}

// Load returns the ignore list for a subcommand: the shared file plus the
// command's own file (new and legacy names), looked up in dir **and every
// ancestor directory up to the filesystem root** (like a flat gitignore
// hierarchy), plus the extra CLI entries. Ignore files in directories below
// dir are loaded lazily for paths beneath them. Missing files are the normal
// case; the second return value holds one deprecation warning per legacy
// file found.
func Load(dir, tool string, extra []string) (List, []string) {
	names := []nameKind{{sharedFiles[0], false}}
	if cmd, ok := commandFiles[tool]; ok {
		names = append(names, nameKind{cmd, false})
	}
	if cmd, ok := legacyCommandFiles[tool]; ok {
		names = append(names, nameKind{cmd, true})
	}

	l := List{scopes: []*scope{{root: dir, names: names, dirs: map[string][]string{}}}}
	var warnings []string
	for d := dir; ; d = filepath.Dir(d) {
		for _, nk := range names {
			path := filepath.Join(d, nk.name)
			if l.readFile(path) && nk.legacy {
				warnings = append(warnings, fmt.Sprintf(
					"deprecated ignore file %s found - rename it to %s",
					path, filepath.Join(d, commandFiles[tool])))
			}
		}
		if d == filepath.Dir(d) {
			break // reached the root
		}
	}
	l.entries = append(l.entries, extra...)
	slog.Debug("ignore list", "tool", tool, "dir", dir, "entries", l.entries)
	return l, warnings
}

// loadDir reads and caches the ignore files of one descendant directory.
func (s *scope) loadDir(dir string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if entries, ok := s.dirs[dir]; ok {
		return entries
	}
	var entries []string
	for _, nk := range s.names {
		entries = append(entries, readEntries(filepath.Join(dir, nk.name))...)
	}
	s.dirs[dir] = entries
	return entries
}

func readEntries(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	var out []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(strings.TrimPrefix(scanner.Text(), "\ufeff"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	return out
}

// readFile loads one ignore file; reports whether it exists.
func (l *List) readFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(strings.TrimPrefix(scanner.Text(), "\ufeff"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		l.entries = append(l.entries, line)
	}
	return true
}

func containsEntry(path string, entries []string) bool {
	lowerPath := strings.ToLower(path)
	for _, e := range entries {
		if strings.Contains(lowerPath, strings.ToLower(e)) {
			return true
		}
	}
	return false
}

// matches reports whether path lies under the scope root and carries an
// entry from any ignore file in its ancestor directories below the root.
func (s *scope) matches(path string) bool {
	rel, err := filepath.Rel(s.root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	dir := filepath.Dir(path)
	if dir == s.root {
		return false
	}
	var dirs []string
	for d := dir; d != s.root; d = filepath.Dir(d) {
		relDir, rerr := filepath.Rel(s.root, d)
		if rerr != nil || relDir == ".." || strings.HasPrefix(relDir, ".."+string(filepath.Separator)) || filepath.IsAbs(relDir) {
			return false
		}
		dirs = append(dirs, d)
		if parent := filepath.Dir(d); parent == d {
			break
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		if containsEntry(path, s.loadDir(dirs[i])) {
			return true
		}
	}
	return false
}

// Match reports whether any entry occurs in the path (literal substring,
// case-insensitive, no globbing).
func (l List) Match(path string) bool {
	if containsEntry(path, l.entries) {
		return true
	}
	for _, s := range l.scopes {
		if s.matches(path) {
			return true
		}
	}
	return false
}

// Len returns the number of entries.
func (l List) Len() int { return len(l.entries) }

// Merge returns a list carrying the entries of both lists (deduplicated);
// batch commands reading two directory trees union their ignore chains.
func (l List) Merge(other List) List {
	seen := make(map[string]bool, len(l.entries)+len(other.entries))
	out := List{
		entries: make([]string, 0, len(l.entries)+len(other.entries)),
		scopes:  append(append([]*scope{}, l.scopes...), other.scopes...),
	}
	for _, e := range append(append([]string{}, l.entries...), other.entries...) {
		if seen[e] {
			continue
		}
		seen[e] = true
		out.entries = append(out.entries, e)
	}
	return out
}
