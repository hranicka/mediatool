// Package analyze plans the convert, clean and ac3 actions for a media
// target without encoding or touching files: every file is probed once and
// the shared pure planners produce machine-readable (or simple human)
// verdicts, including which action's ignore list skips it.
package analyze

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/hranicka/mediatool/internal/ac3"
	"github.com/hranicka/mediatool/internal/clean"
	"github.com/hranicka/mediatool/internal/cli"
	"github.com/hranicka/mediatool/internal/convert"
	"github.com/hranicka/mediatool/internal/encoders"
	"github.com/hranicka/mediatool/internal/ignore"
	"github.com/hranicka/mediatool/internal/media"
	"github.com/hranicka/mediatool/internal/probe"
	"github.com/hranicka/mediatool/internal/run"
	"github.com/hranicka/mediatool/internal/walk"
)

// ac3MinBitrate mirrors the ac3 command's default validity threshold.
const ac3MinBitrate = 448000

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

// Config holds the analyze subcommand settings.
type Config struct {
	Target  string
	JSON    bool
	Ignores []string
}

// convertOptions is the effective convert plan derived from the preset and
// the -c flag.
type convertOptions struct {
	preset      string
	mode        encoders.Mode
	codec       encoders.Codec
	cq          int
	scaleHeight int
	tonemap     bool
	audio       string
}

type tool struct {
	r          run.Runner
	ffprobeBin string
	target     string
	cfg        *Config
	opts       convertOptions
	whitelist  []string
	convIgnore ignore.List
	clnIgnore  ignore.List
	ac3Ignore  ignore.List
	jsonOut    io.Writer
}

// Run executes the analyze subcommand.
func Run(args []string) error {
	fs := flag.NewFlagSet("analyze", flag.ExitOnError)
	var cfg Config
	var presetName, codecArg, langArg string
	fs.StringVar(&presetName, "p", "movie", "preset: movie, tv, tablet, camera, lowq")
	fs.StringVar(&codecArg, "c", string(encoders.CodecHEVC), "output codec: hevc (default) or av1")
	fs.StringVar(&langArg, "l", "cs,en", "keep only audio/subtitle tracks of these languages (comma-separated, ISO 639 codes and names all match)")
	fs.Var(cli.Ignores{Dst: &cfg.Ignores}, "i", "comma-separated substrings to ignore (also read from the dot ignore files)")
	fs.BoolVar(&cfg.JSON, "json", false, "print a single machine-readable JSON document to stdout instead of the human report")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: mediatool analyze [flags] <directory|file>")
		return fmt.Errorf("analyze needs exactly one directory or file argument")
	}
	target, err := cli.ResolveMediaTarget(fs.Arg(0), true)
	if err != nil {
		return err
	}
	cfg.Target = target

	preset, err := convert.Lookup(presetName)
	if err != nil {
		return err
	}
	if preset.Mode == encoders.ModeChromecast {
		return fmt.Errorf("analyze does not support the chromecast preset")
	}
	codec, err := encoders.ParseCodec(codecArg)
	if err != nil {
		return err
	}
	cq := preset.CQ
	if cq == 0 {
		cq = preset.Mode.DefaultCQ()
	}
	audioSpec := preset.Audio
	if audioSpec == "" {
		audioSpec = "copy"
	}

	_, ffprobeBin, err := run.Locate()
	if err != nil {
		return err
	}

	dir := cli.IgnoresDir(target)
	convIgnore, convWarn := ignore.Load(dir, "convert", cfg.Ignores)
	clnIgnore, clnWarn := ignore.Load(dir, "clean", cfg.Ignores)
	ac3Ignore, ac3Warn := ignore.Load(dir, "ac3", cfg.Ignores)
	for _, w := range append(append(convWarn, clnWarn...), ac3Warn...) {
		fmt.Fprintf(os.Stderr, "warning: %s\n", w)
	}

	t := &tool{
		r:          run.Cmd{},
		ffprobeBin: ffprobeBin,
		target:     target,
		cfg:        &cfg,
		opts: convertOptions{
			preset:      presetName,
			mode:        preset.Mode,
			codec:       codec,
			cq:          cq,
			scaleHeight: preset.ScaleHeight,
			tonemap:     preset.Tonemap,
			audio:       audioSpec,
		},
		whitelist:  media.ExpandWhitelist(strings.Split(langArg, ",")),
		convIgnore: convIgnore,
		clnIgnore:  clnIgnore,
		ac3Ignore:  ac3Ignore,
	}
	return t.runAll()
}

func (t *tool) runAll() error {
	start := time.Now()
	st, err := os.Stat(t.target)
	if err != nil {
		return err
	}
	var files []string
	if st.IsDir() {
		files, err = walk.Media(t.target)
		if err != nil {
			return err
		}
	} else {
		files = []string{t.target}
	}

	entries := make([]jsonFile, 0, len(files))
	for _, path := range files {
		ignored := [3]bool{
			t.convIgnore.Match(path),
			t.clnIgnore.Match(path),
			t.ac3Ignore.Match(path),
		}
		info, err := probe.Probe(t.r, t.ffprobeBin, path)
		if err != nil {
			entries = append(entries, t.errorEntry(path, err, ignored))
			continue
		}
		entries = append(entries, t.okEntry(path, info, ignored))
	}

	doc := buildJSONReport(t.target, entries, time.Since(start))
	if t.cfg.JSON {
		w := t.jsonOut
		if w == nil {
			w = os.Stdout
		}
		if err := json.NewEncoder(w).Encode(doc); err != nil {
			slog.Warn("cannot write the JSON report", "err", err)
		}
	} else {
		printHumanReport(os.Stdout, doc)
	}
	if doc.Summary.Failed > 0 {
		return fmt.Errorf("%d file(s) failed", doc.Summary.Failed)
	}
	return nil
}

func (t *tool) okEntry(path string, info *probe.Info, ignored [3]bool) jsonFile {
	f := jsonFile{
		Path:    path,
		Status:  "ok",
		Convert: convertVerdictFor(info, path, t.opts, t.whitelist, ignored[0], nil),
		Clean:   cleanVerdictFor(info, path, t.whitelist, ignored[1]),
		Ac3:     ac3VerdictFor(info, t.whitelist, ignored[2]),
	}
	if st, err := os.Stat(path); err == nil {
		f.SizeBytes = st.Size()
	} else if s, ok := info.Size(); ok {
		f.SizeBytes = s
	}
	if d, ok := info.Duration(); ok {
		f.DurationSeconds = d
	}
	f.OldBackup = fileExists(path + ".old")
	return f
}

func (t *tool) errorEntry(path string, probeErr error, ignored [3]bool) jsonFile {
	f := jsonFile{
		Path:    path,
		Status:  "error",
		Error:   probeErr.Error(),
		Convert: errorConvertVerdict(t.opts, ignored[0]),
		Clean:   errorCleanVerdict(ignored[1]),
		Ac3:     errorAc3Verdict(ignored[2]),
	}
	if st, err := os.Stat(path); err == nil {
		f.SizeBytes = st.Size()
	}
	f.OldBackup = fileExists(path + ".old")
	return f
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// TrackRef is a machine-readable reference to one input stream.
type TrackRef struct {
	Ordinal int    `json:"ordinal"`
	Lang    string `json:"lang"`
	Codec   string `json:"codec"`
}

type jsonReport struct {
	SchemaVersion int         `json:"schema_version"`
	Version       string      `json:"version"`
	Command       string      `json:"command"`
	DryRun        bool        `json:"dry_run"`
	Target        string      `json:"target"`
	Elapsed       float64     `json:"elapsed_seconds"`
	Summary       jsonSummary `json:"summary"`
	Files         []jsonFile  `json:"files"`
}

type jsonSummary struct {
	Files       int `json:"files"`
	Convertible int `json:"convertible"`
	Cleanable   int `json:"cleanable"`
	Ac3Needed   int `json:"ac3_needed"`
	Ignored     int `json:"ignored"`
	Failed      int `json:"failed"`
}

type jsonFile struct {
	Path            string         `json:"path"`
	Status          string         `json:"status"`
	Error           string         `json:"error,omitempty"`
	SizeBytes       int64          `json:"size_bytes"`
	DurationSeconds float64        `json:"duration_seconds,omitempty"`
	Convert         convertVerdict `json:"convert"`
	Clean           cleanVerdict   `json:"clean"`
	Ac3             ac3Verdict     `json:"ac3"`
	OldBackup       bool           `json:"old_backup"`
}

type convertVerdict struct {
	Status      string   `json:"status"`
	ReasonCode  string   `json:"reason_code"`
	Reason      string   `json:"reason"`
	OutputPath  string   `json:"output_path,omitempty"`
	Preset      string   `json:"preset"`
	Codec       string   `json:"codec"`
	CQ          int      `json:"cq"`
	ScaleHeight int      `json:"scale_height"`
	Tonemap     bool     `json:"tonemap"`
	Audio       string   `json:"audio"`
	Lines       []string `json:"lines"`
}

type cleanVerdict struct {
	Status          string     `json:"status"`
	ReasonCode      string     `json:"reason_code"`
	Reason          string     `json:"reason"`
	RemoveAudio     []TrackRef `json:"remove_audio"`
	RemoveSubtitles []TrackRef `json:"remove_subtitles"`
	CoverArt        []TrackRef `json:"cover_art"`
	SoleKept        []TrackRef `json:"sole_kept"`
	Lines           []string   `json:"lines"`
}

type ac3Verdict struct {
	Status     string     `json:"status"`
	ReasonCode string     `json:"reason_code"`
	Reason     string     `json:"reason"`
	Tracks     []TrackRef `json:"tracks"`
}

// buildJSONReport assembles the analyze -json document from the per-file
// entries; it is pure so tests can assert the shape without ffmpeg.
func buildJSONReport(target string, files []jsonFile, elapsed time.Duration) jsonReport {
	if files == nil {
		files = []jsonFile{}
	}
	doc := jsonReport{
		SchemaVersion: 1,
		Version:       version,
		Command:       "analyze",
		DryRun:        true,
		Target:        target,
		Elapsed:       elapsed.Seconds(),
		Files:         files,
	}
	doc.Summary.Files = len(files)
	for _, f := range files {
		if f.Status == "error" {
			doc.Summary.Failed++
		}
		if f.Convert.Status == "available" {
			doc.Summary.Convertible++
		}
		if f.Clean.Status == "available" {
			doc.Summary.Cleanable++
		}
		if f.Ac3.Status == "available" {
			doc.Summary.Ac3Needed++
		}
		if f.Convert.Status == "ignored" && f.Clean.Status == "ignored" && f.Ac3.Status == "ignored" {
			doc.Summary.Ignored++
		}
	}
	return doc
}

func printHumanReport(w io.Writer, doc jsonReport) {
	fmt.Fprintf(w, "Analyze: %s\n", doc.Target)
	for _, f := range doc.Files {
		fmt.Fprintf(w, "%s\n", f.Path)
		if f.Status == "error" {
			fmt.Fprintf(w, "  error: %s\n", f.Error)
			continue
		}
		fmt.Fprintf(w, "  convert: %s (%s)%s\n", f.Convert.Status, f.Convert.ReasonCode, reasonSuffix(f.Convert.Reason))
		fmt.Fprintf(w, "  clean:   %s (%s)%s\n", f.Clean.Status, f.Clean.ReasonCode, reasonSuffix(f.Clean.Reason))
		fmt.Fprintf(w, "  ac3:     %s (%s)%s\n", f.Ac3.Status, f.Ac3.ReasonCode, reasonSuffix(f.Ac3.Reason))
	}
	fmt.Fprintf(w, "Summary: files: %d, convertible: %d, cleanable: %d, ac3 needed: %d, ignored: %d, failed: %d (%.1fs)\n",
		doc.Summary.Files, doc.Summary.Convertible, doc.Summary.Cleanable,
		doc.Summary.Ac3Needed, doc.Summary.Ignored, doc.Summary.Failed, doc.Elapsed)
}

func reasonSuffix(reason string) string {
	if reason == "" {
		return ""
	}
	return " - " + reason
}

func baseConvertVerdict(opts convertOptions) convertVerdict {
	return convertVerdict{
		Preset:      opts.preset,
		Codec:       string(opts.codec),
		CQ:          opts.cq,
		ScaleHeight: opts.scaleHeight,
		Tonemap:     opts.tonemap,
		Audio:       opts.audio,
		Lines:       []string{},
	}
}

// convertVerdictFor computes the convert verdict for one probed file from
// the shared convert planner. exists injects the filesystem presence check
// (nil uses os.Stat) for pure tests.
func convertVerdictFor(info *probe.Info, path string, opts convertOptions, whitelist []string, ignored bool, exists func(string) bool) convertVerdict {
	v := baseConvertVerdict(opts)
	if ignored {
		v.Status = "ignored"
		v.ReasonCode = "ignored"
		return v
	}
	plan := convert.PlanFile(info, path, convert.PlanConfig{
		Mode:        opts.mode,
		Codec:       opts.codec,
		CQ:          opts.cq,
		ScaleHeight: opts.scaleHeight,
		Tonemap:     opts.tonemap,
		Whitelist:   whitelist,
		Exists:      exists,
	})
	if plan.SkipReason == "" {
		v.Status = "available"
		v.ReasonCode = "convertible"
		v.OutputPath = plan.OutputPath
		v.Lines = make([]string, 0, len(plan.CleanupLines)+1)
		if plan.OutputPath != "" && plan.OutputPath != path {
			v.Lines = append(v.Lines, "output: "+plan.OutputPath)
		}
		v.Lines = append(v.Lines, plan.CleanupLines...)
		return v
	}
	v.OutputPath = plan.OutputPath
	switch plan.ReasonCode {
	case "no_video":
		v.Status = "none"
		v.ReasonCode = "no_video"
	case "not_convertible_codec":
		v.Status = "none"
		v.ReasonCode = "already_efficient"
	default:
		v.Status = "blocked"
		v.ReasonCode = plan.ReasonCode
	}
	v.Reason = plan.SkipReason
	return v
}

func errorConvertVerdict(opts convertOptions, ignored bool) convertVerdict {
	if ignored {
		v := baseConvertVerdict(opts)
		v.Status = "ignored"
		v.ReasonCode = "ignored"
		return v
	}
	v := baseConvertVerdict(opts)
	v.Status = "error"
	v.ReasonCode = "probe_error"
	return v
}

// cleanVerdictFor computes the clean verdict for one probed file from the
// shared clean planner.
func cleanVerdictFor(info *probe.Info, path string, whitelist []string, ignored bool) cleanVerdict {
	v := cleanVerdict{
		RemoveAudio:     []TrackRef{},
		RemoveSubtitles: []TrackRef{},
		CoverArt:        []TrackRef{},
		SoleKept:        []TrackRef{},
		Lines:           []string{},
	}
	if ignored {
		v.Status = "ignored"
		v.ReasonCode = "ignored"
		return v
	}
	if clean.BroadcastContainer(path) {
		v.Status = "unsupported"
		v.ReasonCode = "broadcast_container"
		v.Reason = "broadcast container; clean only handles mkv/mp4"
		return v
	}
	plan := clean.PlanFile(info, whitelist, false)
	if plan.NoRealVideo {
		v.Status = "unsupported"
		v.ReasonCode = "no_real_video"
		v.Reason = "no real video stream"
		return v
	}
	v.RemoveAudio = mapCleanRefs(plan.RemoveAudio)
	v.RemoveSubtitles = mapCleanRefs(plan.RemoveSubtitles)
	v.CoverArt = mapCleanRefs(plan.CoverArt)
	v.SoleKept = mapCleanRefs(plan.SoleKept)
	v.Lines = append([]string{}, plan.Lines...)
	if len(plan.RemoveArgs) == 0 {
		v.Status = "none"
		v.ReasonCode = "nothing_to_remove"
		return v
	}
	v.Status = "available"
	v.ReasonCode = "cleanable"
	return v
}

func errorCleanVerdict(ignored bool) cleanVerdict {
	v := cleanVerdict{
		RemoveAudio:     []TrackRef{},
		RemoveSubtitles: []TrackRef{},
		CoverArt:        []TrackRef{},
		SoleKept:        []TrackRef{},
		Lines:           []string{},
	}
	if ignored {
		v.Status = "ignored"
		v.ReasonCode = "ignored"
		return v
	}
	v.Status = "error"
	v.ReasonCode = "probe_error"
	return v
}

func mapCleanRefs(refs []clean.TrackRef) []TrackRef {
	out := make([]TrackRef, 0, len(refs))
	for _, r := range refs {
		out = append(out, TrackRef{Ordinal: r.Ordinal, Lang: r.Lang, Codec: r.Codec})
	}
	return out
}

// ac3VerdictFor computes the ac3 verdict for one probed file from
// ac3.PlanCompatKept with the ac3 command's default 448 kbps threshold,
// restricted to the audio tracks that clean.PlanTracks keeps under the same
// whitelist (an empty whitelist means no filtering).
func ac3VerdictFor(info *probe.Info, whitelist []string, ignored bool) ac3Verdict {
	v := ac3Verdict{Tracks: []TrackRef{}}
	if ignored {
		v.Status = "ignored"
		v.ReasonCode = "ignored"
		return v
	}
	var keep map[int]bool
	if len(whitelist) > 0 {
		tp := clean.PlanTracks(info, whitelist, false)
		removed := make(map[int]bool, len(tp.RemoveAudio))
		for _, o := range tp.RemoveAudio {
			removed[o] = true
		}
		keep = map[int]bool{}
		for _, ta := range info.ByType()[probe.TypeAudio] {
			if !removed[ta.Ordinal] {
				keep[ta.Ordinal] = true
			}
		}
	}
	plans := ac3.PlanCompatKept(info, ac3MinBitrate, keep)
	if len(plans) == 0 {
		v.Status = "none"
		v.ReasonCode = "ok"
		return v
	}
	v.Status = "available"
	v.ReasonCode = "missing_ac3"
	v.Tracks = make([]TrackRef, 0, len(plans))
	for _, p := range plans {
		v.Tracks = append(v.Tracks, TrackRef{Ordinal: p.Ordinal, Lang: p.Lang, Codec: p.Codec})
	}
	return v
}

func errorAc3Verdict(ignored bool) ac3Verdict {
	v := ac3Verdict{Tracks: []TrackRef{}}
	if ignored {
		v.Status = "ignored"
		v.ReasonCode = "ignored"
		return v
	}
	v.Status = "error"
	v.ReasonCode = "probe_error"
	return v
}
