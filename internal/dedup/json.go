package dedup

// The -json mode emits one machine-readable document on stdout instead of
// the human report. Its shape (stable, snake_case):
//
//	{
//	  "version": "2.2.0",              // tool version (omitted when unknown)
//	  "dir": "/media/movies",          // target directory
//	  "apply": false,                  // -apply ran
//	  "elapsed_seconds": 12.3,         // total run duration
//	  "summary": {
//	    "scanned": 812,                // probed items that entered the comparison
//	    "candidates": 790,             // duration-compatible items that were sampled
//	    "groups": 14,                  // duplicate groups found
//	    "reclaimable_bytes": 987654321,// total size of the non-keeper members
//	    "applied_renames": 23,         // -apply only: files renamed to .old
//	    "failed_groups": 1             // -apply only: groups that could not be applied
//	  },
//	  "groups": [
//	    {
//	      "index": 1,                  // 1-based, same numbering as the human report
//	      "match_fraction": 0.97,      // weakest connecting pair (null when unknown)
//	      "files": 2,
//	      "total_bytes": 123,
//	      "reclaimable_bytes": 45,
//	      "self_similar": true,        // low-detail members, matches may be spurious
//	      "members": [
//	        {
//	          "path": "/media/movies/a.mkv", // absolute path
//	          "keeper": true,                // suggested keeper (always exactly one)
//	          "is_image": false,             // still picture member
//	          "width": 1920, "height": 1080,
//	          "codec": "hevc",
//	          "duration_seconds": 7320.5,    // omitted for pictures and unknown durations
//	          "bytes": 8000000,
//	          "bitrate_kbps": 15000,         // max(container, video) bitrate — the ranking value
//	          "audio_channels": 6,
//	          "subtitles": 2,
//	          "hdr": "hdr10",                // sdr | hlg | hdr10 | hdr10_plus | dolby_vision
//	          "bit_depth": 10                // 0 omitted when unknown
//	        }
//	      ],
//	      "renames": [{"from": "/x/b.mp4", "to": "/x/b.mp4.old"}], // -apply successes
//	      "error": "..."               // -apply failure message (renames rolled back)
//	    }
//	  ]
//	}
//
// Unknown/absent values are omitted (zero fields) except match_fraction,
// which is null when no pair connects the group.

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/hranicka/mediatool/internal/vhash"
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

type jsonReport struct {
	Version  string      `json:"version,omitempty"`
	Dir      string      `json:"dir"`
	Apply    bool        `json:"apply"`
	ElapsedS float64     `json:"elapsed_seconds"`
	Summary  jsonSummary `json:"summary"`
	Groups   []jsonGroup `json:"groups"`
}

type jsonSummary struct {
	Scanned     int   `json:"scanned"`
	Candidates  int   `json:"candidates"`
	Groups      int   `json:"groups"`
	Reclaimable int64 `json:"reclaimable_bytes"`
	Applied     *int  `json:"applied_renames,omitempty"` // -apply only
	Failed      *int  `json:"failed_groups,omitempty"`   // -apply only
}

type jsonGroup struct {
	Index         int          `json:"index"`
	MatchFraction *float64     `json:"match_fraction"`
	Files         int          `json:"files"`
	TotalBytes    int64        `json:"total_bytes"`
	ReclaimBytes  int64        `json:"reclaimable_bytes"`
	SelfSimilar   bool         `json:"self_similar,omitempty"`
	Members       []jsonMember `json:"members"`
	Renames       []jsonRename `json:"renames,omitempty"` // -apply successes only
	Error         string       `json:"error,omitempty"`   // -apply failure message
}

type jsonMember struct {
	Path          string  `json:"path"`
	Keeper        bool    `json:"keeper"`
	IsImage       bool    `json:"is_image,omitempty"`
	Width         int     `json:"width,omitempty"`
	Height        int     `json:"height,omitempty"`
	Codec         string  `json:"codec,omitempty"`
	Duration      float64 `json:"duration_seconds,omitempty"` // seconds; pictures and unknown durations omit it
	Bytes         int64   `json:"bytes"`
	BitrateKbps   int64   `json:"bitrate_kbps,omitempty"` // max(container, video) bitrate — the ranking value
	AudioChannels int     `json:"audio_channels,omitempty"`
	Subtitles     int     `json:"subtitles,omitempty"`
	HDR           string  `json:"hdr"`
	BitDepth      int     `json:"bit_depth,omitempty"` // 0 when unknown
}

type jsonRename struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// hdrName maps the internal HDR rank (see hdrRank) to its stable label.
func hdrName(rank int) string {
	switch rank {
	case 1:
		return "hlg"
	case 2:
		return "hdr10"
	case 3:
		return "hdr10_plus"
	case 4:
		return "dolby_vision"
	default:
		return "sdr"
	}
}

// jsonMemberFor renders one group member; members[0] of a sorted group is
// the suggested keeper.
func jsonMemberFor(it item, keeper bool) jsonMember {
	path := it.path
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	jm := jsonMember{
		Path:          path,
		Keeper:        keeper,
		IsImage:       it.isImage,
		Width:         it.width,
		Height:        it.height,
		Codec:         it.codec,
		Bytes:         it.size,
		BitrateKbps:   int64(max(it.overallBitRate, it.videoBitRate)) / 1000,
		AudioChannels: it.audioChannels,
		Subtitles:     it.subtitles,
		HDR:           hdrName(it.hdr),
		BitDepth:      it.bitDepth,
	}
	if it.hasDur && !it.isImage {
		jm.Duration = it.duration
	}
	return jm
}

// buildJSONReport assembles the -json document from the run's results; it
// is pure so the tests can assert the shape without ffmpeg.
func buildJSONReport(cfg *Config, items []item, groups [][]int, pairs [][2]int, scanned, candidates int, ap *applyResult, elapsed time.Duration) jsonReport {
	doc := jsonReport{
		Version:  version,
		ElapsedS: elapsed.Seconds(),
		Groups:   []jsonGroup{},
	}
	if cfg != nil {
		doc.Apply = cfg.Apply
		doc.Dir = cfg.Dir
	}
	doc.Summary.Scanned = scanned
	doc.Summary.Candidates = candidates
	doc.Summary.Groups = len(groups)

	maxBits := 0
	if cfg != nil {
		maxBits = int(cfg.MaxDist * vhash.HashLen * 8)
	}
	for gi, members := range groups {
		jg := jsonGroup{
			Index:        gi + 1,
			Files:        len(members),
			ReclaimBytes: groupSaving(items, members),
			Members:      make([]jsonMember, 0, len(members)),
		}
		var total int64
		for k, m := range members {
			total += items[m].size
			jg.Members = append(jg.Members, jsonMemberFor(items[m], k == 0))
		}
		jg.TotalBytes = total
		if cfg != nil {
			if frac := groupMatchFraction(items, members, pairs, maxBits); frac >= 0 {
				jg.MatchFraction = &frac
			}
		}
		if bg := groupBackground(items, members); bg >= 0 && bg < vhash.SelfSimilarBits {
			jg.SelfSimilar = true
		}
		if ap != nil {
			if gi < len(ap.renames) {
				for _, rn := range ap.renames[gi] {
					jg.Renames = append(jg.Renames, jsonRename{From: rn.from, To: rn.to})
				}
			}
			if msg, ok := ap.failure(gi); ok {
				jg.Error = msg
				jg.Renames = nil // the group rolled back: no rename stands
			}
		}
		doc.Summary.Reclaimable += jg.ReclaimBytes
		doc.Groups = append(doc.Groups, jg)
	}
	if ap != nil {
		applied, failed := ap.renamed, len(ap.failures)
		doc.Summary.Applied = &applied
		doc.Summary.Failed = &failed
	}
	return doc
}

// reportJSON encodes the -json document to the tool's JSON writer (stdout
// by default); the human reporter output stays suppressed in this mode.
func (t *tool) reportJSON(items []item, groups [][]int, pairs [][2]int, elapsed time.Duration) {
	doc := buildJSONReport(t.cfg, items, groups, pairs, t.nScanned, t.nCandidates, t.applied, elapsed)
	w := t.jsonOut
	if w == nil {
		w = os.Stdout
	}
	if err := json.NewEncoder(w).Encode(doc); err != nil {
		slog.Warn("cannot write the JSON report", "err", err)
	}
}
