package convert

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hranicka/mediatool/internal/encoders"
	"github.com/hranicka/mediatool/internal/report"
)

func TestConvertJSONReportBuilder(t *testing.T) {
	oldVersion := version
	SetVersion("1.2.3-test")
	t.Cleanup(func() { version = oldVersion })

	results := []report.Result{
		{
			Path: "/lib/a.mkv", Status: report.StatusDone,
			BytesBefore: 1000, BytesAfter: 500,
			Output: "/lib/a.mkv", Backup: "/lib/a.mkv.old",
			Details: []string{"plan: CQ 22 quality target"},
		},
		{
			Path: "/lib/b.mkv", Status: report.StatusWouldChange,
			BytesBefore: 2000, Output: "/lib/b.mkv",
			Details: []string{"plan: CQ 22 quality target"},
		},
		{
			Path: "/lib/c.mkv", Status: report.StatusSkipped,
			ReasonCode: report.ReasonNotConvertibleCodec,
			Reason:     "video codec is 'hevc', not convertible (want h264 or vc1)",
		},
		{
			Path: "/lib/d.mkv", Status: report.StatusFailed,
			Error: "failed to convert",
		},
	}
	doc := buildJSONReport(&Config{Dir: "/lib"}, results, 2*time.Second)
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got["schema_version"] != float64(1) || got["version"] != "1.2.3-test" ||
		got["command"] != "convert" || got["dry_run"] != false || got["target"] != "/lib" {
		t.Errorf("root fields = %v", got)
	}
	if got["elapsed_seconds"] != 2.0 {
		t.Errorf("elapsed_seconds = %v", got["elapsed_seconds"])
	}
	sum := got["summary"].(map[string]any)
	wantSummary := map[string]float64{"done": 2, "skipped": 1, "failed": 1, "bytes_in": 1000, "bytes_out": 500}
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
		first["bytes_before"] != float64(1000) || first["bytes_after"] != float64(500) {
		t.Errorf("done entry = %v", first)
	}
	second := files[1].(map[string]any)
	if second["status"] != "would_change" || second["backup"] != "" {
		t.Errorf("would_change entry = %v", second)
	}
	third := files[2].(map[string]any)
	if third["status"] != "skipped" || third["reason_code"] != "not_convertible_codec" ||
		!strings.Contains(third["reason"].(string), "not convertible") {
		t.Errorf("skipped entry = %v", third)
	}
	fourth := files[3].(map[string]any)
	if fourth["status"] != "failed" || fourth["error"] != "failed to convert" {
		t.Errorf("failed entry = %v", fourth)
	}
	if details, ok := fourth["details"].([]any); !ok || len(details) != 0 {
		t.Errorf("details must be an empty array, got %v", fourth["details"])
	}

	dry := buildJSONReport(&Config{Dir: "/lib", DryRun: true}, nil, 0)
	rawDry, _ := json.Marshal(dry)
	var gotDry map[string]any
	if err := json.Unmarshal(rawDry, &gotDry); err != nil {
		t.Fatal(err)
	}
	if gotDry["dry_run"] != true {
		t.Errorf("dry_run = %v, want true", gotDry["dry_run"])
	}
	if filesDry, ok := gotDry["files"].([]any); !ok || len(filesDry) != 0 {
		t.Errorf("empty run files = %v", gotDry["files"])
	}
}

func TestConvertJSONRunAll(t *testing.T) {
	scenario := func(t *testing.T) (dir, good, ignored, skip string, ff *fakeFF, cfg *Config) {
		dir = t.TempDir()
		good = filepath.Join(dir, "good.mkv")
		ignored = filepath.Join(dir, "ignore-me.mkv")
		skip = filepath.Join(dir, "skip.mkv")
		writeFile(t, good, 1000)
		writeFile(t, ignored, 100)
		writeFile(t, skip, 100)
		hevcSrc := videoJSON("hevc", "yuv420p", "")
		ff = &fakeFF{
			probeFor: func(src string) (string, bool) {
				if strings.HasSuffix(filepath.Base(src), ".tmp") {
					return jsonFor(600.0)(src)
				}
				if filepath.Base(src) == "skip.mkv" {
					return hevcSrc, true
				}
				return h264JSON, true
			},
			encSize: 500,
		}
		cfg = &Config{
			Dir: dir, Preset: "movie", Mode: encoders.ModeMovie, Codec: encoders.CodecHEVC, CQ: 26,
			Ignores: []string{"ignore-me"}, JSON: true,
		}
		return
	}

	t.Run("real run emits JSON", func(t *testing.T) {
		dir, good, ignored, skip, ff, cfg := scenario(t)
		human := &bytes.Buffer{}
		jsonBuf := &bytes.Buffer{}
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
		if doc["command"] != "convert" || doc["dry_run"] != false {
			t.Errorf("root = %v", doc)
		}
		files := doc["files"].([]any)
		if len(files) != 3 {
			t.Fatalf("files = %d, want 3: %s", len(files), jsonBuf.String())
		}
		first := files[0].(map[string]any)
		if first["path"] != good || first["status"] != "done" ||
			first["output"] != good || first["backup"] != good+".old" ||
			first["bytes_before"] != float64(1000) || first["bytes_after"] != float64(500) {
			t.Errorf("good entry = %v", first)
		}
		second := files[1].(map[string]any)
		if second["path"] != ignored || second["status"] != "skipped" || second["reason_code"] != "ignored" {
			t.Errorf("ignored entry = %v", second)
		}
		third := files[2].(map[string]any)
		if third["path"] != skip || third["status"] != "skipped" || third["reason_code"] != "not_convertible_codec" {
			t.Errorf("skip entry = %v", third)
		}
	})

	t.Run("dry run emits would_change", func(t *testing.T) {
		dir, good, _, _, ff, cfg := scenario(t)
		cfg.DryRun = true
		human := &bytes.Buffer{}
		jsonBuf := &bytes.Buffer{}
		tl := newTestTool(t, dir, ff, cfg, human)
		tl.jsonOut = jsonBuf
		if err := tl.runAll(); err != nil {
			t.Fatalf("runAll: %v", err)
		}
		if len(ff.encCalls) != 0 {
			t.Fatalf("dry run encoded %d times", len(ff.encCalls))
		}
		var doc map[string]any
		if err := json.Unmarshal(jsonBuf.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		if doc["dry_run"] != true {
			t.Errorf("dry_run = %v, want true", doc["dry_run"])
		}
		first := doc["files"].([]any)[0].(map[string]any)
		if first["path"] != good || first["status"] != "would_change" || first["backup"] != "" {
			t.Errorf("dry-run entry = %v", first)
		}
		details := first["details"].([]any)
		if len(details) == 0 || !strings.Contains(details[0].(string), "plan:") {
			t.Errorf("dry-run details = %v", details)
		}
		sum := doc["summary"].(map[string]any)
		if sum["done"] != float64(1) || sum["bytes_in"] != float64(0) || sum["bytes_out"] != float64(0) {
			t.Errorf("dry-run summary = %v", sum)
		}
	})

	t.Run("failed file still emits JSON before the error", func(t *testing.T) {
		dir := t.TempDir()
		bad := filepath.Join(dir, "bad.mkv")
		writeFile(t, bad, 1000)
		ff := &fakeFF{probeFor: jsonFor(600.0), encodeErr: fmt.Errorf("boom"), encStderr: "boom line\n"}
		human := &bytes.Buffer{}
		jsonBuf := &bytes.Buffer{}
		cfg := &Config{Dir: dir, Mode: encoders.ModeMovie, Codec: encoders.CodecHEVC, CQ: 26, JSON: true}
		tl := newTestTool(t, dir, ff, cfg, human)
		tl.jsonOut = jsonBuf
		if err := tl.runAll(); err == nil {
			t.Fatal("runAll must return an error when a file failed")
		}
		var doc map[string]any
		if err := json.Unmarshal(jsonBuf.Bytes(), &doc); err != nil {
			t.Fatalf("JSON must be emitted before returning: %q: %v", jsonBuf.String(), err)
		}
		files := doc["files"].([]any)
		if len(files) != 1 {
			t.Fatalf("files = %d, want 1", len(files))
		}
		entry := files[0].(map[string]any)
		if entry["status"] != "failed" || entry["error"] == "" {
			t.Errorf("failed entry = %v", entry)
		}
		sum := doc["summary"].(map[string]any)
		if sum["failed"] != float64(1) {
			t.Errorf("summary = %v", sum)
		}
	})
}
