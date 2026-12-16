package vhash

import (
	"errors"
	"io"
	"math"
	"math/rand"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// patternFrame fills one Side x Side gray frame with deterministic
// pseudo-random content seeded by the frame index: frame t is always the
// same pixels, so the same content produces the same hash sequence
// (possibly shifted), while different frames and different files hash far
// apart. (A plain gradient would not do: the median-threshold hash is
// brightness invariant, so every gradient frame would hash identically.)
func patternFrame(t int) []byte {
	rng := rand.New(rand.NewSource(int64(t)))
	frame := make([]byte, FrameLen)
	rng.Read(frame)
	return frame
}

// framesAt builds the raw stream of count frames starting at frame index
// start (frame k of the stream is pattern frame start+k).
func framesAt(start, count int) []byte {
	buf := make([]byte, 0, count*FrameLen)
	for t := start; t < start+count; t++ {
		buf = append(buf, patternFrame(t)...)
	}
	return buf
}

func TestFrameHashStable(t *testing.T) {
	a := FrameHash(patternFrame(10))
	b := FrameHash(patternFrame(10))
	if Hamming(a, b) != 0 {
		t.Fatal("hashing the same frame twice must be deterministic")
	}
}

func TestFrameHashToleratesSmallChanges(t *testing.T) {
	frame := patternFrame(5)
	perturbed := make([]byte, len(frame))
	copy(perturbed, frame)
	for i := 0; i < 50; i++ { // encoder noise: a few slightly different pixels
		perturbed[i*17%len(perturbed)]++
	}
	d := Hamming(FrameHash(frame), FrameHash(perturbed))
	if d > HashLen*8/10 { // comfortably below the default 15% threshold
		t.Errorf("small pixel noise must barely move the hash: %d bits differ", d)
	}
}

func TestFrameHashDifferentContentFarApart(t *testing.T) {
	a := FrameHash(patternFrame(3))
	rng := rand.New(rand.NewSource(1))
	var b [HashLen]byte
	rng.Read(b[:])
	if d := Hamming(a, b); d < HashLen*8/4 {
		t.Errorf("unrelated frames must hash far apart, got %d differing bits", d)
	}
}

func TestBackgroundDistance(t *testing.T) {
	// identical frames: background 0 (self-similar extreme)
	same := make([][HashLen]byte, 50)
	if got := BackgroundDistance(same, 5, 200); got != 0 {
		t.Errorf("identical frames: got %d, want 0", got)
	}
	// pseudo-random signatures: background ~half the bits
	rng := rand.New(rand.NewSource(3))
	var noise [][HashLen]byte
	for i := 0; i < 50; i++ {
		var h [HashLen]byte
		rng.Read(h[:])
		noise = append(noise, h)
	}
	if got := BackgroundDistance(noise, 5, 200); got < HashLen*8/3 || got > HashLen*8*2/3 {
		t.Errorf("random signatures: got %d, want within a third around %d", got, HashLen*8/2)
	}
	// not enough frames: -1
	if got := BackgroundDistance(noise[:4], 5, 200); got != -1 {
		t.Errorf("too few frames: got %d, want -1", got)
	}
	// deterministic: two runs agree
	first := BackgroundDistance(noise, 5, 200)
	second := BackgroundDistance(noise, 5, 200)
	if first != second {
		t.Errorf("BackgroundDistance must be deterministic: %d vs %d", first, second)
	}
}

func TestWindowBestWantOutOfRange(t *testing.T) {
	// identical signatures: every candidate ties at distance 0, the tie
	// must go to the position closest to want - including when want sits
	// past the end of the window (prefer the largest k)
	a := make([][HashLen]byte, 3)
	b := make([][HashLen]byte, 10)
	if best, dist := WindowBest(a, b, 0, 5, 10, 10); best != 9 || dist != 0 {
		t.Errorf("got %d dist %d, want 9 dist 0", best, dist)
	}
	if best, _ := WindowBest(a, b, 0, 2, 6, 5); best != 5 {
		t.Errorf("got %d, want 5 (closest to want inside the window)", best)
	}
}

func TestMedian(t *testing.T) {
	if got := median([]float64{3, 1, 2}); got != 2 {
		t.Errorf("odd count: got %v, want 2", got)
	}
	if got := median([]float64{4, 1, 3, 2}); got != 2.5 {
		t.Errorf("even count: got %v, want 2.5", got)
	}
}

func TestHamming(t *testing.T) {
	var a, b [HashLen]byte
	if got := Hamming(a, b); got != 0 {
		t.Errorf("identical: got %d", got)
	}
	b[0] = 0xff
	b[HashLen-1] = 0x01
	if got := Hamming(a, b); got != 9 {
		t.Errorf("known distance: got %d, want 9", got)
	}
}

type fakeFF struct {
	framesFor func(src string) []byte
	frameArgs [][]string
}

func (f *fakeFF) Output(name string, args ...string) ([]byte, error) {
	if name == "ffmpeg" {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-i" {
				f.frameArgs = append(f.frameArgs, args)
				if f.framesFor != nil {
					return f.framesFor(args[i+1]), nil
				}
			}
		}
		return []byte{}, nil
	}
	return []byte{}, nil
}

func (f *fakeFF) Stream(name string, args ...string) ([]byte, error) {
	return nil, nil
}

func TestExtract(t *testing.T) {
	raw := framesAt(4, 7)
	ff := &fakeFF{framesFor: func(src string) []byte { return raw }}

	hashes, err := Extract(ff, "ffmpeg", "/x/a.mkv", 2)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if len(hashes) != 7 {
		t.Fatalf("got %d signatures, want 7", len(hashes))
	}
	for i := range hashes {
		if hashes[i] != FrameHash(raw[i*FrameLen:(i+1)*FrameLen]) {
			t.Errorf("signature %d does not match its frame", i)
		}
	}

	// the extraction must be a single ffmpeg pass with the sampling chain
	args := ff.frameArgs[0]
	for _, pair := range [][2]string{
		{"-vf", "fps=1/2,scale=32:32,format=gray"},
		{"-f", "rawvideo"},
	} {
		found := false
		for i := 0; i+1 < len(args); i++ {
			if args[i] == pair[0] && args[i+1] == pair[1] {
				found = true
			}
		}
		if !found {
			t.Errorf("args missing %q %q: %v", pair[0], pair[1], args)
		}
	}
}

// streamingFF exercises the OutputStreamer fast path with writes split
// across frame boundaries.
type streamingFF struct {
	fakeFF
	raw []byte
}

func (f *streamingFF) OutputTo(w io.Writer, name string, args ...string) error {
	for i := 0; i < len(args); i++ {
		if args[i] == "-i" {
			f.frameArgs = append(f.frameArgs, args)
		}
	}
	for len(f.raw) > 0 {
		n := min(len(f.raw), 777) // deliberately not a frame multiple
		if _, err := w.Write(f.raw[:n]); err != nil {
			return err
		}
		f.raw = f.raw[n:]
	}
	return nil
}

func TestExtractStreamsFrames(t *testing.T) {
	raw := framesAt(4, 7)
	ff := &streamingFF{raw: raw}
	hashes, err := Extract(ff, "ffmpeg", "/x/a.mkv", 2)
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if len(hashes) != 7 {
		t.Fatalf("got %d signatures, want 7", len(hashes))
	}
	for i := range hashes {
		if hashes[i] != FrameHash(raw[i*FrameLen:(i+1)*FrameLen]) {
			t.Errorf("signature %d does not match its frame", i)
		}
	}
	if len(ff.frameArgs) != 1 {
		t.Errorf("the streaming path must make one extraction pass, got %d", len(ff.frameArgs))
	}
}

func TestExtractNoFrames(t *testing.T) {
	ff := &fakeFF{framesFor: func(string) []byte { return nil }}
	hashes, err := Extract(ff, "ffmpeg", "/x/a.mkv", 2)
	if err != nil {
		t.Fatalf("empty output must not be an error: %v", err)
	}
	if len(hashes) != 0 {
		t.Errorf("got %d signatures, want 0", len(hashes))
	}
}

type failingFF struct{ fakeFF }

func (f *failingFF) Output(name string, args ...string) ([]byte, error) {
	return nil, errors.New("boom")
}

func TestExtractError(t *testing.T) {
	if _, err := Extract(&failingFF{}, "ffmpeg", "/x/a.mkv", 2); err == nil {
		t.Fatal("expected an error from a failing ffmpeg run")
	}
}

func TestExtractArgsSequence(t *testing.T) {
	// the -i path must be consumed as the input, not an output name
	ff := &fakeFF{framesFor: func(src string) []byte {
		if src != "/x/a.mkv" {
			return nil
		}
		return framesAt(0, 1)
	}}
	hashes, err := Extract(ff, "ffmpeg", "/x/a.mkv", 2)
	if err != nil || len(hashes) != 1 {
		t.Fatalf("Extract: %v, %d hashes", err, len(hashes))
	}
	if !strings.HasSuffix(ff.frameArgs[0][len(ff.frameArgs[0])-1], "pipe:1") {
		t.Errorf("frames must be read from stdout, got %v", ff.frameArgs[0])
	}
}

// seekFF answers single-frame grabs keyed by the seek time of each call.
type seekFF struct {
	mu       sync.Mutex
	frameFor func(src string, t float64) []byte
	calls    []seekCall
}

type seekCall struct {
	src  string
	t    float64
	args []string
}

func (f *seekFF) Output(name string, args ...string) ([]byte, error) {
	if name != "ffmpeg" {
		return []byte{}, nil
	}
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
	f.calls = append(f.calls, call)
	f.mu.Unlock()
	if f.frameFor != nil {
		return f.frameFor(call.src, call.t), nil
	}
	return []byte{}, nil
}

func (f *seekFF) Stream(name string, args ...string) ([]byte, error) {
	return nil, nil
}

func TestExtractAtSeeksEachFrame(t *testing.T) {
	times := []float64{10.5, 30.25, 50}
	ff := &seekFF{frameFor: func(src string, t float64) []byte {
		return patternFrame(int(t * 2))
	}}
	hashes, err := ExtractAt(ff, "ffmpeg", "/x/a.mkv", times)
	if err != nil {
		t.Fatalf("ExtractAt: %v", err)
	}
	if len(hashes) != len(times) {
		t.Fatalf("got %d signatures, want %d", len(hashes), len(times))
	}
	for i, sec := range times {
		want := FrameHash(patternFrame(int(sec * 2)))
		if hashes[i] != want {
			t.Errorf("signature %d does not match the frame at %gs", i, sec)
		}
	}
	if len(ff.calls) != len(times) {
		t.Fatalf("got %d ffmpeg calls, want one per timestamp", len(ff.calls))
	}
	for i, sec := range times {
		call := ff.calls[i]
		if call.src != "/x/a.mkv" || math.Abs(call.t-sec) > 1e-9 {
			t.Errorf("call %d: src=%q t=%v, want /x/a.mkv at %v", i, call.src, call.t, sec)
		}
	}

	// the seek must come before the input (fast input seek), a single
	// frame must be requested and the grayscale downscale applied
	args := ff.calls[0].args
	ssIdx, iIdx := -1, -1
	for i := 0; i+1 < len(args); i++ {
		switch args[i] {
		case "-ss":
			ssIdx = i
			if args[i+1] != "10.500" {
				t.Errorf("-ss value = %q, want 10.500", args[i+1])
			}
		case "-i":
			iIdx = i
		}
	}
	if ssIdx < 0 || iIdx < 0 || ssIdx > iIdx {
		t.Errorf("-ss must precede -i for the fast seek, got %v", args)
	}
	for _, pair := range [][2]string{
		{"-frames:v", "1"},
		{"-vf", "scale=32:32,format=gray"},
		{"-f", "rawvideo"},
	} {
		found := false
		for i := 0; i+1 < len(args); i++ {
			if args[i] == pair[0] && args[i+1] == pair[1] {
				found = true
			}
		}
		if !found {
			t.Errorf("args missing %q %q: %v", pair[0], pair[1], args)
		}
	}
	if !strings.HasSuffix(args[len(args)-1], "pipe:1") {
		t.Errorf("frames must be read from stdout, got %v", args)
	}
}

func TestExtractAtNoFrameAtTime(t *testing.T) {
	ff := &seekFF{frameFor: func(string, float64) []byte { return nil }}
	_, err := ExtractAt(ff, "ffmpeg", "/x/a.mkv", []float64{99999})
	if err == nil || !strings.Contains(err.Error(), "no frame at") {
		t.Fatalf("a timestamp past the last frame must error, got %v", err)
	}
}

func TestExtractAtEmptyTimes(t *testing.T) {
	ff := &seekFF{}
	hashes, err := ExtractAt(ff, "ffmpeg", "/x/a.mkv", nil)
	if err != nil || len(hashes) != 0 {
		t.Fatalf("ExtractAt(nil times) = %v, %d hashes", err, len(hashes))
	}
	if len(ff.calls) != 0 {
		t.Errorf("no timestamp must mean no ffmpeg calls, got %d", len(ff.calls))
	}
}

type failingSeekFF struct{ seekFF }

func (f *failingSeekFF) Output(name string, args ...string) ([]byte, error) {
	return nil, errors.New("boom")
}

func TestExtractAtError(t *testing.T) {
	if _, err := ExtractAt(&failingSeekFF{}, "ffmpeg", "/x/a.mkv", []float64{1}); err == nil {
		t.Fatal("expected an error from a failing ffmpeg run")
	}
}

func TestExtractSingle(t *testing.T) {
	ff := &seekFF{frameFor: func(string, float64) []byte {
		return patternFrame(7)
	}}
	h, err := ExtractSingle(ff, "ffmpeg", "/x/poster.jpg")
	if err != nil {
		t.Fatalf("ExtractSingle: %v", err)
	}
	if h != FrameHash(patternFrame(7)) {
		t.Error("signature does not match the decoded frame")
	}
	if len(ff.calls) != 1 {
		t.Fatalf("got %d ffmpeg calls, want one", len(ff.calls))
	}
	// a picture needs no seek: the input comes directly, one frame and the
	// grayscale downscale are requested, output goes to stdout
	args := ff.calls[0].args
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-ss" {
			t.Errorf("a picture must not be seeked, got %v", args)
		}
	}
	for _, pair := range [][2]string{
		{"-frames:v", "1"},
		{"-vf", "scale=32:32,format=gray"},
		{"-f", "rawvideo"},
	} {
		found := false
		for i := 0; i+1 < len(args); i++ {
			if args[i] == pair[0] && args[i+1] == pair[1] {
				found = true
			}
		}
		if !found {
			t.Errorf("args missing %q %q: %v", pair[0], pair[1], args)
		}
	}
	if !strings.HasSuffix(args[len(args)-1], "pipe:1") {
		t.Errorf("frames must be read from stdout, got %v", args)
	}
}

func TestExtractSingleNoFrame(t *testing.T) {
	ff := &seekFF{frameFor: func(string, float64) []byte { return nil }}
	if _, err := ExtractSingle(ff, "ffmpeg", "/x/poster.jpg"); err == nil || !strings.Contains(err.Error(), "no frame") {
		t.Fatalf("a picture without a frame must error, got %v", err)
	}
}

func TestExtractSingleError(t *testing.T) {
	if _, err := ExtractSingle(&failingSeekFF{}, "ffmpeg", "/x/poster.jpg"); err == nil {
		t.Fatal("expected an error from a failing ffmpeg run")
	}
}
