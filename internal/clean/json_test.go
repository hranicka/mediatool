package clean

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hranicka/mediatool/internal/report"
)

func TestCleanJSONReportBuilder(t *testing.T) {
	oldVersion := version
	SetVersion("1.2.3-test")
	t.Cleanup(func() { version = oldVersion })

	results := []report.Result{
		{
			Path: "/lib/a.mkv", Status: report.StatusDone,
			BytesBefore: 1000, BytesAfter: 800,
			Output: "/lib/a.mkv", Backup: "/lib/a.mkv.old",
			Details: []string{"remove audio #1 (dts, lang 'ger')"},
		},
		{
			Path: "/lib/b.mkv", Status: report.StatusSkipped,
			ReasonCode: report.ReasonNothingToRemove, Reason: "nothing to remove",
		},
		{
			Path: "/lib/c.mkv", Status: report.StatusSkipped,
			ReasonCode: report.ReasonIgnored, Reason: "ignored",
		},
		{
			Path: "/lib/d.mkv", Status: report.StatusFailed,
			Error: "failed to clean",
		},
	}
	doc := buildJSONReport(&Config{Target: "/lib"}, results, 1500*time.Millisecond)
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got["schema_version"] != float64(1) || got["version"] != "1.2.3-test" ||
		got["command"] != "clean" || got["dry_run"] != false || got["target"] != "/lib" {
		t.Errorf("root fields = %v", got)
	}
	if got["elapsed_seconds"] != 1.5 {
		t.Errorf("elapsed_seconds = %v", got["elapsed_seconds"])
	}
	sum := got["summary"].(map[string]any)
	wantSummary := map[string]float64{"done": 1, "skipped": 2, "failed": 1, "bytes_in": 1000, "bytes_out": 800}
	for k, want := range wantSummary {
		if sum[k] != want {
			t.Errorf("summary.%s = %v, want %v", k, sum[k], want)
		}
	}
	files := got["files"].([]any)
	if len(files) != 4 {
		t.Fatalf("files = %d, want 4", len(files))
	}
	first := files[0].(map[string]any)
	for _, key := range []string{"path", "status", "reason_code", "reason", "bytes_before", "bytes_after", "output", "backup", "details", "error"} {
		if _, ok := first[key]; !ok {
			t.Errorf("file entry missing %q: %v", key, first)
		}
	}
	if first["status"] != "done" || first["backup"] != "/lib/a.mkv.old" ||
		first["bytes_before"] != float64(1000) || first["bytes_after"] != float64(800) {
		t.Errorf("done entry = %v", first)
	}
	second := files[1].(map[string]any)
	if second["status"] != "skipped" || second["reason_code"] != "nothing_to_remove" {
		t.Errorf("skip entry = %v", second)
	}
	fourth := files[3].(map[string]any)
	if fourth["status"] != "failed" || fourth["error"] != "failed to clean" {
		t.Errorf("failed entry = %v", fourth)
	}
	if details, ok := fourth["details"].([]any); !ok || len(details) != 0 {
		t.Errorf("details must be an empty array, got %v", fourth["details"])
	}

	dry := buildJSONReport(&Config{Target: "/lib", DryRun: true}, nil, 0)
	if !dry.DryRun || dry.Files == nil {
		t.Errorf("dry-run report = %+v", dry)
	}
}

func TestCleanJSONRunAll(t *testing.T) {
	dir := t.TempDir()
	cleanFile := filepath.Join(dir, "a-clean.mkv")
	goodFile := filepath.Join(dir, "b-good.mkv")
	ignoredFile := filepath.Join(dir, "c-ignore-me.mkv")
	writeFile(t, cleanFile, 1000)
	writeFile(t, goodFile, 1_000_000)
	writeFile(t, ignoredFile, 100)

	cleanJSON := fmt.Sprintf(`{"streams":[%s,%s,%s],"format":{"duration":"600.0","size":"1000","bit_rate":"1"}}`,
		streamJSON("h264", "video", "", ""),
		streamJSON("ac3", "audio", "ces", ""),
		streamJSON("subrip", "subtitle", "eng", ""),
	)
	ff := &fakeFF{probeFor: func(src string) (string, bool) {
		switch filepath.Base(src) {
		case "a-clean.mkv":
			return cleanJSON, true
		case "b-good.mkv":
			return libraryJSON(), true
		}
		if strings.HasSuffix(filepath.Base(src), ".tmp") {
			return remuxJSON(1, 2), true
		}
		return libraryJSON(), true
	}, remuxSize: 500_000}
	human := &bytes.Buffer{}
	jsonBuf := &bytes.Buffer{}
	cfg := &Config{
		Target: dir, Langs: "cs,en", Ignores: []string{"ignore-me"}, JSON: true,
	}
	tl := newTestTool(t, dir, ff, cfg, human)
	tl.jsonOut = jsonBuf
	if err := tl.runAll(); err != nil {
		t.Fatalf("runAll: %v", err)
	}
	if strings.Contains(human.String(), `"schema_version"`) {
		t.Errorf("JSON leaked into the human/reporter stream: %s", human.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(jsonBuf.Bytes(), &doc); err != nil {
		t.Fatalf("stdout is not one JSON document: %q: %v", jsonBuf.String(), err)
	}
	if doc["command"] != "clean" || doc["dry_run"] != false {
		t.Errorf("root = %v", doc)
	}
	files := doc["files"].([]any)
	if len(files) != 3 {
		t.Fatalf("files = %d, want 3: %s", len(files), jsonBuf.String())
	}
	first := files[0].(map[string]any)
	if first["path"] != cleanFile || first["status"] != "skipped" || first["reason_code"] != "nothing_to_remove" {
		t.Errorf("clean file entry = %v", first)
	}
	second := files[1].(map[string]any)
	if second["path"] != goodFile || second["status"] != "done" ||
		second["output"] != goodFile || second["backup"] != goodFile+".old" ||
		second["bytes_before"] != float64(1_000_000) || second["bytes_after"] != float64(500_000) {
		t.Errorf("good entry = %v", second)
	}
	details := second["details"].([]any)
	if len(details) != 3 {
		t.Errorf("details = %v, want 3 plan lines", details)
	}
	third := files[2].(map[string]any)
	if third["path"] != ignoredFile || third["status"] != "skipped" || third["reason_code"] != "ignored" {
		t.Errorf("ignored entry = %v", third)
	}
	sum := doc["summary"].(map[string]any)
	if sum["done"] != float64(1) || sum["skipped"] != float64(2) || sum["failed"] != float64(0) ||
		sum["bytes_in"] != float64(1_000_000) || sum["bytes_out"] != float64(500_000) {
		t.Errorf("summary = %v", sum)
	}
}

func TestCleanJSONFailureStillEmitsJSON(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "bad.mkv")
	writeFile(t, src, 1_000_000)
	ff := &fakeFF{
		probeFor:  func(string) (string, bool) { return libraryJSON(), true },
		streamErr: fmt.Errorf("boom"),
	}
	human := &bytes.Buffer{}
	jsonBuf := &bytes.Buffer{}
	tl := newTestTool(t, dir, ff, &Config{Target: dir, Langs: "cs,en", JSON: true}, human)
	tl.jsonOut = jsonBuf
	if err := tl.runAll(); err == nil {
		t.Fatal("runAll must return an error when a file failed")
	}
	var doc map[string]any
	if err := json.Unmarshal(jsonBuf.Bytes(), &doc); err != nil {
		t.Fatalf("JSON must be emitted before returning: %q: %v", jsonBuf.String(), err)
	}
	entry := doc["files"].([]any)[0].(map[string]any)
	if entry["status"] != "failed" || entry["error"] == "" {
		t.Errorf("failed entry = %v", entry)
	}
}
