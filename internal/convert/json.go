package convert

import (
	"log/slog"
	"os"
	"time"

	"github.com/hranicka/mediatool/internal/report"
)

// version is the tool version reported by -json; main sets it from its
// build-time value.
var version = "dev"

// SetVersion records the tool version for the -json document (main passes
// the build-time value; an empty string keeps the default).
func SetVersion(v string) {
	if v != "" {
		version = v
	}
}

// buildJSONReport assembles the convert -json document from the run's
// per-file results; it is pure so tests can assert the shape without
// ffmpeg.
func buildJSONReport(cfg *Config, results []report.Result, elapsed time.Duration) report.Document {
	return report.Build(version, "convert", cfg.DryRun, cfg.Dir, results, elapsed)
}

// reportJSON encodes the -json document to stdout by default.
func (t *tool) reportJSON(elapsed time.Duration) {
	doc := buildJSONReport(t.cfg, t.results, elapsed)
	w := t.jsonOut
	if w == nil {
		w = os.Stdout
	}
	if err := report.Write(w, doc); err != nil {
		slog.Warn("cannot write the JSON report", "err", err)
	}
}
