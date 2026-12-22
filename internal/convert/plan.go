package convert

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/hranicka/mediatool/internal/clean"
	"github.com/hranicka/mediatool/internal/encoders"
	"github.com/hranicka/mediatool/internal/media"
	"github.com/hranicka/mediatool/internal/probe"
)

// PlanConfig carries the per-file convert decision inputs shared by the
// convert command and the analyze planner.
type PlanConfig struct {
	Mode        encoders.Mode
	Codec       encoders.Codec
	CQ          int
	ScaleHeight int
	Tonemap     bool
	Force       bool
	NoBackup    bool
	Whitelist   []string
	// Exists checks whether a path is present on disk; nil uses os.Stat.
	Exists func(path string) bool
}

// FilePlan is the pure convert decision for one probed file: output path and
// container, stream mapping, track cleanup and the skip reason when the file
// is not convertible.
type FilePlan struct {
	SkipReason string
	// ReasonCode is the stable plan reason: no_video, no_usable_video,
	// multiple_video_streams, dolby_vision, backup_exists,
	// not_convertible_codec, output_exists or already_chromecast.
	ReasonCode   string
	Video        probe.Typed
	OutputPath   string
	OutFmt       string
	MuxArgs      []string
	Cover        []int
	Tonemapped   bool
	Scaling      bool
	ScaleInfo    string
	CleanupLines []string
	SoleKept     []string
	KeptAudio    []probe.Typed
	KeptSubs     int
	DropArgs     []string
	DVForced     bool
	HDR10Plus    bool
	CodecForced  bool
}

// PlanFile decides how one probed file would be converted under cfg. It only
// reads the filesystem through cfg.Exists (backup/output collision checks),
// so convert and analyze share the exact same decision rules.
func PlanFile(info *probe.Info, path string, cfg PlanConfig) FilePlan {
	exists := cfg.Exists
	if exists == nil {
		exists = func(p string) bool {
			_, err := os.Stat(p)
			return err == nil
		}
	}
	var plan FilePlan
	byType := info.ByType()
	var real []probe.Typed
	var cover []int
	for _, tv := range byType[probe.TypeVideo] {
		if media.IsCoverArt(tv.Stream) {
			cover = append(cover, tv.Ordinal)
		} else {
			real = append(real, tv)
		}
	}
	plan.Cover = cover
	if len(real) != 1 {
		if len(real) == 0 {
			if len(byType[probe.TypeVideo]) > 0 {
				plan.SkipReason = "no usable video stream, only cover art"
				plan.ReasonCode = "no_usable_video"
			} else {
				plan.SkipReason = "no usable video stream"
				plan.ReasonCode = "no_video"
			}
		} else {
			plan.SkipReason = "multiple video streams, e.g. 3D MVC - not safe to re-encode"
			plan.ReasonCode = "multiple_video_streams"
		}
		return plan
	}

	rv := real[0]
	v := rv.Stream
	plan.Video = rv
	plan.Tonemapped = cfg.Tonemap && isHDRSource(v)
	plan.Scaling = cfg.ScaleHeight > 0 && v.Height > cfg.ScaleHeight
	if cfg.ScaleHeight > 0 {
		if plan.Scaling {
			plan.ScaleInfo = fmt.Sprintf("downscale %dx%d -> %dp", v.Width, v.Height, cfg.ScaleHeight)
		} else {
			plan.ScaleInfo = fmt.Sprintf("size %dx%d, no downscale to %dp", v.Width, v.Height, cfg.ScaleHeight)
		}
	}

	if info.IsDolbyVision() && !cfg.Force {
		plan.SkipReason = "Dolby Vision would be lost in re-encode"
		plan.ReasonCode = "dolby_vision"
		return plan
	}
	plan.DVForced = info.IsDolbyVision()
	plan.HDR10Plus = info.IsHDR10Plus()

	switch cfg.Mode {
	case encoders.ModeChromecast:
		base := filepath.Base(path)
		if strings.HasSuffix(base, "_CC4_FIXED.mkv") {
			plan.SkipReason = "already a Chromecast conversion"
			plan.ReasonCode = "already_chromecast"
			return plan
		}
		plan.OutputPath = filepath.Join(filepath.Dir(path), strings.TrimSuffix(base, filepath.Ext(path))+"_CC4_FIXED.mkv")
		if exists(plan.OutputPath) {
			plan.SkipReason = fmt.Sprintf("output %s already exists", plan.OutputPath)
			plan.ReasonCode = "output_exists"
			return plan
		}
		plan.OutFmt = "matroska"
	default:
		if !cfg.NoBackup {
			backupPath := path + ".old"
			if exists(backupPath) {
				plan.SkipReason = fmt.Sprintf("backup %s already exists", backupPath)
				plan.ReasonCode = "backup_exists"
				return plan
			}
		}
		if !convertibleSource(v.CodecName) && !cfg.Force {
			plan.SkipReason = fmt.Sprintf("video codec is '%s', not convertible (want h264 or vc1)", v.CodecName)
			plan.ReasonCode = "not_convertible_codec"
			return plan
		}
		plan.CodecForced = !convertibleSource(v.CodecName)
		switch {
		case strings.EqualFold(filepath.Ext(path), ".mkv"):
			plan.OutFmt = "matroska"
			plan.OutputPath = path
		case onlyVideoAudio(info):
			plan.OutFmt = "mp4"
			plan.MuxArgs = []string{"-movflags", "+use_metadata_tags+faststart"}
			plan.OutputPath = withExt(path, ".mp4")
		default:
			plan.OutFmt = "matroska"
			plan.OutputPath = withExt(path, ".mkv")
		}
		if plan.OutputPath != path && exists(plan.OutputPath) {
			plan.SkipReason = fmt.Sprintf("output %s already exists", plan.OutputPath)
			plan.ReasonCode = "output_exists"
			return plan
		}
	}

	keptAudio := byType[probe.TypeAudio]
	keptSubs := len(byType[probe.TypeSubtitle])
	if len(cfg.Whitelist) > 0 {
		tp := clean.PlanTracks(info, cfg.Whitelist, false)
		for _, o := range tp.RemoveAudio {
			plan.DropArgs = append(plan.DropArgs, "-map", fmt.Sprintf("-0:a:%d", o))
		}
		for _, o := range tp.RemoveSubs {
			plan.DropArgs = append(plan.DropArgs, "-map", fmt.Sprintf("-0:s:%d", o))
		}
		dropped := map[int]bool{}
		for _, o := range tp.RemoveAudio {
			dropped[o] = true
		}
		var kept []probe.Typed
		for _, ta := range keptAudio {
			if !dropped[ta.Ordinal] {
				kept = append(kept, ta)
			}
		}
		keptAudio, keptSubs = kept, tp.KeptSubs
		plan.CleanupLines = tp.Lines
		plan.SoleKept = tp.SoleKept
	}
	plan.KeptAudio = keptAudio
	plan.KeptSubs = keptSubs
	return plan
}
