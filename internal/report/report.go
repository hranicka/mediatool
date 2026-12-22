// Package report builds the shared -json document of the library-touching
// commands (convert, clean, ac3): run metadata, summary totals derived from
// the per-file results and stable snake_case file entries.
package report

import (
	"encoding/json"
	"io"
	"time"
)

// SchemaVersion identifies the -json document contract.
const SchemaVersion = 1

// Per-file statuses in the -json report.
const (
	StatusDone        = "done"
	StatusWouldChange = "would_change"
	StatusSkipped     = "skipped"
	StatusFailed      = "failed"
)

// Stable machine-readable reason codes shared by the -json reports.
const (
	ReasonIgnored              = "ignored"
	ReasonProbeError           = "probe_error"
	ReasonNoUsableVideo        = "no_usable_video"
	ReasonMultipleVideoStreams = "multiple_video_streams"
	ReasonDolbyVision          = "dolby_vision"
	ReasonNotConvertibleCodec  = "not_convertible_codec"
	ReasonBackupExists         = "backup_exists"
	ReasonOutputExists         = "output_exists"
	ReasonAlreadyChromecast    = "already_chromecast"
	ReasonBroadcastContainer   = "broadcast_container"
	ReasonNoRealVideo          = "no_real_video"
	ReasonNothingToRemove      = "nothing_to_remove"
	ReasonNothingToConvert     = "nothing_to_convert"
	ReasonOther                = "other"
)

// Result is one processed file's outcome recorded by a command.
type Result struct {
	Path        string
	Status      string
	ReasonCode  string
	Reason      string
	BytesBefore int64
	BytesAfter  int64
	Output      string
	Backup      string
	Details     []string
	Error       string
}

// Document is the top-level -json report.
type Document struct {
	SchemaVersion int     `json:"schema_version"`
	Version       string  `json:"version"`
	Command       string  `json:"command"`
	DryRun        bool    `json:"dry_run"`
	Target        string  `json:"target"`
	Elapsed       float64 `json:"elapsed_seconds"`
	Summary       Summary `json:"summary"`
	Files         []File  `json:"files"`
}

// Summary aggregates the run's per-file outcomes.
type Summary struct {
	Done     int   `json:"done"`
	Skipped  int   `json:"skipped"`
	Failed   int   `json:"failed"`
	BytesIn  int64 `json:"bytes_in"`
	BytesOut int64 `json:"bytes_out"`
}

// File is one processed file entry.
type File struct {
	Path        string   `json:"path"`
	Status      string   `json:"status"`
	ReasonCode  string   `json:"reason_code"`
	Reason      string   `json:"reason"`
	BytesBefore int64    `json:"bytes_before"`
	BytesAfter  int64    `json:"bytes_after"`
	Output      string   `json:"output"`
	Backup      string   `json:"backup"`
	Details     []string `json:"details"`
	Error       string   `json:"error"`
}

// Build assembles the report document from a command's per-file results.
// Dry-run plans count as done in the summary (matching the human tallies)
// and only performed actions contribute to the byte totals.
func Build(version, command string, dryRun bool, target string, results []Result, elapsed time.Duration) Document {
	doc := Document{
		SchemaVersion: SchemaVersion,
		Version:       version,
		Command:       command,
		DryRun:        dryRun,
		Target:        target,
		Elapsed:       elapsed.Seconds(),
		Files:         make([]File, 0, len(results)),
	}
	for _, r := range results {
		details := r.Details
		if details == nil {
			details = []string{}
		}
		doc.Files = append(doc.Files, File{
			Path:        r.Path,
			Status:      r.Status,
			ReasonCode:  r.ReasonCode,
			Reason:      r.Reason,
			BytesBefore: r.BytesBefore,
			BytesAfter:  r.BytesAfter,
			Output:      r.Output,
			Backup:      r.Backup,
			Details:     details,
			Error:       r.Error,
		})
		switch r.Status {
		case StatusDone:
			doc.Summary.Done++
			doc.Summary.BytesIn += r.BytesBefore
			doc.Summary.BytesOut += r.BytesAfter
		case StatusWouldChange:
			doc.Summary.Done++
		case StatusSkipped:
			doc.Summary.Skipped++
		case StatusFailed:
			doc.Summary.Failed++
		}
	}
	return doc
}

// Write encodes the document as one JSON value.
func Write(w io.Writer, doc Document) error {
	return json.NewEncoder(w).Encode(doc)
}
