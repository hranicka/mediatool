package dedup

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hranicka/mediatool/internal/ignore"
	"github.com/hranicka/mediatool/internal/media"
	"github.com/hranicka/mediatool/internal/ui"
	"github.com/hranicka/mediatool/internal/vhash"
)

// patternFrame fills one vhash.Side x vhash.Side gray frame with
// deterministic pseudo-random content seeded by the frame index: frame t
// is always the same pixels, so the same content produces the same hash
// sequence, while different frames hash far apart.
func patternFrame(t int) []byte {
	rng := rand.New(rand.NewSource(int64(t)))
	frame := make([]byte, vhash.FrameLen)
	rng.Read(frame)
	return frame
}

// framesAt builds the raw stream of count frames starting at frame index
// start (frame k of the stream is pattern frame start+k).
func framesAt(start, count int) []byte {
	buf := make([]byte, 0, count*vhash.FrameLen)
	for t := start; t < start+count; t++ {
		buf = append(buf, patternFrame(t)...)
	}
	return buf
}

type seekCall struct {
	src  string
	t    float64
	args []string
}

type fakeFF struct {
	probeFor func(src string) (string, bool)
	frameFor func(src string, t float64) []byte

	mu    sync.Mutex
	seeks []seekCall
}

func (f *fakeFF) Output(name string, args ...string) ([]byte, error) {
	if name == "ffprobe" {
		src := args[len(args)-1]
		if f.probeFor != nil {
			if json, ok := f.probeFor(src); ok {
				return []byte(json), nil
			}
		}
		return []byte(`{"streams":[],"format":{}}`), nil
	}
	if name == "ffmpeg" {
		var call seekCall
		for i := 0; i+1 < len(args); i++ {
			switch args[i] {
			case "-ss":
				call.t, _ = strconv.ParseFloat(args[i+1], 64)
			case "-i":
				call.src = args[i+1]
			}
		}
		call.args = args
		f.mu.Lock()
		f.seeks = append(f.seeks, call)
		f.mu.Unlock()
		if f.frameFor != nil {
			return f.frameFor(call.src, call.t), nil
		}
		return []byte{}, nil
	}
	return []byte{}, nil
}

func (f *fakeFF) Stream(name string, args ...string) ([]byte, error) {
	return nil, nil
}

// seekCount reports how many frame extractions ran.
func (f *fakeFF) seekCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.seeks)
}

// seekSources counts the frame extractions per file base name.
func (f *fakeFF) seekSources() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]int{}
	for _, s := range f.seeks {
		out[filepath.Base(s.src)]++
	}
	return out
}

// contentFrames builds a frameFor answering the frame at seek time t: the
// file's content is one pattern frame per equal time region of regionW
// seconds, offset by the file's content group base. Files sharing a group
// answer identical frames for samples landing in the same region, so
// re-encodes of one edit match position by position, while a time shift
// wider than a region moves the samples to different frames.
func contentFrames(group map[string]int, regionW float64) func(src string, t float64) []byte {
	return func(src string, t float64) []byte {
		base := 1000 * group[filepath.Base(src)]
		return patternFrame(base + int(math.Floor(t/regionW)))
	}
}

func videoJSON(codec string, w, h int, dur string) string {
	return fmt.Sprintf(`{"streams":[{"index":0,"codec_name":"%s","codec_type":"video","width":%d,"height":%d,"disposition":{"attached_pic":0}}],"format":{"duration":"%s","size":"1000","bit_rate":"1"}}`, codec, w, h, dur)
}

// imageJSON answers ffprobe for a still picture: a single video stream
// with an image codec (mjpeg for jpg, png) and no container duration —
// the timeline pictures do not carry.
func imageJSON(codec string, w, h int) string {
	return fmt.Sprintf(`{"streams":[{"index":0,"codec_name":"%s","codec_type":"video","width":%d,"height":%d,"pix_fmt":"yuvj444p","disposition":{"attached_pic":0}}],"format":{"size":"1000"}}`, codec, w, h)
}

// testProfile drives videoProfileJSON for the technical-profile tests.
type testProfile struct {
	w, h                          int
	codec, pixFmt, transfer, prim string
	videoBitRate, overallBitRate  string
	audio                         []int
	subtitles                     int
	sideData                      []string
}

func videoProfileJSON(p testProfile) string {
	var b strings.Builder
	b.WriteString(`{"streams":[`)
	fmt.Fprintf(&b, `{"index":0,"codec_name":"%s","codec_type":"video","width":%d,"height":%d,"pix_fmt":"%s","color_transfer":"%s","color_primaries":"%s","bit_rate":"%s","disposition":{"attached_pic":0}`,
		p.codec, p.w, p.h, p.pixFmt, p.transfer, p.prim, p.videoBitRate)
	if len(p.sideData) > 0 {
		b.WriteString(`,"side_data_list":[`)
		for i, sd := range p.sideData {
			if i > 0 {
				b.WriteString(",")
			}
			fmt.Fprintf(&b, `{"side_data_type":"%s"}`, sd)
		}
		b.WriteString(`]`)
	}
	b.WriteString(`}`)
	idx := 1
	for _, ch := range p.audio {
		fmt.Fprintf(&b, `,{"index":%d,"codec_name":"aac","codec_type":"audio","channels":%d}`, idx, ch)
		idx++
	}
	for i := 0; i < p.subtitles; i++ {
		fmt.Fprintf(&b, `,{"index":%d,"codec_name":"subrip","codec_type":"subtitle"}`, idx)
		idx++
	}
	fmt.Fprintf(&b, `],"format":{"duration":"200.0","size":"1000","bit_rate":"%s"}}`, p.overallBitRate)
	return b.String()
}

func newDedupTool(dir string, ff *fakeFF, out *bytes.Buffer, cfg Config) *tool {
	cfg.Dir = dir
	if cfg.Frames == 0 {
		cfg.Frames = defaultFrames
	}
	if cfg.MinMatch == 0 {
		cfg.MinMatch = 0.8
	}
	if cfg.MaxDist == 0 {
		cfg.MaxDist = 0.15
	}
	if cfg.Tolerance == 0 {
		cfg.Tolerance = 5
	}
	if cfg.VerifyFrames == 0 {
		cfg.VerifyFrames = defaultVerifyFrames
	}
	if cfg.VerifyMatch == 0 {
		cfg.VerifyMatch = defaultVerifyMatch
	}
	return &tool{
		r:          ff,
		ffmpegBin:  "ffmpeg",
		ffprobeBin: "ffprobe",
		cfg:        &cfg,
		ignores:    mustIgnore(dir, "dedup", nil),
		rep:        ui.New(out, ui.Profile{}),
		cache:      vhash.Cache{Dir: cfg.CacheDir},
	}
}

// mustIgnore loads the ignore list, dropping the deprecation warnings
// (only the ignore package's own tests assert those).
func mustIgnore(dir, tool string, extra []string) ignore.List {
	l, _ := ignore.Load(dir, tool, extra)
	return l
}

func writeFile(t *testing.T, path string, n int) {
	t.Helper()
	if err := os.WriteFile(path, make([]byte, n), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestDedupRunAll pins the full pipeline: two re-encodes of one edit (with
// slightly different durations) form a group with the keeper suggestion,
// an unrelated file stays out entirely, and a video-less file is skipped.
func TestDedupRunAll(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "movie-a.mkv") // the content, 200 s
	b := filepath.Join(dir, "movie-b.mp4") // same edit, 198 s
	c := filepath.Join(dir, "unrelated.mkv")
	d := filepath.Join(dir, "audio-only.mkv")
	writeFile(t, a, 2_000)
	writeFile(t, b, 1_000)
	writeFile(t, c, 5_000)
	writeFile(t, d, 10)

	group := map[string]int{"movie-a.mkv": 1, "movie-b.mp4": 1, "unrelated.mkv": 2}
	ff := &fakeFF{probeFor: func(src string) (string, bool) {
		switch filepath.Base(src) {
		case "movie-a.mkv":
			return videoJSON("h264", 1920, 1080, "200.0"), true
		case "movie-b.mp4":
			return videoJSON("hevc", 1920, 1080, "198.0"), true
		case "unrelated.mkv":
			return videoJSON("h264", 1280, 720, "400.0"), true
		default:
			return `{"streams":[{"index":0,"codec_name":"mp3","codec_type":"audio"}],"format":{"duration":"100.0"}}`, true
		}
	}, frameFor: contentFrames(group, 20)}

	out := &bytes.Buffer{}
	tl := newDedupTool(dir, ff, out, Config{})
	if err := tl.runAll(); err != nil {
		t.Fatalf("runAll: %v", err)
	}

	got := out.String()
	if !strings.Contains(got, "Duplicate content group #1: 2 files") {
		t.Errorf("missing group header: %s", got)
	}
	if !strings.Contains(got, "keep "+a) || !strings.Contains(got, "dup  "+b) {
		t.Errorf("missing group members with tags (keeper first): %s", got)
	}
	if !strings.Contains(got, "(1920x1080 h264") || !strings.Contains(got, "(1920x1080 hevc") {
		t.Errorf("missing member metadata: %s", got)
	}
	if strings.Contains(got, "unrelated.mkv") {
		t.Errorf("the out-of-tolerance file must not appear at all: %s", got)
	}
	if !strings.Contains(got, "Skipping (no real video stream): "+d) {
		t.Errorf("the video-less file must be skipped: %s", got)
	}
	if !strings.Contains(got, "Potential savings: "+media.HumanBytes(1000)+" in 1 group(s)") {
		t.Errorf("missing savings line: %s", got)
	}
	if !strings.Contains(got, "Mode          : report only") {
		t.Errorf("non-apply run must advertise report-only mode: %s", got)
	}
	if !strings.Contains(got, "Done. Duplicate content groups: 1.") {
		t.Errorf("missing summary: %s", got)
	}
	// only the two duration-compatible files pay for frame extraction:
	// the screen grid (defaultFrames) each, then the dense verify grid
	// (defaultVerifyFrames) for the matched pair
	sources := ff.seekSources()
	if sources["movie-a.mkv"] != defaultFrames+defaultVerifyFrames || sources["movie-b.mp4"] != defaultFrames+defaultVerifyFrames {
		t.Errorf("exactly %d+%d seeks per verified pair required, got %v", defaultFrames, defaultVerifyFrames, sources)
	}
	if sources["unrelated.mkv"] != 0 || sources["audio-only.mkv"] != 0 {
		t.Errorf("unpaired files must not be sampled: %v", sources)
	}
}

// TestDedupImages pins picture support: two encodes of one picture group
// (the larger file keeps), an unrelated picture stays out, pictures carry
// no duration column and cost exactly one decode each; the no-duration
// note must not count them (they have no timeline by design).
func TestDedupImages(t *testing.T) {
	dir := t.TempDir()
	best := filepath.Join(dir, "poster.jpg")
	low := filepath.Join(dir, "fanart.png")
	other := filepath.Join(dir, "unrelated.jpg")
	writeFile(t, best, 2_000)
	writeFile(t, low, 1_000)
	writeFile(t, other, 500)

	ff := &fakeFF{probeFor: func(src string) (string, bool) {
		switch filepath.Base(src) {
		case "poster.jpg":
			return imageJSON("mjpeg", 1920, 1080), true
		case "fanart.png":
			return imageJSON("png", 1920, 1080), true
		default:
			return imageJSON("mjpeg", 1280, 720), true
		}
	}, frameFor: func(src string, _ float64) []byte {
		if filepath.Base(src) == "unrelated.jpg" {
			return patternFrame(43)
		}
		return patternFrame(42)
	}}

	// the no-duration note goes to stderr (rep.Note); capture it via a pipe
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStderr := os.Stderr
	os.Stderr = errW
	out := &bytes.Buffer{}
	tl := newDedupTool(dir, ff, out, Config{})
	runErr := tl.runAll()
	errW.Close()
	os.Stderr = oldStderr
	note, _ := io.ReadAll(errR)
	if runErr != nil {
		t.Fatalf("runAll: %v (out: %s)", runErr, out.String())
	}

	got := out.String()
	if !strings.Contains(got, "Duplicate content group #1: 2 files") {
		t.Errorf("the two picture encodes must group: %s", got)
	}
	if !strings.Contains(got, "keep "+best) || !strings.Contains(got, "dup  "+low) {
		t.Errorf("the larger picture must be keeper, got: %s", got)
	}
	if strings.Contains(got, "unrelated.jpg") {
		t.Errorf("the unrelated picture must not appear at all: %s", got)
	}
	if !strings.Contains(got, "(1920x1080 mjpeg, -, ") || !strings.Contains(got, "(1920x1080 png, -, ") {
		t.Errorf("pictures must carry no duration column: %s", got)
	}
	if strings.Contains(string(note), "no container duration") {
		t.Errorf("pictures must not count towards the no-duration note: %s", note)
	}
	// every picture pays exactly one decode
	sources := ff.seekSources()
	if sources["poster.jpg"] != 1 || sources["fanart.png"] != 1 || sources["unrelated.jpg"] != 1 {
		t.Errorf("each picture must cost one decode, got %v", sources)
	}
}

// TestDedupImagesNeverPairWithVideos pins the kind boundary: a picture
// whose hash collides with the video frames at the comparison position
// (a poster matching a film's shot) must not group with it — videos and
// pictures form separate same-kind groups even when every hash collides.
func TestDedupImagesNeverPairWithVideos(t *testing.T) {
	dir := t.TempDir()
	v1 := filepath.Join(dir, "v1.mkv")
	v2 := filepath.Join(dir, "v2.mkv")
	img1 := filepath.Join(dir, "poster.jpg")
	img2 := filepath.Join(dir, "fanart.png")
	writeFile(t, v1, 2_000)
	writeFile(t, v2, 1_000)
	writeFile(t, img1, 2_000)
	writeFile(t, img2, 1_000)

	// videos: one content-rich frame per 20 s region (distinct screen and
	// dense samples, trusted background); pictures: the region-0 frame —
	// the position where both grids start — so every cross-kind comparison
	// collides there. Without the kind rule the four files would form one
	// group.
	videos := contentFrames(map[string]int{"v1.mkv": 1, "v2.mkv": 1}, 20)
	isPicture := func(src string) bool {
		base := filepath.Base(src)
		return base == "poster.jpg" || base == "fanart.png"
	}
	ff := &fakeFF{probeFor: func(src string) (string, bool) {
		switch filepath.Base(src) {
		case "poster.jpg":
			return imageJSON("mjpeg", 1920, 1080), true
		case "fanart.png":
			return imageJSON("png", 1920, 1080), true
		default:
			return videoJSON("h264", 1920, 1080, "200.0"), true
		}
	}, frameFor: func(src string, t float64) []byte {
		if isPicture(src) {
			return patternFrame(1000) // region 0, where both grids start
		}
		return videos(src, t)
	}}

	out := &bytes.Buffer{}
	tl := newDedupTool(dir, ff, out, Config{})
	if err := tl.runAll(); err != nil {
		t.Fatalf("runAll: %v", err)
	}
	got := out.String()
	// split the report into group blocks: each must be same-kind
	var blocks []string
	var cur []string
	for _, line := range strings.Split(got, "\n") {
		if strings.HasPrefix(line, "Duplicate content group #") {
			if cur != nil {
				blocks = append(blocks, strings.Join(cur, "\n"))
			}
			cur = []string{line}
			continue
		}
		if cur != nil {
			cur = append(cur, line)
		}
	}
	if cur != nil {
		blocks = append(blocks, strings.Join(cur, "\n"))
	}
	if len(blocks) != 2 {
		t.Fatalf("expected two same-kind groups, got %d:\n%s", len(blocks), got)
	}
	videoBlock, pictureBlock := -1, -1
	for i, b := range blocks {
		hasVideo := strings.Contains(b, ".mkv")
		hasPicture := strings.Contains(b, ".jpg") || strings.Contains(b, ".png")
		switch {
		case hasVideo && !hasPicture:
			videoBlock = i
		case hasPicture && !hasVideo:
			pictureBlock = i
		default:
			t.Errorf("group block mixes pictures with videos:\n%s", b)
		}
	}
	if videoBlock < 0 || pictureBlock < 0 {
		t.Fatalf("missing a video or a picture group:\n%s", got)
	}
	sources := ff.seekSources()
	if sources["v1.mkv"] != defaultFrames+defaultVerifyFrames || sources["v2.mkv"] != defaultFrames+defaultVerifyFrames {
		t.Errorf("videos must be screened and verified, got %v", sources)
	}
	if sources["poster.jpg"] != 1 || sources["fanart.png"] != 1 {
		t.Errorf("pictures must cost one decode each, got %v", sources)
	}
}

// TestDedupImageApplyRenames pins that -apply treats picture losers like
// video copies: the lower-quality picture is renamed to .old, the keeper
// stays.
func TestDedupImageApplyRenames(t *testing.T) {
	dir := t.TempDir()
	best := filepath.Join(dir, "poster.jpg")
	low := filepath.Join(dir, "fanart.png")
	writeFile(t, best, 2_000)
	writeFile(t, low, 1_000)
	same := func(string, float64) []byte { return patternFrame(42) }
	ff := &fakeFF{probeFor: func(src string) (string, bool) {
		if filepath.Base(src) == "poster.jpg" {
			return imageJSON("mjpeg", 1920, 1080), true
		}
		return imageJSON("png", 1920, 1080), true
	}, frameFor: same}
	out := &bytes.Buffer{}
	tl := newDedupTool(dir, ff, out, Config{Apply: true})
	if err := tl.runAll(); err != nil {
		t.Fatalf("runAll: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "renamed "+low+" -> "+low+".old") {
		t.Errorf("picture loser must be renamed: %s", got)
	}
	if _, err := os.Stat(low); !os.IsNotExist(err) {
		t.Errorf("loser must be renamed away: %v", err)
	}
	if _, err := os.Stat(best); err != nil {
		t.Errorf("keeper must remain: %v", err)
	}
	if _, err := os.Stat(best + ".old"); !os.IsNotExist(err) {
		t.Errorf("keeper must not get a .old backup: %v", err)
	}
}

// TestDedupImageCacheReuse pins the picture signatures' cache: the second
// run reads the cached whole-frame hashes and touches ffmpeg not at all.
func TestDedupImageCacheReuse(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.jpg")
	b := filepath.Join(dir, "b.png")
	writeFile(t, a, 2_000)
	writeFile(t, b, 1_000)
	same := func(string, float64) []byte { return patternFrame(42) }
	newFF := func() *fakeFF {
		return &fakeFF{probeFor: func(src string) (string, bool) {
			if filepath.Base(src) == "a.jpg" {
				return imageJSON("mjpeg", 1920, 1080), true
			}
			return imageJSON("png", 1920, 1080), true
		}, frameFor: same}
	}
	cacheDir := t.TempDir()

	ff1 := newFF()
	out1 := &bytes.Buffer{}
	tl1 := newDedupTool(dir, ff1, out1, Config{CacheDir: cacheDir})
	if err := tl1.runAll(); err != nil {
		t.Fatalf("first runAll: %v", err)
	}
	if ff1.seekCount() != 2 {
		t.Fatalf("first run must decode both pictures once each, got %d seeks", ff1.seekCount())
	}

	ff2 := newFF()
	out2 := &bytes.Buffer{}
	tl2 := newDedupTool(dir, ff2, out2, Config{CacheDir: cacheDir})
	if err := tl2.runAll(); err != nil {
		t.Fatalf("second runAll: %v", err)
	}
	if ff2.seekCount() != 0 {
		t.Errorf("second run must be served entirely from the cache, got %d seeks", ff2.seekCount())
	}
	if out2.String() != out1.String() {
		t.Errorf("cached run must report the same result:\n%s\nvs\n%s", out1.String(), out2.String())
	}
}

// TestDedupPictureLookalikesStayOut is the end-to-end regression for the
// lookalike group: two different pictures 91 bits apart — within the old
// -max-dist budget, far beyond the picture threshold — must not group with
// their near-identical neighbour, while the true duplicate does. The
// crafted signatures go through the frame cache, so the pipeline decides
// them without ffmpeg.
func TestDedupPictureLookalikesStayOut(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.jpg")
	lookalike := filepath.Join(dir, "lookalike.jpg")
	dup := filepath.Join(dir, "copy.jpg")
	writeFile(t, a, 2_000)
	writeFile(t, lookalike, 1_000)
	writeFile(t, dup, 1_500)

	ha, h91 := hashesKDiffer(91)
	cacheDir := t.TempDir()
	cache := vhash.Cache{Dir: cacheDir}
	for path, h := range map[string][vhash.HashLen]byte{a: ha, lookalike: h91, dup: ha} {
		if err := cache.StoreKey(path, imageCacheKey(), [][vhash.HashLen]byte{h}); err != nil {
			t.Fatal(err)
		}
	}

	ff := &fakeFF{probeFor: func(string) (string, bool) {
		return imageJSON("mjpeg", 1920, 1080), true
	}}
	out := &bytes.Buffer{}
	tl := newDedupTool(dir, ff, out, Config{CacheDir: cacheDir})
	if err := tl.runAll(); err != nil {
		t.Fatalf("runAll: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "Duplicate content group #1: 2 files") {
		t.Errorf("the true duplicate must group with its original: %s", got)
	}
	if strings.Contains(got, lookalike) {
		t.Errorf("the 91-bit lookalike must not group: %s", got)
	}
	if !strings.Contains(got, "- match 100%") {
		t.Errorf("identical hashes must report match 100%%: %s", got)
	}
	if ff.seekCount() != 0 {
		t.Errorf("cached signatures must skip ffmpeg entirely: %v", ff.seekSources())
	}
}

// TestMatchRowNeverPairsAcrossKinds pins the kind rule at its source: a
// video and a picture with identical hashes must not pair, even though the
// positional comparison alone would pass them.
func TestMatchRowNeverPairsAcrossKinds(t *testing.T) {
	h := constantHash(0xAA)
	items := []item{
		{path: "/x/a.mkv", hashes: [][vhash.HashLen]byte{h}, bg: 500},
		{path: "/x/b.jpg", isImage: true, hashes: [][vhash.HashLen]byte{h}, bg: -1},
	}
	tl := &tool{cfg: &Config{MinMatch: 0.8, MaxDist: 0.15, Tolerance: 5}}
	maxDist := 0.15
	maxBits := int(maxDist * float64(vhash.HashLen) * 8)
	if got := tl.matchRow(items, 0, maxBits); len(got) != 0 {
		t.Errorf("a video must never pair with a picture: %v", got)
	}
	// same-kind pairs with the identical hash still pair
	items[1].isImage = false
	if got := tl.matchRow(items, 0, maxBits); len(got) != 1 {
		t.Errorf("the same-kind identical pair must pair: %v", got)
	}
}

// hashesKDiffer returns two signatures exactly k bits apart: b carries the
// low k bits set against the all-zero a.
func hashesKDiffer(k int) ([vhash.HashLen]byte, [vhash.HashLen]byte) {
	a := constantHash(0x00)
	b := a
	rem := k
	for i := range b {
		n := min(rem, 8)
		b[i] |= byte((1 << uint(n)) - 1)
		rem -= n
		if rem == 0 {
			break
		}
	}
	return a, b
}

// TestMatchRowPictureThreshold pins the picture budget: picture pairs need
// the much tighter built-in threshold (-max-dist can only tighten it),
// while video pairs keep the full -max-dist budget.
func TestMatchRowPictureThreshold(t *testing.T) {
	for _, tc := range []struct {
		name    string
		isImage bool
		bits    int
		maxDist float64
		want    bool
	}{
		{"picture at the budget pairs", true, 51, 0.15, true},
		{"picture one bit over the budget does not pair", true, 52, 0.15, false},
		{"picture lookalike distance does not pair", true, 91, 0.15, false},
		{"tighter -max-dist tightens pictures", true, 40, 0.03, false},
		{"video lookalike distance still pairs", false, 91, 0.15, true},
		{"video at the budget pairs", false, 153, 0.15, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ha, hb := hashesKDiffer(tc.bits)
			items := []item{
				{path: "/x/a", isImage: tc.isImage, hashes: [][vhash.HashLen]byte{ha}},
				{path: "/x/b", isImage: tc.isImage, hashes: [][vhash.HashLen]byte{hb}},
			}
			tl := &tool{cfg: &Config{MinMatch: 0.8, MaxDist: tc.maxDist, Tolerance: 5}}
			maxBits := int(tc.maxDist * float64(vhash.HashLen) * 8)
			if got := len(tl.matchRow(items, 0, maxBits)); (got == 1) != tc.want {
				t.Errorf("matchRow paired = %v, want %v", got == 1, tc.want)
			}
		})
	}
}

// TestDedupImageWithDurationBypassesTheGrid pins the bogus-duration case:
// ffprobe reports a tiny container duration for mjpeg pictures, which
// would make them duration candidates and run them through both the seek
// grid and the picture path — they must take the single-frame picture
// path exactly once and show no duration in the report.
func TestDedupImageWithDurationBypassesTheGrid(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.jpg")
	b := filepath.Join(dir, "b.jpg")
	writeFile(t, a, 2_000)
	writeFile(t, b, 1_000)
	same := func(string, float64) []byte { return patternFrame(42) }
	ff := &fakeFF{probeFor: func(string) (string, bool) {
		// the 0.04 s container duration ffprobe reports for mjpeg images
		return `{"streams":[{"index":0,"codec_name":"mjpeg","codec_type":"video","width":640,"height":480,"pix_fmt":"yuvj444p","disposition":{"attached_pic":0}}],"format":{"duration":"0.040000","size":"1000"}}`, true
	}, frameFor: same}
	out := &bytes.Buffer{}
	tl := newDedupTool(dir, ff, out, Config{})
	if err := tl.runAll(); err != nil {
		t.Fatalf("runAll: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "Duplicate content group #1: 2 files") {
		t.Errorf("the pictures must group: %s", got)
	}
	if !strings.Contains(got, "(640x480 mjpeg, -, ") {
		t.Errorf("pictures must carry no duration column: %s", got)
	}
	sources := ff.seekSources()
	if sources["a.jpg"] != 1 || sources["b.jpg"] != 1 {
		t.Errorf("each picture must take the single-frame path once, got %v", sources)
	}
}

// TestDedupSampleTimes pins the even spread: the centre of each of k equal
// duration bins, clear of the file's very start and end.
func TestDedupSampleTimes(t *testing.T) {
	got := sampleTimes(item{duration: 200, hasDur: true}, 10)
	want := []float64{10, 30, 50, 70, 90, 110, 130, 150, 170, 190}
	if len(got) != len(want) {
		t.Fatalf("got %d times, want %d", len(got), len(want))
	}
	for i := range want {
		if math.Abs(got[i]-want[i]) > 1e-9 {
			t.Errorf("time %d = %v, want %v", i, got[i], want[i])
		}
	}
	if one := sampleTimes(item{duration: 100, hasDur: true}, 1); len(one) != 1 || one[0] != 50 {
		t.Errorf("single sample must sit mid-file, got %v", one)
	}
}

// TestDedupShiftedCopyPinsTheTradeoff: the positional comparison matches
// re-encodes of one edit even with small duration differences or shifts,
// but a shift wide enough to move dense-grid samples across scene
// boundaries sinks the verified fraction. The cheap screen tolerates more
// drift than the dense verify grid on purpose: the denser evidence is what
// keeps lookalikes out, and shifted-start copies are the documented cost.
func TestDedupShiftedCopyPinsTheTradeoff(t *testing.T) {
	for _, tc := range []struct {
		name    string
		shift   float64
		wantDir bool // the shifted copy must still group
	}{
		{"small shift still groups", 2, true},
		{"shift across scene boundaries does not group", 5, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			a := filepath.Join(dir, "a.mkv")
			b := filepath.Join(dir, "b.mp4")
			writeFile(t, a, 2_000)
			writeFile(t, b, 1_000)
			// a: content frame per 20 s region; b: the same content shifted
			// by tc.shift seconds (b's frame at t is a's frame at t+shift).
			shift := tc.shift
			ff := &fakeFF{probeFor: func(src string) (string, bool) {
				if filepath.Base(src) == "a.mkv" {
					return videoJSON("h264", 1920, 1080, "200.0"), true
				}
				return videoJSON("hevc", 1920, 1080, "198.0"), true
			}, frameFor: func(src string, t float64) []byte {
				if filepath.Base(src) == "b.mp4" {
					return patternFrame(int(math.Floor((t + shift) / 20)))
				}
				return patternFrame(int(math.Floor(t / 20)))
			}}
			out := &bytes.Buffer{}
			tl := newDedupTool(dir, ff, out, Config{})
			if err := tl.runAll(); err != nil {
				t.Fatalf("runAll: %v", err)
			}
			grouped := strings.Contains(out.String(), "Duplicate content group #1: 2 files")
			if grouped != tc.wantDir {
				t.Errorf("shift %gs: grouped = %v, want %v (%s)", shift, grouped, tc.wantDir, out.String())
			}
		})
	}
}

// TestBGTrustworthy pins the background gate: content-rich files (median
// background at or above the self-similar threshold) and unknown estimates
// (nothing to distrust) pass; sparse low-detail content does not.
func TestBGTrustworthy(t *testing.T) {
	for _, tc := range []struct {
		bg   int
		want bool
	}{
		{-1, true},   // unknown: nothing to distrust
		{0, false},   // static content: every frame hashes the same
		{149, false}, // one bit below the threshold
		{150, true},  // at the threshold
		{500, true},
	} {
		if got := bgTrustworthy(item{bg: tc.bg}); got != tc.want {
			t.Errorf("bgTrustworthy(bg=%d) = %v, want %v", tc.bg, got, tc.want)
		}
	}
}

// regionDriftFrames answers b's frames like a's except in narrow time
// windows near the end of every 20 s region: the cheap screen grid lands on
// region centres and never sees the drift, the dense grid does. windowW
// selects the dense mismatch count: 20 s windows drift on every third
// dense sample (lookalike evidence), 200 s windows on exactly one (a true
// re-encode with a single scene-boundary outlier).
func regionDriftFrames(windowW float64) func(src string, t float64) []byte {
	return func(src string, t float64) []byte {
		if filepath.Base(src) == "b.mp4" {
			m := math.Mod(t, windowW)
			if m >= windowW-4 && m < windowW-2 {
				return patternFrame(7777)
			}
		}
		return patternFrame(int(math.Floor(t / 20)))
	}
}

// TestVerifyRejectsWeakDenseMatch pins the dense gate: a pair that clears
// the cheap screen (identical region-centre frames) but drifts across the
// denser grid stays out — the note reports the weak dense match and no
// group forms.
func TestVerifyRejectsWeakDenseMatch(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.mkv")
	b := filepath.Join(dir, "b.mp4")
	writeFile(t, a, 2_000)
	writeFile(t, b, 1_000)
	ff := &fakeFF{probeFor: func(src string) (string, bool) {
		if filepath.Base(src) == "a.mkv" {
			return videoJSON("h264", 1920, 1080, "200.0"), true
		}
		return videoJSON("hevc", 1920, 1080, "200.0"), true
	}, frameFor: regionDriftFrames(20)}
	out := &bytes.Buffer{}
	tl := newDedupTool(dir, ff, out, Config{})

	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStderr := os.Stderr
	os.Stderr = errW
	runErr := tl.runAll()
	errW.Close()
	os.Stderr = oldStderr
	note, _ := io.ReadAll(errR)
	if runErr != nil {
		t.Fatalf("runAll: %v (out: %s)", runErr, out.String())
	}

	if strings.Contains(out.String(), "Duplicate content group #") {
		t.Errorf("weak dense match must not group: %s", out.String())
	}
	if !strings.Contains(string(note), "weak dense match") {
		t.Errorf("stderr must note the weak dense match: %s", note)
	}
	// both members are trusted, so both pay for the dense grid even though
	// the pair does not survive
	sources := ff.seekSources()
	if sources["a.mkv"] != defaultFrames+defaultVerifyFrames || sources["b.mp4"] != defaultFrames+defaultVerifyFrames {
		t.Errorf("trusted members must be screened and verified, got %v", sources)
	}
}

// TestVerifyReportUsesDenseFraction pins that the group header reports the
// verified (dense) match fraction, not the screening one: the pair drifts
// on exactly one dense sample, clears the gate and shows 97% instead of
// the screen's 100%.
func TestVerifyReportUsesDenseFraction(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.mkv")
	b := filepath.Join(dir, "b.mp4")
	writeFile(t, a, 2_000)
	writeFile(t, b, 1_000)
	ff := &fakeFF{probeFor: func(src string) (string, bool) {
		if filepath.Base(src) == "a.mkv" {
			return videoJSON("h264", 1920, 1080, "200.0"), true
		}
		return videoJSON("hevc", 1920, 1080, "200.0"), true
	}, frameFor: regionDriftFrames(200)}
	out := &bytes.Buffer{}
	tl := newDedupTool(dir, ff, out, Config{})
	if err := tl.runAll(); err != nil {
		t.Fatalf("runAll: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "Duplicate content group #1: 2 files") {
		t.Fatalf("the dense-verified pair must group: %s", got)
	}
	if !strings.Contains(got, "- match 97%") {
		t.Errorf("header must show the dense fraction 29/30: %s", got)
	}
}

func TestReportSelfSimilarNote(t *testing.T) {
	items := []item{
		{path: "/x/a.mkv", size: 1000, width: 1920, height: 1080, codec: "h264", duration: 100, hasDur: true, bg: 60},
		{path: "/x/b.mp4", size: 800, width: 1920, height: 1080, codec: "h264", duration: 100, hasDur: true, bg: 500},
	}

	out := &bytes.Buffer{}
	tl := &tool{rep: ui.New(out, ui.Profile{})}
	tl.report(items, [][]int{{0, 1}}, [][2]int{{0, 1}}, 0)
	if !strings.Contains(out.String(), "highly self-similar (background median 60") {
		t.Errorf("self-similar group must carry a caution note: %s", out.String())
	}

	// content-rich members: no note
	items[0].bg = 500
	out.Reset()
	tl.report(items, [][]int{{0, 1}}, [][2]int{{0, 1}}, 0)
	if strings.Contains(out.String(), "self-similar") {
		t.Errorf("rich-content group must not warn: %s", out.String())
	}
}

// constantHash fills one signature with a single byte value: two different
// constants differ in every bit, identical constants match everywhere.
func constantHash(b byte) [vhash.HashLen]byte {
	var h [vhash.HashLen]byte
	for i := range h {
		h[i] = b
	}
	return h
}

// TestReportWeakestMatchFraction pins the group header's match fraction:
// the share of sample positions the weakest connecting pair in the group
// agrees on, so borderline groups (a match that only just clears
// -min-match) stand out instead of looking like certain duplicates.
func TestReportWeakestMatchFraction(t *testing.T) {
	a := make([][vhash.HashLen]byte, 10)
	b := make([][vhash.HashLen]byte, 10)
	c := make([][vhash.HashLen]byte, 10)
	for i := range a {
		a[i] = constantHash(byte(i))
		b[i] = constantHash(byte(i))
		c[i] = constantHash(byte(i))
	}
	// c differs from a/b at two positions: 8/10 = 80% of positions match
	c[3] = constantHash(0xAA)
	c[7] = constantHash(0xBB)

	items := []item{
		{path: "/x/a.mkv", size: 1000, width: 1920, height: 1080, codec: "h264", hashes: a},
		{path: "/x/b.mkv", size: 900, width: 1920, height: 1080, codec: "h264", hashes: b},
		{path: "/x/c.mkv", size: 800, width: 1920, height: 1080, codec: "h264", hashes: c},
	}
	out := &bytes.Buffer{}
	tl := &tool{rep: ui.New(out, ui.Profile{}), cfg: &Config{MaxDist: 0.15}}

	// identical pair: 100%
	tl.report(items, [][]int{{0, 1}}, [][2]int{{0, 1}}, 0)
	if !strings.Contains(out.String(), "- match 100%") {
		t.Errorf("identical pair must report match 100%%: %s", out.String())
	}

	// three-member group chained through b: the weakest connecting pair
	// (b/c at 80%) decides the header, not the identical a/b pair
	out.Reset()
	tl.report(items, [][]int{{0, 1, 2}}, [][2]int{{0, 1}, {1, 2}}, 0)
	if !strings.Contains(out.String(), "- match 80%") {
		t.Errorf("weakest pair must decide the fraction: %s", out.String())
	}

	// signature-less members (synthetic report calls) omit the fraction
	out.Reset()
	empty := []item{{path: "/x/a.mkv", size: 1000}, {path: "/x/b.mkv", size: 900}}
	tl.report(empty, [][]int{{0, 1}}, [][2]int{{0, 1}}, 0)
	if strings.Contains(out.String(), "reclaimable) - match") {
		t.Errorf("members without signatures must not show a fraction: %s", out.String())
	}
}

// TestReportPictureMatchFraction pins the picture group header's match
// fraction: the share of the whole-frame hash's bits the two pictures
// agree on (51 of 1024 differ → 95%), not a binary verdict.
func TestReportPictureMatchFraction(t *testing.T) {
	ha, hb := hashesKDiffer(51)
	items := []item{
		{path: "/x/a.jpg", size: 1000, width: 1920, height: 1080, codec: "mjpeg", isImage: true, bg: -1, hashes: [][vhash.HashLen]byte{ha}},
		{path: "/x/b.jpg", size: 900, width: 1920, height: 1080, codec: "mjpeg", isImage: true, bg: -1, hashes: [][vhash.HashLen]byte{hb}},
	}
	out := &bytes.Buffer{}
	tl := &tool{rep: ui.New(out, ui.Profile{}), cfg: &Config{MaxDist: 0.15}}
	tl.report(items, [][]int{{0, 1}}, [][2]int{{0, 1}}, 0)
	if !strings.Contains(out.String(), "- match 95%") {
		t.Errorf("picture pair must report its bit agreement: %s", out.String())
	}
}

func TestDedupFlagValidation(t *testing.T) {
	for _, args := range [][]string{
		{"-frames", "0", "dir"},
		{"-frames", "-2", "dir"},
		{"-min-match", "0", "dir"},
		{"-min-match", "1.2", "dir"},
		{"-max-dist", "0", "dir"},
		{"-max-dist", "1.5", "dir"},
		{"-verify-frames", "5", "dir"}, // denser than the screen grid
		{"-verify-match", "0", "dir"},
		{"-verify-match", "1.5", "dir"},
	} {
		if err := Run(args); err == nil {
			t.Errorf("Run(%v) must fail validation", args)
		}
	}
}

func TestCandidateIndicesWithMissingDuration(t *testing.T) {
	items := []item{
		{path: "a", duration: 100, hasDur: true},
		{path: "b", duration: 101, hasDur: true},                     // compatible with a
		{path: "c", duration: 300, hasDur: true},                     // incompatible with a and b
		{path: "d", hasDur: false},                                   // no duration: never sampled
		{path: "e.jpg", isImage: true, duration: 0.04, hasDur: true}, // picture: own path, never a candidate
	}
	got := candidateIndices(items, 5)
	if len(got) != 2 || got[0] != 0 || got[1] != 1 {
		t.Errorf("got %v, want [0 1] (only the compatible pair; duration-less items and pictures stay out)", got)
	}
}

func TestDedupNoDurationNote(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.mkv")
	b := filepath.Join(dir, "b.mkv")
	writeFile(t, a, 100)
	writeFile(t, b, 100)

	noDur := `{"streams":[{"index":0,"codec_name":"h264","codec_type":"video","width":320,"height":240,"disposition":{"attached_pic":0}}],"format":{"size":"1000","bit_rate":"1"}}`
	ff := &fakeFF{probeFor: func(src string) (string, bool) {
		if filepath.Base(src) == "a.mkv" {
			return noDur, true
		}
		return videoJSON("h264", 320, 240, "200.0"), true
	}, frameFor: func(string, float64) []byte {
		return patternFrame(1)
	}}
	out := &bytes.Buffer{}
	tl := newDedupTool(dir, ff, out, Config{})
	// the no-duration note goes to stderr (rep.Note); capture it via a pipe
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStderr := os.Stderr
	os.Stderr = errW
	runErr := tl.runAll()
	errW.Close()
	os.Stderr = oldStderr
	note, _ := io.ReadAll(errR)
	if runErr != nil {
		t.Fatalf("runAll: %v (out: %s)", runErr, out.String())
	}
	if !strings.Contains(string(note), "have no container duration") {
		t.Errorf("missing no-duration note on stderr: %s", note)
	}
	// without a duration there is no timeline to sample: neither file is
	// extracted and nothing groups
	if ff.seekCount() != 0 {
		t.Errorf("duration-less pairing must not extract anything, got %d seeks", ff.seekCount())
	}
	if !strings.Contains(out.String(), "Done. Duplicate content groups: 0.") {
		t.Errorf("no group expected: %s", out.String())
	}
}

func TestDedupSkipsIncompatiblePairs(t *testing.T) {
	dir := t.TempDir()
	paths := []string{
		filepath.Join(dir, "a.mkv"), // 100 s
		filepath.Join(dir, "b.mkv"), // 100 s - same content as a
		filepath.Join(dir, "c.mkv"), // 200 s - same frames, out of tolerance for a/b
	}
	for _, p := range paths {
		writeFile(t, p, 500)
	}
	durs := []string{"100.0", "100.0", "200.0"}
	group := map[string]int{"a.mkv": 1, "b.mkv": 1, "c.mkv": 1}
	ff := &fakeFF{probeFor: func(src string) (string, bool) {
		base := filepath.Base(src)
		for i, name := range []string{"a.mkv", "b.mkv", "c.mkv"} {
			if base == name {
				return videoJSON("h264", 320, 240, durs[i]), true
			}
		}
		return "", false
	}, frameFor: contentFrames(group, 10)}
	out := &bytes.Buffer{}
	tl := newDedupTool(dir, ff, out, Config{})
	if err := tl.runAll(); err != nil {
		t.Fatalf("runAll: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "Duplicate content group #1: 2 files") {
		t.Errorf("a and b must group, c must stay out: %s", got)
	}
	if strings.Contains(got, "dup  "+paths[2]) {
		t.Errorf("the out-of-tolerance c must not be grouped: %s", got)
	}
	sources := ff.seekSources()
	if sources["c.mkv"] != 0 {
		t.Errorf("only a and b may be sampled, got %v", sources)
	}
	if sources["a.mkv"] != defaultFrames+defaultVerifyFrames || sources["b.mkv"] != defaultFrames+defaultVerifyFrames {
		t.Errorf("a and b must each be screened and verified (%d+%d seeks), got %v", defaultFrames, defaultVerifyFrames, sources)
	}
}

func TestReportGroupOrderDeterministic(t *testing.T) {
	items := []item{
		{path: "/x/b1.mkv", size: 1000, width: 100, height: 100, codec: "h264"},
		{path: "/x/a1.mkv", size: 900, width: 100, height: 100, codec: "h264"},
		{path: "/x/d2.mkv", size: 1000, width: 100, height: 100, codec: "h264"},
		{path: "/x/c2.mkv", size: 900, width: 100, height: 100, codec: "h264"},
	}
	// two equal-saving groups: the tie-break (keeper path) must keep the
	// report stable regardless of union-find map order
	var first string
	for run := 0; run < 50; run++ {
		groups := unionGroups(4, [][2]int{{0, 1}, {2, 3}})
		sortGroups(items, groups)
		out := &bytes.Buffer{}
		tl := &tool{rep: ui.New(out, ui.Profile{})}
		tl.report(items, groups, [][2]int{{0, 1}, {2, 3}}, 0)
		if run == 0 {
			first = out.String()
			continue
		}
		if out.String() != first {
			t.Fatal("group order is not deterministic across runs")
		}
	}
	if !strings.Contains(first, "keep /x/b1.mkv") || strings.Index(first, "/x/b1.mkv") > strings.Index(first, "/x/d2.mkv") {
		t.Errorf("groups must be ordered by keeper path on ties: %s", first)
	}
}

func TestDedupRunAllIgnores(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "movie.mkv")
	writeFile(t, a, 100)

	ff := &fakeFF{probeFor: func(string) (string, bool) {
		return videoJSON("h264", 1920, 1080, "200.0"), true
	}}
	out := &bytes.Buffer{}
	tl := newDedupTool(dir, ff, out, Config{Ignores: []string{"movie"}})
	tl.ignores = mustIgnore(dir, "dedup", []string{"movie"})
	if err := tl.runAll(); err != nil {
		t.Fatalf("runAll: %v", err)
	}
	if !strings.Contains(out.String(), "Skipping (ignored): "+a) {
		t.Errorf("ignored file must be skipped: %s", out.String())
	}
	if ff.seekCount() != 0 {
		t.Errorf("ignored files must not be sampled: %v", ff.seekSources())
	}
}

func TestDedupRunAllGroupsThreeVersions(t *testing.T) {
	dir := t.TempDir()
	paths := []string{
		filepath.Join(dir, "x.mkv"),          // the content, big
		filepath.Join(dir, "x-reencode.mp4"), // smaller encode
		filepath.Join(dir, "x-old.avi"),      // smallest, worst
	}
	for i, p := range paths {
		writeFile(t, p, 3_000-1_000*i)
	}

	group := map[string]int{"x.mkv": 1, "x-reencode.mp4": 1, "x-old.avi": 1}
	ff := &fakeFF{probeFor: func(string) (string, bool) {
		return videoJSON("h264", 1920, 1080, "200.0"), true
	}, frameFor: contentFrames(group, 20)}

	out := &bytes.Buffer{}
	tl := newDedupTool(dir, ff, out, Config{})
	if err := tl.runAll(); err != nil {
		t.Fatalf("runAll: %v", err)
	}

	got := out.String()
	if !strings.Contains(got, "Duplicate content group #1: 3 files, "+media.HumanBytes(6000)+" ("+media.HumanBytes(3000)+" reclaimable)") {
		t.Errorf("missing three-member group header: %s", got)
	}
	// members ordered by size: the keeper first
	if !strings.Contains(got, "keep "+paths[0]) || !strings.Contains(got, "dup  "+paths[2]) {
		t.Errorf("wrong member order: %s", got)
	}
	if !strings.Contains(got, "Done. Duplicate content groups: 1.") {
		t.Errorf("missing summary: %s", got)
	}
}

// TestDedupCacheReuse pins the frame cache: the first run pays for the
// screen and verify seeks, a second run over unchanged files reads the
// cached signatures (both grids) and reports the same groups without
// touching ffmpeg; -no-cache opts out.
func TestDedupCacheReuse(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.mkv")
	b := filepath.Join(dir, "b.mkv")
	writeFile(t, a, 2_000)
	writeFile(t, b, 1_000)
	group := map[string]int{"a.mkv": 1, "b.mkv": 1}
	newFF := func() *fakeFF {
		return &fakeFF{probeFor: func(string) (string, bool) {
			return videoJSON("h264", 1920, 1080, "200.0"), true
		}, frameFor: contentFrames(group, 20)}
	}
	cacheDir := t.TempDir()

	ff1 := newFF()
	out1 := &bytes.Buffer{}
	tl1 := newDedupTool(dir, ff1, out1, Config{CacheDir: cacheDir})
	if err := tl1.runAll(); err != nil {
		t.Fatalf("first runAll: %v", err)
	}
	if ff1.seekCount() != 2*(defaultFrames+defaultVerifyFrames) {
		t.Fatalf("first run must seek every candidate on both grids, got %d", ff1.seekCount())
	}

	ff2 := newFF()
	out2 := &bytes.Buffer{}
	tl2 := newDedupTool(dir, ff2, out2, Config{CacheDir: cacheDir})
	if err := tl2.runAll(); err != nil {
		t.Fatalf("second runAll: %v", err)
	}
	if ff2.seekCount() != 0 {
		t.Errorf("second run must be served entirely from the cache, got %d seeks", ff2.seekCount())
	}
	if out2.String() != out1.String() {
		t.Errorf("cached run must report the same result:\n%s\nvs\n%s", out1.String(), out2.String())
	}

	ff3 := newFF()
	out3 := &bytes.Buffer{}
	tl3 := newDedupTool(dir, ff3, out3, Config{CacheDir: cacheDir, NoCache: true})
	if err := tl3.runAll(); err != nil {
		t.Fatalf("no-cache runAll: %v", err)
	}
	if ff3.seekCount() != 2*(defaultFrames+defaultVerifyFrames) {
		t.Errorf("-no-cache must re-extract, got %d seeks", ff3.seekCount())
	}
}

// TestDedupParallelMatchesSequential pins that the worker pools (extraction
// and pair matching) do not change the result: the parallel run reports
// byte-identical output to the sequential one.
func TestDedupParallelMatchesSequential(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.mkv")
	b := filepath.Join(dir, "b.mkv")
	c := filepath.Join(dir, "c.mkv")
	d := filepath.Join(dir, "d.mkv")
	writeFile(t, a, 2_000)
	writeFile(t, b, 1_000)
	writeFile(t, c, 3_000)
	writeFile(t, d, 500)
	group := map[string]int{"a.mkv": 1, "b.mkv": 1, "c.mkv": 2, "d.mkv": 2}
	newFF := func() *fakeFF {
		return &fakeFF{probeFor: func(src string) (string, bool) {
			switch filepath.Base(src) {
			case "a.mkv", "b.mkv":
				return videoJSON("h264", 1920, 1080, "200.0"), true
			case "c.mkv":
				return videoJSON("hevc", 1280, 720, "198.0"), true
			default:
				return videoJSON("h264", 1280, 720, "199.0"), true
			}
		}, frameFor: contentFrames(group, 20)}
	}

	outSeq := &bytes.Buffer{}
	tlSeq := newDedupTool(dir, newFF(), outSeq, Config{Jobs: 1})
	if err := tlSeq.runAll(); err != nil {
		t.Fatalf("sequential runAll: %v", err)
	}
	outPar := &bytes.Buffer{}
	tlPar := newDedupTool(dir, newFF(), outPar, Config{Jobs: 4})
	if err := tlPar.runAll(); err != nil {
		t.Fatalf("parallel runAll: %v", err)
	}
	// the Workers header line legitimately differs between the runs; the
	// found groups and their ordering must not
	withoutWorkers := func(s string) string {
		var kept []string
		for _, line := range strings.Split(s, "\n") {
			if !strings.HasPrefix(line, "Workers") {
				kept = append(kept, line)
			}
		}
		return strings.Join(kept, "\n")
	}
	if withoutWorkers(outPar.String()) != withoutWorkers(outSeq.String()) {
		t.Errorf("parallel output differs from sequential:\n%s\nvs\n%s", outSeq.String(), outPar.String())
	}
	if !strings.Contains(outSeq.String(), "Duplicate content group #1: 2 files") {
		t.Errorf("expected the a/b group in both runs: %s", outSeq.String())
	}
}

func TestQualityScoreRanksTechnicalProfile(t *testing.T) {
	base := item{width: 1920, height: 1080, bitDepth: 8, overallBitRate: 10_000_000, audioChannels: 6, subtitles: 1}
	baseScore := base.qualityScore()
	cases := map[string]func(*item){
		"resolution":      func(it *item) { it.width, it.height = 3840, 2160 },
		"HDR":             func(it *item) { it.hdr = 2 },
		"bit depth":       func(it *item) { it.bitDepth = 10 },
		"overall bitrate": func(it *item) { it.overallBitRate = 20_000_000 },
		"video bitrate":   func(it *item) { it.videoBitRate = 15_000_000 },
		"audio channels":  func(it *item) { it.audioChannels = 8 },
		"subtitles":       func(it *item) { it.subtitles = 3 },
	}
	for name, mutate := range cases {
		it := base
		mutate(&it)
		if got := it.qualityScore(); got <= baseScore {
			t.Errorf("%s score %d must be above baseline %d", name, got, baseScore)
		}
	}

	// max(overall, video) feeds the bitrate field.
	viaVideo := base
	viaVideo.videoBitRate = 15_000_000
	viaOverall := base
	viaOverall.overallBitRate = 15_000_000
	viaOverall.videoBitRate = 2_000_000
	if viaVideo.qualityScore() != viaOverall.qualityScore() {
		t.Errorf("bitrate must use max(overall, video): video=%d overall=%d", viaVideo.qualityScore(), viaOverall.qualityScore())
	}

	// HDR ranks strictly: SDR < HLG/bt2020 < HDR10 < HDR10+ < Dolby Vision.
	prev := int64(-1)
	for _, rank := range []int{0, 1, 2, 3, 4} {
		it := base
		it.hdr = rank
		got := it.qualityScore()
		if got <= prev {
			t.Errorf("HDR rank %d score %d must exceed previous %d", rank, got, prev)
		}
		prev = got
	}

	// Resolution dominates every lower field: 1080p SDR beats 720p DV.
	sdr1080 := item{width: 1920, height: 1080, bitDepth: 8, overallBitRate: 1_000_000}
	dv720 := item{width: 1280, height: 720, hdr: 4, bitDepth: 10, overallBitRate: 50_000_000, audioChannels: 8, subtitles: 5}
	if sdr1080.qualityScore() <= dv720.qualityScore() {
		t.Errorf("1080p SDR (%d) must outrank 720p DV (%d)", sdr1080.qualityScore(), dv720.qualityScore())
	}

	// HDR outranks bit depth at the same resolution.
	hdr8 := item{width: 1920, height: 1080, hdr: 2, bitDepth: 8}
	sdr10 := item{width: 1920, height: 1080, bitDepth: 10}
	if hdr8.qualityScore() <= sdr10.qualityScore() {
		t.Errorf("HDR10 8-bit (%d) must outrank SDR 10-bit (%d)", hdr8.qualityScore(), sdr10.qualityScore())
	}

	// All fields clamp so the packed score stays within 63 bits.
	huge := item{width: 200_000, height: 200_000, hdr: 99, bitDepth: 99, overallBitRate: 1 << 40, videoBitRate: 1 << 40, audioChannels: 99, subtitles: 99}
	if score := huge.qualityScore(); score <= 0 {
		t.Errorf("clamped score must stay positive within 63 bits, got %d", score)
	}
}

func TestSortMembersUsesQualityProfile(t *testing.T) {
	items := []item{
		{path: "/x/big-sdr.mkv", size: 5000, width: 1920, height: 1080, hdr: 0, bitDepth: 8, overallBitRate: 5_000_000},
		{path: "/x/small-hdr.mkv", size: 1000, width: 1920, height: 1080, hdr: 2, bitDepth: 10, overallBitRate: 10_000_000},
	}
	members := []int{0, 1}
	sortMembers(items, members)
	if members[0] != 1 {
		t.Fatalf("HDR10 copy must be keeper despite smaller size, got order %v", members)
	}

	// Same profile: size desc, then path asc.
	tied := []item{
		{path: "/x/c.mkv", size: 100, width: 1280, height: 720, bitDepth: 8},
		{path: "/x/a.mkv", size: 100, width: 1280, height: 720, bitDepth: 8},
		{path: "/x/b.mkv", size: 200, width: 1280, height: 720, bitDepth: 8},
	}
	order := []int{0, 1, 2}
	sortMembers(tied, order)
	want := []int{2, 1, 0}
	for i := range want {
		if order[i] != want[i] {
			t.Errorf("tie order = %v, want %v", order, want)
			break
		}
	}
}

func TestProbeItemQualityProfile(t *testing.T) {
	dir := t.TempDir()
	type want struct {
		hdr, depth, videoBR, overallBR, channels, audioStreams, subtitles int
	}
	cases := []struct {
		name string
		json string
		want want
	}{
		{
			name: "dolby vision",
			json: videoProfileJSON(testProfile{w: 3840, h: 2160, codec: "hevc", pixFmt: "yuv420p10le", transfer: "smpte2084", prim: "bt2020", videoBitRate: "15000000", overallBitRate: "25000000", audio: []int{2, 6}, subtitles: 2, sideData: []string{"DOVI configuration record"}}),
			want: want{hdr: 4, depth: 10, videoBR: 15_000_000, overallBR: 25_000_000, channels: 6, audioStreams: 2, subtitles: 2},
		},
		{
			name: "hdr10 plus",
			json: videoProfileJSON(testProfile{w: 1920, h: 1080, codec: "hevc", pixFmt: "yuv420p12le", transfer: "smpte2084", prim: "bt2020", videoBitRate: "12000000", overallBitRate: "18000000", audio: []int{6}, sideData: []string{"HDR10+ dynamic metadata"}}),
			want: want{hdr: 3, depth: 12, videoBR: 12_000_000, overallBR: 18_000_000, channels: 6, audioStreams: 1},
		},
		{
			name: "hdr10 pq",
			json: videoProfileJSON(testProfile{w: 1920, h: 1080, codec: "hevc", pixFmt: "p010le", transfer: "smpte2084", prim: "bt2020", videoBitRate: "10000000", overallBitRate: "15000000"}),
			want: want{hdr: 2, depth: 10, videoBR: 10_000_000, overallBR: 15_000_000},
		},
		{
			name: "hlg transfer",
			json: videoProfileJSON(testProfile{w: 1920, h: 1080, codec: "hevc", pixFmt: "yuv420p10le", transfer: "arib-std-b67", prim: "bt2020"}),
			want: want{hdr: 1, depth: 10},
		},
		{
			name: "bt2020 fallback",
			json: videoProfileJSON(testProfile{w: 1920, h: 1080, codec: "hevc", pixFmt: "yuv420p", prim: "bt2020"}),
			want: want{hdr: 1, depth: 8},
		},
		{
			name: "sdr 8bit",
			json: videoProfileJSON(testProfile{w: 1280, h: 720, codec: "h264", pixFmt: "yuv420p", prim: "bt709", videoBitRate: "4000000", overallBitRate: "5000000", audio: []int{2}}),
			want: want{hdr: 0, depth: 8, videoBR: 4_000_000, overallBR: 5_000_000, channels: 2, audioStreams: 1},
		},
		{
			name: "nv12 is 8bit",
			json: videoProfileJSON(testProfile{w: 1280, h: 720, codec: "h264", pixFmt: "nv12"}),
			want: want{depth: 8},
		},
		{
			name: "unknown fields",
			json: videoProfileJSON(testProfile{w: 640, h: 480, codec: "h264"}),
			want: want{},
		},
	}
	probes := map[string]string{}
	for i, c := range cases {
		probes[fmt.Sprintf("f%d.mkv", i)] = c.json
	}
	ff := &fakeFF{probeFor: func(src string) (string, bool) {
		js, ok := probes[filepath.Base(src)]
		return js, ok
	}}
	tl := &tool{r: ff, ffprobeBin: "ffprobe"}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(dir, fmt.Sprintf("f%d.mkv", i))
			it, err := tl.probeItem(path)
			if err != nil {
				t.Fatalf("probeItem: %v", err)
			}
			got := want{it.hdr, it.bitDepth, it.videoBitRate, it.overallBitRate, it.audioChannels, it.audioStreams, it.subtitles}
			if got != c.want {
				t.Errorf("profile = %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestDedupApplyRenamesAndRescanFindsNoGroup(t *testing.T) {
	dir := t.TempDir()
	// z-best sorts after the losers in walk order and is the smallest file,
	// so only the quality profile can put it first.
	best := filepath.Join(dir, "z-best.mkv")
	low1 := filepath.Join(dir, "low1.mp4")
	low2 := filepath.Join(dir, "low2.avi")
	writeFile(t, best, 1_000)
	writeFile(t, low1, 5_000)
	writeFile(t, low2, 3_000)
	probes := map[string]string{
		"z-best.mkv": videoProfileJSON(testProfile{w: 1920, h: 1080, codec: "hevc", pixFmt: "yuv420p10le", transfer: "smpte2084", prim: "bt2020", videoBitRate: "15000000", overallBitRate: "20000000", audio: []int{6}, subtitles: 2}),
		"low1.mp4":   videoProfileJSON(testProfile{w: 1920, h: 1080, codec: "h264", pixFmt: "yuv420p", prim: "bt709", videoBitRate: "5000000", overallBitRate: "8000000", audio: []int{2}}),
		"low2.avi":   videoProfileJSON(testProfile{w: 1280, h: 720, codec: "mpeg4", pixFmt: "yuv420p", videoBitRate: "2000000", overallBitRate: "3000000", audio: []int{2}}),
	}
	group := map[string]int{"z-best.mkv": 1, "low1.mp4": 1, "low2.avi": 1}
	newFF := func() *fakeFF {
		return &fakeFF{probeFor: func(src string) (string, bool) {
			js, ok := probes[filepath.Base(src)]
			return js, ok
		}, frameFor: contentFrames(group, 20)}
	}
	out := &bytes.Buffer{}
	tl := newDedupTool(dir, newFF(), out, Config{Apply: true})
	if err := tl.runAll(); err != nil {
		t.Fatalf("runAll: %v", err)
	}
	got := out.String()
	for _, want := range []string{
		"rename lower-quality copies to .old",
		"Duplicate content group #1: 3 files",
		"keep " + best,
		"dup  " + low1,
		"dup  " + low2,
		"renamed " + low1 + " -> " + low1 + ".old",
		"renamed " + low2 + " -> " + low2 + ".old",
		"Renamed 2 lower-quality copy(ies) to .old; space is reclaimable once the .old backups are deleted.",
		"Done. Duplicate content groups: 1.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Potential savings") || strings.Contains(got, "deletion is manual") {
		t.Errorf("apply footer must not claim manual deletion or free space: %s", got)
	}
	if _, err := os.Stat(best); err != nil {
		t.Errorf("keeper must remain untouched: %v", err)
	}
	if _, err := os.Stat(best + ".old"); !os.IsNotExist(err) {
		t.Errorf("keeper must not get a .old backup, stat err=%v", err)
	}
	for _, p := range []string{low1, low2} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s must be renamed away, stat err=%v", p, err)
		}
		if st, err := os.Stat(p + ".old"); err != nil || st.Size() == 0 {
			t.Errorf("%s.old must exist with content, size=%v err=%v", p, st, err)
		}
	}

	// A fresh scan sees only the keeper: .old is not a media extension.
	out2 := &bytes.Buffer{}
	tl2 := newDedupTool(dir, newFF(), out2, Config{})
	if err := tl2.runAll(); err != nil {
		t.Fatalf("rescan runAll: %v", err)
	}
	got2 := out2.String()
	if !strings.Contains(got2, "Done. Duplicate content groups: 0.") {
		t.Errorf("rescan must find no group: %s", got2)
	}
	if strings.Contains(got2, "Duplicate content group #1") || strings.Contains(got2, "low1.mp4") || strings.Contains(got2, "low2.avi") {
		t.Errorf("rescan must ignore .old backups: %s", got2)
	}
}

func TestDedupApplyRefusesExistingOldAndContinues(t *testing.T) {
	dir := t.TempDir()
	a1 := filepath.Join(dir, "a1.mkv")
	a2 := filepath.Join(dir, "a2.mkv")
	b1 := filepath.Join(dir, "b1.mkv")
	b2 := filepath.Join(dir, "b2.mkv")
	writeFile(t, a1, 2_000) // same profile: the larger file wins the keeper slot
	writeFile(t, a2, 1_000)
	writeFile(t, b1, 3_000)
	writeFile(t, b2, 1_000)
	if err := os.WriteFile(a2+".old", []byte("existing backup"), 0o644); err != nil {
		t.Fatal(err)
	}
	probe := videoProfileJSON(testProfile{w: 1920, h: 1080, codec: "h264", pixFmt: "yuv420p", prim: "bt709", videoBitRate: "5000000", overallBitRate: "8000000", audio: []int{2}})
	group := map[string]int{"a1.mkv": 1, "a2.mkv": 1, "b1.mkv": 2, "b2.mkv": 2}
	ff := &fakeFF{probeFor: func(string) (string, bool) { return probe, true }, frameFor: contentFrames(group, 20)}
	out := &bytes.Buffer{}
	tl := newDedupTool(dir, ff, out, Config{Apply: true})
	if err := tl.runAll(); err != nil {
		t.Fatalf("runAll: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "Duplicate content group #1:") || !strings.Contains(got, "Duplicate content group #2:") {
		t.Fatalf("expected two groups: %s", got)
	}
	if !strings.Contains(got, "failed: target already exists: "+a2+".old") {
		t.Errorf("missing refusal failure: %s", got)
	}
	if !strings.Contains(got, "renamed "+b2+" -> "+b2+".old") {
		t.Errorf("the other group must still apply: %s", got)
	}
	if strings.Contains(got, "renamed "+a2) {
		t.Errorf("failed group must not rename anything: %s", got)
	}
	if !strings.Contains(got, "Renamed 1 lower-quality copy(ies) to .old") {
		t.Errorf("footer must count only successful renames: %s", got)
	}
	if !strings.Contains(got, "Done. Duplicate content groups: 2.") {
		t.Errorf("summary must count the groups: %s", got)
	}
	for _, p := range []string{a1, a2, b1} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s must remain: %v", p, err)
		}
	}
	if _, err := os.Stat(a1 + ".old"); !os.IsNotExist(err) {
		t.Errorf("kept/failed group must not have .old backups, err=%v", err)
	}
	data, err := os.ReadFile(a2 + ".old")
	if err != nil || string(data) != "existing backup" {
		t.Errorf("existing .old must stay intact: %q err=%v", data, err)
	}
	if _, err := os.Stat(b2); !os.IsNotExist(err) {
		t.Errorf("loser in successful group must be renamed: err=%v", err)
	}
	if _, err := os.Stat(b2 + ".old"); err != nil {
		t.Errorf("loser backup missing: %v", err)
	}
}

func TestDedupApplyRollsBackGroupOnRenameError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("permission-based rename failure is not reproducible as root")
	}
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(dir, "keep.mkv")
	ok := filepath.Join(dir, "ok.mkv")
	fail := filepath.Join(sub, "fail.mkv")
	writeFile(t, keep, 3_000)
	writeFile(t, ok, 2_000)
	writeFile(t, fail, 1_000)
	probe := videoProfileJSON(testProfile{w: 1920, h: 1080, codec: "h264", pixFmt: "yuv420p", prim: "bt709", videoBitRate: "5000000", overallBitRate: "8000000", audio: []int{2}})
	group := map[string]int{"keep.mkv": 1, "ok.mkv": 1, "fail.mkv": 1}
	ff := &fakeFF{probeFor: func(string) (string, bool) { return probe, true }, frameFor: contentFrames(group, 20)}
	if err := os.Chmod(sub, 0o555); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(sub, 0o755)
	out := &bytes.Buffer{}
	tl := newDedupTool(dir, ff, out, Config{Apply: true})
	if err := tl.runAll(); err != nil {
		t.Fatalf("runAll: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "failed: rename ") {
		t.Errorf("missing rename failure: %s", got)
	}
	if !strings.Contains(got, "Done. Duplicate content groups: 1.") {
		t.Errorf("summary must count the groups: %s", got)
	}
	if !strings.Contains(got, "Renamed 0 lower-quality copy(ies) to .old") {
		t.Errorf("footer must report zero completed renames: %s", got)
	}
	for _, p := range []string{keep, ok, fail} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s must remain after rollback: %v", p, err)
		}
		if _, err := os.Stat(p + ".old"); !os.IsNotExist(err) {
			t.Errorf("%s.old must not exist after rollback, err=%v", p, err)
		}
	}
}

// TestDedupSelfSimilarPairsGatedByDefault pins the background gate: pairs
// on low-detail content (every frame hashes the same, background median 0)
// pass the cheap screen but never form a group by default — the dense
// verification rejects them before grouping and the members do not even pay
// for the dense grid. -force includes them and the report keeps the
// self-similar caution note.
func TestDedupSelfSimilarPairsGatedByDefault(t *testing.T) {
	for _, tc := range []struct {
		name  string
		force bool
	}{
		{"gated without force", false},
		{"included with force", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			best := filepath.Join(dir, "a.mkv")
			low := filepath.Join(dir, "b.mkv")
			writeFile(t, best, 2_000)
			writeFile(t, low, 1_000)
			probe := videoProfileJSON(testProfile{w: 1920, h: 1080, codec: "h264", pixFmt: "yuv420p", prim: "bt709", videoBitRate: "5000000", overallBitRate: "8000000", audio: []int{2}})
			// identical (all-zero) frames at every seek: every hash is the
			// same, the background median is 0 and the content is not
			// detailed enough to trust positional matches.
			ff := &fakeFF{probeFor: func(string) (string, bool) { return probe, true }, frameFor: func(string, float64) []byte {
				return make([]byte, vhash.FrameLen)
			}}
			out := &bytes.Buffer{}
			tl := newDedupTool(dir, ff, out, Config{Apply: true, Force: tc.force})

			// verification notes go to stderr
			errR, errW, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			oldStderr := os.Stderr
			os.Stderr = errW
			runErr := tl.runAll()
			errW.Close()
			os.Stderr = oldStderr
			note, _ := io.ReadAll(errR)
			if runErr != nil {
				t.Fatalf("runAll: %v (out: %s)", runErr, out.String())
			}

			got := out.String()
			if tc.force {
				if !strings.Contains(got, "(force: including self-similar pairs)") {
					t.Errorf("header must note force mode: %s", got)
				}
				if !strings.Contains(got, "Duplicate content group #1: 2 files") {
					t.Errorf("forced run must group the pair: %s", got)
				}
				if !strings.Contains(got, "highly self-similar") {
					t.Errorf("self-similar caution note must remain: %s", got)
				}
				if !strings.Contains(got, "renamed "+low+" -> "+low+".old") {
					t.Errorf("forced run must rename the loser: %s", got)
				}
				if _, err := os.Stat(low); !os.IsNotExist(err) {
					t.Errorf("loser must be renamed with -force, err=%v", err)
				}
				if _, err := os.Stat(low + ".old"); err != nil {
					t.Errorf("forced .old backup missing: %v", err)
				}
				if _, err := os.Stat(best); err != nil {
					t.Errorf("keeper must remain: %v", err)
				}
				// both members pay for the dense grid when forced
				sources := ff.seekSources()
				if sources["a.mkv"] != defaultFrames+defaultVerifyFrames || sources["b.mkv"] != defaultFrames+defaultVerifyFrames {
					t.Errorf("forced members must be screened and verified, got %v", sources)
				}
			} else {
				if !strings.Contains(got, "Done. Duplicate content groups: 0.") {
					t.Errorf("gated pair must not form a group: %s", got)
				}
				if strings.Contains(got, "  renamed ") {
					t.Errorf("gated run must rename nothing: %s", got)
				}
				if !strings.Contains(string(note), "failed verification") || !strings.Contains(string(note), "self-similar low-detail content") {
					t.Errorf("gating must be noted on stderr: %s", note)
				}
				for _, p := range []string{best, low} {
					if _, err := os.Stat(p); err != nil {
						t.Errorf("%s must remain when gated: %v", p, err)
					}
					if _, err := os.Stat(p + ".old"); !os.IsNotExist(err) {
						t.Errorf("%s.old must not exist when gated, err=%v", p, err)
					}
				}
				// gate-rejected members skip the dense grid entirely
				sources := ff.seekSources()
				if sources["a.mkv"] != defaultFrames || sources["b.mkv"] != defaultFrames {
					t.Errorf("gate-rejected members must not pay for verification, got %v", sources)
				}
			}
		})
	}
}

func TestApplyRejectsPathsOutsideTargetDir(t *testing.T) {
	dir := t.TempDir()
	sibling := dir + "2" // shares the target dir as a string prefix
	outside := t.TempDir()
	if err := os.Mkdir(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(sibling)
	keep := filepath.Join(dir, "keep.mkv")
	siblingLow := filepath.Join(sibling, "low.mkv")
	low := filepath.Join(outside, "low.mkv")
	writeFile(t, keep, 2_000)
	writeFile(t, siblingLow, 1_000)
	writeFile(t, low, 1_000)
	items := []item{
		{path: keep, size: 2_000, width: 1920, height: 1080, bitDepth: 8, bg: 500},
		{path: siblingLow, size: 1_000, width: 1920, height: 1080, bitDepth: 8, bg: 500},
		{path: low, size: 1_000, width: 1920, height: 1080, bitDepth: 8, bg: 500},
	}
	out := &bytes.Buffer{}
	tl := newDedupTool(dir, &fakeFF{}, out, Config{Apply: true})
	for _, group := range [][]int{{0, 1}, {0, 2}} {
		res := tl.apply(items, [][]int{group})
		if res.renamed != 0 || len(res.failures) != 1 {
			t.Fatalf("apply outside path: renamed=%d failures=%+v", res.renamed, res.failures)
		}
		if !strings.Contains(res.failures[0].msg, "outside target directory") {
			t.Errorf("failure must explain the outside path: %+v", res.failures[0])
		}
	}
	for _, p := range []string{keep, siblingLow, low} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s must remain: %v", p, err)
		}
	}
	if _, err := os.Stat(low + ".old"); !os.IsNotExist(err) {
		t.Errorf("outside loser must not be renamed, err=%v", err)
	}
}

func TestApplyRefusesWhenKeeperMissing(t *testing.T) {
	dir := t.TempDir()
	keep := filepath.Join(dir, "keep.mkv")
	low := filepath.Join(dir, "low.mkv")
	writeFile(t, low, 1_000)
	items := []item{
		{path: keep, size: 2_000, width: 1920, height: 1080, bitDepth: 8, bg: 500},
		{path: low, size: 1_000, width: 1920, height: 1080, bitDepth: 8, bg: 500},
	}
	tl := newDedupTool(dir, &fakeFF{}, &bytes.Buffer{}, Config{Apply: true})
	res := tl.apply(items, [][]int{{0, 1}})
	if res.renamed != 0 || len(res.failures) != 1 {
		t.Fatalf("apply missing keeper: renamed=%d failures=%+v", res.renamed, res.failures)
	}
	if !strings.Contains(res.failures[0].msg, "keeper unavailable") {
		t.Errorf("failure must explain the missing keeper: %+v", res.failures[0])
	}
	if _, err := os.Stat(low); err != nil {
		t.Errorf("loser must remain when the keeper is missing: %v", err)
	}
	if _, err := os.Stat(low + ".old"); !os.IsNotExist(err) {
		t.Errorf("loser must not be renamed without a keeper, err=%v", err)
	}
}

func TestRenameNoReplace(t *testing.T) {
	dir := t.TempDir()

	from := filepath.Join(dir, "a.mkv")
	to := filepath.Join(dir, "a.mkv.old")
	if err := os.WriteFile(from, []byte("source"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := renameNoReplace(from, to); err != nil {
		t.Fatalf("renameNoReplace to missing target: %v", err)
	}
	if _, err := os.Stat(from); !os.IsNotExist(err) {
		t.Errorf("source must be gone, err=%v", err)
	}
	if data, err := os.ReadFile(to); err != nil || string(data) != "source" {
		t.Errorf("target content = %q, err=%v", data, err)
	}

	from2 := filepath.Join(dir, "b.mkv")
	to2 := filepath.Join(dir, "b.mkv.old")
	if err := os.WriteFile(from2, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to2, []byte("existing"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := renameNoReplace(from2, to2)
	if err == nil || !strings.Contains(err.Error(), "target already exists: "+to2) {
		t.Fatalf("renameNoReplace over existing target = %v, want target already exists", err)
	}
	if data, err := os.ReadFile(from2); err != nil || string(data) != "new" {
		t.Errorf("source must remain intact, data=%q err=%v", data, err)
	}
	if data, err := os.ReadFile(to2); err != nil || string(data) != "existing" {
		t.Errorf("existing target must not be overwritten, data=%q err=%v", data, err)
	}
}

func TestLinkThenRemoveRefusesExistingTarget(t *testing.T) {
	dir := t.TempDir()
	from := filepath.Join(dir, "a.mkv")
	to := filepath.Join(dir, "a.mkv.old")
	if err := os.WriteFile(from, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(to, []byte("existing"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := linkThenRemove(from, to); err == nil {
		t.Fatal("linkThenRemove must refuse an existing target")
	}
	if data, err := os.ReadFile(from); err != nil || string(data) != "new" {
		t.Errorf("source must remain intact, data=%q err=%v", data, err)
	}
	if data, err := os.ReadFile(to); err != nil || string(data) != "existing" {
		t.Errorf("existing target must not be overwritten, data=%q err=%v", data, err)
	}

	toMissing := filepath.Join(dir, "c.mkv.old")
	from2 := filepath.Join(dir, "c.mkv")
	if err := os.WriteFile(from2, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := linkThenRemove(from2, toMissing); err != nil {
		t.Fatalf("linkThenRemove to missing target: %v", err)
	}
	if _, err := os.Stat(from2); !os.IsNotExist(err) {
		t.Errorf("source must be gone, err=%v", err)
	}
	if data, err := os.ReadFile(toMissing); err != nil || string(data) != "ok" {
		t.Errorf("target content = %q, err=%v", data, err)
	}
}

func TestRollbackRenamesRefusesRecreatedOriginal(t *testing.T) {
	dir := t.TempDir()
	original := filepath.Join(dir, "a.mkv")
	old := original + ".old"
	if err := os.WriteFile(original, []byte("recreated"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, []byte("backup"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := rollbackRenames([]renameOp{{from: original, to: old}})
	if err == nil || !strings.Contains(err.Error(), "target already exists: "+original) {
		t.Fatalf("rollback over recreated original = %v, want target already exists", err)
	}
	if data, err := os.ReadFile(original); err != nil || string(data) != "recreated" {
		t.Errorf("recreated original must not be overwritten, data=%q err=%v", data, err)
	}
	if data, err := os.ReadFile(old); err != nil || string(data) != "backup" {
		t.Errorf("backup must remain intact, data=%q err=%v", data, err)
	}
}

// jsonTestItems builds a two-member video group with every quality field
// populated (the first member outranks the second): identical signatures
// give the group a 100% match fraction.
func jsonTestItems() ([]item, [][]int, [][2]int) {
	h := constantHash(0x5A)
	hashes := [][vhash.HashLen]byte{h, h}
	items := []item{
		{path: "/lib/a.mkv", size: 5_000, width: 1920, height: 1080, codec: "hevc",
			duration: 7320.5, hasDur: true, hdr: 2, bitDepth: 10,
			videoBitRate: 15_000_000, overallBitRate: 20_000_000,
			audioChannels: 6, audioStreams: 2, subtitles: 2, bg: 500, hashes: hashes},
		{path: "/lib/b.mp4", size: 2_000, width: 1920, height: 1080, codec: "h264",
			duration: 7310, hasDur: true, bitDepth: 8,
			overallBitRate: 8_000_000, audioChannels: 2, bg: 500, hashes: hashes},
	}
	return items, [][]int{{0, 1}}, [][2]int{{0, 1}}
}

// marshalJSONReport renders a document the way -json does (single line) and
// parses it back so the assertions see exactly what a consumer would.
func marshalJSONReport(t *testing.T, doc jsonReport) map[string]any {
	t.Helper()
	buf := &bytes.Buffer{}
	if err := json.NewEncoder(buf).Encode(doc); err != nil {
		t.Fatalf("encode: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("invalid JSON %q: %v", buf.String(), err)
	}
	return got
}

// wantKeys pins the exact key set of one JSON object.
func wantKeys(t *testing.T, where string, m map[string]any, want ...string) {
	t.Helper()
	if len(m) != len(want) {
		t.Errorf("%s keys = %v, want exactly %v", where, mapKeys(m), want)
		return
	}
	for _, k := range want {
		if _, ok := m[k]; !ok {
			t.Errorf("%s missing key %q (has %v)", where, k, mapKeys(m))
		}
	}
}

func mapKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

func jsonSub(t *testing.T, where string, m map[string]any, key string) map[string]any {
	t.Helper()
	sub, ok := m[key].(map[string]any)
	if !ok {
		t.Fatalf("%s.%s is not an object: %v", where, key, m[key])
	}
	return sub
}

func jsonArr(t *testing.T, where string, m map[string]any, key string) []any {
	t.Helper()
	arr, ok := m[key].([]any)
	if !ok {
		t.Fatalf("%s.%s is not an array: %v", where, key, m[key])
	}
	return arr
}

func jsonNum(t *testing.T, where string, m map[string]any, key string, want float64) {
	t.Helper()
	v, ok := m[key].(float64)
	if !ok {
		t.Fatalf("%s.%s is not a number: %v (%T)", where, key, m[key], m[key])
	}
	if v != want {
		t.Errorf("%s.%s = %v, want %v", where, key, v, want)
	}
}

func jsonStr(t *testing.T, where string, m map[string]any, key, want string) {
	t.Helper()
	v, ok := m[key].(string)
	if !ok {
		t.Fatalf("%s.%s is not a string: %v (%T)", where, key, m[key], m[key])
	}
	if v != want {
		t.Errorf("%s.%s = %q, want %q", where, key, v, want)
	}
}

// TestDedupJSONReportShape pins the -json document: its top-level keys, the
// run summary, the group and member shapes with the ranking metrics, and
// the apply-mode rename/failure fields. No ffmpeg is involved — the
// document is built from crafted items and marshalled.
func TestDedupJSONReportShape(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T) jsonReport
		check func(t *testing.T, doc map[string]any)
	}{
		{
			name: "report-only pins the full shape",
			setup: func(t *testing.T) jsonReport {
				items, groups, pairs := jsonTestItems()
				cfg := &Config{Dir: "/lib", MaxDist: 0.15}
				return buildJSONReport(cfg, items, groups, pairs, 5, 4, nil, 90*time.Second)
			},
			check: func(t *testing.T, doc map[string]any) {
				wantKeys(t, "root", doc, "version", "dir", "apply", "elapsed_seconds", "summary", "groups")
				jsonStr(t, "root", doc, "dir", "/lib")
				jsonNum(t, "root", doc, "elapsed_seconds", 90)
				if apply, ok := doc["apply"].(bool); !ok || apply {
					t.Errorf("root.apply = %v, want false", doc["apply"])
				}
				sum := jsonSub(t, "root", doc, "summary")
				wantKeys(t, "summary", sum, "scanned", "candidates", "groups", "reclaimable_bytes")
				jsonNum(t, "summary", sum, "scanned", 5)
				jsonNum(t, "summary", sum, "candidates", 4)
				jsonNum(t, "summary", sum, "groups", 1)
				jsonNum(t, "summary", sum, "reclaimable_bytes", 2000)

				groups := jsonArr(t, "root", doc, "groups")
				if len(groups) != 1 {
					t.Fatalf("want 1 group, got %d", len(groups))
				}
				g := groups[0].(map[string]any)
				wantKeys(t, "group", g, "index", "match_fraction", "files", "total_bytes", "reclaimable_bytes", "members")
				jsonNum(t, "group", g, "index", 1)
				jsonNum(t, "group", g, "match_fraction", 1)
				jsonNum(t, "group", g, "files", 2)
				jsonNum(t, "group", g, "total_bytes", 7000)
				jsonNum(t, "group", g, "reclaimable_bytes", 2000)

				members := jsonArr(t, "group", g, "members")
				if len(members) != 2 {
					t.Fatalf("want 2 members, got %d", len(members))
				}
				keep := members[0].(map[string]any)
				wantKeys(t, "member", keep, "path", "keeper", "width", "height", "codec",
					"duration_seconds", "bytes", "bitrate_kbps", "audio_channels", "subtitles", "hdr", "bit_depth")
				jsonStr(t, "member", keep, "path", "/lib/a.mkv")
				jsonStr(t, "member", keep, "codec", "hevc")
				jsonStr(t, "member", keep, "hdr", "hdr10")
				if k, ok := keep["keeper"].(bool); !ok || !k {
					t.Errorf("member 0 must be the keeper: %v", keep["keeper"])
				}
				jsonNum(t, "member", keep, "duration_seconds", 7320.5)
				jsonNum(t, "member", keep, "bitrate_kbps", 20000) // max(overall, video) in kbps
				jsonNum(t, "member", keep, "bit_depth", 10)
				dup := members[1].(map[string]any)
				if k, ok := dup["keeper"].(bool); !ok || k {
					t.Errorf("member 1 must not be the keeper: %v", dup["keeper"])
				}
				jsonStr(t, "member", dup, "hdr", "sdr")
			},
		},
		{
			name: "picture member omits duration and bitrate",
			setup: func(t *testing.T) jsonReport {
				h := constantHash(0x5A)
				items := []item{
					{path: "poster.jpg", isImage: true, size: 2_000, width: 1920, height: 1080, codec: "mjpeg", bg: -1, hashes: [][vhash.HashLen]byte{h}},
					{path: "fanart.png", isImage: true, size: 1_000, width: 1920, height: 1080, codec: "png", bg: -1, hashes: [][vhash.HashLen]byte{h}},
				}
				return buildJSONReport(&Config{Dir: "/lib", MaxDist: 0.15}, items, [][]int{{0, 1}}, [][2]int{{0, 1}}, 2, 0, nil, 0)
			},
			check: func(t *testing.T, doc map[string]any) {
				members := jsonArr(t, "group", jsonArr(t, "root", doc, "groups")[0].(map[string]any), "members")
				m := members[0].(map[string]any)
				wantKeys(t, "picture member", m, "path", "keeper", "is_image", "width", "height", "codec", "bytes", "hdr")
				if img, ok := m["is_image"].(bool); !ok || !img {
					t.Errorf("is_image must be true for a picture: %v", m["is_image"])
				}
			},
		},
		{
			name: "apply records renames and counts",
			setup: func(t *testing.T) jsonReport {
				items, groups, pairs := jsonTestItems()
				ap := &applyResult{
					renames: [][]renameOp{{{from: "/lib/b.mp4", to: "/lib/b.mp4.old"}}},
					renamed: 1,
				}
				return buildJSONReport(&Config{Dir: "/lib", MaxDist: 0.15, Apply: true}, items, groups, pairs, 2, 2, ap, 0)
			},
			check: func(t *testing.T, doc map[string]any) {
				if apply, ok := doc["apply"].(bool); !ok || !apply {
					t.Errorf("root.apply must be true: %v", doc["apply"])
				}
				g := jsonArr(t, "root", doc, "groups")[0].(map[string]any)
				wantKeys(t, "group", g, "index", "match_fraction", "files", "total_bytes", "reclaimable_bytes", "members", "renames")
				renames := jsonArr(t, "group", g, "renames")
				if len(renames) != 1 {
					t.Fatalf("want 1 rename, got %d", len(renames))
				}
				rn := renames[0].(map[string]any)
				wantKeys(t, "rename", rn, "from", "to")
				jsonStr(t, "rename", rn, "from", "/lib/b.mp4")
				jsonStr(t, "rename", rn, "to", "/lib/b.mp4.old")
				sum := jsonSub(t, "root", doc, "summary")
				jsonNum(t, "summary", sum, "applied_renames", 1)
				jsonNum(t, "summary", sum, "failed_groups", 0)
			},
		},
		{
			name: "apply failure records the error and drops renames",
			setup: func(t *testing.T) jsonReport {
				items, groups, pairs := jsonTestItems()
				ap := &applyResult{
					failures: []groupFailure{{group: 0, path: "/lib/a.mkv", msg: "target already exists: /lib/b.mp4.old"}},
				}
				return buildJSONReport(&Config{Dir: "/lib", MaxDist: 0.15, Apply: true}, items, groups, pairs, 2, 2, ap, 0)
			},
			check: func(t *testing.T, doc map[string]any) {
				g := jsonArr(t, "root", doc, "groups")[0].(map[string]any)
				wantKeys(t, "group", g, "index", "match_fraction", "files", "total_bytes", "reclaimable_bytes", "members", "error")
				jsonStr(t, "group", g, "error", "target already exists: /lib/b.mp4.old")
				sum := jsonSub(t, "root", doc, "summary")
				jsonNum(t, "summary", sum, "applied_renames", 0)
				jsonNum(t, "summary", sum, "failed_groups", 1)
			},
		},
		{
			name: "empty run emits an empty groups array",
			setup: func(t *testing.T) jsonReport {
				return buildJSONReport(&Config{Dir: "/lib", MaxDist: 0.15}, nil, nil, nil, 0, 0, nil, 0)
			},
			check: func(t *testing.T, doc map[string]any) {
				if arr, ok := doc["groups"].([]any); !ok || len(arr) != 0 {
					t.Errorf("groups must be an empty array, got %v (%T)", doc["groups"], doc["groups"])
				}
			},
		},
		{
			name: "self-similar and unknown fraction are flagged",
			setup: func(t *testing.T) jsonReport {
				// no signatures: the match fraction stays null; low background
				// trips the self-similar caution
				items := []item{
					{path: "/x/a.mkv", size: 1000, bg: 60},
					{path: "/x/b.mkv", size: 900, bg: 60},
				}
				return buildJSONReport(&Config{Dir: "/x", MaxDist: 0.15}, items, [][]int{{0, 1}}, [][2]int{{0, 1}}, 2, 0, nil, 0)
			},
			check: func(t *testing.T, doc map[string]any) {
				g := jsonArr(t, "root", doc, "groups")[0].(map[string]any)
				if doc["groups"].([]any)[0].(map[string]any)["match_fraction"] != nil {
					t.Errorf("match_fraction must be null without signatures: %v", g["match_fraction"])
				}
				if ss, ok := g["self_similar"].(bool); !ok || !ss {
					t.Errorf("self_similar must be true for low-detail members: %v", g["self_similar"])
				}
			},
		},
		{
			name: "version is reported when set",
			setup: func(t *testing.T) jsonReport {
				old := version
				SetVersion("9.9.9-test")
				t.Cleanup(func() { version = old })
				return buildJSONReport(&Config{Dir: "/lib", MaxDist: 0.15}, nil, nil, nil, 0, 0, nil, 0)
			},
			check: func(t *testing.T, doc map[string]any) {
				jsonStr(t, "root", doc, "version", "9.9.9-test")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.check(t, marshalJSONReport(t, tc.setup(t)))
		})
	}
}

// TestDedupJSONRunAll pins the -json wiring end to end (fake ffmpeg, no
// network): stdout (the human reporter writer) stays free of the report and
// the JSON document carries the group with keeper and metrics.
func TestDedupJSONRunAll(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "movie-a.mkv")
	b := filepath.Join(dir, "movie-b.mp4")
	writeFile(t, a, 2_000)
	writeFile(t, b, 1_000)
	group := map[string]int{"movie-a.mkv": 1, "movie-b.mp4": 1}
	ff := &fakeFF{probeFor: func(src string) (string, bool) {
		if filepath.Base(src) == "movie-a.mkv" {
			return videoJSON("h264", 1920, 1080, "200.0"), true
		}
		return videoJSON("hevc", 1920, 1080, "198.0"), true
	}, frameFor: contentFrames(group, 20)}

	out := &bytes.Buffer{} // the human writer: -json mode redirects it to stderr
	jsonBuf := &bytes.Buffer{}
	tl := newDedupTool(dir, ff, out, Config{JSON: true})
	tl.jsonOut = jsonBuf
	if err := tl.runAll(); err != nil {
		t.Fatalf("runAll: %v", err)
	}
	if strings.Contains(out.String(), "Duplicate content group") {
		t.Errorf("the human report must not print in -json mode: %s", out.String())
	}
	var doc map[string]any
	if err := json.Unmarshal(jsonBuf.Bytes(), &doc); err != nil {
		t.Fatalf("invalid JSON %q: %v", jsonBuf.String(), err)
	}
	groups := jsonArr(t, "root", doc, "groups")
	if len(groups) != 1 {
		t.Fatalf("want the one duplicate group, got %d: %s", len(groups), jsonBuf.String())
	}
	g := groups[0].(map[string]any)
	members := jsonArr(t, "group", g, "members")
	if len(members) != 2 {
		t.Fatalf("want 2 members, got %d", len(members))
	}
	keep := members[0].(map[string]any)
	jsonStr(t, "member", keep, "path", a)
	if k, ok := keep["keeper"].(bool); !ok || !k {
		t.Errorf("the bigger copy must be the keeper: %v", keep["keeper"])
	}
	if _, ok := g["renames"]; ok {
		t.Errorf("report-only mode must not carry renames: %s", jsonBuf.String())
	}
}

// TestDedupJSONApplyRunAll pins -json with -apply: the renames land in the
// document (old -> new path) and on disk, and the summary counts them.
func TestDedupJSONApplyRunAll(t *testing.T) {
	dir := t.TempDir()
	best := filepath.Join(dir, "poster.jpg")
	low := filepath.Join(dir, "fanart.png")
	writeFile(t, best, 2_000)
	writeFile(t, low, 1_000)
	same := func(string, float64) []byte { return patternFrame(42) }
	ff := &fakeFF{probeFor: func(src string) (string, bool) {
		if filepath.Base(src) == "poster.jpg" {
			return imageJSON("mjpeg", 1920, 1080), true
		}
		return imageJSON("png", 1920, 1080), true
	}, frameFor: same}

	out := &bytes.Buffer{}
	jsonBuf := &bytes.Buffer{}
	tl := newDedupTool(dir, ff, out, Config{JSON: true, Apply: true})
	tl.jsonOut = jsonBuf
	if err := tl.runAll(); err != nil {
		t.Fatalf("runAll: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(jsonBuf.Bytes(), &doc); err != nil {
		t.Fatalf("invalid JSON %q: %v", jsonBuf.String(), err)
	}
	g := jsonArr(t, "root", doc, "groups")[0].(map[string]any)
	renames := jsonArr(t, "group", g, "renames")
	if len(renames) != 1 {
		t.Fatalf("want 1 rename, got %d: %s", len(renames), jsonBuf.String())
	}
	rn := renames[0].(map[string]any)
	jsonStr(t, "rename", rn, "from", low)
	jsonStr(t, "rename", rn, "to", low+".old")
	sum := jsonSub(t, "root", doc, "summary")
	jsonNum(t, "summary", sum, "applied_renames", 1)
	jsonNum(t, "summary", sum, "failed_groups", 0)
	if _, err := os.Stat(low + ".old"); err != nil {
		t.Errorf("the loser must be renamed on disk: %v", err)
	}
}
