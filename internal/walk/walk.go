// Package walk discovers media files under a directory.
package walk

import (
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Extensions lists the media file extensions the walk picks up: the
// library containers (mkv, mp4) plus the camera/dump formats the retired
// bash hevc-convert.sh handled (.mts, .avi, .mpg, ...).
var Extensions = []string{".mkv", ".mp4", ".avi", ".mpg", ".mpeg", ".mts", ".m2ts", ".mov", ".ts", ".wmv"}

// ImageExtensions lists the still-picture extensions the walk picks up:
// the poster/fanart formats a media library carries. Animated formats
// (.gif) stay out — a single-frame signature would misrepresent them.
var ImageExtensions = []string{".jpg", ".jpeg", ".png", ".webp", ".bmp", ".tif", ".tiff"}

// hasNoMedia reports whether dir carries a .nomedia marker file (Kodi
// convention for excluding a folder from media scans).
func hasNoMedia(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, ".nomedia"))
	return err == nil && !info.IsDir()
}

// IsMedia reports whether a file extension (compared case-insensitively)
// is a media extension the walk picks up.
func IsMedia(ext string) bool {
	ext = strings.ToLower(ext)
	for _, e := range Extensions {
		if ext == e {
			return true
		}
	}
	return false
}

// IsImage reports whether a file extension (compared case-insensitively)
// is a still-picture extension the walk picks up.
func IsImage(ext string) bool {
	ext = strings.ToLower(ext)
	for _, e := range ImageExtensions {
		if ext == e {
			return true
		}
	}
	return false
}

// Media returns the paths of media files under dir (case-insensitive on
// the extensions), excluding hidden entries and AppleDouble files; .old
// backups never match because the path must end in a media extension. The
// result is sorted for a deterministic order. Unreadable subdirectories are
// logged and skipped, not fatal (like find); only an unreadable root fails.
func Media(dir string) ([]string, error) {
	return walkAll(dir, func(path string, _ fs.DirEntry) bool {
		return IsMedia(filepath.Ext(path))
	})
}

// Images returns the paths of still-picture files under dir with the same
// rules as Media: case-insensitive extensions, ._ files and .old backups
// excluded, sorted.
func Images(dir string) ([]string, error) {
	return walkAll(dir, func(path string, _ fs.DirEntry) bool {
		return IsImage(filepath.Ext(path))
	})
}

// OldFiles returns the paths of .old backup files under dir (files whose
// name ends in ".old", case-sensitive — the tool only ever creates
// lowercase), excluding AppleDouble ._ files. The result is sorted for a
// deterministic order. Unreadable subdirectories are logged and skipped,
// not fatal (like find); only an unreadable root fails.
func OldFiles(dir string) ([]string, error) {
	return walkAll(dir, func(path string, _ fs.DirEntry) bool {
		return strings.HasSuffix(filepath.Base(path), ".old")
	})
}

// walkAll runs filepath.WalkDir over dir with the shared error policy and
// collects the paths the matcher accepts, sorted; hidden entries (dot
// names, including AppleDouble ._ files) and directories marked with a
// .nomedia file are skipped (below the target root; a hidden root itself
// is walked normally). Unreadable subdirectories are logged and skipped,
// not fatal (like find), only an unreadable root fails.
func walkAll(dir string, match func(path string, d fs.DirEntry) bool) ([]string, error) {
	var paths []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == dir {
				return err
			}
			slog.Warn("skipping unreadable path", "path", path, "err", err)
			return nil
		}
		if path != dir {
			if strings.HasPrefix(filepath.Base(path), ".") {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() && hasNoMedia(path) {
				return filepath.SkipDir
			}
		}
		if d.IsDir() {
			return nil
		}
		if match(path, d) {
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("cannot walk %s: %w", dir, err)
	}
	sort.Strings(paths)
	return paths, nil
}
