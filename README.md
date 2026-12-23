# MediaTool 2.0

Single-binary media library toolkit for MKV/MP4 compaction and management on
Linux. One `mediatool` binary serves NVIDIA (NVENC), Intel (QSV/VAAPI) and
AMD (VAAPI via Mesa) machines alike — the encoder is probed at runtime, not
chosen at build time. 2.0 replaces the retired per-tool generation
(hevcconverter/ac3converter/cleaner/dupfinder) and the interim bash suite
(hevc-convert.sh, hevc-tablet.sh and friends).

## Install

Grab a binary from [GitHub Releases](../../releases) (linux/amd64, static,
no runtime dependencies beyond ffmpeg/ffprobe), or build from source:

```shell
make build      # dist/mediatool
```

## Commands

| Command | Purpose |
|---|---|
| `analyze` | plan convert/clean/ac3 verdicts for a target (read-only; `-json` for machine-readable output) |
| `convert` | re-encode video to HEVC/AV1 via presets (movie, tv, tablet, camera, lowq, chromecast) |
| `clean` | remove audio/subtitle tracks of non-whitelisted languages (default: cs + en) |
| `ac3` | append AC3 640k compatibility tracks for DTS/TrueHD/FLAC audio |
| `dup` | report duplicate audio tracks (read-only) |
| `dedup` | report content duplicates (`-json` for machine-readable output), or rename lower-quality copies to `.old` with `-apply` |
| `align` | append a dubbed audio track timed by frame matching (single pair or directory batch) |
| `enhance` | AI-upscale with Real-ESRGAN and re-encode to HEVC 1080p |
| `version` | print the version |

Run `mediatool <command> -h` for the full flag list of each command.

### convert

```
mediatool convert [-p movie|tv|tablet|camera|lowq|chromecast]
                  [-c hevc|av1] [-e auto|nvenc|qsv|vaapi|sw] [-q cq] [-r height]
                  [-a copy|aac[:bitrate[:channels]]|ac3[:bitrate]] [-l cs,en]
                  [-tonemap] [-vaapi_device dev] [-i list] [-f] [-n] [-json]
                  <dir|file>
```

Presets bundle the common workflows; every preset value is overridable by
an explicitly passed flag (`-p tablet -r 1080p -q 28 -a copy`):

| preset | quality | scale | HDR | audio |
|---|---|---|---|---|
| `movie` (default) | CQ 22 quality target | – | kept | copy |
| `tv` | CQ 26 | 1080p | → SDR | AC3 compat appended |
| `tablet` | CQ 33 | 720p | → SDR | AAC 192k stereo |
| `camera` | CQ 28, capped at ~65 % of the source bitrate | – | – | AAC 128k |
| `lowq` | CQ 31, capped at ~50 % | – | – | copy |
| `chromecast` | CQ 22, 15M cap, level 4.1, written as a new `*_CC4_FIXED.mkv` (originals untouched) | – | – | copy |

Lower CQ means higher quality (and bigger files). `movie` defaults to
CQ 22 — a quality-leaning target that still compacts well; override with
`-q` (`-q 18` for action, grainy film or near-transparent 1080p/4K HDR,
`-q 26` for smaller files). `movie` keeps the source resolution and HDR.
NVENC encodes use spatial + temporal AQ, 32-frame lookahead and fullres
multipass to spend bits better on motion and grain.

- `-c av1` targets AV1 instead of HEVC (hardware `av1_nvenc`/`av1_qsv`/
  `av1_vaapi` where available, `libsvtav1` software fallback); HEVC stays
  the default output. The chromecast preset is HEVC-only (the target device
  decodes HEVC). GPUs without AV1 hardware encode (e.g. the Intel N100)
  fall back to slow software encoding.
- Sources: H.264 and VC-1 (`vc1`, including `wmv3`) convert without
  flags; anything else needs `-f`.
- **Tonemap** (`-tonemap`, on by default in tv/tablet): HDR10/HLG sources
  re-map to SDR bt709 (bt2390) — on NVENC via the GPU-resident CUDA chain
  (`tonemap_cuda`), otherwise in software through libplacebo when the
  ffmpeg build has it; with neither available, HDR files are skipped
  untouched. Without tonemapping, HDR10/HLG metadata is preserved (p010
  for 10-bit); Dolby Vision sources are skipped (`-f` forces, losing the
  DV layer); HDR10+ dynamic metadata is dropped (static HDR10 stays).
- **Audio target** (`-a`): `copy` keeps all audio as-is; `aac[:bitrate[:channels]]`
  transcodes non-AAC tracks (existing AAC tracks are copied; `-a aac:192k:2`
  = 192 kbps stereo); `ac3[:bitrate]` appends AC3 compatibility tracks by
  the `ac3` command's rules, in the same encode pass (only for audio tracks
  surviving `-l` cleanup; E-AC3 never validates or gets converted).
- **Track cleanup** (`-l cs,en`): audio and subtitle tracks outside the
  language whitelist are dropped during the encode, by the `clean`
  command's rules (ISO 639 alias expansion, untagged and reserved
  `qaa`–`qtz` tracks always stay). Cleanup never removes the last audio
  track: when no audio track matches the whitelist, one track always stays
  (a single track as the sole track; with several, the preferred track by
  default disposition flag, more channels, higher bitrate, then lowest
  ordinal). A single non-whitelisted subtitle stays; several are all
  removed. The plan lines list every removal (kept sole/preferred tracks
  surface as notices); a stream-count gate verifies the output. E.g. the
  classic one-shot library sweep: `mediatool convert -q 22 -l cs,en <dir>`.
- **Deinterlace is automatic**: sources flagged interlaced (field order
  tt/tb/bt/bb) are yadif-deinterlaced before scaling, on every backend.
- `-r 1080p` downscales only (never upscales), aspect ratio preserved.
- Container selection: MKV sources stay MKV. Other sources mux to MP4
  (with `+faststart`) only when they carry video+audio alone; anything with
  subtitles, teletext/data or attachments goes to MKV so nothing is lost.
  The output extension follows the container (`part1.ts` → `part1.mkv`,
  `cam.ts` → `cam.mp4`), the original is kept as `<source>.old`, and the
  rename is shown as an `output:` line. The walk picks up `.mkv/.mp4` plus
  the camera formats `.mts/.m2ts/.ts/.mpg/.mpeg/.avi/.mov/.wmv`; MPEG-TS/AVI
  inputs get `+genpts`. The converted file keeps the source's mtime.
- Files with several real video streams (3D MVC) are skipped; cover-art
  streams (mjpeg/png/attached_pic) are dropped from the encode.
- Retry ladder: hardware decode with subtitles → without → software decode
  (tonemapped HDR files use the CUDA chain first, then libplacebo).
- Outputs are adopted only when smaller and at least 99 % of the source
  duration (and, with appended AC3 tracks, only when every track survived);
  otherwise the original stays untouched.
- `-json` prints a single machine-readable JSON document on stdout instead
  of the human output (progress and warnings move to stderr; exit codes are
  unchanged): run metadata (`schema_version`, `version`, `command`,
  `dry_run`, `target`, `elapsed_seconds`), a `summary`
  (`done`/`skipped`/`failed`/`bytes_in`/`bytes_out`) and one entry per
  processed file in process order with `status` (`done`/`would_change`/
  `skipped`/`failed`), stable `reason_code`/`reason`, byte counts, final
  `output` and kept `backup` paths, `details` plan/cleanup lines and
  `error` for failures.

### clean

```
mediatool clean [-l cs,en] [-e] [-old] [-i list] [-n] [-json] <dir|file>
```

Removes audio and subtitle tracks whose language tag is outside the
whitelist (any ISO 639 alias matches: 2-letter codes, 3-letter codes, the
bibliographic variant and full English names — `fr`, `fra`, `fre`,
`French` all count as the same language; `cz` is accepted as Czech).
Missing/und/unknown tags and the reserved
local-use codes `qaa`–`qtz` (broadcast "original audio") always count as
kept. When at least one audio track matches the whitelist, every
non-whitelisted audio track is removed. When none matches, clean keeps
exactly one audio track unless `-e`: a single track survives as the sole
audio track, while several tracks keep the preferred one (ffprobe default
disposition flag first, then more channels, then higher bitrate, then
lowest ordinal) and remove the rest. The kept audio track is flagged with
a notice and reported under `sole_kept` in the JSON report. A single
non-whitelisted subtitle is kept unless `-e`; several non-whitelisted
subtitles are all removed. `-e` purges even the last non-whitelisted
audio/subtitle track. Cover-art video streams are always removed. Pure
`-c copy` remux — never re-encodes. Verified by duration, size and
stream-count gates. Only `.mkv`/`.mp4` are processed; broadcast dumps
(`.ts/.mts/.m2ts/.mpg/.mpeg`) are skipped — clean would drop their
teletext/data streams — use `convert` for those. Note: MP4 files usually
carry no language tags, so cleaning them is mostly a no-op except
cover-art removal.

With `-old` the command switches to a deletion mode: it removes the
`.old` backup files of previous runs instead of cleaning tracks (the
target may be a directory or a single `.old` file; `-l`/`-e` do not
apply). Honors the ignore rules and `-n`; the summary reports the freed
space. `-json` emits the same machine-readable report schema as `convert`
(command `clean`).

### ac3

```
mediatool ac3 [-b 448000] [-l lang] [-w cs,en] [-i list] [-n] [-json] <dir|file>
```

For audio in DTS/TrueHD/FLAC without an AC3 track of the same language,
appends an AC3 640k track (video and everything else copied). The AC3
compatibility rule is strict: an existing same-language AC3 track counts as
"already converted" unless it is a commentary track, below `-b` (bit/s, so
the default 448000 = 448 kbps), or has an unknown bitrate with fewer than 6
channels. E-AC3 is neither converted nor counted as an AC3 track (both
playback targets decode it natively), so a DTS/TrueHD/FLAC track paired
with a same-language E-AC3 still gets an AC3 track appended. `-l lang`
only processes files containing at least one audio track of that language.
`-w cs,en` restricts AC3 planning to audio tracks that `clean` keeps under
the same whitelist (`-w` empty = all tracks); pass the same languages to
`clean -l` and `ac3 -w` so removed tracks never receive AC3 copies and
every kept track does. `-json` emits the same machine-readable report
schema as `convert` (command `ac3`).

### analyze

```
mediatool analyze [-p movie|tv|tablet|camera|lowq] [-c hevc|av1]
                  [-l cs,en] [-i list] [-json] <dir|file>
```

Read-only planner for the library-touching commands: probes each media file
once (no encoder probing and no GPU work) and reports what `convert`
(preset/codec, forced off), `clean` (whitelist from `-l`, keeping one audio
track when none is whitelisted and keeping sole tracks) and `ac3` (min
bitrate 448000, no language gate, restricted to audio tracks surviving
`clean` under the same `-l` whitelist; an empty whitelist means no
filtering and E-AC3 never satisfies the AC3 verdict) would do, including
each command's ignore files (the shared ignore file and `-i` apply to all
three). Cover-art video streams count as cleanable. `-json` prints one document on
stdout (`schema_version`, `version`, `command: "analyze"`, `dry_run: true`,
`target`, `elapsed_seconds`, a `summary` with
`files`/`convertible`/`cleanable`/`ac3_needed`/`ignored`/`failed` and one
entry per file with `status: "ok"` or `"error"`, `size_bytes`,
`duration_seconds`, `old_backup` and the `convert`/`clean`/`ac3` verdicts
with stable statuses, reason codes, track refs (`ordinal`/`lang`/`codec`)
and plan lines). A probe failure marks the entry `status: "error"` with the
error text; the command exits non-zero after emitting the report when any
file failed.

### dup

```
mediatool dup [-i list] <dir>
```

Read-only report of audio tracks sharing codec, bitrate, channel count and
language tag within one file. Useful before `clean`.

### dedup

```
mediatool dedup [-frames 10] [-min-match 0.8] [-max-dist 0.15]
                [-verify-frames 30] [-verify-match 0.8] [-tolerance 5]
                [-jobs N] [-cache-dir dir] [-no-cache] [-apply] [-force]
                [-json] [-i list] <dir>
```

Finds media files that carry the **same content** across the library —
different encodes, sizes, extensions or names of one movie or episode, and
still pictures (posters, fanart) among themselves. `.old` backups excluded.
The comparison runs in two cheap stages:

1. **Screen** — only files whose durations are within `-tolerance` percent
   (10 s floor) pair up, each is sampled at `-frames` evenly spread
   timestamps (downscaled grayscale, median-threshold perceptual hashes,
   robust against encoder noise, brightness shifts and resolution changes)
   and the samples are compared position by position. A pair survives the
   screen when at least `-min-match` of the positions match reliably
   (hamming distance ≤ `-max-dist` of the hash bits).
2. **Dense verification** — every screened pair is re-sampled at
   `-verify-frames` (default 30, three times the screen grid) and kept only
   when at least `-verify-match` of the dense positions match **and** both
   members' content is detailed enough for positional hashes to be
   trustworthy. Lookalikes — different episodes of one show, same-genre
   productions — share sets and cast but drift apart under the denser grid,
   and low-detail content (dim VR rips, synthetic patterns, long static
   shots) hashes sparse enough that unrelated files collide near the
   threshold; pairs with a member whose background distance falls below the
   self-similarity gate are rejected there and never reach the report (the
   run notes them, `-force` includes them anyway). Groups are the connected
   components of the verified pairs.

Each sampled frame costs one fast input seek — ffmpeg decodes only from
the nearest keyframe up to the timestamp, never the whole file — so
screening a whole library goes through in minutes and the dense grid is
only paid for files that actually carry a candidate. `-jobs` (default
`min(8, NumCPU)`) parallelizes extraction and matching, and the sampled
signatures are cached under `-cache-dir` (default: the tool's cache
directory), keyed by file and frame count: an interrupted run resumes where
it stopped and a repeat run (report, then `-apply`) skips ffmpeg entirely.
`-no-cache` opts out.

**Pictures** join the walk as still images (`.jpg`, `.jpeg`, `.png`,
`.webp`, `.bmp`, `.tif`, `.tiff`, case-insensitive; animated `.gif` stays
out — a single-frame signature would misrepresent it). Each picture
contributes one whole-frame signature, and two pictures are duplicates
when those hashes agree within a much tighter built-in threshold — 5% of
the signature bits (51 of 1024); `-max-dist` tightens it but never
loosens it. Pictures carry one signature and no verification grid, so
the threshold is the only guard against lookalikes: measured on a real
library, re-encodes, resizes, brightness and format changes of one
picture land within 10 bits and its true duplicate pairs at 0-21, while
different pictures of one style — same shoot, different pose — start at
65. Crop and re-process variants drifting past the threshold stay
unmatched on purpose: the hash cannot tell them apart from lookalikes,
and a missed duplicate is harmless while a wrongly grouped one is not.
Pictures pair only with pictures: a video never groups with a poster
resembling one of its shots, and the denser verify grid has no meaning
for a single frame, so a screened picture pair is the final verdict.
Picture signatures cache under their own key, and the keeper ranking
falls back to pixel count and then file size (bitrate, audio and
subtitles carry no signal for a picture).

The fast path matches re-encodes of one edit: copies with shifted starts,
different cuts or framerate variants can drift off the sample positions
and be missed — the denser verify grid tightens that tolerance further,
part of the price of the strictness. Video files without a container
duration have no timeline to spread the samples over and stay out of the
comparison (the run notes them); pictures have no timeline by design and
are compared as single frames.

By default the run is a read-only report: it groups the matches, marks the
suggested keeper and totals the reclaimable space — deletion stays manual.
Each group header carries the match fraction of its weakest **connecting**
pair — the least two members a pair holding the group together agrees on;
a group is the connected component of its matching pairs, so members far
apart from each other were never claimed to be duplicates. For videos the
fraction is the share of dense sample positions the two signature lists
agree on, for pictures (no dense grid exists for a single frame) the share
of signature bits the two whole-frame hashes agree on; a group that only
just clears the thresholds still merits a manual look before deleting. The
keeper is the copy with the best technical
profile: pixel count, then HDR rank (Dolby Vision > HDR10+ > HDR10 >
HLG/bt2020 > SDR), bit depth, bitrate (the higher of container and video
bitrate), max audio channels, subtitle count, and finally the larger file
size and path as tie-breaks. Under `-force`, groups whose members' frames
are highly self-similar carry a caution note: matches may be spurious
there.

With `-apply`, every lower-quality copy of each group (everything after
the keeper) is renamed to `<file>.old` and each rename is printed under
its group; the keeper stays untouched. Renames atomically refuse an
existing `<file>.old` target (no check-then-rename race) and reject paths
that escape the target directory; on any error within a group the renames
already done for that group are rolled back in reverse order without
overwriting anything recreated in the meantime (all originals remain), the
group is counted as failed and later groups continue. The footer reports how
many copies were renamed and that the space is reclaimable only once the
`.old` backups are deleted (they are not removed automatically). Groups
are connected components of pairwise matches, so a member renamed by
`-apply` may have matched another duplicate rather than the keeper
directly.

`-json` prints a single machine-readable JSON document on stdout instead
of the human report (for scripts and media library managers that parse
groups instead of scraping text); progress and warnings move to stderr and
the exit codes are unchanged. The document carries the run metadata
(`version`, `dir`, `apply`, `elapsed_seconds` and a `summary` with
`scanned`/`candidates`/`groups`/`reclaimable_bytes`, plus
`applied_renames`/`failed_groups` under `-apply`) and one object per
group: `index` (the same numbering as the human report), the
`match_fraction` of its weakest connecting pair (`null` when unknown),
byte totals, a `self_similar` caution flag, the `members` — absolute
`path`, `keeper`, and the ranking metrics (`width`/`height`, `codec`,
`duration_seconds`, `bytes`, `bitrate_kbps`, `audio_channels`,
`subtitles`, `hdr`, `bit_depth`) — and, under `-apply`, the group's
`renames` (`from` → `to`) or its `error` when the group rolled back.
Fields that do not apply are omitted.

### align

```
mediatool align [-interval 0.05] [-match-dist 45] [-bitrate 192k]
                [-lang-ref eng] [-lang-dub ces] [-n] <reference> <dubbed> [output]
mediatool align [same flags] [-pair ref=dub] [-pair-only] [-no-backup]
                [-no-content-pair] <refdir> <dubdir>
mediatool align [same flags] <reference> <dubbed-dir>
mediatool align [same flags] <reference-dir> <dubbed>
mediatool align [same flags] -dub-suffix .cz <dir>
mediatool align -clean-cache [-cache-dir dir] [-n]
```

Appends a **dubbed audio track to a reference video** by frame matching.
The aligned file carries **every reference stream** — video, all audio
tracks, subtitles, attachments/fonts, chapters and metadata — plus the
selected dub track as an AAC track tagged with `-lang-dub` and titled
`Dubbed (resampled)`. Reference audio tags are left untouched and the
appended track is marked non-default, so players keep selecting one of
the reference tracks. The dub track is chosen by `-lang-dub` (alias
aware); when the dub has no matching language tag, the first audio track
is used with a notice.

**Single pair (two files)** writes a new `<ref-stem>+dub.mkv` (or the
given output) and leaves both inputs untouched. `-n` stops after the
timing map and prints it.

**One file + one directory** (`align <reference> <dubdir>` or
`align <refdir> <dubbed>`) searches the directory for the counterpart
using the same pairing rules, then treats the result as a **one-pair
batch run**: the matched reference is replaced in place, with both inputs
kept as `.old` (`-no-backup` removes them). This is the mode for "I have
this one episode and a folder of dubs". `-pair-only`, `-n`, `-pair` and
`-i` work; `-dub-suffix` does not apply. With no counterpart the run
skips and prints the closest suggestion, touching nothing. Positional
paths may start with `~` even when quoted; a side that cannot be read is
reported by name (reference or dubbed) with the OS reason.

**Directory batch** pairs two directories and replaces each reference in
place with the aligned file:

```
Show.S01E02.mkv          aligned file (reference streams + Czech audio)
Show.S01E02.mkv.old      original reference
Show.S01E02.CZ.mkv.old   original dub
```

`-no-backup` replaces the reference and deletes the dub instead. A
reference without a counterpart, an unused dub, an ambiguous name and an
existing `.old` backup are reported and skipped; other pairs still run.
A reference that already carries a `Dubbed (resampled)` track is skipped,
so reruns are safe. The aligned file keeps the reference's mtime.

**Pairing.** Two directories (`align <refdir> <dubdir>`) are the
recommended layout: the names may differ. Pairing uses, in order: exact
normalized stem → episode tag (`S06E02`, `6x02`, `Season 6 Episode 2`,
`E02` with the folder as show name) plus show-title similarity → movie
title+year. **A matching episode tag is enough on its own** — `S02E05`,
`02x05` and `S2E5` all resolve to the same episode even when the show
names differ; the plan marks such a pair `title differs` and adds a
verify notice. Release tags (`1080p`, `WEB-DL`, `x265`, …) and trailing
language markers (`CZ`, `CZE`, `dabing`, …) are ignored. A unique fuzzy
title match is accepted and marked in the plan; ambiguous candidates
(including several dubs sharing one episode) are never guessed — the run
lists the closest dub as a suggestion. Use `-pair ref=dub` (repeatable)
for files the naming magic cannot resolve; multi-episode names
(`S01E01E02`) are never auto-paired. With one directory, `-dub-suffix
.cz` splits the walk: `Movie.mkv` is the reference, `Movie.cz.mkv` the
dub. `-pair-only` prints the pairing plan and stops before any decoding.

When a pair rests only on an episode tag with a different title (or on a
fuzzy title), batch mode verifies it against the video before decoding
timing: short frame samples spread over each file are compared, and the
plan is repaired when another episode matches clearly better. This fixes
releases whose Czech (or other dub) numbering skips episodes, so
`S36E12` may really be `S36E11`. The check prints `content verified` or
`re-paired by content` with the share of matching samples; strong name
matches and `-pair` entries are never touched. Fingerprints are cached
like the timing hashes, so a repeated run is instant. Use
`-no-content-pair` to keep the pure name pairing.

**Timing.** Frames sampled from both files every `-interval` seconds
(default 0.05, i.e. 20 fps) are perceptually hashed, and a **timing map**
is fitted through the matches. The model: both files are the same edit up
to one global speed difference (dub masters often run at PAL speedup, an
NTSC transfer, or the reverse), one time shift (a shorter or longer intro
or credits), and a few mid-video cuts — TV broadcasts routinely trim
scenes to fit their timeslot. The map is therefore piecewise, with all
segments sharing one speed and differing only in offset; the reference
regions between segments (removed scenes, trimmed credits) stay silent on
the dub track while the original audio keeps playing. A coarse global
pass estimates the speed (Theil–Sen over short-baseline pairs, so cuts
cannot bias it) and locates the offset jumps; a constrained walk refines
every segment at the full sampling grid; the final fit keeps only the
matches that agree with their segment, and cut boundaries are refined to
the exact match where the offset flips. The 50 ms grid puts the residual
around 20–30 ms, well under one video frame. The run validates the map
and refuses loudly — instead of producing wrong lipsync — when the
matches do not support it (low inlier count or span support, large
median or p95 residual, a segment that will not hold one offset, a speed
outside the plausible conversions, fragmentation). The duration ratio is
reported next to the fitted speed for context and cross-checked against
the detected cuts (a mismatch warns about missed small cuts), but it
never refuses: a modified intro or credits can flip it against the true
speed. Highly self-similar content (synthetic patterns, long static
scenes) gets a caution note. If the dubbed audio stream starts after the
first video frame (common in broadcast TS), that lead is kept as silence
so the authored A/V relationship survives. The dub is resampled as AAC
192k stereo (`-bitrate` overrides).

**Frame cache.** The hashing phase decodes each file fully, so the
perceptual hashes are cached under `$XDG_CACHE_HOME/mediatool/align`
(default `~/.cache/mediatool/align`, override with `-cache-dir` or
`MEDIATOOL_CACHE_DIR`). Entries are keyed by path + size + mtime +
interval, and contain only the 1024-bit hashes — **no video frames are
written** (~9 MB per hour at the default 0.05 s interval). The sparse
content fingerprints used for pairing are stored in the same directory
and are likewise invalidated when the file changes. A `-n` run
populates the cache, so the next real run reuses it
(the phase line says "using cached … frames" instead of decoding). A
changed file, a different `-interval` or a corrupt entry simply causes a
re-hash. `-no-cache` disables reads and writes. `-no-backup` removes the
entries of both aligned files after a successful swap. Clear the whole
cache with `mediatool align -clean-cache` (`-n` only reports the file
count and size); the directory is also safe to delete manually.

The extracted dub audio is temporary: `dub.raw` and `dub_resampled.raw`
live in the system temp directory (`/tmp/mediatool-align-*` on typical
Linux) only during one pair and are removed after it (and on interrupt).
A dry run does not extract audio at all.

### enhance

```
mediatool enhance [-q 22] [-engine path] [-vaapi_device dev] [-i list] [-n] <dir>
```

Extracts frames with hardware decoding, upscales them 2× with the
Real-ESRGAN anime model (ncnn Vulkan) and encodes to HEVC 1080p
(`scale=-2:1080`, aspect-preserving), written as MKV for both MKV and MP4
inputs. Output: `<stem>_enhanced_1080p_hevc.mkv` next to the source. The
engine binary is downloaded on first use to `~/.local/share/mediatool/`
(override with `-engine` or `REALESRGAN_BIN`). Frame directories are
cleaned on exit and on interrupt.

## Ignore files

A file is skipped when its path contains **any** entry from any of these
(union; one plain substring per line, matched case-insensitively against
the full path — directory and file names both count; surrounding whitespace
ignored and `#` comments allowed):

| File | Read by |
|---|---|
| `.mediatool-ignore` in the target dir or any subdirectory | all commands |
| `.mediatool-convert-ignore` / `.mediatool-clean-ignore` / `.mediatool-ac3-ignore` / `.mediatool-enhance-ignore` / `.mediatool-align-ignore` | their command (analyze honors convert/clean/ac3) — per-command ignore lists, e.g. "not to clean" vs "not to re-encode" |
| `.hevcconverter-ignore` / `.cleaner-ignore` / `.ac3converter-ignore` / `.enhance-ignore` | deprecated pre-2.0 per-command names, still honored with a rename warning |
| `-i "a,b"` CLI list | all commands |

Files are looked up in the target directory, **every ancestor up to the
filesystem root**, and (for directory targets) **every subdirectory along
each file's path** (like a flat gitignore hierarchy; for a single-file
target the search starts at the file's directory), so an ignore file in
`/foo` or `/foo/bar` also governs `mediatool clean /foo/bar/baz`, and one
placed in a library subfolder governs only that folder's subtree.

Media walks also skip hidden entries (dot-prefixed files and directories,
including AppleDouble `._*`) and directories marked with a `.nomedia` file,
so library bins and other hidden trees are never scanned.

## Conventions

- **`.old` backups**: in-place replacements never clobber an existing
  `<file>.old` — convert skips such files up front; clean and ac3 refuse
  the swap and keep the original when one exists. Pass `-no-backup` to
  convert/clean/ac3/align to replace files in place without creating a
  backup (the original is removed; `mediatool clean -old` removes the
  backups a previous run left behind). Batch align keeps both the
  reference and the dub as `.old`.
- **Safety gates**: outputs are adopted only after duration, size and
  stream-count checks; align verifies duration, the exact stream
  inventory and the appended track's language.
- **Dry run**: every modifying command accepts `-n` and prints its plan.

## Output & colors

When stdout and stderr are both terminals, the output renders for humans:
a settings header, a line per processed file with a status symbol (green ✓
processed, red ✗ failed, yellow ⚠ notices), `[i/n]` position markers, a
per-file progress bar driven by ffmpeg's own `time=`/`speed=` stats
(convert, clean, ac3, enhance), failure lines with the captured ffmpeg
error tail, and a closing summary with size aggregates, the failure list
and elapsed time. The enhance engine download shows a byte progress bar.

By default only files that are (or would be) processed get a permanent
line; skipped/untouched files collapse into a single dim "walking" line
that rewrites in place (`– [i/n] path — reason`) so you can see the run
moving through the library without a scroll of gray skips. `-v` shows
every skip/OK line permanently and swaps the progress bar for ffmpeg's
raw stats passthrough.

Piped or redirected output stays plain — line-for-line identical to the
earlier releases — so scripts and greps keep working. Color control
follows the usual conventions: `NO_COLOR` disables colors, `CLICOLOR_FORCE=1`
forces them, `TERM=dumb` disables them.

## Requirements

- ffmpeg / ffprobe (`FFMPEG_BIN`/`FFPROBE_BIN` env overrides, else
  Jellyfin's build, common locations, PATH)
- hardware encoders: NVIDIA driver for nvenc; the `render` group for
  `/dev/dri/renderD128` on Intel/AMD (VAAPI); Intel mfx runtime for QSV.
  A missing backend is probed away — everything falls back to libx265.
- jq is not needed — 2.0 parses ffprobe JSON natively

## Development

```shell
make install   # staticcheck
make test      # vet + staticcheck + race tests
make lint      # gofmt check
make build     # dist/mediatool
```

CI runs the same checks on every push/PR; tagged releases (`v*`) build the
linux/amd64 binaries via GoReleaser and publish them to GitHub Releases.
