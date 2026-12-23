package walk

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIsMedia(t *testing.T) {
	for _, ext := range Extensions {
		if !IsMedia(ext) {
			t.Errorf("IsMedia(%q) must be true", ext)
		}
		if !IsMedia(strings.ToUpper(ext)) {
			t.Errorf("IsMedia(%q) must be case-insensitive", ext)
		}
	}
	for _, ext := range []string{"", ".txt", ".nfo", ".jpg"} {
		if IsMedia(ext) {
			t.Errorf("IsMedia(%q) must be false", ext)
		}
	}
}

func TestIsImage(t *testing.T) {
	for _, ext := range ImageExtensions {
		if !IsImage(ext) {
			t.Errorf("IsImage(%q) must be true", ext)
		}
		if !IsImage(strings.ToUpper(ext)) {
			t.Errorf("IsImage(%q) must be case-insensitive", ext)
		}
		if IsMedia(ext) {
			t.Errorf("IsImage(%q) must not be a media extension", ext)
		}
	}
	for _, ext := range []string{"", ".txt", ".nfo", ".mkv", ".gif"} {
		if IsImage(ext) {
			t.Errorf("IsImage(%q) must be false", ext)
		}
	}
}

func TestImages(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "fanart")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	files := []string{
		"poster.jpg",
		filepath.Join("fanart", "cover.PNG"), // case-insensitive - picked up
		"disc.png.old",                       // backup - excluded
		"anim.gif",                           // animated - excluded
		"notes.txt",                          // not a picture - excluded
		"._poster.jpg",                       // AppleDouble - excluded
		"movie.mkv",                          // video - excluded
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	got, err := Images(dir)
	if err != nil {
		t.Fatalf("Images: %v", err)
	}
	want := []string{
		filepath.Join(dir, "fanart", "cover.PNG"),
		filepath.Join(dir, "poster.jpg"),
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestImagesMissingDir(t *testing.T) {
	if _, err := Images(filepath.Join(t.TempDir(), "nope")); err == nil {
		t.Fatal("expected error for missing directory")
	}
}

func TestMedia(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "season 1")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	files := []string{
		"a.mkv",
		"c.mp4",
		filepath.Join("season 1", "b.MKV"),
		filepath.Join("season 1", "._hidden.mkv"), // AppleDouble - excluded
		"movie.mkv.old",  // backup - excluded
		"notes.txt",      // not media - excluded
		"clip.mts",       // camera format - picked up
		"cam.AVI",        // camera format, case-insensitive
		"movie.m2ts.old", // camera-format backup - excluded
		"e.txt.mts",      // media extension wins over the stem
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	got, err := Media(dir)
	if err != nil {
		t.Fatalf("Media: %v", err)
	}
	want := []string{
		filepath.Join(dir, "a.mkv"),
		filepath.Join(dir, "c.mp4"),
		filepath.Join(dir, "cam.AVI"),
		filepath.Join(dir, "clip.mts"),
		filepath.Join(dir, "e.txt.mts"),
		filepath.Join(sub, "b.MKV"),
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestMediaMissingDir(t *testing.T) {
	if _, err := Media(filepath.Join(t.TempDir(), "nope")); err == nil {
		t.Fatal("expected error for missing directory")
	}
}

func TestOldFiles(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "season 1")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	files := []string{
		"movie.mkv.old",                          // backup - picked up
		filepath.Join("season 1", "show.ts.old"), // camera-format backup - picked up
		"SHOW.MKV.OLD",                           // uppercase suffix is not the tool's convention - excluded
		"a.mkv",                                  // media - excluded
		"notes.old.bak",                          // .old must be the suffix - excluded
		"._movie.mkv.old",                        // AppleDouble - excluded
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	got, err := OldFiles(dir)
	if err != nil {
		t.Fatalf("OldFiles: %v", err)
	}
	want := []string{
		filepath.Join(dir, "movie.mkv.old"),
		filepath.Join(sub, "show.ts.old"),
	}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestOldFilesMissingDir(t *testing.T) {
	if _, err := OldFiles(filepath.Join(t.TempDir(), "nope")); err == nil {
		t.Fatal("expected error for missing directory")
	}
}

func TestMediaSkipsUnreadableSubdir(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "locked")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	okFile := filepath.Join(dir, "ok.mkv")
	if err := os.WriteFile(okFile, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sub, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sub, 0o755) })

	got, err := Media(dir)
	if err != nil {
		t.Fatalf("unreadable subdirectory must not abort the scan: %v", err)
	}
	if len(got) != 1 || got[0] != okFile {
		t.Errorf("got %v, want [%s]", got, okFile)
	}
}

func TestMediaSkipsHiddenAndNoMediaDirs(t *testing.T) {
	dir := t.TempDir()
	for _, d := range []string{".deleted", ".mm-trash", "normal", "marked", "root-marked"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{
		filepath.Join(".deleted", "old.mkv"),
		filepath.Join(".mm-trash", "backup.mkv"),
		filepath.Join("normal", "ok.mkv"),
		".hidden.mkv",
		filepath.Join("marked", ".nomedia"),
		filepath.Join("marked", "marked.mkv"),
		filepath.Join("root-marked", ".nomedia"),
	} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, err := Media(dir)
	if err != nil {
		t.Fatalf("Media: %v", err)
	}
	want := []string{filepath.Join(dir, "normal", "ok.mkv")}
	if len(got) != len(want) || got[0] != want[0] {
		t.Fatalf("got %v, want %v", got, want)
	}
}
