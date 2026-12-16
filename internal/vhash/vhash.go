// Package vhash computes perceptual frame signatures for video files: a
// frame is sampled (downscaled grayscale), smoothed with a 3x3 box kernel
// and thresholded against its own median. The signatures are robust
// against encoder noise, brightness shifts and resolution changes, so
// re-encodes of the same scene hash nearly identically while different
// scenes stay far apart. Three sampling strategies are offered: Extract
// decodes the whole file at a fixed interval (align's dense timeline),
// ExtractAt fast-seeks to individual timestamps (dedup's cheap
// whole-file overview) and ExtractSingle hashes the one frame of a still
// picture (dedup's image signature) — all porting pieces of the
// align_audio.py scheme.
package vhash

import (
	"encoding/binary"
	"fmt"
	"math/bits"
	"math/rand"
	"sort"
	"strconv"

	"github.com/hranicka/mediatool/internal/run"
)

const (
	// Side is the signature frame size (Side x Side grayscale pixels).
	Side = 32
	// HashLen is the signature size in bytes: Side*Side bits.
	HashLen = Side * Side / 8
	// FrameLen is one raw grayscale frame as delivered by ffmpeg.
	FrameLen = Side * Side
	// SelfSimilarBits is the BackgroundDistance below which a file's frames
	// count as self-similar: matches then carry little evidence regardless
	// of their absolute distance. Measured medians: synthetic gradients
	// (testsrc2) ~68, content-rich animation ~470, real footage ~520.
	SelfSimilarBits = 150
)

// Hamming returns the number of differing bits between two signatures.
func Hamming(a, b [HashLen]byte) int {
	n := 0
	for i := 0; i < HashLen; i += 8 {
		n += bits.OnesCount64(binary.LittleEndian.Uint64(a[i:]) ^ binary.LittleEndian.Uint64(b[i:]))
	}
	return n
}

// FrameHash computes the signature of one raw Side x Side grayscale frame.
func FrameHash(frame []byte) [HashLen]byte {
	const w, h = Side, Side
	// 3x3 box smooth with edge padding
	sm := make([]float64, w*h)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			sum := 0.0
			for dy := -1; dy <= 1; dy++ {
				yy := clampIdx(y+dy, h)
				for dx := -1; dx <= 1; dx++ {
					xx := clampIdx(x+dx, w)
					sum += float64(frame[yy*w+xx])
				}
			}
			sm[y*w+x] = sum / 9
		}
	}
	med := median(sm)
	var out [HashLen]byte
	for i, v := range sm {
		if v > med {
			out[i/8] |= 1 << (i % 8)
		}
	}
	return out
}

func clampIdx(v, max int) int {
	if v < 0 {
		return 0
	}
	if v >= max {
		return max - 1
	}
	return v
}

// median returns the mean of the two middle values (np.median parity).
func median(v []float64) float64 {
	s := make([]float64, len(v))
	copy(s, v)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

// Extract runs one ffmpeg pass over the whole of path, sampling frames at
// every interval seconds down to Side x Side grayscale, and hashes each
// frame. Files with no sampled frames (no video, or shorter than the
// interval) return an empty signature list.
func Extract(r run.Runner, ffmpegBin, path string, interval float64) ([][HashLen]byte, error) {
	vf := fmt.Sprintf("fps=1/%g,scale=%d:%d,format=gray", interval, Side, Side)
	args := []string{"-v", "error", "-nostdin", "-i", path,
		"-vf", vf, "-f", "rawvideo", "pipe:1"}
	hashes := make([][HashLen]byte, 0, 1024)
	if s, ok := r.(run.OutputStreamer); ok {
		h := frameHasher{hashes: &hashes}
		if err := s.OutputTo(&h, ffmpegBin, args...); err != nil {
			return nil, fmt.Errorf("cannot extract frames: %w", err)
		}
		return hashes, nil
	}
	raw, err := r.Output(ffmpegBin, args...)
	if err != nil {
		return nil, fmt.Errorf("cannot extract frames: %w", err)
	}
	n := len(raw) / FrameLen
	for i := 0; i < n; i++ {
		hashes = append(hashes, FrameHash(raw[i*FrameLen:(i+1)*FrameLen]))
	}
	return hashes, nil
}

// ExtractAt hashes one frame at each of the given timestamps of path: one
// ffmpeg pass per timestamp with the seek before the input (-ss), so each
// frame costs only a seek-and-decode up to the target instead of a full
// decode — the cheap way to sample a whole file. Times may sit anywhere in
// [0, duration]; a timestamp past the last frame is an error, so callers
// keep the whole signature list only when every frame was sampled.
func ExtractAt(r run.Runner, ffmpegBin, path string, times []float64) ([][HashLen]byte, error) {
	hashes := make([][HashLen]byte, 0, len(times))
	for _, t := range times {
		h, err := extractFrameAt(r, ffmpegBin, path, t)
		if err != nil {
			return nil, err
		}
		hashes = append(hashes, h)
	}
	return hashes, nil
}

// extractFrameAt grabs the first frame at or after t (accurate input seek)
// and hashes its Side x Side grayscale downscale.
func extractFrameAt(r run.Runner, ffmpegBin, path string, t float64) ([HashLen]byte, error) {
	var zero [HashLen]byte
	args := []string{"-v", "error", "-nostdin",
		"-ss", strconv.FormatFloat(t, 'f', 3, 64),
		"-i", path,
		"-frames:v", "1", "-an", "-sn", "-dn",
		"-vf", fmt.Sprintf("scale=%d:%d,format=gray", Side, Side),
		"-f", "rawvideo", "pipe:1"}
	raw, err := r.Output(ffmpegBin, args...)
	if err != nil {
		return zero, fmt.Errorf("cannot extract frame at %gs: %w", t, err)
	}
	if len(raw) < FrameLen {
		return zero, fmt.Errorf("no frame at %gs", t)
	}
	return FrameHash(raw[:FrameLen]), nil
}

// ExtractSingle hashes the one frame a still picture carries: a single
// decode without a seek (there is no timeline to position a sample on).
// It is the whole evidence an image contributes to the dedup comparison.
func ExtractSingle(r run.Runner, ffmpegBin, path string) ([HashLen]byte, error) {
	var zero [HashLen]byte
	args := []string{"-v", "error", "-nostdin",
		"-i", path,
		"-frames:v", "1", "-an", "-sn", "-dn",
		"-vf", fmt.Sprintf("scale=%d:%d,format=gray", Side, Side),
		"-f", "rawvideo", "pipe:1"}
	raw, err := r.Output(ffmpegBin, args...)
	if err != nil {
		return zero, fmt.Errorf("cannot decode picture: %w", err)
	}
	if len(raw) < FrameLen {
		return zero, fmt.Errorf("no frame in picture")
	}
	return FrameHash(raw[:FrameLen]), nil
}

// frameHasher turns a raw frame byte stream (arbitrary Write boundaries)
// into signatures without buffering the whole extraction.
type frameHasher struct {
	pending [FrameLen]byte
	n       int
	hashes  *[][HashLen]byte
}

func (h *frameHasher) Write(p []byte) (int, error) {
	total := len(p)
	for len(p) > 0 {
		n := copy(h.pending[h.n:], p)
		h.n += n
		p = p[n:]
		if h.n == FrameLen {
			*h.hashes = append(*h.hashes, FrameHash(h.pending[:]))
			h.n = 0
		}
	}
	return total, nil
}

// WindowBest returns the position and distance of the best match of
// a[j] within b[lo:hi). Distance ties prefer the position closest to
// want — the natural continuation of the walk — so runs of near-identical
// frames (static scenes, slow sources) advance instead of stalling at the
// window's leading edge.
func WindowBest(a, b [][HashLen]byte, j, lo, hi, want int) (int, int) {
	best, bestDist := lo, Hamming(a[j], b[lo])
	for k := lo + 1; k < hi; k++ {
		if d := Hamming(a[j], b[k]); d < bestDist ||
			(d == bestDist && abs(k-want) < abs(best-want)) {
			best, bestDist = k, d
		}
	}
	return best, bestDist
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// BackgroundDistance returns the median Hamming distance between sampled
// signature pairs at least minFrames apart — how strongly the file's own
// frames differ from one another. Low values mark self-similar content
// (synthetic patterns, long static scenes) where a hash match is barely
// better evidence than chance, however small its absolute distance.
// Returns -1 when there are not enough frames. Deterministic (fixed seed).
func BackgroundDistance(hashes [][HashLen]byte, minFrames, samples int) int {
	n := len(hashes)
	if n < minFrames+2 {
		return -1
	}
	rng := rand.New(rand.NewSource(1))
	dists := make([]int, 0, samples)
	for i := 0; i < samples; i++ {
		j := rng.Intn(n - minFrames)
		k := j + minFrames + rng.Intn(n-j-minFrames)
		dists = append(dists, Hamming(hashes[j], hashes[k]))
	}
	sort.Ints(dists)
	return dists[len(dists)/2]
}
