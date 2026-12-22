package ac3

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

func TestAC3JSONReportBuilder(t *testing.T) {
	oldVersion := version
	SetVersion("1.2.3-test")
	t.Cleanup(func() { version = oldVersion })

	results := []report.Result{
		{
			Path: "/lib/a.mkv", Status: report.StatusDone,
			BytesBefore: 1000, BytesAfter: 1200,
			Output: "/lib/a.mkv", Backup: "/lib/a.mkv.old",
			Details: []string{"append AC3 640k for audio #0 (dts, lang 'eng')"},
		},
		{
			Path: "/lib/b.mkv", Status: report.StatusSkipped,
			ReasonCode: report.ReasonNothingToConvert, Reason: "nothing to convert",
		},
		{
			Path: "/lib/c.mkv", Status: report.StatusSkipped,
			ReasonCode: report.ReasonIgnored, Reason: "ignored",
		},
		{
			Path: "/lib/d.mkv", Status: report.StatusFailed,
			Error: "failed to convert",
		},
	}
	doc := buildJSONReport(&Config{Target: "/lib"}, results, 2500*time.Millisecond)
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got["schema_version"] != float64(1) || got["version"] != "1.2.3-test" ||
		got["command"] != "ac3" || got["dry_run"] != false || got["target"] != "/lib" {
		t.Errorf("root fields = %v", got)
	}
	if got["elapsed_seconds"] != 2.5 {
		t.Errorf("elapsed_seconds = %v", got["elapsed_seconds"])
	}
	sum := got["summary"].(map[string]any)
	wantSummary := map[string]float64{"done": 1, "skipped": 2, "failed": 1, "bytes_in": 1000, "bytes_out": 1200}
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
		first["bytes_before"] != float64(1000) || first["bytes_after"] != float64(1200) {
		t.Errorf("done entry = %v", first)
	}
	second := files[1].(map[string]any)
	if second["status"] != "skipped" || second["reason_code"] != "nothing_to_convert" {
		t.Errorf("skip entry = %v", second)
	}
	fourth := files[3].(map[string]any)
	if fourth["status"] != "failed" || fourth["error"] != "failed to convert" {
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

func TestAC3JSONRunAll(t *testing.T) {
	dir := t.TempDir()
	goodFile := filepath.Join(dir, "a-good.mkv")
	validFile := filepath.Join(dir, "b-valid.mkv")
	ignoredFile := filepath.Join(dir, "c-ignore-me.mkv")
	writeFile(t, goodFile, 1_000_000)
	writeFile(t, validFile, 1000)
	writeFile(t, ignoredFile, 100)

	validJSON := fmt.Sprintf(`{"streams":[%s,%s],"format":{"duration":"600.0","size":"1000","bit_rate":"1"}}`,
		audioJSON("dts", "eng", "", "1536000", 6),
		audioJSON("ac3", "eng", "", "640000", 6))
	ff := &fakeFF{probeFor: func(src string) (string, bool) {
		switch filepath.Base(src) {
		case "a-good.mkv":
			return mixedJSON(), true
		case "b-valid.mkv":
			return validJSON, true
		}
		if strings.HasSuffix(filepath.Base(src), ".tmp") {
			return remuxJSON(5, 3), true
		}
		return mixedJSON(), true
	}, encSize: 1_200_000}
	human := &bytes.Buffer{}
	jsonBuf := &bytes.Buffer{}
	cfg := &Config{Target: dir, MinBR: 448000, Ignores: []string{"ignore-me"}, JSON: true}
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
	if doc["command"] != "ac3" || doc["dry_run"] != false {
		t.Errorf("root = %v", doc)
	}
	files := doc["files"].([]any)
	if len(files) != 3 {
		t.Fatalf("files = %d, want 3: %s", len(files), jsonBuf.String())
	}
	first := files[0].(map[string]any)
	if first["path"] != goodFile || first["status"] != "done" ||
		first["output"] != goodFile || first["backup"] != goodFile+".old" ||
		first["bytes_before"] != float64(1_000_000) || first["bytes_after"] != float64(1_200_000) {
		t.Errorf("good entry = %v", first)
	}
	details := first["details"].([]any)
	if len(details) != 2 {
		t.Errorf("details = %v, want 2 plan lines", details)
	}
	second := files[1].(map[string]any)
	if second["path"] != validFile || second["status"] != "skipped" || second["reason_code"] != "nothing_to_convert" {
		t.Errorf("valid entry = %v", second)
	}
	third := files[2].(map[string]any)
	if third["path"] != ignoredFile || third["status"] != "skipped" || third["reason_code"] != "ignored" {
		t.Errorf("ignored entry = %v", third)
	}
	sum := doc["summary"].(map[string]any)
	if sum["done"] != float64(1) || sum["skipped"] != float64(2) || sum["failed"] != float64(0) ||
		sum["bytes_in"] != float64(1_000_000) || sum["bytes_out"] != float64(1_200_000) {
		t.Errorf("summary = %v", sum)
	}
}
