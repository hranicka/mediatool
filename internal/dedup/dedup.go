// Package dedup finds groups of media files carrying the same content —
// different encodes, sizes, extensions or names of one movie or episode.
// The comparison runs in two cheap stages: only files with similar
// durations pair up, each is sampled at a handful of evenly spread frames
// (one fast input seek per frame, no full decode) and the samples are
// compared position by position; every screened pair is then re-sampled on
// a denser grid and kept only when the dense match holds and both members'
// content is detailed enough for positional hashes to be trustworthy
// (low-detail content — dim VR rips, static shots — lets unrelated
// lookalikes collide; -force includes it anyway). So the tool reports
// same-media-different-encode pairs and not same-genre lookalikes. Copies
// with shifted starts, different cuts or framerate variants may be missed
// — that is the price of the fast path. Still pictures join the walk too:
// each contributes one whole-frame signature, two pictures are duplicates
// when those hashes agree within the much tighter built-in picture
// threshold (-max-dist can only tighten it), and a picture never pairs
// with a video (the denser verify grid has no meaning for a single frame). By
// default it is a read-only report; with -apply every lower-quality copy
// in each group is renamed to <file>.old. .old backups never enter the
// walk and deletion stays manual.
package dedup

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hranicka/mediatool/internal/cli"
	"github.com/hranicka/mediatool/internal/ignore"
	"github.com/hranicka/mediatool/internal/media"
	"github.com/hranicka/mediatool/internal/probe"
	"github.com/hranicka/mediatool/internal/run"
	"github.com/hranicka/mediatool/internal/ui"
	"github.com/hranicka/mediatool/internal/vhash"
	"github.com/hranicka/mediatool/internal/walk"
)

// Config holds the dedup subcommand settings.
type Config struct {
	Dir          string
	Frames       int
	MinMatch     float64
	MaxDist      float64
	VerifyFrames int
	VerifyMatch  float64
	Tolerance    float64
	Jobs         int
	CacheDir     string
	NoCache      bool
	Ignores      []string
	Verbose      bool
	Apply        bool
	Force        bool
	JSON         bool
}

type tool struct {
	r           run.Runner
	ffmpegBin   string
	ffprobeBin  string
	cfg         *Config
	ignores     ignore.List
	rep         *ui.Reporter
	applied     *applyResult
	cache       vhash.Cache
	repMu       sync.Mutex
	jsonOut     io.Writer // -json document writer (nil: stdout)
	nScanned    int       // items that entered the comparison (-json summary)
	nCandidates int       // duration-compatible items sampled (-json summary)
}

// item is one scanned file with its cheap metadata; frame signatures load
// only for files with at least one duration-compatible candidate.
type item struct {
	path           string
	size           int64
	isImage        bool // still picture: one whole-frame signature, no timeline
	duration       float64
	hasDur         bool
	width          int
	height         int
	hdr            int // 0 SDR, 1 HLG/bt2020, 2 HDR10 (PQ), 3 HDR10+, 4 Dolby Vision
	bitDepth       int
	videoBitRate   int
	overallBitRate int
	audioChannels  int
	audioStreams   int
	subtitles      int
	codec          string
	hashes         [][vhash.HashLen]byte
	bg             int // median background distance, -1 when unknown
}

// Run executes the dedup subcommand.
func Run(args []string) error {
	fs := flag.NewFlagSet("dedup", flag.ExitOnError)
	var cfg Config
	var verbose bool
	fs.IntVar(&cfg.Frames, "frames", defaultFrames, "sample this many frames evenly through each file (one fast seek per frame)")
	fs.Float64Var(&cfg.MinMatch, "min-match", 0.8, "minimum fraction of reliably matched frames for two files to count as the same content")
	fs.Float64Var(&cfg.MaxDist, "max-dist", 0.15, "maximum normalized frame-hash distance (0-1) for a reliable frame match (pictures pair under a tighter built-in threshold)")
	fs.IntVar(&cfg.VerifyFrames, "verify-frames", defaultVerifyFrames, "denser re-sampling that verifies every screened pair (one fast seek per frame)")
	fs.Float64Var(&cfg.VerifyMatch, "verify-match", defaultVerifyMatch, "minimum fraction of densely matched frames for a screened pair to count as the same content")
	fs.Float64Var(&cfg.Tolerance, "tolerance", 5, "duration tolerance in percent for candidate pairs (10 s floor)")
	fs.IntVar(&cfg.Jobs, "jobs", defaultJobs(), "parallel workers for frame extraction and pair matching")
	fs.StringVar(&cfg.CacheDir, "cache-dir", "", "frame-hash cache directory (default: $XDG_CACHE_HOME/mediatool/align)")
	fs.BoolVar(&cfg.NoCache, "no-cache", false, "do not read or write the frame-hash cache")
	fs.Var(cli.Ignores{Dst: &cfg.Ignores}, "i", "comma-separated substrings to ignore (also read from the dot ignore files)")
	fs.BoolVar(&cfg.Apply, "apply", false, "rename lower-quality copies of each group to <file>.old (default: report only)")
	fs.BoolVar(&cfg.Force, "force", false, "include self-similar (low-detail) pairs in the comparison (their matches may be spurious)")
	fs.BoolVar(&cfg.JSON, "json", false, "print a single machine-readable JSON document to stdout instead of the human report (progress and warnings go to stderr)")
	fs.BoolVar(&verbose, "v", false, "verbose/debug output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if verbose {
		slog.SetLogLoggerLevel(slog.LevelDebug)
	}
	cfg.Verbose = verbose
	if cfg.Frames < 1 {
		return fmt.Errorf("-frames must be positive")
	}
	if cfg.MinMatch <= 0 || cfg.MinMatch > 1 {
		return fmt.Errorf("-min-match must be in (0, 1]")
	}
	if cfg.MaxDist <= 0 || cfg.MaxDist > 1 {
		return fmt.Errorf("-max-dist must be in (0, 1]")
	}
	if cfg.VerifyFrames < cfg.Frames {
		return fmt.Errorf("-verify-frames must be at least -frames")
	}
	if cfg.VerifyMatch <= 0 || cfg.VerifyMatch > 1 {
		return fmt.Errorf("-verify-match must be in (0, 1]")
	}
	if cfg.Jobs < 1 {
		return fmt.Errorf("-jobs must be positive")
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: mediatool dedup [flags] <directory>")
		return fmt.Errorf("dedup needs exactly one directory argument")
	}
	dir, err := cli.ResolveMediaTarget(fs.Arg(0), false)
	if err != nil {
		return err
	}
	cfg.Dir = dir
	if cfg.CacheDir == "" {
		cfg.CacheDir = vhash.DefaultCacheDir()
	}
	if abs, err := filepath.Abs(cfg.CacheDir); err == nil {
		cfg.CacheDir = abs
	}

	ffmpegBin, ffprobeBin, err := run.Locate()
	if err != nil {
		return err
	}

	// a read-only report like dup: the shared ignore file and -i only
	ignores, warnings := ignore.Load(dir, "dedup", cfg.Ignores)
	prof := ui.Detect(os.Stdout, os.Stderr)
	prof.Verbose = cfg.Verbose
	out := io.Writer(os.Stdout)
	if cfg.JSON {
		// stdout carries the JSON document only: the human rendering
		// (header, skips, summary) moves to stderr, plain and colorless
		prof.Interactive = false
		out = os.Stderr
	}
	rep := ui.New(out, prof)
	for _, w := range warnings {
		rep.Raw(ui.WarnTone, "warning: %s\n", w)
	}

	t := &tool{
		r:          run.Cmd{},
		ffmpegBin:  ffmpegBin,
		ffprobeBin: ffprobeBin,
		cfg:        &cfg,
		ignores:    ignores,
		rep:        rep,
		cache:      vhash.Cache{Dir: cfg.CacheDir},
	}
	return t.runAll()
}

func (t *tool) runAll() error {
	mode := "report only"
	if t.cfg.Apply {
		mode = "rename lower-quality copies to .old"
	}
	if t.cfg.Force {
		mode += " (force: including self-similar pairs)"
	}
	t.rep.Header([]ui.KV{
		ui.Pair("Mode", mode),
		ui.Pair("FFmpeg binary", t.ffmpegBin),
		ui.Pair("Sample frames", fmt.Sprintf("%d evenly spaced per file", t.cfg.Frames)),
		ui.Pair("Min match", fmt.Sprintf("%.0f%% of frames", t.cfg.MinMatch*100)),
		ui.Pair("Max distance", fmt.Sprintf("%.0f%% of hash bits", t.cfg.MaxDist*100)),
		ui.Pair("Picture max dist", fmt.Sprintf("%.0f%% of hash bits", min(t.cfg.MaxDist, imageMaxDist)*100)),
		ui.Pair("Verify", fmt.Sprintf("%d frames, %.0f%% match", t.cfg.VerifyFrames, t.cfg.VerifyMatch*100)),
		ui.Pair("Duration tolerance", fmt.Sprintf("%g%% (10 s floor)", t.cfg.Tolerance)),
		ui.Pair("Workers", strconv.Itoa(t.jobs())),
		ui.Pair("Frame cache", t.cacheLabel()),
		ui.Pair("Target", t.cfg.Dir),
		ui.Pair("Ignore entries", strconv.Itoa(t.ignores.Len())),
	})

	start := time.Now()
	files, err := walk.Media(t.cfg.Dir)
	if err != nil {
		return err
	}
	pictures, err := walk.Images(t.cfg.Dir)
	if err != nil {
		return err
	}
	files = append(files, pictures...)
	t.rep.Found(len(files))

	// phase 1: cheap metadata for every file
	items := t.scan(files)
	t.nScanned = len(items)
	if n := countWithoutDuration(items); n > 0 {
		t.rep.Note(fmt.Sprintf("note: %d file(s) have no container duration and cannot be sampled - they stay out of the comparison", n))
	}

	// phase 2: frame signatures only for the duration-compatible candidates
	candidates := candidateIndices(items, t.cfg.Tolerance)
	t.nCandidates = len(candidates)
	t.extract(items, candidates)

	// phase 3: the cheap screen passes candidate pairs, the dense
	// verification decides them; groups form from verified pairs only
	matched := t.matchPairs(items)
	verified := t.verifyPairs(items, matched)
	groups := unionGroups(len(items), verified)
	sortGroups(items, groups)
	if t.cfg.Apply {
		res := t.apply(items, groups)
		t.applied = &res
	}
	t.report(items, groups, verified, time.Since(start))
	slog.Debug("done", "items", len(items), "candidates", len(candidates), "groups", len(groups))
	return nil
}

// scan probes every walked file and keeps those with a real video stream;
// the result drives everything else. Read-only, so failures just skip a
// file.
func (t *tool) scan(files []string) []item {
	items := make([]item, 0, len(files))
	for i, path := range files {
		if t.ignores.Match(path) {
			t.rep.Skip(i+1, len(files), path, "ignored")
			continue
		}
		t.rep.Phase("probing %d/%d %s", i+1, len(files), filepath.Base(path))
		it, err := t.probeItem(path)
		if err != nil {
			t.rep.Skip(i+1, len(files), path, err.Error())
			continue
		}
		items = append(items, it)
	}
	return items
}

func (t *tool) probeItem(path string) (item, error) {
	info, err := probe.Probe(t.r, t.ffprobeBin, path)
	if err != nil {
		return item{}, fmt.Errorf("cannot probe: %v", err)
	}
	isImage := walk.IsImage(filepath.Ext(path))
	byType := info.ByType()
	videos := byType[probe.TypeVideo]
	var video *probe.Typed
	for i := range videos {
		if isImage {
			// the picture's own stream: mjpeg/png are exactly the codecs
			// IsCoverArt rejects when looking for real video
			video = &videos[i]
			break
		}
		if !media.IsCoverArt(videos[i].Stream) {
			video = &videos[i]
			break
		}
	}
	if video == nil {
		return item{}, fmt.Errorf("no real video stream")
	}
	overallBitRate, _ := strconv.Atoi(info.Format.BitRate)
	it := item{
		path:           path,
		isImage:        isImage,
		bg:             -1, // unknown until the signatures are sampled
		width:          video.Stream.Width,
		height:         video.Stream.Height,
		hdr:            hdrRank(info, video.Stream),
		bitDepth:       bitDepth(video.Stream.PixFmt),
		videoBitRate:   video.Stream.BitRateInt(),
		overallBitRate: overallBitRate,
		codec:          video.Stream.CodecName,
		subtitles:      len(byType[probe.TypeSubtitle]),
	}
	if audio := byType[probe.TypeAudio]; len(audio) > 0 {
		it.audioStreams = len(audio)
		for _, a := range audio {
			if a.Stream.Channels > it.audioChannels {
				it.audioChannels = a.Stream.Channels
			}
		}
	}
	if d, ok := info.Duration(); ok {
		it.duration, it.hasDur = d, true
	}
	if st, err := os.Stat(path); err == nil {
		it.size = st.Size()
	} else if s, ok := info.Size(); ok {
		it.size = s
	}
	return it, nil
}

// hdrRank orders the video HDR flavours: Dolby Vision (4) > HDR10+ (3) >
// HDR10/PQ (2) > HLG or bt2020 fallback (1) > SDR (0).
func hdrRank(info *probe.Info, s probe.Stream) int {
	switch {
	case info.IsDolbyVision():
		return 4
	case info.IsHDR10Plus():
		return 3
	case s.ColorTransfer == "smpte2084":
		return 2
	case s.ColorTransfer == "arib-std-b67", s.ColorPrimaries == "bt2020":
		return 1
	}
	return 0
}

// bitDepth maps the video pixel format to its bit depth: 12/10-bit format
// names carry an explicit depth suffix or p0xx prefix (avoids matching
// 8-bit nv12), any other non-empty format is 8-bit, unknown is 0.
func bitDepth(pixFmt string) int {
	switch {
	case strings.Contains(pixFmt, "12le"), strings.Contains(pixFmt, "12be"), strings.Contains(pixFmt, "p012"):
		return 12
	case strings.Contains(pixFmt, "10le"), strings.Contains(pixFmt, "10be"), strings.Contains(pixFmt, "p010"):
		return 10
	case pixFmt != "":
		return 8
	}
	return 0
}

// defaultFrames is the number of sample frames taken through each file:
// enough positions that one or two scene-cut outliers cannot sink a match
// (min-match 0.8 tolerates two of ten), few enough that a whole library
// costs one fast seek per frame per file. It is the cheap screen only —
// every screened pair is re-sampled denser before it counts.
const defaultFrames = 10

// defaultVerifyFrames is the denser grid the verification stage re-samples
// screened pairs on. The screen can pass lookalikes on low-detail content
// (dim VR rips, static-set episodes); three times as many positions make
// that coincidence far less likely and true re-encodes trivially safe.
const defaultVerifyFrames = 30

// defaultVerifyMatch is the fraction of densely sampled positions a
// screened pair must agree on to count as the same content. Re-encodes of
// one edit with timing drift still drift across scene boundaries at the
// denser grid (real library pairs land at 0.80-0.83), so this mirrors the
// screen threshold; the strictness against lookalikes comes from the
// background gate and the three-times-denser evidence.
const defaultVerifyMatch = 0.8

// imageMaxDist is the picture-pair threshold as a fraction of the hash
// bits: two pictures are duplicates when their single whole-frame
// signatures differ by at most this share, and -max-dist can only
// tighten it. Pictures carry one signature and no verification grid, so
// this is the only guard against lookalikes. Calibration on a real
// library (595 pictures, 176k pairs): re-encodes, resizes, brightness
// and format changes of one picture land within 10 bits of 1024 and its
// true duplicate pairs at 0-21 bits; different pictures of one style —
// same shoot, different pose — start at 65 bits. 0.05 (51 bits) clears
// the duplicate band 2.5-fold and the lookalikes by 14 bits; crop and
// re-process variants drifting past it (63-87 bits in the measured
// library, overlapping the lookalike band) stay unmatched on purpose — a
// missed duplicate is harmless, a wrongly grouped one is not.
const imageMaxDist = 0.05

// defaultJobs caps the default worker pool: a single ffmpeg already
// multi-threads its decoder, so a few concurrent files fill the cores
// without thrashing.
func defaultJobs() int {
	n := runtime.NumCPU()
	if n > 8 {
		n = 8
	}
	if n < 1 {
		n = 1
	}
	return n
}

func (t *tool) jobs() int {
	if t.cfg.Jobs <= 0 {
		return 1
	}
	return t.cfg.Jobs
}

func (t *tool) cacheLabel() string {
	if t.cfg.NoCache {
		return "off (-no-cache)"
	}
	if t.cache.Dir == "" {
		return "off"
	}
	return t.cache.Dir
}

func (t *tool) cacheEnabled() bool { return !t.cfg.NoCache && t.cache.Enabled() }

// phase and note serialize reporter access; frame extraction runs on
// several workers and the reporter/live line is not concurrency-safe.
func (t *tool) phase(format string, args ...any) {
	t.repMu.Lock()
	defer t.repMu.Unlock()
	t.rep.Phase(format, args...)
}

func (t *tool) note(msg string) {
	t.repMu.Lock()
	defer t.repMu.Unlock()
	t.rep.Note(msg)
}

// sampleTimes returns k evenly spread sample times for an item: the centre
// of each of k equal duration bins, so the first and last sample stay clear
// of the file's very start and end (often black frames or fades) and two
// files of slightly different duration still sample the same moments of
// the content. Only items with a known duration are sampled.
func sampleTimes(it item, k int) []float64 {
	times := make([]float64, k)
	for i := range times {
		times[i] = (float64(i) + 0.5) / float64(k) * it.duration
	}
	return times
}

// frameCacheKey namespaces the cached signatures by frame count; the
// version tag keeps a changed sample placement from reusing old hashes.
func frameCacheKey(frames int) string {
	return fmt.Sprintf("dedup:frames:v1:%d", frames)
}

// hashFrames returns an item's frame signatures sampled at frames evenly
// spread timestamps, from the cache or by seeking ffmpeg; k/n drive the
// progress line only.
func (t *tool) hashFrames(it *item, k, n, frames int) ([][vhash.HashLen]byte, bool, error) {
	key := frameCacheKey(frames)
	if t.cacheEnabled() {
		if hashes, ok := t.cache.LoadKey(it.path, key); ok && len(hashes) == frames {
			t.phase("hashing %d/%d %s (using cached frames)", k, n, filepath.Base(it.path))
			return hashes, true, nil
		}
	}
	t.phase("hashing %d/%d %s (%d frame seeks)", k, n, filepath.Base(it.path), frames)
	hashes, err := vhash.ExtractAt(t.r, t.ffmpegBin, it.path, sampleTimes(*it, frames))
	if err != nil {
		return nil, false, err
	}
	if t.cacheEnabled() {
		if err := t.cache.StoreKey(it.path, key, hashes); err != nil {
			slog.Warn("cannot write the frame cache", "path", it.path, "err", err)
		}
	}
	return hashes, false, nil
}

// imageCacheKey namespaces the cached single-frame picture signatures; the
// version tag keeps a changed hash from reusing old entries.
func imageCacheKey() string {
	return "dedup:image:v1"
}

// hashImage returns the item's whole-frame signature, from the cache or by
// decoding the picture; k/n drive the progress line only.
func (t *tool) hashImage(it *item, k, n int) ([vhash.HashLen]byte, bool, error) {
	key := imageCacheKey()
	if t.cacheEnabled() {
		if hashes, ok := t.cache.LoadKey(it.path, key); ok && len(hashes) == 1 {
			t.phase("hashing %d/%d %s (using cached frame)", k, n, filepath.Base(it.path))
			return hashes[0], true, nil
		}
	}
	t.phase("hashing %d/%d %s (1 frame)", k, n, filepath.Base(it.path))
	h, err := vhash.ExtractSingle(t.r, t.ffmpegBin, it.path)
	if err != nil {
		return [vhash.HashLen]byte{}, false, err
	}
	if t.cacheEnabled() {
		if err := t.cache.StoreKey(it.path, key, [][vhash.HashLen]byte{h}); err != nil {
			slog.Warn("cannot write the frame cache", "path", it.path, "err", err)
		}
	}
	return h, false, nil
}

// extract hashes the frame signatures of every candidate: the video
// candidates on the screen grid, the still pictures as one whole-frame
// signature each. A failed extraction surfaces as a note and leaves the
// item out of the pairing.
func (t *tool) extract(items []item, candidates []int) {
	var pictures []int
	for i := range items {
		if items[i].isImage {
			pictures = append(pictures, i)
		}
	}
	total := len(candidates) + len(pictures)
	workers := min(t.jobs(), total)
	if workers <= 0 {
		return
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				k := int(next.Add(1)) - 1
				if k >= total {
					return
				}
				if k < len(candidates) {
					idx := candidates[k]
					it := &items[idx]
					hashes, cached, err := t.hashFrames(it, k+1, total, t.cfg.Frames)
					if err != nil {
						t.note(fmt.Sprintf("note: %s: %v", it.path, err))
						continue
					}
					it.hashes = hashes
					it.bg = vhash.BackgroundDistance(hashes, bgMinFrames(*it, t.cfg.Frames), 200)
					slog.Debug("signatures", "path", it.path, "frames", len(hashes), "background", it.bg, "cached", cached)
					continue
				}
				idx := pictures[k-len(candidates)]
				it := &items[idx]
				h, cached, err := t.hashImage(it, k+1, total)
				if err != nil {
					t.note(fmt.Sprintf("note: %s: %v", it.path, err))
					continue
				}
				it.hashes = [][vhash.HashLen]byte{h}
				slog.Debug("signatures", "path", it.path, "frames", 1, "cached", cached)
			}
		}()
	}
	wg.Wait()
}

// bgMinFrames returns how many sample positions apart two signatures must
// be for the self-similar background estimate: the calibration basis is
// 5 s of separation, which the evenly spread samples cover with one
// position on any file longer than a couple of minutes.
func bgMinFrames(it item, frames int) int {
	if it.duration <= 0 || frames <= 0 {
		return 1
	}
	spacing := it.duration / float64(frames)
	if spacing <= 0 {
		return 1
	}
	return max(1, int(math.Ceil(5/spacing)))
}

// bgTrustworthy reports whether a member's background estimate lets its
// positional matches be trusted: content-rich files (high background
// median) produce hashes that distinguish scenes, while low-detail content
// (dim VR rips, synthetic patterns, long static shots) hashes sparse and
// lets unrelated lookalikes collide near the threshold. An unknown
// background (-1) passes — there is nothing to distrust.
func bgTrustworthy(it item) bool {
	return it.bg < 0 || it.bg >= vhash.SelfSimilarBits
}

// verifyPairs re-samples the members of every screened pair on the denser
// verify grid and decides them. A pair survives only when both members'
// backgrounds are trustworthy (unless -force) and the dense positional
// fraction reaches -verify-match. The cheap screen on low-detail content
// can pass lookalikes; the dense grid plus the background gate is what
// keeps them out. Picture pairs carry their whole evidence in the single
// frame the screen compared — no denser grid exists for them — and skip
// both the gate and the dense extraction. Members the background gate
// rejects (without -force) skip the dense extraction — no pair containing
// them can survive. Groups form from verified pairs only, and the dense
// signatures replace the screening ones on the items so the report shows
// the verified fraction. A member whose dense extraction fails drops out
// of every pair it belongs to.
func (t *tool) verifyPairs(items []item, pairs [][2]int) [][2]int {
	if len(pairs) == 0 {
		return nil
	}
	maxBits := int(t.cfg.MaxDist * vhash.HashLen * 8)

	seen := map[int]bool{}
	var members []int
	for _, p := range pairs {
		if !t.cfg.Force && (!bgTrustworthy(items[p[0]]) || !bgTrustworthy(items[p[1]])) {
			continue // gate-rejected members would pay for nothing
		}
		for _, m := range p {
			if !seen[m] && !items[m].isImage {
				seen[m] = true
				members = append(members, m)
			}
		}
	}

	dense := make([][][vhash.HashLen]byte, len(items))
	var next atomic.Int64
	workers := min(t.jobs(), len(members))
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				k := int(next.Add(1)) - 1
				if k >= len(members) {
					return
				}
				idx := members[k]
				it := &items[idx]
				hashes, _, err := t.hashFrames(it, k+1, len(members), t.cfg.VerifyFrames)
				if err != nil {
					t.note(fmt.Sprintf("note: %s: verification failed: %v", it.path, err))
					continue
				}
				dense[idx] = hashes
			}
		}()
	}
	wg.Wait()

	var verified [][2]int
	rejectedSelf, rejectedWeak := 0, 0
	for _, p := range pairs {
		a, b := &items[p[0]], &items[p[1]]
		if a.isImage && b.isImage {
			// one frame is the whole evidence: the screen's distance
			// criterion decided it, there is no denser grid to re-sample
			verified = append(verified, p)
			continue
		}
		if !t.cfg.Force && (!bgTrustworthy(*a) || !bgTrustworthy(*b)) {
			rejectedSelf++
			continue
		}
		da, db := dense[p[0]], dense[p[1]]
		if len(da) == 0 || len(db) == 0 {
			continue // extraction failures already noted
		}
		frac := positionalFraction(da, db, maxBits)
		slog.Debug("verify pair", "a", a.path, "b", b.path, "fraction", frac, "bgA", a.bg, "bgB", b.bg)
		if frac < t.cfg.VerifyMatch {
			rejectedWeak++
			continue
		}
		verified = append(verified, p)
	}
	if rejectedSelf+rejectedWeak > 0 {
		t.note(fmt.Sprintf("note: %d screened pair(s) failed verification (%d self-similar low-detail content, %d weak dense match)",
			rejectedSelf+rejectedWeak, rejectedSelf, rejectedWeak))
	}
	for idx, h := range dense {
		if len(h) > 0 {
			items[idx].hashes = h
		}
	}
	return verified
}

// matchPairs screens every pair of signature-bearing items on the cheap
// grid, parallelizing across the outer (driver) rows while preserving
// deterministic pair order; verifyPairs decides the survivors. A picture
// pair's "grid" is its single whole frame: the screen passes it exactly
// when the two hashes sit within the picture budget of each other
// (imageMaxDist, capped by -max-dist).
func (t *tool) matchPairs(items []item) [][2]int {
	maxBits := int(t.cfg.MaxDist * vhash.HashLen * 8)
	workers := min(t.jobs(), len(items))
	if workers <= 1 {
		var matched [][2]int
		for i := range items {
			matched = append(matched, t.matchRow(items, i, maxBits)...)
		}
		return matched
	}
	rows := make([][][2]int, len(items))
	var next atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(next.Add(1)) - 1
				if i >= len(items) {
					return
				}
				rows[i] = t.matchRow(items, i, maxBits)
			}
		}()
	}
	wg.Wait()
	var matched [][2]int
	for _, row := range rows {
		matched = append(matched, row...)
	}
	return matched
}

func (t *tool) matchRow(items []item, i, maxBits int) [][2]int {
	if len(items[i].hashes) == 0 {
		return nil
	}
	// pictures carry one signature and no verification grid: they pair
	// under the much tighter built-in budget, which -max-dist can only
	// tighten
	bits := maxBits
	if items[i].isImage {
		share := imageMaxDist * float64(vhash.HashLen*8)
		bits = min(maxBits, int(share))
	}
	var matched [][2]int
	for j := i + 1; j < len(items); j++ {
		if len(items[j].hashes) == 0 {
			continue
		}
		if items[i].isImage != items[j].isImage {
			continue // a picture never pairs with a video
		}
		if !items[i].isImage && !compatibleDuration(items[i], items[j], t.cfg.Tolerance) {
			// transitive candidates may still be mutually incompatible
			// (A-B and B-C within tolerance, A-C not); the duration
			// tolerance means nothing for pictures
			continue
		}
		frac := positionalFraction(items[i].hashes, items[j].hashes, bits)
		slog.Debug("pair match", "a", items[i].path, "b", items[j].path, "fraction", frac)
		if frac >= t.cfg.MinMatch {
			matched = append(matched, [2]int{i, j})
		}
	}
	return matched
}

// positionalFraction returns the fraction of sample positions where two
// signature lists agree within maxBits. Both files sampled the same
// relative positions of their duration, so identical re-encodes hash nearly
// identically position by position; scene-cut outliers only cost their own
// position and stay tolerated by -min-match.
func positionalFraction(a, b [][vhash.HashLen]byte, maxBits int) float64 {
	n := min(len(a), len(b))
	if n == 0 {
		return 0
	}
	matched := 0
	for i := 0; i < n; i++ {
		if vhash.Hamming(a[i], b[i]) <= maxBits {
			matched++
		}
	}
	return float64(matched) / float64(n)
}

// report prints the duplicate groups (already ordered by sortGroups), the
// suggested keeper first, any applied renames or group failures, plus the
// savings/apply footer and the summary. With -json it emits the
// machine-readable document instead (see json.go) and prints nothing
// human-readable on stdout.
func (t *tool) report(items []item, groups [][]int, pairs [][2]int, elapsed time.Duration) {
	if t.cfg != nil && t.cfg.JSON {
		t.reportJSON(items, groups, pairs, elapsed)
		return
	}
	maxBits := 0
	if t.cfg != nil {
		maxBits = int(t.cfg.MaxDist * vhash.HashLen * 8)
	}
	var totalSaving int64
	for gi, members := range groups {
		var total int64
		for _, m := range members {
			total += items[m].size
		}
		saving := groupSaving(items, members)
		totalSaving += saving
		matchNote := ""
		if t.cfg != nil {
			if frac := groupMatchFraction(items, members, pairs, maxBits); frac >= 0 {
				matchNote = fmt.Sprintf(" - match %.0f%%", frac*100)
			}
		}
		t.rep.Raw(ui.WarnTone, "Duplicate content group #%d: %d files, %s (%s reclaimable)%s\n",
			gi+1, len(members), media.HumanBytes(total), media.HumanBytes(saving), matchNote)
		for k, m := range members {
			tag := "dup"
			if k == 0 {
				tag = "keep"
			}
			dur := "-" // pictures carry no timeline, whatever ffprobe says
			if items[m].hasDur && !items[m].isImage {
				dur = clock(items[m].duration)
			}
			t.rep.Raw(ui.Neutral, "  %-5s%s (%dx%d %s, %s, %s)\n", tag, items[m].path,
				items[m].width, items[m].height, items[m].codec, dur, media.HumanBytes(items[m].size))
		}
		if t.applied != nil {
			if gi < len(t.applied.renames) {
				for _, rn := range t.applied.renames[gi] {
					t.rep.Raw(ui.Neutral, "  renamed %s -> %s\n", rn.from, rn.to)
				}
			}
			if msg, ok := t.applied.failure(gi); ok {
				t.rep.Raw(ui.BadTone, "  failed: %s\n", msg)
			}
		}
		if bg := groupBackground(items, members); bg >= 0 && bg < vhash.SelfSimilarBits {
			t.rep.Raw(ui.WarnTone, "  note: member frames are highly self-similar (background median %d of %d bits) - matches may be spurious, verify manually before deleting\n", bg, vhash.Side*vhash.Side)
		}
	}
	if len(groups) > 0 {
		if t.applied != nil {
			t.rep.Raw(ui.Neutral, "\nRenamed %d lower-quality copy(ies) to .old; space is reclaimable once the .old backups are deleted.\n", t.applied.renamed)
		} else {
			t.rep.Raw(ui.Neutral, "\nPotential savings: %s in %d group(s); deletion is manual.\n", media.HumanBytes(totalSaving), len(groups))
		}
	}
	if t.applied != nil {
		failures := make([]ui.Failure, 0, len(t.applied.failures))
		for _, f := range t.applied.failures {
			failures = append(failures, ui.Failure{Path: f.path, Msg: f.msg})
		}
		// no skipped segment: verification rejects untrusted pairs before
		// grouping, so apply never skips a group
		t.rep.Summary("Done.", "Duplicate content groups", "", ui.Outcome{
			Done:     len(groups),
			Failed:   len(t.applied.failures),
			Failures: failures,
			Elapsed:  elapsed,
		})
		return
	}
	t.rep.Summary("Done.", "Duplicate content groups", "", ui.Outcome{
		Done:    len(groups),
		Elapsed: elapsed,
	})
}

// renameOp records one successful .old rename.
type renameOp struct {
	from, to string
}

// groupFailure records one group-level refusal/apply error.
type groupFailure struct {
	group int
	path  string
	msg   string
}

// applyResult carries the per-group rename lists plus counts and failures
// for the report.
type applyResult struct {
	renames  [][]renameOp // indexed by group, renames in order
	failures []groupFailure
	renamed  int
}

// failure returns the failure message recorded for a group, if any.
func (r applyResult) failure(group int) (string, bool) {
	for _, f := range r.failures {
		if f.group == group {
			return f.msg, true
		}
	}
	return "", false
}

// apply renames every lower-quality member (all but the keeper at index 0)
// of each group to <path>.old. Self-similar content never reaches here —
// verification rejects those pairs unless -force — so every group is
// applied; one whose paths leave the target directory, whose target already
// exists or whose rename fails is rolled back in reverse order and counted
// as one failure, while other groups continue.
func (t *tool) apply(items []item, groups [][]int) applyResult {
	res := applyResult{renames: make([][]renameOp, len(groups))}
	root, absErr := filepath.Abs(t.cfg.Dir)
	for gi, members := range groups {
		if absErr != nil {
			res.failures = append(res.failures, groupFailure{group: gi, path: items[members[0]].path, msg: fmt.Sprintf("cannot resolve target directory: %v", absErr)})
			continue
		}
		ops, err := renameGroup(root, items, members)
		if err != nil {
			res.failures = append(res.failures, groupFailure{group: gi, path: items[members[0]].path, msg: err.Error()})
			continue
		}
		res.renames[gi] = ops
		res.renamed += len(ops)
	}
	return res
}

// renameGroup validates and renames the losing members to <path>.old,
// rolling back any already-renamed member of the same group on error.
func renameGroup(root string, items []item, members []int) ([]renameOp, error) {
	if len(members) < 2 {
		return nil, nil
	}
	for _, m := range members {
		if err := insideDir(root, items[m].path); err != nil {
			return nil, err
		}
	}
	// The library scan can take hours; never rename the group away if the
	// keeper vanished or was replaced by something other than a file.
	keeper := items[members[0]].path
	if st, err := os.Stat(keeper); err != nil {
		return nil, fmt.Errorf("keeper unavailable: %v", err)
	} else if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("keeper is not a regular file: %s", keeper)
	}
	ops := make([]renameOp, 0, len(members)-1)
	for _, m := range members[1:] {
		from := items[m].path
		to := from + ".old"
		if err := insideDir(root, to); err != nil {
			return nil, err
		}
		if err := checkTarget(to); err != nil {
			return nil, err
		}
		ops = append(ops, renameOp{from: from, to: to})
	}
	var done []renameOp
	for _, op := range ops {
		// The pre-check above makes the common refusal happen before any
		// rename; renameNoReplace atomically refuses a target that appears
		// after that check instead of overwriting it.
		if err := renameNoReplace(op.from, op.to); err != nil {
			rb := rollbackRenames(done)
			if errors.Is(err, errTargetExists) {
				if rb != nil {
					return nil, fmt.Errorf("%v (rollback failed: %v)", err, rb)
				}
				return nil, err
			}
			if rb != nil {
				return nil, fmt.Errorf("rename %s -> %s failed: %v (rollback failed: %v)", op.from, op.to, err, rb)
			}
			return nil, fmt.Errorf("rename %s -> %s failed: %v", op.from, op.to, err)
		}
		done = append(done, op)
	}
	return done, nil
}

// checkTarget refuses an existing .old target (or one that cannot be
// checked), so an earlier backup is never overwritten.
func checkTarget(to string) error {
	if _, err := os.Lstat(to); err == nil {
		return fmt.Errorf("%w: %s", errTargetExists, to)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("cannot check target %s: %v", to, err)
	}
	return nil
}

// rollbackRenames restores renamed files in reverse order, refusing to
// overwrite an original that was recreated in the meantime.
func rollbackRenames(done []renameOp) error {
	var firstErr error
	for i := len(done) - 1; i >= 0; i-- {
		op := done[i]
		if err := renameNoReplace(op.to, op.from); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("%s -> %s: %v", op.to, op.from, err)
		}
	}
	return firstErr
}

// insideDir reports an error when path (resolved with filepath.Abs and
// filepath.Rel) falls outside the configured target directory root.
func insideDir(root, path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("cannot resolve path %s: %v", path, err)
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("path %s is outside target directory %s", path, root)
	}
	return nil
}

// sortGroups puts each group's highest-quality member first and orders the
// groups by reclaimable space with the keeper path as deterministic
// tie-break, so apply and report agree on numbering regardless of union
// order.
func sortGroups(items []item, groups [][]int) {
	for _, members := range groups {
		sortMembers(items, members)
	}
	sort.Slice(groups, func(a, b int) bool {
		if sa, sb := groupSaving(items, groups[a]), groupSaving(items, groups[b]); sa != sb {
			return sa > sb
		}
		return items[groups[a][0]].path < items[groups[b][0]].path
	})
}

// groupSaving totals the members' sizes minus the keeper (member 0, which
// sortMembers placed first).
func groupSaving(items []item, members []int) int64 {
	var total int64
	for _, m := range members {
		total += items[m].size
	}
	return total - items[members[0]].size
}

// groupBackground returns the smallest known background median among the
// members, or -1 when none carries one.
func groupBackground(items []item, members []int) int {
	bg := -1
	for _, m := range members {
		if b := items[m].bg; b >= 0 && (bg == -1 || b < bg) {
			bg = b
		}
	}
	return bg
}

// groupMatchFraction returns the match fraction of the group's weakest
// connecting pair — the least two members a pair holding the group
// together agrees on — or -1 when any member carries no signatures or no
// pair connects the group. The report shows it so borderline groups whose
// weakest link only just clears the thresholds stand out. Taking the
// weakest connecting pair rather than the weakest pair of any two members
// keeps a chained group's number honest: members far apart from each other
// were never claimed to be duplicates, the chain through the matching
// pairs is.
func groupMatchFraction(items []item, members []int, pairs [][2]int, maxBits int) float64 {
	inGroup := make(map[int]bool, len(members))
	for _, m := range members {
		if len(items[m].hashes) == 0 {
			return -1
		}
		inGroup[m] = true
	}
	frac := -1.0
	for _, p := range pairs {
		if !inGroup[p[0]] || !inGroup[p[1]] {
			continue
		}
		if f := pairMatchFraction(items, p[0], p[1], maxBits); frac < 0 || f < frac {
			frac = f
		}
	}
	return frac
}

// pairMatchFraction returns how much two members' signatures agree: for a
// picture pair the share of the whole-frame hash's bits that is identical
// (one signature carries no timeline, so bit agreement is its match
// fraction), for a video pair the positional fraction of the sampled
// signatures.
func pairMatchFraction(items []item, a, b, maxBits int) float64 {
	if items[a].isImage {
		return 1 - float64(vhash.Hamming(items[a].hashes[0], items[b].hashes[0]))/float64(vhash.HashLen*8)
	}
	return positionalFraction(items[a].hashes, items[b].hashes, maxBits)
}

// qualityScore packs the ranking profile into one comparable signed 64-bit
// integer (higher is better): pixels (24 bits) << 39, HDR rank (3) << 36,
// bit depth (4) << 32, bitrate in kbps (24) << 8, max audio channels (4)
// << 4, subtitle count (4). 24+3+4+24+4+4 = 63 bits, so the value stays
// non-negative and fits in an int64.
func (it item) qualityScore() int64 {
	pixels := clamp(int64(it.width)*int64(it.height), 16_777_215)
	hdr := clamp(int64(it.hdr), 7)
	depth := clamp(int64(it.bitDepth), 15)
	// ffprobe reports bitrates in bps; kbps keeps 24 bits ample for any encode.
	bitrate := clamp(int64(max(it.overallBitRate, it.videoBitRate))/1000, 16_777_215)
	channels := clamp(int64(it.audioChannels), 15)
	subs := clamp(int64(it.subtitles), 15)
	return pixels<<39 | hdr<<36 | depth<<32 | bitrate<<8 | channels<<4 | subs
}

// clamp limits v to [0, limit].
func clamp(v, limit int64) int64 {
	if v < 0 {
		return 0
	}
	if v > limit {
		return limit
	}
	return v
}

// sortMembers orders a group with the best quality profile first (see
// qualityScore), then the larger file, with the path as the deterministic
// tie-break; member 0 is the suggested keeper.
func sortMembers(items []item, members []int) {
	sort.Slice(members, func(a, b int) bool {
		x, y := items[members[a]], items[members[b]]
		if sx, sy := x.qualityScore(), y.qualityScore(); sx != sy {
			return sx > sy
		}
		if x.size != y.size {
			return x.size > y.size
		}
		return x.path < y.path
	})
}

// countWithoutDuration returns how many video items ffprobe could not
// produce a container duration for; still pictures have no timeline by
// design (they carry one frame, not a sampled one) and do not count.
func countWithoutDuration(items []item) int {
	n := 0
	for i := range items {
		if !items[i].hasDur && !items[i].isImage {
			n++
		}
	}
	return n
}

// candidateIndices marks items with at least one duration-compatible peer;
// only those pay for frame extraction. Items without a usable duration are
// never sampled (there is no timeline to spread the frames over), so they
// stay out of the comparison entirely; still pictures are sampled through
// their own single-frame path regardless of any bogus container duration.
func candidateIndices(items []item, tolPct float64) []int {
	compatible := make([]bool, len(items))
	for i := range items {
		if items[i].isImage || !items[i].hasDur {
			continue
		}
		for j := i + 1; j < len(items); j++ {
			if items[j].isImage || !items[j].hasDur {
				continue
			}
			if compatibleDuration(items[i], items[j], tolPct) {
				compatible[i], compatible[j] = true, true
			}
		}
	}
	var out []int
	for i, ok := range compatible {
		if ok {
			out = append(out, i)
		}
	}
	return out
}

func compatibleDuration(a, b item, tolPct float64) bool {
	if !a.hasDur || !b.hasDur {
		return true
	}
	return durationCompatible(a.duration, b.duration, tolPct)
}

// clock renders a media duration as h:mm:ss.
func clock(d float64) string {
	sec := int(math.Round(d))
	return fmt.Sprintf("%d:%02d:%02d", sec/3600, sec/60%60, sec%60)
}
