package analyze

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hranicka/mediatool/internal/clean"
	"github.com/hranicka/mediatool/internal/encoders"
	"github.com/hranicka/mediatool/internal/media"
	"github.com/hranicka/mediatool/internal/probe"
)

func videoStream(codec string) probe.Stream {
	return probe.Stream{CodecName: codec, CodecType: probe.TypeVideo, Width: 1920, Height: 1080}
}

func coverStream(codec string) probe.Stream {
	return probe.Stream{CodecName: codec, CodecType: probe.TypeVideo, Disposition: probe.Disposition{AttachedPic: 1}}
}

func audioStream(codec, lang, bitrate string, channels int) probe.Stream {
	return probe.Stream{CodecName: codec, CodecType: probe.TypeAudio, BitRate: bitrate, Channels: channels, Tags: probe.Tags{Language: lang}}
}

func audioStreamWithDefault(codec, lang, bitrate string, channels, defaultFlag int) probe.Stream {
	s := audioStream(codec, lang, bitrate, channels)
	s.Disposition.Default = defaultFlag
	return s
}

func subtitleStream(codec, lang string) probe.Stream {
	return probe.Stream{CodecName: codec, CodecType: probe.TypeSubtitle, Tags: probe.Tags{Language: lang}}
}

func synthInfo(streams ...probe.Stream) *probe.Info {
	return &probe.Info{Streams: streams, Format: probe.Format{Duration: "45.6", Size: "123"}}
}

func movieOpts() convertOptions {
	return convertOptions{preset: "movie", mode: encoders.ModeMovie, codec: encoders.CodecHEVC, cq: 22, audio: "copy"}
}

func defaultWhitelist() []string { return media.ExpandWhitelist([]string{"cs", "en"}) }

func TestAnalyzeConvertVerdicts(t *testing.T) {
	noExists := func(string) bool { return false }
	cases := []struct {
		name       string
		info       *probe.Info
		path       string
		opts       convertOptions
		whitelist  []string
		exists     func(string) bool
		ignored    bool
		wantStatus string
		wantCode   string
		check      func(t *testing.T, v convertVerdict)
	}{
		{
			name: "h264 mkv available",
			info: synthInfo(videoStream("h264")),
			path: "/lib/movie.mkv",
			opts: movieOpts(), whitelist: defaultWhitelist(), exists: noExists,
			wantStatus: "available", wantCode: "convertible",
			check: func(t *testing.T, v convertVerdict) {
				if v.OutputPath != "/lib/movie.mkv" {
					t.Errorf("output_path = %q", v.OutputPath)
				}
				if v.Preset != "movie" || v.Codec != "hevc" || v.CQ != 22 || v.ScaleHeight != 0 || v.Tonemap || v.Audio != "copy" {
					t.Errorf("plan settings = %+v", v)
				}
				if len(v.Lines) != 0 {
					t.Errorf("lines = %v, want none", v.Lines)
				}
			},
		},
		{
			name: "foreign track appears in cleanup lines",
			info: synthInfo(videoStream("h264"), audioStream("ac3", "ces", "", 6), audioStream("dts", "ger", "", 6)),
			path: "/lib/movie.mkv",
			opts: movieOpts(), whitelist: defaultWhitelist(), exists: noExists,
			wantStatus: "available", wantCode: "convertible",
			check: func(t *testing.T, v convertVerdict) {
				if len(v.Lines) != 1 || !strings.Contains(v.Lines[0], "remove audio #1") {
					t.Errorf("lines = %v", v.Lines)
				}
			},
		},
		{
			name: "container change reports new output path",
			info: synthInfo(videoStream("h264"), subtitleStream("subrip", "eng")),
			path: "/lib/part1.ts",
			opts: movieOpts(), whitelist: defaultWhitelist(), exists: noExists,
			wantStatus: "available", wantCode: "convertible",
			check: func(t *testing.T, v convertVerdict) {
				if v.OutputPath != "/lib/part1.mkv" {
					t.Errorf("output_path = %q, want /lib/part1.mkv", v.OutputPath)
				}
				if len(v.Lines) == 0 || v.Lines[0] != "output: /lib/part1.mkv" {
					t.Errorf("lines = %v", v.Lines)
				}
			},
		},
		{
			name: "hevc already efficient",
			info: synthInfo(videoStream("hevc")),
			path: "/lib/movie.mkv",
			opts: movieOpts(), whitelist: defaultWhitelist(), exists: noExists,
			wantStatus: "none", wantCode: "already_efficient",
		},
		{
			name: "av1 already efficient",
			info: synthInfo(videoStream("av1")),
			path: "/lib/movie.mkv",
			opts: movieOpts(), whitelist: defaultWhitelist(), exists: noExists,
			wantStatus: "none", wantCode: "already_efficient",
		},
		{
			name: "no video stream",
			info: synthInfo(audioStream("flac", "eng", "", 2)),
			path: "/lib/audio.mkv",
			opts: movieOpts(), whitelist: defaultWhitelist(), exists: noExists,
			wantStatus: "none", wantCode: "no_video",
		},
		{
			name: "cover art only",
			info: synthInfo(coverStream("mjpeg")),
			path: "/lib/cover.mkv",
			opts: movieOpts(), whitelist: defaultWhitelist(), exists: noExists,
			wantStatus: "blocked", wantCode: "no_usable_video",
		},
		{
			name: "multiple video streams",
			info: synthInfo(videoStream("h264"), videoStream("h264")),
			path: "/lib/mvc.mkv",
			opts: movieOpts(), whitelist: defaultWhitelist(), exists: noExists,
			wantStatus: "blocked", wantCode: "multiple_video_streams",
		},
		{
			name: "dolby vision blocked",
			info: func() *probe.Info {
				v := videoStream("h264")
				v.SideDataList = []probe.SideData{{SideDataType: "DOVI configuration record"}}
				return synthInfo(v)
			}(),
			path: "/lib/dv.mkv",
			opts: movieOpts(), whitelist: defaultWhitelist(), exists: noExists,
			wantStatus: "blocked", wantCode: "dolby_vision",
		},
		{
			name: "existing backup blocked",
			info: synthInfo(videoStream("h264")),
			path: "/lib/movie.mkv",
			opts: movieOpts(), whitelist: defaultWhitelist(),
			exists:     func(p string) bool { return p == "/lib/movie.mkv.old" },
			wantStatus: "blocked", wantCode: "backup_exists",
		},
		{
			name: "existing output blocked",
			info: synthInfo(videoStream("h264"), audioStream("aac", "eng", "", 2)),
			path: "/lib/clip.avi",
			opts: movieOpts(), whitelist: defaultWhitelist(),
			exists:     func(p string) bool { return p == "/lib/clip.mp4" },
			wantStatus: "blocked", wantCode: "output_exists",
			check: func(t *testing.T, v convertVerdict) {
				if v.OutputPath != "/lib/clip.mp4" {
					t.Errorf("output_path = %q, want /lib/clip.mp4", v.OutputPath)
				}
			},
		},
		{
			name: "ignored",
			info: synthInfo(videoStream("h264")),
			path: "/lib/ignored.mkv",
			opts: movieOpts(), whitelist: defaultWhitelist(), exists: noExists, ignored: true,
			wantStatus: "ignored", wantCode: "ignored",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v := convertVerdictFor(tc.info, tc.path, tc.opts, tc.whitelist, tc.ignored, tc.exists)
			if v.Status != tc.wantStatus || v.ReasonCode != tc.wantCode {
				t.Fatalf("verdict = %s/%s (%s), want %s/%s", v.Status, v.ReasonCode, v.Reason, tc.wantStatus, tc.wantCode)
			}
			if v.Lines == nil {
				t.Error("lines must always be an array")
			}
			if tc.check != nil {
				tc.check(t, v)
			}
		})
	}
}

func TestAnalyzeCleanVerdicts(t *testing.T) {
	library := synthInfo(
		videoStream("h264"),
		coverStream("mjpeg"),
		audioStream("ac3", "ces", "", 6),
		audioStream("dts", "ger", "", 6),
		subtitleStream("subrip", "eng"),
		subtitleStream("subrip", "ger"),
	)
	t.Run("removals available", func(t *testing.T) {
		v := cleanVerdictFor(library, "/lib/movie.mkv", defaultWhitelist(), false)
		if v.Status != "available" || v.ReasonCode != "cleanable" {
			t.Fatalf("verdict = %s/%s", v.Status, v.ReasonCode)
		}
		if len(v.RemoveAudio) != 1 || v.RemoveAudio[0] != (TrackRef{Ordinal: 1, Lang: "ger", Codec: "dts"}) {
			t.Errorf("remove_audio = %+v", v.RemoveAudio)
		}
		if len(v.RemoveSubtitles) != 1 || v.RemoveSubtitles[0] != (TrackRef{Ordinal: 1, Lang: "ger", Codec: "subrip"}) {
			t.Errorf("remove_subtitles = %+v", v.RemoveSubtitles)
		}
		if len(v.CoverArt) != 1 || v.CoverArt[0] != (TrackRef{Ordinal: 1, Lang: "", Codec: "mjpeg"}) {
			t.Errorf("cover_art = %+v", v.CoverArt)
		}
		if len(v.Lines) != 3 {
			t.Errorf("lines = %v, want 3 plan lines", v.Lines)
		}
	})
	t.Run("sole tracks kept", func(t *testing.T) {
		info := synthInfo(
			videoStream("h264"),
			audioStream("aac", "rus", "", 2),
			subtitleStream("subrip", "rus"),
		)
		v := cleanVerdictFor(info, "/lib/solo.mkv", defaultWhitelist(), false)
		if v.Status != "none" || v.ReasonCode != "nothing_to_remove" {
			t.Fatalf("verdict = %s/%s", v.Status, v.ReasonCode)
		}
		if len(v.RemoveAudio) != 0 || len(v.RemoveSubtitles) != 0 || len(v.Lines) != 0 {
			t.Errorf("sole tracks must not be removed: %+v", v)
		}
		if len(v.SoleKept) != 2 ||
			v.SoleKept[0] != (TrackRef{Ordinal: 0, Lang: "rus", Codec: "aac"}) ||
			v.SoleKept[1] != (TrackRef{Ordinal: 0, Lang: "rus", Codec: "subrip"}) {
			t.Errorf("sole_kept = %+v", v.SoleKept)
		}
	})
	t.Run("nothing to remove", func(t *testing.T) {
		info := synthInfo(videoStream("h264"), audioStream("ac3", "ces", "", 6), subtitleStream("subrip", "eng"))
		v := cleanVerdictFor(info, "/lib/clean.mkv", defaultWhitelist(), false)
		if v.Status != "none" || v.ReasonCode != "nothing_to_remove" {
			t.Fatalf("verdict = %s/%s", v.Status, v.ReasonCode)
		}
	})
	t.Run("broadcast container unsupported", func(t *testing.T) {
		v := cleanVerdictFor(library, "/lib/dump.ts", defaultWhitelist(), false)
		if v.Status != "unsupported" || v.ReasonCode != "broadcast_container" {
			t.Fatalf("verdict = %s/%s", v.Status, v.ReasonCode)
		}
	})
	t.Run("no real video unsupported", func(t *testing.T) {
		v := cleanVerdictFor(synthInfo(audioStream("flac", "jpn", "", 2)), "/lib/audio.mkv", defaultWhitelist(), false)
		if v.Status != "unsupported" || v.ReasonCode != "no_real_video" {
			t.Fatalf("verdict = %s/%s", v.Status, v.ReasonCode)
		}
		coverOnly := cleanVerdictFor(synthInfo(coverStream("mjpeg")), "/lib/cover.mkv", defaultWhitelist(), false)
		if coverOnly.Status != "unsupported" || coverOnly.ReasonCode != "no_real_video" {
			t.Fatalf("cover-only verdict = %s/%s", coverOnly.Status, coverOnly.ReasonCode)
		}
	})
	t.Run("multiple foreign audio keeps preferred and reports it", func(t *testing.T) {
		info := synthInfo(
			videoStream("h264"),
			audioStreamWithDefault("truehd", "fre", "", 6, 1),
			audioStreamWithDefault("eac3", "fre", "768000", 2, 0),
		)
		v := cleanVerdictFor(info, "/lib/movie.mkv", defaultWhitelist(), false)
		if v.Status != "available" || v.ReasonCode != "cleanable" {
			t.Fatalf("verdict = %s/%s", v.Status, v.ReasonCode)
		}
		if len(v.RemoveAudio) != 1 || v.RemoveAudio[0] != (TrackRef{Ordinal: 1, Lang: "fre", Codec: "eac3"}) {
			t.Errorf("remove_audio = %+v, want only eac3", v.RemoveAudio)
		}
		if len(v.SoleKept) != 1 || v.SoleKept[0] != (TrackRef{Ordinal: 0, Lang: "fre", Codec: "truehd"}) {
			t.Errorf("sole_kept = %+v, want kept truehd", v.SoleKept)
		}
		if len(v.Lines) != 1 || !strings.Contains(v.Lines[0], "remove audio #1") {
			t.Errorf("lines = %v, want only the removal", v.Lines)
		}
	})
	t.Run("multiple foreign audio purge removes all", func(t *testing.T) {
		info := synthInfo(
			videoStream("h264"),
			audioStreamWithDefault("truehd", "fre", "", 6, 1),
			audioStreamWithDefault("eac3", "fre", "768000", 2, 0),
		)
		plan := clean.PlanTracks(info, defaultWhitelist(), true)
		if len(plan.RemoveAudio) != 2 || plan.KeptAudio != 0 || len(plan.SoleKept) != 0 {
			t.Errorf("purge plan = %+v", plan)
		}
	})
	t.Run("ignored", func(t *testing.T) {
		v := cleanVerdictFor(library, "/lib/movie.mkv", defaultWhitelist(), true)
		if v.Status != "ignored" || v.ReasonCode != "ignored" {
			t.Fatalf("verdict = %s/%s", v.Status, v.ReasonCode)
		}
		if v.RemoveAudio == nil || v.RemoveSubtitles == nil || v.CoverArt == nil || v.SoleKept == nil || v.Lines == nil {
			t.Errorf("ignored verdict arrays must be present: %+v", v)
		}
	})
}

func TestAnalyzeAc3Verdicts(t *testing.T) {
	t.Run("missing ac3", func(t *testing.T) {
		info := synthInfo(videoStream("h264"), audioStream("dts", "eng", "1536000", 6))
		v := ac3VerdictFor(info, defaultWhitelist(), false)
		if v.Status != "available" || v.ReasonCode != "missing_ac3" {
			t.Fatalf("verdict = %s/%s", v.Status, v.ReasonCode)
		}
		if len(v.Tracks) != 1 || v.Tracks[0] != (TrackRef{Ordinal: 0, Lang: "eng", Codec: "dts"}) {
			t.Errorf("tracks = %+v", v.Tracks)
		}
	})
	t.Run("valid ac3 present", func(t *testing.T) {
		info := synthInfo(
			videoStream("h264"),
			audioStream("dts", "eng", "1536000", 6),
			audioStream("ac3", "eng", "640000", 6),
		)
		v := ac3VerdictFor(info, defaultWhitelist(), false)
		if v.Status != "none" || v.ReasonCode != "ok" {
			t.Fatalf("verdict = %s/%s", v.Status, v.ReasonCode)
		}
		if len(v.Tracks) != 0 {
			t.Errorf("tracks = %+v", v.Tracks)
		}
	})
	t.Run("low-bitrate ac3 does not count", func(t *testing.T) {
		info := synthInfo(
			videoStream("h264"),
			audioStream("dts", "eng", "1536000", 6),
			audioStream("ac3", "eng", "192000", 2),
		)
		v := ac3VerdictFor(info, defaultWhitelist(), false)
		if v.Status != "available" || v.ReasonCode != "missing_ac3" {
			t.Fatalf("verdict = %s/%s", v.Status, v.ReasonCode)
		}
	})
	t.Run("eac3 never converted", func(t *testing.T) {
		info := synthInfo(videoStream("h264"), audioStream("eac3", "ger", "768000", 6))
		v := ac3VerdictFor(info, defaultWhitelist(), false)
		if v.Status != "none" || v.ReasonCode != "ok" {
			t.Fatalf("verdict = %s/%s", v.Status, v.ReasonCode)
		}
	})
	t.Run("only tracks clean keeps are considered", func(t *testing.T) {
		// TrueHD fre is preferred and kept; E-AC3 fre is removed by clean.
		info := synthInfo(
			videoStream("h264"),
			audioStreamWithDefault("truehd", "fre", "", 6, 1),
			audioStreamWithDefault("eac3", "fre", "768000", 2, 0),
		)
		cleanV := cleanVerdictFor(info, "/lib/movie.mkv", defaultWhitelist(), false)
		if len(cleanV.RemoveAudio) != 1 || cleanV.RemoveAudio[0].Codec != "eac3" ||
			len(cleanV.SoleKept) != 1 || cleanV.SoleKept[0].Codec != "truehd" {
			t.Errorf("clean verdict = %+v", cleanV)
		}
		v := ac3VerdictFor(info, defaultWhitelist(), false)
		if v.Status != "available" || v.ReasonCode != "missing_ac3" {
			t.Fatalf("verdict = %s/%s", v.Status, v.ReasonCode)
		}
		if len(v.Tracks) != 1 || v.Tracks[0] != (TrackRef{Ordinal: 0, Lang: "fre", Codec: "truehd"}) {
			t.Errorf("tracks = %+v, want kept truehd only", v.Tracks)
		}
	})
	t.Run("whitelisted tracks keep strict ac3 rule", func(t *testing.T) {
		// Both tracks are whitelisted (cs,en,fr): clean removes nothing, but
		// E-AC3 still neither validates nor replaces an AC3 track.
		info := synthInfo(
			videoStream("h264"),
			audioStreamWithDefault("truehd", "fre", "", 6, 1),
			audioStreamWithDefault("eac3", "fre", "768000", 2, 0),
		)
		wl := media.ExpandWhitelist([]string{"cs", "en", "fr"})
		if cleanV := cleanVerdictFor(info, "/lib/movie.mkv", wl, false); cleanV.Status != "none" {
			t.Errorf("clean verdict under cs,en,fr = %+v, want none", cleanV)
		}
		v := ac3VerdictFor(info, wl, false)
		if v.Status != "available" || v.ReasonCode != "missing_ac3" {
			t.Fatalf("verdict = %s/%s", v.Status, v.ReasonCode)
		}
		if len(v.Tracks) != 1 || v.Tracks[0] != (TrackRef{Ordinal: 0, Lang: "fre", Codec: "truehd"}) {
			t.Errorf("tracks = %+v, want truehd despite eac3 companion", v.Tracks)
		}
	})
	t.Run("empty whitelist means no filtering", func(t *testing.T) {
		info := synthInfo(
			videoStream("h264"),
			audioStream("ac3", "ces", "", 6),
			audioStream("dts", "ger", "1536000", 6),
		)
		filtered := ac3VerdictFor(info, defaultWhitelist(), false)
		if len(filtered.Tracks) != 0 || filtered.Status != "none" {
			t.Errorf("filtered verdict = %+v, want none (ger removed by clean)", filtered)
		}
		unfiltered := ac3VerdictFor(info, nil, false)
		if unfiltered.Status != "available" || len(unfiltered.Tracks) != 1 || unfiltered.Tracks[0] != (TrackRef{Ordinal: 1, Lang: "ger", Codec: "dts"}) {
			t.Errorf("unfiltered verdict = %+v, want ger dts", unfiltered)
		}
	})
	t.Run("ignored", func(t *testing.T) {
		info := synthInfo(videoStream("h264"), audioStream("dts", "eng", "1536000", 6))
		v := ac3VerdictFor(info, defaultWhitelist(), true)
		if v.Status != "ignored" || v.ReasonCode != "ignored" {
			t.Fatalf("verdict = %s/%s", v.Status, v.ReasonCode)
		}
	})
}

func TestAnalyzeJSONShape(t *testing.T) {
	oldVersion := version
	SetVersion("9.9.9-test")
	t.Cleanup(func() { version = oldVersion })

	info := synthInfo(
		videoStream("h264"),
		coverStream("mjpeg"),
		audioStream("ac3", "ces", "", 6),
		audioStream("dts", "ger", "1536000", 6),
		audioStream("truehd", "eng", "", 6),
	)
	opts := movieOpts()
	ok := jsonFile{
		Path:            "/lib/movie.mkv",
		Status:          "ok",
		SizeBytes:       123,
		DurationSeconds: 45.6,
		Convert:         convertVerdictFor(info, "/lib/movie.mkv", opts, defaultWhitelist(), false, nil),
		Clean:           cleanVerdictFor(info, "/lib/movie.mkv", defaultWhitelist(), false),
		Ac3:             ac3VerdictFor(info, defaultWhitelist(), false),
		OldBackup:       false,
	}
	ignored := jsonFile{
		Path:    "/lib/ignored.mkv",
		Status:  "ok",
		Convert: convertVerdictFor(info, "/lib/ignored.mkv", opts, defaultWhitelist(), true, nil),
		Clean:   cleanVerdictFor(info, "/lib/ignored.mkv", defaultWhitelist(), true),
		Ac3:     ac3VerdictFor(info, defaultWhitelist(), true),
	}
	failed := jsonFile{
		Path:    "/lib/broken.mkv",
		Status:  "error",
		Error:   "cannot open file",
		Convert: errorConvertVerdict(opts, false),
		Clean:   errorCleanVerdict(false),
		Ac3:     errorAc3Verdict(false),
	}

	doc := buildJSONReport("/lib", []jsonFile{ok, ignored, failed}, 1500*time.Millisecond)
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got["schema_version"] != float64(1) || got["version"] != "9.9.9-test" ||
		got["command"] != "analyze" || got["dry_run"] != true || got["target"] != "/lib" {
		t.Errorf("root fields = %v", got)
	}
	if got["elapsed_seconds"] != 1.5 {
		t.Errorf("elapsed_seconds = %v", got["elapsed_seconds"])
	}
	sum := got["summary"].(map[string]any)
	wantSummary := map[string]float64{
		"files": 3, "convertible": 1, "cleanable": 1,
		"ac3_needed": 1, "ignored": 1, "failed": 1,
	}
	for k, want := range wantSummary {
		if sum[k] != want {
			t.Errorf("summary.%s = %v, want %v", k, sum[k], want)
		}
	}
	files := got["files"].([]any)
	first := files[0].(map[string]any)
	for _, key := range []string{"path", "status", "size_bytes", "duration_seconds", "convert", "clean", "ac3", "old_backup"} {
		if _, ok := first[key]; !ok {
			t.Errorf("file entry missing %q: %v", key, first)
		}
	}
	if first["duration_seconds"] != 45.6 || first["old_backup"] != false {
		t.Errorf("file entry fields = %v", first)
	}
	cv := first["convert"].(map[string]any)
	for _, key := range []string{"status", "reason_code", "reason", "output_path", "preset", "codec", "cq", "scale_height", "tonemap", "audio", "lines"} {
		if _, ok := cv[key]; !ok {
			t.Errorf("convert verdict missing %q: %v", key, cv)
		}
	}
	if cv["status"] != "available" || cv["reason_code"] != "convertible" || cv["output_path"] != "/lib/movie.mkv" {
		t.Errorf("convert verdict = %v", cv)
	}
	cleanV := first["clean"].(map[string]any)
	for _, key := range []string{"status", "reason_code", "reason", "remove_audio", "remove_subtitles", "cover_art", "sole_kept", "lines"} {
		if _, ok := cleanV[key]; !ok {
			t.Errorf("clean verdict missing %q: %v", key, cleanV)
		}
	}
	if cleanV["status"] != "available" || cleanV["reason_code"] != "cleanable" {
		t.Errorf("clean verdict = %v", cleanV)
	}
	ref := cleanV["remove_audio"].([]any)[0].(map[string]any)
	if ref["ordinal"] != float64(1) || ref["lang"] != "ger" || ref["codec"] != "dts" {
		t.Errorf("track ref = %v", ref)
	}
	ac3V := first["ac3"].(map[string]any)
	for _, key := range []string{"status", "reason_code", "reason", "tracks"} {
		if _, ok := ac3V[key]; !ok {
			t.Errorf("ac3 verdict missing %q: %v", key, ac3V)
		}
	}
	if ac3V["status"] != "available" || ac3V["reason_code"] != "missing_ac3" {
		t.Errorf("ac3 verdict = %v", ac3V)
	}
	second := files[1].(map[string]any)
	if second["convert"].(map[string]any)["status"] != "ignored" ||
		second["clean"].(map[string]any)["status"] != "ignored" ||
		second["ac3"].(map[string]any)["status"] != "ignored" {
		t.Errorf("ignored file verdicts = %v", second)
	}
	third := files[2].(map[string]any)
	if third["status"] != "error" || third["error"] != "cannot open file" {
		t.Errorf("error file entry = %v", third)
	}
	for _, action := range []string{"convert", "clean", "ac3"} {
		v := third[action].(map[string]any)
		if v["status"] != "error" || v["reason_code"] != "probe_error" {
			t.Errorf("error action %s = %v", action, v)
		}
	}
}

func TestAnalyzeRejectsChromecastPreset(t *testing.T) {
	if err := Run([]string{"-p", "chromecast", t.TempDir()}); err == nil {
		t.Fatal("chromecast preset must be rejected by analyze")
	}
}

func TestAnalyzeOkEntryFilesystemFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "movie.mkv")
	if err := os.WriteFile(path, make([]byte, 123), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".old", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	tl := &tool{
		opts:      movieOpts(),
		whitelist: defaultWhitelist(),
	}
	f := tl.okEntry(path, synthInfo(videoStream("h264")), [3]bool{})
	if f.Status != "ok" || f.SizeBytes != 123 || f.DurationSeconds != 45.6 || !f.OldBackup {
		t.Errorf("entry = %+v", f)
	}
}
