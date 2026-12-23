// Package clean removes audio and subtitle tracks whose language is outside
// the whitelist (default: Czech + English) with a pure -c copy remux.
// Port of the bash clean-tracks.sh: sole-track protection, cover-art
// removal, safety gates, .old backups and dry runs.
package clean

import (
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/hranicka/mediatool/internal/backup"
	"github.com/hranicka/mediatool/internal/cli"
	"github.com/hranicka/mediatool/internal/gates"
	"github.com/hranicka/mediatool/internal/ignore"
	"github.com/hranicka/mediatool/internal/media"
	"github.com/hranicka/mediatool/internal/probe"
	"github.com/hranicka/mediatool/internal/report"
	"github.com/hranicka/mediatool/internal/run"
	"github.com/hranicka/mediatool/internal/ui"
	"github.com/hranicka/mediatool/internal/walk"
)

// Config holds the clean subcommand settings.
type Config struct {
	Target    string
	Langs     string
	PurgeSole bool
	RemoveOld bool
	Ignores   []string
	DryRun    bool
	NoBackup  bool
	Verbose   bool
	JSON      bool
}

type tool struct {
	r          run.Runner
	ffmpegBin  string
	ffprobeBin string
	cfg        *Config
	whitelist  []string
	ignores    ignore.List
	rep        *ui.Reporter
	guard      *run.TmpGuard

	cleaned, untouched, failed int
	bytesIn, bytesOut          int64
	failures                   []ui.Failure
	results                    []report.Result
	jsonOut                    io.Writer
}

// fail renders the standard "Error: ..." line and records the failure for
// the summary and the -json report.
func (t *tool) fail(path, msg string) {
	t.rep.Fail(msg, "")
	t.failures = append(t.failures, ui.Failure{Path: path, Msg: msg})
	t.failed++
	t.results = append(t.results, report.Result{Path: path, Status: report.StatusFailed, Error: msg})
}

// recordSkip records a skipped file for the -json report and renders the
// skip line.
func (t *tool) recordSkip(i, n int, path, reason, code string) {
	t.rep.Skip(i, n, path, reason)
	t.untouched++
	t.results = append(t.results, report.Result{
		Path: path, Status: report.StatusSkipped, ReasonCode: code, Reason: reason,
	})
}

// recordIgnored records an ignored file for the -json report without
// altering the human skip counters.
func (t *tool) recordIgnored(path string) {
	t.results = append(t.results, report.Result{
		Path: path, Status: report.StatusSkipped, ReasonCode: report.ReasonIgnored, Reason: "ignored",
	})
}

// swap puts the new file in place, honoring -no-backup. Returns the backup
// path (empty when the original was removed instead).
func (t *tool) swap(path, tmp string) (string, error) {
	if t.cfg.NoBackup {
		return "", backup.Replace(path, tmp)
	}
	return backup.Swap(path, tmp)
}

// Run executes the clean subcommand.
func Run(args []string) error {
	fs := flag.NewFlagSet("clean", flag.ExitOnError)
	var cfg Config
	var verbose bool
	fs.StringVar(&cfg.Langs, "l", "cs,en", "whitelist languages, comma separated (ISO 639 codes and names all match)")
	fs.BoolVar(&cfg.PurgeSole, "e", false, "purge even the only track of its type when its language is not whitelisted")
	fs.BoolVar(&cfg.RemoveOld, "old", false, "remove the .old backup files of previous runs instead of cleaning tracks (-l/-e do not apply)")
	fs.Var(cli.Ignores{Dst: &cfg.Ignores}, "i", "comma-separated substrings to ignore (also read from the dot ignore files)")
	fs.BoolVar(&cfg.DryRun, "n", false, "dry run: list what would be removed")
	fs.BoolVar(&cfg.NoBackup, "no-backup", false, "replace files in place without keeping .old backups (the originals are removed)")
	fs.BoolVar(&cfg.JSON, "json", false, "print a single machine-readable JSON document to stdout instead of the human output (progress and warnings go to stderr)")
	fs.BoolVar(&verbose, "v", false, "verbose/debug output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if verbose {
		slog.SetLogLoggerLevel(slog.LevelDebug)
	}
	cfg.Verbose = verbose
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: mediatool clean [flags] <directory|file>")
		return fmt.Errorf("clean needs exactly one directory or file argument")
	}
	var target string
	var err error
	if cfg.RemoveOld {
		// the -old mode deletes backups, so the target may be a .old file
		// (no media extension) as well as a directory
		target, err = cli.ResolvePath(fs.Arg(0))
	} else {
		target, err = cli.ResolveMediaTarget(fs.Arg(0), true)
	}
	if err != nil {
		return err
	}
	cfg.Target = target

	ffmpegBin, ffprobeBin, err := run.Locate()
	if err != nil {
		return err
	}

	ignores, warnings := ignore.Load(cli.IgnoresDir(target), "clean", cfg.Ignores)
	prof := ui.Detect(os.Stdout, os.Stderr)
	prof.Verbose = cfg.Verbose
	repOut := os.Stdout
	if cfg.JSON {
		// stdout carries the JSON document only: the human rendering moves
		// to stderr, plain and colorless
		prof.Interactive = false
		repOut = os.Stderr
	}
	rep := ui.New(repOut, prof)
	for _, w := range warnings {
		rep.Raw(ui.WarnTone, "warning: %s\n", w)
	}

	t := &tool{
		r:          run.Cmd{},
		ffmpegBin:  ffmpegBin,
		ffprobeBin: ffprobeBin,
		cfg:        &cfg,
		whitelist:  media.ExpandWhitelist(strings.Split(cfg.Langs, ",")),
		ignores:    ignores,
		rep:        rep,
		guard:      run.NewTmpGuard(),
	}
	return t.runAll()
}

// counts tallies real video (non-cover-art), audio and subtitle streams.
type counts struct {
	video, audio, subtitle int
}

func countStreams(info *probe.Info) counts {
	var c counts
	for _, s := range info.Streams {
		switch s.CodecType {
		case probe.TypeVideo:
			if !media.IsCoverArt(s) {
				c.video++
			}
		case probe.TypeAudio:
			c.audio++
		case probe.TypeSubtitle:
			c.subtitle++
		}
	}
	return c
}

func (t *tool) runAll() error {
	if t.cfg.RemoveOld {
		return t.runOld()
	}
	soleNote := "kept even when not whitelisted"
	if t.cfg.PurgeSole {
		soleNote = "purged too (-e)"
	}
	backupNote := "keep .old"
	if t.cfg.NoBackup {
		backupNote = "none (-no-backup)"
	}
	kvs := []ui.KV{
		ui.Pair("FFmpeg binary", t.ffmpegBin),
		ui.Pair("Keep languages", strings.Join(t.whitelist, " ")+" (+ no/und tags)"),
		ui.Pair("Sole tracks", soleNote),
		ui.Pair("Backups", backupNote),
		ui.Pair("Ignore entries", strconv.Itoa(t.ignores.Len())),
	}
	if t.cfg.DryRun {
		kvs = append(kvs, ui.Pair("Extra", "DRY RUN"))
	}
	t.rep.Header(kvs)

	start := time.Now()
	target := t.cfg.Target
	info, err := os.Stat(target)
	if err != nil {
		return err
	}
	if info.IsDir() {
		files, err := walk.Media(target)
		if err != nil {
			return err
		}
		t.rep.Found(len(files))
		for i, path := range files {
			if t.ignores.Match(path) {
				t.rep.Skip(i+1, len(files), path, "ignored")
				t.recordIgnored(path)
				continue
			}
			t.processFile(i+1, len(files), path)
		}
	} else if t.ignores.Match(target) {
		t.rep.Skip(1, 1, target, "ignored")
		t.recordIgnored(target)
	} else {
		t.processFile(1, 1, target)
	}

	elapsed := time.Since(start)
	t.rep.Summary("Done.", "Cleaned", "untouched", ui.Outcome{
		Done:     t.cleaned,
		Skipped:  t.untouched,
		Failed:   t.failed,
		BytesIn:  t.bytesIn,
		BytesOut: t.bytesOut,
		Failures: t.failures,
		Elapsed:  elapsed,
	})
	if t.cfg.JSON {
		t.reportJSON(elapsed)
	}
	if t.failed > 0 {
		return fmt.Errorf("%d file(s) failed", t.failed)
	}
	return nil
}

// runOld removes the .old backup files of previous runs (-old mode): a
// walk for .old files, honoring the ignore rules, with the usual dry run.
func (t *tool) runOld() error {
	kvs := []ui.KV{
		ui.Pair("Mode", "remove .old backup files"),
		ui.Pair("Ignore entries", strconv.Itoa(t.ignores.Len())),
	}
	if t.cfg.DryRun {
		kvs = append(kvs, ui.Pair("Extra", "DRY RUN"))
	}
	t.rep.Header(kvs)

	start := time.Now()
	target := t.cfg.Target
	info, err := os.Stat(target)
	if err != nil {
		return err
	}
	var files []string
	if info.IsDir() {
		if files, err = walk.OldFiles(target); err != nil {
			return err
		}
	} else {
		// single-file target: remove just that one backup
		files = []string{target}
	}
	t.rep.Found(len(files))
	for i, path := range files {
		if t.ignores.Match(path) {
			t.recordSkip(i+1, len(files), path, "ignored", report.ReasonIgnored)
			continue
		}
		t.removeOld(i+1, len(files), path)
	}

	elapsed := time.Since(start)
	t.rep.Summary("Done.", "Removed", "kept", ui.Outcome{
		Done:     t.cleaned,
		Skipped:  t.untouched,
		Failed:   t.failed,
		BytesIn:  t.bytesIn,
		Failures: t.failures,
		Elapsed:  elapsed,
	})
	if t.cfg.JSON {
		t.reportJSON(elapsed)
	}
	if t.failed > 0 {
		return fmt.Errorf("%d file(s) failed", t.failed)
	}
	return nil
}

// removeOld deletes one .old backup file. A single-file target that is not
// a .old file is refused - only the tool's own backups are removable here.
func (t *tool) removeOld(i, n int, path string) {
	if !strings.HasSuffix(filepath.Base(path), ".old") {
		t.recordSkip(i, n, path, "not a .old file", report.ReasonOther)
		return
	}
	st, err := os.Stat(path)
	if err != nil {
		t.fail(path, err.Error())
		return
	}
	size := media.HumanBytes(st.Size())
	if t.cfg.DryRun {
		t.rep.Would("Would remove", i, n, path, size)
		t.cleaned++
		t.bytesIn += st.Size()
		t.results = append(t.results, report.Result{
			Path: path, Status: report.StatusWouldChange, BytesBefore: st.Size(), Output: path,
		})
		return
	}
	if err := os.Remove(path); err != nil {
		t.fail(path, err.Error())
		return
	}
	t.rep.Removed(i, n, path, size)
	t.cleaned++
	t.bytesIn += st.Size()
	t.results = append(t.results, report.Result{
		Path: path, Status: report.StatusDone, BytesBefore: st.Size(), Output: path,
	})
}

// TrackRef is a machine-readable reference to one input stream.
type TrackRef struct {
	Ordinal int    `json:"ordinal"`
	Lang    string `json:"lang"`
	Codec   string `json:"codec"`
}

// TrackPlan is the audio/subtitle removal plan for one file under a
// language whitelist: the input per-type ordinals to drop and the counts
// that must survive the remux. Sole tracks are kept unless purgeSole.
// Lines describes the removals; SoleKept lists the foreign sole tracks
// kept by the sole-track rule, which callers surface as a notice.
type TrackPlan struct {
	RemoveAudio []int
	RemoveSubs  []int
	KeptAudio   int
	KeptSubs    int
	Lines       []string
	SoleKept    []string

	RemoveAudioRefs []TrackRef
	RemoveSubsRefs  []TrackRef
	SoleKeptRefs    []TrackRef
}

// PlanTracks classifies audio and subtitle tracks against the whitelist —
// the clean command's rules, shared with convert's -l cleanup. Tracks whose
// language is outside the whitelist are removed when at least one audio
// track is whitelisted; otherwise one audio track is kept unless purgeSole
// (the only track for a single-track file, else the preferred track: default
// disposition, more channels, higher bitrate, lowest ordinal). Subtitles
// keep the only track unless purgeSole, and remove every foreign track when
// several exist.
func PlanTracks(info *probe.Info, whitelist []string, purgeSole bool) TrackPlan {
	src := countStreams(info)
	plan := TrackPlan{KeptAudio: src.audio, KeptSubs: src.subtitle}
	audio := info.ByType()[probe.TypeAudio]

	hasWhitelistedAudio := false
	for _, ta := range audio {
		if media.LangKept(ta.Stream.Tags.Language, whitelist) {
			hasWhitelistedAudio = true
			break
		}
	}
	keepAudio := -1
	if !hasWhitelistedAudio && src.audio > 0 && !purgeSole {
		if src.audio == 1 {
			keepAudio = 0
		} else {
			keepAudio = preferredAudioIndex(audio)
		}
	}

	for i, ta := range audio {
		lang := ta.Stream.Tags.Language
		ref := TrackRef{Ordinal: ta.Ordinal, Lang: lang, Codec: ta.Stream.CodecName}
		if media.LangKept(lang, whitelist) {
			continue
		}
		if i == keepAudio {
			msg := fmt.Sprintf("keep audio #%d (%s, lang '%s') - only kept audio track", ta.Ordinal, ta.Stream.CodecName, media.LangDisplay(lang))
			if src.audio == 1 {
				msg = fmt.Sprintf("keep audio #%d (%s, lang '%s') - sole audio track", ta.Ordinal, ta.Stream.CodecName, media.LangDisplay(lang))
			}
			plan.SoleKept = append(plan.SoleKept, msg)
			plan.SoleKeptRefs = append(plan.SoleKeptRefs, ref)
			continue
		}
		plan.RemoveAudio = append(plan.RemoveAudio, ta.Ordinal)
		plan.RemoveAudioRefs = append(plan.RemoveAudioRefs, ref)
		plan.Lines = append(plan.Lines, fmt.Sprintf("remove audio #%d (%s, lang '%s')", ta.Ordinal, ta.Stream.CodecName, media.LangDisplay(lang)))
		plan.KeptAudio--
	}
	for _, ts := range info.ByType()[probe.TypeSubtitle] {
		lang := ts.Stream.Tags.Language
		ref := TrackRef{Ordinal: ts.Ordinal, Lang: lang, Codec: ts.Stream.CodecName}
		if media.LangKept(lang, whitelist) {
			continue
		}
		if src.subtitle == 1 && !purgeSole {
			plan.SoleKept = append(plan.SoleKept, fmt.Sprintf("keep subtitle #%d (%s, lang '%s') - sole subtitle track", ts.Ordinal, ts.Stream.CodecName, media.LangDisplay(lang)))
			plan.SoleKeptRefs = append(plan.SoleKeptRefs, ref)
			continue
		}
		plan.RemoveSubs = append(plan.RemoveSubs, ts.Ordinal)
		plan.RemoveSubsRefs = append(plan.RemoveSubsRefs, ref)
		plan.Lines = append(plan.Lines, fmt.Sprintf("remove subtitle #%d (%s, lang '%s')", ts.Ordinal, ts.Stream.CodecName, media.LangDisplay(lang)))
		plan.KeptSubs--
	}
	return plan
}

// preferredAudioIndex picks the audio track to keep when every audio track is
// outside the whitelist: default disposition flag first, then more channels,
// then higher bitrate, then the lowest ordinal.
func preferredAudioIndex(tracks []probe.Typed) int {
	best := 0
	for i := 1; i < len(tracks); i++ {
		if betterAudio(tracks[i], tracks[best]) {
			best = i
		}
	}
	return best
}

// betterAudio reports whether a is preferred over b under the deterministic
// keep-one track order.
func betterAudio(a, b probe.Typed) bool {
	ad, bd := a.Stream.Disposition.Default != 0, b.Stream.Disposition.Default != 0
	if ad != bd {
		return ad
	}
	if a.Stream.Channels != b.Stream.Channels {
		return a.Stream.Channels > b.Stream.Channels
	}
	if ab, bb := a.Stream.BitRateInt(), b.Stream.BitRateInt(); ab != bb {
		return ab > bb
	}
	return a.Ordinal < b.Ordinal
}

// FilePlan is the complete clean decision for one probed file: cover-art
// removals plus the whitelist track plan. NoRealVideo marks files clean
// refuses (clean only removes tracks from files with real video).
type FilePlan struct {
	NoRealVideo     bool
	CoverArt        []TrackRef
	RemoveAudio     []TrackRef
	RemoveSubtitles []TrackRef
	SoleKept        []TrackRef
	SoleKeptLines   []string
	Lines           []string
	RemoveArgs      []string
	keep            counts
}

// PlanFile classifies one probed file with the clean command's rules: cover
// art is always removed and audio/subtitle tracks outside the whitelist are
// dropped unless they are the sole track of their type (unless purgeSole).
func PlanFile(info *probe.Info, whitelist []string, purgeSole bool) FilePlan {
	src := countStreams(info)
	var plan FilePlan
	if src.video == 0 {
		plan.NoRealVideo = true
		return plan
	}
	tp := PlanTracks(info, whitelist, purgeSole)
	for _, tv := range info.ByType()[probe.TypeVideo] {
		if media.IsCoverArt(tv.Stream) {
			plan.RemoveArgs = append(plan.RemoveArgs, "-map", fmt.Sprintf("-0:v:%d", tv.Ordinal))
			plan.Lines = append(plan.Lines, fmt.Sprintf("remove cover art video #%d (%s)", tv.Ordinal, tv.Stream.CodecName))
			plan.CoverArt = append(plan.CoverArt, TrackRef{Ordinal: tv.Ordinal, Lang: tv.Stream.Tags.Language, Codec: tv.Stream.CodecName})
		}
	}
	for _, o := range tp.RemoveAudio {
		plan.RemoveArgs = append(plan.RemoveArgs, "-map", fmt.Sprintf("-0:a:%d", o))
	}
	for _, o := range tp.RemoveSubs {
		plan.RemoveArgs = append(plan.RemoveArgs, "-map", fmt.Sprintf("-0:s:%d", o))
	}
	plan.Lines = append(plan.Lines, tp.Lines...)
	plan.RemoveAudio = tp.RemoveAudioRefs
	plan.RemoveSubtitles = tp.RemoveSubsRefs
	plan.SoleKept = tp.SoleKeptRefs
	plan.SoleKeptLines = tp.SoleKept
	plan.keep = counts{video: src.video, audio: tp.KeptAudio, subtitle: tp.KeptSubs}
	return plan
}

// BroadcastContainer reports whether path is a broadcast/dump container
// clean cannot remux losslessly: it only maps video/audio/subtitles (so
// data streams like teletext are dropped) and would rewrite the container
// under the original name. convert handles these formats instead.
func BroadcastContainer(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".ts", ".mts", ".m2ts", ".mpg", ".mpeg":
		return true
	}
	return false
}

func (t *tool) processFile(i, n int, path string) {
	if BroadcastContainer(path) {
		t.recordSkip(i, n, path, "broadcast container; clean only handles mkv/mp4", report.ReasonBroadcastContainer)
		return
	}
	info, err := probe.Probe(t.r, t.ffprobeBin, path)
	if err != nil {
		t.recordSkip(i, n, path, fmt.Sprintf("cannot probe: %v", err), report.ReasonProbeError)
		return
	}

	plan := PlanFile(info, t.whitelist, t.cfg.PurgeSole)
	if plan.NoRealVideo {
		t.recordSkip(i, n, path, "no real video stream", report.ReasonNoRealVideo)
		return
	}

	// foreign sole tracks survive the sole-track rule; surface that as a
	// notice even when nothing else is removed (the file stays untouched)
	for _, s := range plan.SoleKeptLines {
		t.rep.Notice(i, n, path, s)
	}

	if len(plan.RemoveArgs) == 0 {
		t.rep.OK(i, n, path, "nothing to remove")
		t.untouched++
		t.results = append(t.results, report.Result{
			Path: path, Status: report.StatusSkipped, ReasonCode: report.ReasonNothingToRemove, Reason: "nothing to remove",
		})
		return
	}

	srcSize := int64(0)
	if s, ok := info.Size(); ok {
		srcSize = s
	}
	if st, err := os.Stat(path); err == nil {
		srcSize = st.Size()
	}

	if t.cfg.DryRun {
		t.rep.Would("Would clean", i, n, path, media.HumanBytes(srcSize), plan.Lines...)
		t.cleaned++
		t.results = append(t.results, report.Result{
			Path: path, Status: report.StatusWouldChange, BytesBefore: srcSize, Output: path, Details: plan.Lines,
		})
		return
	}

	srcDur := time.Duration(0)
	if d, ok := info.Duration(); ok {
		srcDur = time.Duration(d * float64(time.Second))
	}
	fileStart := time.Now()
	t.rep.Start("Cleaning", i, n, path, media.HumanBytes(srcSize), srcDur, plan.Lines...)

	var fmtName string
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp4":
		fmtName = "mp4"
	default:
		fmtName = "matroska"
	}

	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	t.guard.Add(tmp)
	defer func() {
		t.guard.Remove(tmp)
		if _, err := os.Stat(tmp); err == nil {
			os.Remove(tmp)
		}
	}()

	args := []string{"-hide_banner", "-loglevel", "error", "-stats", "-nostdin", "-y", "-i", path,
		"-map", "0:v", "-map", "0:a?", "-map", "0:s?"}
	args = append(args, plan.RemoveArgs...)
	args = append(args, "-c", "copy", "-map_metadata:g", "0:g", "-max_muxing_queue_size", "4096", "-f", fmtName, tmp)
	var onStats func(elapsed time.Duration, speed string)
	if t.rep.Interactive() && !t.cfg.Verbose {
		onStats = t.rep.Progress
	}
	if _, err := run.StreamProgress(t.r, t.ffmpegBin, onStats, args...); err != nil {
		t.fail(path, fmt.Sprintf("failed to clean %s (left untouched)", path))
		return
	}

	if !t.gatesPass(path, tmp, info, plan.keep) {
		return
	}

	newSize := int64(0)
	if st, err := os.Stat(tmp); err == nil {
		newSize = st.Size()
	}
	backupPath, err := t.swap(path, tmp)
	if err != nil {
		t.fail(path, err.Error())
		return
	}
	if t.cfg.NoBackup {
		t.rep.SuccessNoBackup("Cleaned", path, srcSize, newSize, time.Since(fileStart))
	} else {
		t.rep.Success("Cleaned", path, srcSize, newSize, backupPath, time.Since(fileStart))
	}
	t.bytesIn += srcSize
	t.bytesOut += newSize
	t.cleaned++
	t.results = append(t.results, report.Result{
		Path: path, Status: report.StatusDone, BytesBefore: srcSize, BytesAfter: newSize,
		Output: path, Backup: backupPath, Details: plan.Lines,
	})
}

// gatesPass verifies duration and the exact planned stream counts of the
// remuxed output; on failure it reports and leaves the original. Size is
// deliberately not gated: a removal-only -c copy remux copies the payload
// verbatim, so the size only reflects muxer layout economics (audio
// lacing, cluster and index granularity) that has nothing to do with
// correctness - and any growth shows in the Cleaned line.
func (t *tool) gatesPass(path, tmp string, info *probe.Info, keep counts) bool {
	newInfo, err := probe.Probe(t.r, t.ffprobeBin, tmp)
	if err != nil {
		t.fail(path, fmt.Sprintf("cannot probe the output: %v", err))
		return false
	}
	if srcDur, ok1 := info.Duration(); ok1 {
		if newDur, ok2 := newInfo.Duration(); ok2 && !gates.DurationKept(newDur, srcDur, 0.99) {
			t.fail(path, fmt.Sprintf("output (%.3fs) is much shorter than source (%.3fs) - keeping original", newDur, srcDur))
			return false
		}
	}
	newCounts := countStreams(newInfo)
	if newCounts != keep {
		t.fail(path, fmt.Sprintf("output streams (video %d, audio %d, subs %d) do not match the plan (video %d, audio %d, subs %d) - keeping original",
			newCounts.video, newCounts.audio, newCounts.subtitle, keep.video, keep.audio, keep.subtitle))
		return false
	}
	return true
}
