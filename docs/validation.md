# Validation

Run commands from the repository root. Use the Go version required by
`go.mod` (currently 1.26.2 or newer). Install FFmpeg and ffprobe for media
integration tests; `-race` also requires a working C toolchain.

## Canonical checks

```sh
go test -race ./...
go vet ./...
go mod verify
test -z "$(gofmt -l cmd internal)"
git diff --check
make build
make release
```

- **Tests:** local mock servers and synthetic media check discovery,
  config version resets, source toggles/order, upstream preservation, Movy
  metadata decoding, source request headers, server discovery (including
  deferred script loaders), catalog and server fallbacks on the default site,
  server-provided subtitle preservation and VixSrc audio integration, standalone
  official subtitles as distinct local HLS renditions without duplicate JSON
  attachments, lazy/coalesced subtitle downloads and session-owned conversion
  caching, extensionless UTF-8 SRT/WebVTT (BOMs, line endings, multiline cues,
  emphasis, language deduplication and safe IDs), seek/window selection with
  full cue timing across boundaries and empty or final segments,
  rollover/discontinuity clocks independent of VixSrc timing,
  isolated subtitle failures and bounded parsing/reads, cancellation/cache
  invalidation, playback-ticket metadata and track reconstruction, VixSrc
  qualities and native playback across restarts, unknown-language audio
  fallback/default selection and embedded AAC discovery (including mixed external
  and embedded audio renditions), native subtitle preloading without playback
  position or prefetch changes (including nested playlists), HTTP ranges and retries,
  HLS proxying, file remuxing/timing, progressive video publication with complete
  short GOPs at segment boundaries and publication before the following GOP
  (including reordered clocks and either pipe arrival order), generated fMP4 audio
  (including parallel requests, retries, temporary HLS failures, preserved
  rate limits during discontinuity clock probes and mixed source failures,
  clock probes with unavailable read-ahead segments,
  rejected silence padding after failed/truncated source reads, cancellation, byte
  ranges, short final GOPs, wrapped HLS clocks with
  TS initialization maps, bounded/ranged/encrypted initialization detection,
  adjacent fragment clocks, and decoded waveform continuity across segment joins
  with source-boundary cuts, timing offsets and source-end padding, recovery
  from missing preroll/lookahead segments and repeated TS packet timestamps,
  retained samples on both sides of fMP4 resets including short final PCM
  writes, rejected headers-only TS segments before a marker, byte-identical
  AAC fragments across continuous markers in audio-only and muxed HLS,
  exact marker cuts and markers inside encoder context, rejection of a
  one-sample shortfall before AAC flush, sample-accurate padding for 48 kHz
  and 44.1 kHz sources, continuous 44.1 kHz TS reads across resampling,
  headers-only leading segments and recovery from a transient empty range,
  independent TS and fMP4 cuts on the muxed video clock, audio ending
  at a reset or before video-only segments, rejection of truncated muxed
  tails, original tone presentation timestamps with B-frames, retries where
  the next TS or fMP4 segment owns audio before the video cut, independent
  tone joins with millisecond-rounded audio-only durations, whole-second
  rounding at the last AAC packet, seeks after accumulated rounding in either
  direction, seeks past the advertised end, independent seeks across continuous
  markers, consecutive unavailable probes before a readable target, waveform
  comparisons for rounded TS and fMP4 video cuts with embedded and external
  muxed audio across continuous markers and clock resets, alignment offsets
  and English reference samples on rounded playlists, rounded
  muxed video tails and missing interior prefixes even when the remaining video
  exceeds the advertised duration, truncated
  interior audio that still rounds to the advertised duration, changed responses above
  the 2 MiB replay budget, 200-second stereo fragments above 4 MiB, and silent offset windows
  with zero origin media requests), alignment,
  dashboard APIs, and session/cache lifecycle, partial discovery results at
  provider deadlines with request/lookup/playback
  cancellation preserved, next-episode thresholds/metadata/source restriction, exact binge-group
  matching, the simple `dublift:` addon binge-group prefix and unchanged upstream
  matching values, preparation/alignment reuse, one-use handoff, concurrent consumption,
  cancellation and config migration chaining. The race detector checks executed
  Go code for data races.
- **Vet / module verification:** static Go diagnostics and cached dependency
  integrity. These do not prove playback or provider availability.
- **Formatting / diff:** Go formatting and patch whitespace. Review Markdown
  links and commands when changing docs; there is no checked-in docs linter.
- **Builds:** `make build` compiles the local server; `make release` uses
  `scripts/build.sh` to build Linux amd64/arm64 binaries with CGO disabled.
  Cross-compilation does not prove execution on the target hardware.

Media tests skip when FFmpeg/ffprobe are missing. Fixtures also need the
encoders used by the tests, including `libx264`, `libopus`, AAC and ALAC. HEVC/AV1 tests skip
without `libx265`/`libsvtav1`. Error-clip tests need `lavfi`, `drawtext`, and a
usable font. Inspect skip messages before claiming media coverage.

To check sparse MPEG-TS timestamps, short AAC tails, Opus end padding, and
the origin reads for a one-second AAC seek through rounded discontinuity
markers, run

```sh
go test -race ./internal/dublift -run '^Test(GeneratedAudioSparsePacketClock|GeneratedAudioShortAACTail|RoundedAACSeekProbeBudget)$' -count=1 -v
```

The fixtures compare independent fragments with a continuous decode for Opus
in TS and fMP4 and for AAC-LATM in TS. The short-tail test checks a repeated
AAC timestamp and rejects the same tail with a packet removed. The seek test
counts media requests at 110 seconds, across nearby fragments, and after a
timestamp reset.

To check that retries discard clocks from changed origin responses and that
incomplete reads count towards the download limit, run

```sh
go test -race ./internal/dublift -run '^Test(GeneratedAudioChangedLargeInput|AudioProbeChargesIncompleteBlocks|CacheBatchPublication|CacheBatchPreservesConcurrentBuild)$' -count=1 -v
```

To check a splice hidden by whole-second rounding, unavailable media before a
reset, zero-padded millisecond durations, marker reuse and the shared read
budget, run

```sh
go test -race ./internal/dublift -run '^Test(RoundedAACSpliceSeek|RoundedAACUnavailablePredecessor|AACSeekPaddedEXTINF|CoarseAACSeekReusesMarkerClocks|EmbeddedClockSharesAudioReadBudget)$' -count=1 -v
```

The coarse-duration fixture checks the waveform on both seeks. The first
seek verifies ambiguous joins. The nearby seek must make at most five segment
requests and avoid all historical segments before segment 49.

To test the recorded Movy 1080p cuts and Italian audio offset with a synthetic
rendition, run

```sh
go test -race ./internal/dublift -run '^TestGenerated(AudioMovyItalianJoins|TrackMovyItalianRequestBudget)$' -count=1 -v
```

On `3c939ad`, mpv 0.37.0 played a continuous excerpt of Movy 1080p for
`tt7366338:1:3` from 54:54.720 with **Italian · Vixsrc** at +15.407347 s.
The first measured join at 55:00.480 had a small spike. At 55:06.240,
55:12.000 and 55:19.680, the peak sample jumps in player output were 0.103,
0.123 and 0.070 on a full-scale range of ±1. A continuous decode of the same
Vixsrc source bytes measured 0.012, 0.011 and 0.006 in the same windows.
A full live replay of this passage with Movy video and the corrected audio
remains unverified.

The offline waveform test decodes the generated fragments together and compares
them with a single continuous encode. At each join, the peak sample jump may
exceed the reference by at most 0.01 and the RMS error may reach 0.02. The
test repeats the cuts with one join within an AAC frame after a source boundary.
`TestGeneratedAudioWaveformAcrossBoundaries` also checks an exact source cut
with independently requested fragments.

The traffic test counts from opening the mock Italian rendition
through the last prefetched fragment. Both scenarios request the same four
target fragments. Sequential playback also plays the preceding fragment and
lets prefetch finish first. The successful FFmpeg 6.1.1 baseline was

| Playback | Total requests | Manifest / init / key | TS reads (repeats) | Bytes served |
| --- | ---: | --- | ---: | ---: |
| Cold | 18 | 1 / 0 / 5 | 12 (4) | 1,522,432 |
| Sequential | 22 | 1 / 0 / 6 | 15 (5) | 1,903,936 |

Verbose output lists each origin URL and range. The test computes the byte
ceiling from the same read counts and the local FFmpeg build's fixture sizes.
These counts apply to the recorded offset. Increasing the fixture offset by
256 ms moved a cut close enough to a source boundary to fetch the preceding
TS segment for encoder context. On FFmpeg 6.1.1 this added one request and
128,608 bytes in each scenario.

## Dashboard sources, filters, and titles

For dashboard source-editing, filtering, or title-display changes, also run the
regressions with Node.js (no third-party packages are needed):

```sh
node --test scripts/dashboard-sources.test.cjs
node --test scripts/dashboard-filters.test.cjs
node --test scripts/dashboard-content.test.cjs
node --test scripts/dashboard-prefetch.test.cjs
```

These check valid addon additions, rapid reorder saves, draft URLs, failed
saves, reuse of addon details on blur and reorder, lookup retries, source editing
waiting for synchronization between settings and setup,
manifest validation during pending saves, and preserving other settings.
They use a small DOM fixture and do not check browser rendering. Filter checks
cover combined source/type selections, saved
preferences, source refreshes, result counts, and keeping playback visible.
Next-episode controls check toggle/input loading, disabled behavior, saving,
reloading, numeric validation attributes, preparation steps and audio-check
progress, concise waiting and outcome messages, matched/manual/original/unmatched
audio summaries, disclosure retention and clearing between episodes, and section
visibility limited to enabled prefetch during series playback.
API/event-stream regressions verify separate
automatic summaries, finite outcome retention, handoff-to-playback rollover
without new provider requests, cached-master adoption (including the IMDb
S1E2 → S1E3 transition), public-base path prefixes on adopted master playlists,
prepared alignment retention through cleanup and handoff, concurrent selection,
exact media/source identity,
master-only alias cleanup, unrelated-addon-lookup cancellation (including
unresolved metadata and consumption races), and read-only polling. Title checks cover resolver
presets, consistent headings, decorated title deduplication, and preserving technical
stream details.
Node.js is not needed to run the server.

## Standalone subtitle regressions

For focused subtitle changes, run:

```sh
go test -race ./internal/dublift -run '^Test(Standalone|GeneratedAudioWrappedHLSClock|SubtitleShift|MappedSubtitles|OriginalSubtitles|MovyListingUsesVixAudioAndSourceOrder|FallbackPreservesEveryFieldAndUpstreamOrder)' -count=1
```

Fixtures use local mock servers and synthetic media. Standalone files are
content-detected UTF-8 WebVTT/SRT with an optional UTF-8 BOM; no subtitle catalog,
FFmpeg subtitle conversion, or live provider is involved. Bounds are 200
attachment entries, 4 MiB input, 8 MiB normalized/segment output, 20,000 cues,
8 KiB per line, 64 KiB/1,024 lines per cue, and seven-day timestamps. Tests reject
unsupported encodings, HTML, malformed cues, and WebVTT STYLE/REGION blocks,
and verify that subtitle failures leave synthetic audio/video usable.

## Optional playback and provider checks

With VLC installed, run:

```sh
DUBLIFT_VLC_TESTS=1 go test ./internal/dublift -run '^Test(VirtualHLSEndToEnd|GeneratedAudioWrappedHLSClock)$' -count=1 -v
```

This uses synthetic MKV, MPEG-TS HLS, and fMP4 HLS sources. It requires VLC
to decode video and select Italian audio both before and after a seek, including
MPEG-TS timestamp rollover. The wrapped-clock fixture separately checks generated
fragment clocks after discontinuity resets; VLC cannot seek directly into that
fixture's reset section even when playing its original TS playlist.
If VLC's custom HTTP client fails local connections (observed with the Snap
build), add `DUBLIFT_VLC_USE_ACCESS=1` to test with `--adaptive-use-access`.

With upstream addons configured in a private config, run:

```sh
go run ./cmd/dublift-check -config .local/config.json -out .local/live-report.json
```

The checker fetches enabled addon/Movy stream lists and Vixsrc manifests for its built-in title
set (S1E1 for series). It reports availability and errors; it does not assert
success, decode playback, or download complete titles. Keep reports private.

## Manual checks and gaps

- Start `./bin/dublift` with a private test config. Check `/healthz`, guided
  setup, settings save/reload, source toggles/reordering/removal, VixSrc-only setup,
  Movy URL edits and preparation with VixSrc video disabled,
  and manifest installation.
- Check desktop and narrow mobile dashboard layouts, browser errors,
  stream ordering/filtering, preparation, and manual timing/reset controls.
- Play through Stremio/Nuvio and VLC: verify video and Italian audio at
  startup, after forward/backward seeks, and after timing changes. Refresh
  results during playback and select a different stream to check lifecycle.
- With a Movy result offering official subtitles, select audio and subtitles
  independently in Stremio/Nuvio. Check multiple languages and duplicate-language
  tracks, empty windows, boundary-spanning cues, and the final segment. Change
  audio timing and seek: VixSrc subtitles should shift with its audio while
  Movy subtitles keep the original video's timing.
- Test from another LAN device with dynamic LAN address or configured Public base URL. Check real
  codecs/HDR, long playback, and slow or failing providers on target players.

Automated tests do not cover browser rendering, physical Stremio/Nuvio
players, full-title playback, or third-party uptime. There is no CI workflow
in this repository. Android APK and device validation belongs to
[DubLiftApp](https://github.com/joojoooo/DubLiftApp).
