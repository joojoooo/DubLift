package dublift

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
)

func audioPart(t *testing.T, data []byte) *fmp4.Part {
	t.Helper()
	var parts fmp4.Parts
	if err := parts.Unmarshal(data); err != nil {
		t.Fatal(err)
	}
	if len(parts) != 1 || len(parts[0].Tracks) != 1 || len(parts[0].Tracks[0].Samples) == 0 {
		t.Fatal("expected one nonempty audio fragment")
	}
	return parts[0]
}

func assertContinuousAudioFragments(t *testing.T, segments ...[]byte) {
	t.Helper()
	var end uint64
	var sequence uint32
	for i, data := range segments {
		part := audioPart(t, data)
		track := part.Tracks[0]
		if i > 0 && (track.BaseTime != end || part.SequenceNumber != sequence+1) {
			t.Fatalf("audio fragment %d: clock %d, want %d; sequence %d after %d", i, track.BaseTime, end, part.SequenceNumber, sequence)
		}
		end, sequence = track.BaseTime, part.SequenceNumber
		for _, sample := range track.Samples {
			if sample.Duration != 1024 || sample.PTSOffset != 0 || len(sample.Payload) == 0 {
				t.Fatal("invalid AAC sample")
			}
			end += uint64(sample.Duration)
		}
	}
}

func TestAudioBoundaryIgnoresSubsampleRoundingNoise(t *testing.T) {
	// This shared boundary falls halfway between two AAC frames. Subtracting
	// and adding a segment start may move its float representation by one ULP.
	at := 281.5 * 1024 / 48000
	for _, boundary := range []float64{math.Nextafter(at, math.Inf(-1)), at, math.Nextafter(at, math.Inf(1))} {
		if got := audioBoundary(boundary); got != 282*1024 {
			t.Fatalf("boundary %.17g moved to sample %d", boundary, got)
		}
	}
}

func decodeAudioFragments(t *testing.T, channels int, fragments ...[]byte) []float64 {
	t.Helper()
	data, err := audioInit()
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range fragments {
		data = append(data, fragment...)
	}
	path := filepath.Join(t.TempDir(), "audio.mp4")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	pcm := command(t, "ffmpeg", "-v", "error", "-xerror", "-i", path, "-ac", strconv.Itoa(channels), "-f", "f32le", "pipe:1")
	samples := make([]float64, len(pcm)/4)
	for i := range samples {
		samples[i] = float64(math.Float32frombits(binary.LittleEndian.Uint32(pcm[4*i:])))
	}
	return samples
}

func TestGeneratedAudioWaveformAcrossBoundaries(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	// Smooth bass exposes encoder flush transients that silence and timestamp
	// checks miss. Encode the source continuously, as Vixsrc does.
	command(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i",
		"aevalsrc=0.5*sin(2*PI*137*t+0.7)|0.4*sin(2*PI*173*t+1.1):s=48000:d=16",
		"-c:a", "aac", "-b:a", "192k", "-hls_time", "2", "-hls_playlist_type", "vod", filepath.Join(dir, "source.m3u8"))
	origin := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer origin.Close()
	e := testEngine(t)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	a, err := e.OpenAsset(ctx, Origin{URL: origin.URL + "/source.m3u8"}, true)
	if err != nil {
		t.Fatal(err)
	}
	track := Track{Asset: a, Selector: "0:a:0"}
	for _, tc := range []struct {
		name          string
		offset, clock float64
	}{
		{"source_boundaries", 0, 0},
		{"positive_offset", .437, 1.4},
		{"negative_offset", -.317, 1.4},
		{"source_end_padding", -8, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Include a cut exactly on a source HLS boundary to exercise decoder
			// startup, plus video cuts that fall between AAC frame boundaries.
			bounds := []float64{0, 2.013, a.HLS.Segments[2].Start, 6.023, 8, 10.019, 12.001}
			fragments := make([][]byte, len(bounds)-1)
			for _, n := range []int{4, 1, 5, 0, 3, 2} {
				fragments[n], err = e.Audio(ctx, track, bounds[n], bounds[n+1]-bounds[n], tc.offset, tc.clock, uint32(n+1))
				if err != nil {
					t.Fatalf("segment %d: %v", n, err)
				}
			}
			assertContinuousAudioFragments(t, fragments...)
			continuous, err := e.Audio(ctx, track, 0, bounds[len(bounds)-1], tc.offset, tc.clock, 1)
			if err != nil {
				t.Fatal(err)
			}
			got, want := decodeAudioFragments(t, 2, fragments...), decodeAudioFragments(t, 2, continuous)
			if len(got) != len(want) {
				t.Fatalf("segmented samples %d, continuous %d", len(got), len(want))
			}
			base := audioBoundary(tc.clock)
			for _, at := range bounds[1 : len(bounds)-1] {
				boundary := int(audioBoundary(at+tc.clock) - base)
				var jump, referenceJump, squaredError float64
				const radius = 2 * audioFrameSamples
				for sample := boundary - radius; sample < boundary+radius; sample++ {
					for ch := 0; ch < 2; ch++ {
						i := sample*2 + ch
						jump = max(jump, math.Abs(got[i]-got[i-2]))
						referenceJump = max(referenceJump, math.Abs(want[i]-want[i-2]))
						diff := got[i] - want[i]
						squaredError += diff * diff
					}
				}
				rms := math.Sqrt(squaredError / (2 * radius * 2))
				if jump > referenceJump+.01 || rms > .01 {
					t.Errorf("boundary %.6f: jump %.6f (continuous %.6f), waveform RMS error %.6f", at, jump, referenceJump, rms)
				}
			}
		})
	}
	t.Run("continuous_audio_at_discontinuity_tag", func(t *testing.T) {
		checkContinuousAudioMarker(t, ctx, e, track)
	})
}

func TestGeneratedAudioMuxedHLSContinuousMarker(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	// Video cuts on two-second keyframes while AAC packet boundaries fall
	// on a different grid. EXTINF describes the video duration.
	command(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i",
		"color=size=160x90:rate=24:duration=6", "-f", "lavfi", "-i",
		"aevalsrc=0.5*sin(2*PI*137*t+0.7)|0.4*sin(2*PI*173*t+1.1):s=48000:d=6",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-bf", "0",
		"-c:a", "aac", "-b:a", "192k", "-hls_time", "2", "-hls_playlist_type", "vod", filepath.Join(dir, "source.m3u8"))
	origin := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer origin.Close()
	e := testEngine(t)
	a, err := e.OpenAsset(t.Context(), Origin{URL: origin.URL + "/source.m3u8"}, true)
	if err != nil {
		t.Fatal(err)
	}
	checkContinuousAudioMarker(t, t.Context(), e, Track{Asset: a, Selector: "0:a:0"})
}

func checkContinuousAudioMarker(t *testing.T, ctx context.Context, e *Engine, track Track) {
	t.Helper()
	raw := strings.Replace(track.Asset.HLS.Raw, "source0.ts\n", "source0.ts\n#EXT-X-DISCONTINUITY\n", 1)
	marked, err := ParseHLS([]byte(raw), track.Asset.HLS.Origin)
	if err != nil || !marked.Segments[1].Discontinuity {
		t.Fatal("fixture lacks its discontinuity", err)
	}
	markedTrack := Track{Asset: &Asset{HLS: marked, Origin: track.Asset.Origin}, Selector: track.Selector}
	marker := marked.Segments[1].Start
	// Align the marker with the published AAC grid, including for muxed cuts.
	exactClock := pcmSeconds(audioBoundary(marker)) - marker
	const duration = 1.5
	for _, tc := range []struct {
		name         string
		start, clock float64
	}{
		{"rounded_start", marker, .010},
		{"rounded_end", marker - duration, .012},
		{"start_on_marker", marker, exactClock},
		{"end_on_marker", marker - duration, exactClock},
		{"preroll_only", marker + .064, exactClock},
		{"lookahead_only", marker - duration - .064, exactClock},
		{"across_marker", marker - duration/2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plain, err := e.Audio(ctx, track, tc.start, duration, 0, tc.clock, 1)
			if err != nil {
				t.Fatal(err)
			}
			joined, err := e.Audio(ctx, markedTrack, tc.start, duration, 0, tc.clock, 1)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(joined, plain) {
				t.Fatal("discontinuity tag changed the encoded audio")
			}
		})
	}
}

func TestGeneratedAudioContextAtHLSDiscontinuity(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	var sections []string
	for n, frequency := range []int{137, 331} {
		path := filepath.Join(dir, fmt.Sprintf("section%d.m3u8", n))
		// Independently muxed sections reset their fMP4 timestamps and init.
		command(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i",
			fmt.Sprintf("sine=frequency=%d:sample_rate=48000:duration=6", frequency),
			"-c:a", "aac", "-hls_time", "6", "-hls_playlist_type", "vod",
			"-hls_segment_type", "fmp4", "-hls_fmp4_init_filename", fmt.Sprintf("section%d-init.mp4", n), path)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "#EXTINF:") || strings.HasPrefix(line, "#EXT-X-MAP:") || line != "" && !strings.HasPrefix(line, "#") {
				lines = append(lines, line)
			}
		}
		sections = append(sections, strings.Join(lines, "\n"))
	}
	playlist := "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:7\n#EXT-X-PLAYLIST-TYPE:VOD\n" +
		sections[0] + "\n#EXT-X-DISCONTINUITY\n" + sections[1] + "\n#EXT-X-ENDLIST\n"
	if err := os.WriteFile(filepath.Join(dir, "source.m3u8"), []byte(playlist), 0600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var requests []string
	files := http.FileServer(http.Dir(dir))
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.URL.Path)
		mu.Unlock()
		files.ServeHTTP(w, r)
	}))
	defer origin.Close()
	e := testEngine(t)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	a, err := e.OpenAsset(ctx, Origin{URL: origin.URL + "/source.m3u8"}, true)
	if err != nil {
		t.Fatal(err)
	}
	var reset float64
	for _, segment := range a.HLS.Segments {
		if segment.Discontinuity {
			reset = segment.Start
			break
		}
	}
	if reset == 0 {
		t.Fatal("fixture lost its timestamp reset")
	}
	init, err := audioInit()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                 string
		start, offset, clock float64
	}{
		{"after_reset", reset, 0, 0},
		{"both_sections", reset - 1, 0, 0},
		{"before_reset", reset - 2, 0, 0},
		{"partial_preroll", reset + .064, 0, 0},
		{"partial_lookahead", reset - 2 - .064, 0, 0},
		{"reset_outside_preroll", reset + .25, 0, 0},
		{"reset_outside_lookahead", reset - 2 - .25, 0, 0},
		{"positive_offset", reset + .437, .437, 1.4},
		{"negative_offset", reset - .317, -.317, 1.4},
		{"reset_clock", reset, 0, -reset},
		// The requested window crosses the reset by 1 ms, but its published
		// AAC frames all fall in one section.
		{"rounded_start_after_reset", 6, 6 - reset + .001, 1.4},
		{"rounded_end_before_reset", 4, 6 - reset - .001, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			requests = nil
			mu.Unlock()
			data, err := e.Audio(ctx, Track{Asset: a, Selector: "0:a:0"}, tc.start, 2, tc.offset, tc.clock, 1)
			if err != nil {
				t.Fatal(err)
			}
			track := audioPart(t, data).Tracks[0]
			base := audioBoundary(tc.start + tc.clock)
			end := audioBoundary(tc.start + 2 + tc.clock)
			frames := (end - base) / audioFrameSamples
			sourceStart := float64(base)/audioSampleRate - tc.clock - tc.offset
			sourceEnd := float64(end)/audioSampleRate - tc.clock - tc.offset
			first, end, marker := pcmSample(sourceStart), pcmSample(sourceEnd), pcmSample(reset)
			required := [2]bool{first < marker, end > marker}
			// Clock probes may inspect a neighboring section inside encoder context.
			allowed := [2]bool{first-audioContextSamples < marker, end+audioContextSamples > marker}
			var seen [2]bool
			mu.Lock()
			for _, path := range requests {
				for i := range seen {
					if strings.HasPrefix(path, fmt.Sprintf("/section%d", i)) {
						seen[i] = true
					}
				}
			}
			mu.Unlock()
			for i := range seen {
				if (required[i] && !seen[i]) || (seen[i] && !allowed[i]) {
					t.Fatalf("section reads %v, required %v and allowed %v for window %.6f..%.6f", seen, required, allowed, sourceStart, sourceEnd)
				}
			}
			if track.BaseTime != uint64(base) || len(track.Samples) != int(frames) {
				t.Fatal("context clipping changed the published audio clock or duration")
			}
			path := filepath.Join(t.TempDir(), "audio.mp4")
			if err := os.WriteFile(path, append(append([]byte(nil), init...), data...), 0600); err != nil {
				t.Fatal(err)
			}
			pcm := command(t, "ffmpeg", "-v", "error", "-xerror", "-i", path, "-ac", "1", "-f", "f32le", "pipe:1")
			if len(pcm) != int(frames)*audioFrameSamples*4 {
				t.Fatal("decoded audio has the wrong duration", len(pcm))
			}
			// Check every quarter of the retained window for the correct section's
			// tone, including both ends where clipped context must not add gaps.
			for quarter := 0; quarter < 4; quarter++ {
				first, last := quarter*(len(pcm)/4)/4, (quarter+1)*(len(pcm)/4)/4
				frequency := 137.0
				if sourceStart+float64(first+last)/(2*audioSampleRate) >= reset {
					frequency = 331
				}
				var power, sine, cosine float64
				for i := first; i < last; i++ {
					sample := float64(math.Float32frombits(binary.LittleEndian.Uint32(pcm[4*i:])))
					phase := 2 * math.Pi * frequency * float64(i) / audioSampleRate
					power += sample * sample
					sine += sample * math.Sin(phase)
					cosine += sample * math.Cos(phase)
				}
				rms := math.Sqrt(power / float64(last-first))
				purity := 2 * (sine*sine + cosine*cosine) / (float64(last-first) * power)
				if rms < .03 || purity < .8 {
					t.Errorf("quarter %d: missing %g Hz tone (RMS %.6f, purity %.6f)", quarter, frequency, rms, purity)
				}
			}
		})
	}
}

func TestGeneratedAudioRetainsSamplesAcrossReset(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "audio.m3u8")
	// Two identical lossless sections each contain exactly 256 tone periods
	// and 96 AAC frames. Only the input timestamps reset at the splice.
	command(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i",
		"aevalsrc=0.5*sin(2*PI*125*t+0.7):s=48000:d=2.048", "-c:a", "alac",
		"-hls_time", "3", "-hls_playlist_type", "vod", "-hls_segment_type", "fmp4", path)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	header, section, ok := strings.Cut(string(raw), "#EXT-X-MAP:")
	if !ok {
		t.Fatal("missing fMP4 initialization")
	}
	section = "#EXT-X-MAP:" + strings.Split(section, "#EXT-X-ENDLIST")[0]
	playlist := header + section + "#EXT-X-DISCONTINUITY\n" + section + "#EXT-X-ENDLIST\n"
	if err := os.WriteFile(path, []byte(playlist), 0600); err != nil {
		t.Fatal(err)
	}
	origin := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer origin.Close()
	e := testEngine(t)
	a, err := e.OpenAsset(t.Context(), Origin{URL: origin.URL + "/audio.m3u8"}, true)
	if err != nil {
		t.Fatal(err)
	}
	track := Track{Asset: a, Selector: "0:a:0"}
	reset := a.HLS.Segments[1].Start
	const duration = .512
	for _, tc := range []struct{ start, clock float64 }{{reset, .010}, {reset - duration, .012}, {reset, 13.0 / audioSampleRate}} {
		extract := func(start float64) []float64 {
			t.Helper()
			data, err := e.Audio(t.Context(), track, start, duration, 0, tc.clock, 1)
			if err != nil {
				t.Fatal(err)
			}
			return decodeAudioFragments(t, 1, data)
		}
		// Moving exactly 1.024 seconds earlier preserves the tone phase and
		// AAC grid but places the whole window in a single timestamp section.
		got, want := extract(tc.start), extract(tc.start-1.024)
		if len(got) != len(want) {
			t.Fatalf("decoded samples %d, want %d", len(got), len(want))
		}
		for i := range got {
			if math.Abs(got[i]-want[i]) > .01 {
				t.Fatalf("cut at %.6f, sample %d: got %.4f, continuous %.4f", tc.start, i, got[i], want[i])
			}
		}
	}
}

func TestPCMWriterKeepsFinalShortRead(t *testing.T) {
	const bytesPerSample = 2 * 4
	// The pipe can deliver a final 13 samples after six full AAC frames.
	// Both writes must land in the slice that the encoder will read.
	prefix := bytes.Repeat([]byte{0x11}, 6144*bytesPerSample)
	tail := bytes.Repeat([]byte{0x22}, 13*bytesPerSample)
	dst := make([]byte, len(prefix)+len(tail))
	out := pcmWriter(dst)
	for _, chunk := range [][]byte{prefix, tail} {
		if _, err := io.Copy(&out, struct{ io.Reader }{bytes.NewReader(chunk)}); err != nil {
			t.Fatal(err)
		}
	}
	if len(out) != 0 || !bytes.Equal(dst[:len(prefix)], prefix) || !bytes.Equal(dst[len(prefix):], tail) {
		t.Fatal("decoded PCM did not fill the encoder's input")
	}
	if n, err := out.Write(tail); n != 0 || !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("excess PCM write returned %d, %v", n, err)
	}
}

func TestGeneratedAudioOffsetGapSkipsOrigin(t *testing.T) {
	ffmpegAvailable(t)
	var mediaReads atomic.Int64
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			duration := "6"
			if r.URL.Path == "/precise.m3u8" {
				duration = "6.000000"
			}
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:%s,\naudio.ts\n#EXT-X-ENDLIST\n", duration)
			return
		}
		mediaReads.Add(1)
		http.NotFound(w, r)
	}))
	defer origin.Close()
	e := testEngine(t)
	init, err := audioInit()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, playlist string
		offset         float64
	}{
		{"before_source", "source.m3u8", 2.1},
		// A whole-second EXTINF of 6 may represent up to 6.5 seconds.
		{"after_source", "source.m3u8", -6.6},
		{"after_precise_source", "precise.m3u8", -6.1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := e.OpenAsset(t.Context(), Origin{URL: origin.URL + "/" + tc.playlist}, true)
			if err != nil {
				t.Fatal(err)
			}
			readsBefore := mediaReads.Load()
			data, err := e.Audio(t.Context(), Track{Asset: a, Selector: "0:a:0"}, 0, 2, tc.offset, 0, 1)
			if reads := mediaReads.Load() - readsBefore; reads != 0 || err != nil {
				t.Fatalf("silent window made %d origin reads: %v", reads, err)
			}
			path := filepath.Join(t.TempDir(), "audio.mp4")
			if err := os.WriteFile(path, append(init, data...), 0600); err != nil {
				t.Fatal(err)
			}
			pcm := command(t, "ffmpeg", "-v", "error", "-xerror", "-i", path, "-ac", "1", "-f", "s16le", "pipe:1")
			if len(pcm) != int(audioBoundary(2))*2 || len(bytes.Trim(pcm, "\x00")) != 0 {
				t.Fatal("expected silence for the entire published window")
			}
		})
	}
}

func TestGeneratedAudioClippedContextPreservesSampleTiming(t *testing.T) {
	ffmpegAvailable(t)
	for _, sampleRate := range []int{48000, 44100} {
		t.Run(strconv.Itoa(sampleRate), func(t *testing.T) {
			dir := t.TempDir()
			// Video fixes the section duration at six seconds, between AAC frame
			// boundaries. Repeating it resets the source timestamps at that cut.
			path := filepath.Join(dir, "section.m3u8")
			command(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i",
				fmt.Sprintf("sine=frequency=997:sample_rate=%d:duration=6", sampleRate),
				"-f", "lavfi", "-i", "color=size=160x90:rate=24:duration=6", "-t", "6",
				"-c:v", "libx264", "-preset", "ultrafast", "-g", "144", "-bf", "0",
				"-c:a", "aac", "-hls_time", "6", "-hls_playlist_type", "vod", "-hls_segment_type", "fmp4", path)
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var lines []string
			for _, line := range strings.Split(string(data), "\n") {
				if strings.HasPrefix(line, "#EXTINF:") || strings.HasPrefix(line, "#EXT-X-MAP:") || line != "" && !strings.HasPrefix(line, "#") {
					lines = append(lines, line)
				}
			}
			section := strings.Join(lines, "\n")
			playlist := "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:6\n#EXT-X-PLAYLIST-TYPE:VOD\n" +
				section + "\n#EXT-X-DISCONTINUITY\n" + section + "\n#EXT-X-ENDLIST\n"
			if err := os.WriteFile(filepath.Join(dir, "source.m3u8"), []byte(playlist), 0600); err != nil {
				t.Fatal(err)
			}
			origin := httptest.NewServer(http.FileServer(http.Dir(dir)))
			defer origin.Close()
			e := testEngine(t)
			ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
			defer cancel()
			a, err := e.OpenAsset(ctx, Origin{URL: origin.URL + "/source.m3u8"}, true)
			if err != nil {
				t.Fatal(err)
			}
			if len(a.HLS.Segments) != 2 || a.HLS.Segments[1].Start != 6 || !a.HLS.Segments[1].Discontinuity {
				t.Fatal("fixture lost its six-second timestamp reset")
			}
			track := Track{Asset: a, Selector: "0:a:0"}
			// This presentation clock requires 125 1/3 ms of clipped preroll.
			// Whole-millisecond padding moves the first window by 16 samples;
			// counting 48 kHz samples before resampling also shifts 44.1 kHz input.
			const reset, clock = 6.0, 1.4
			first, err := e.Audio(ctx, track, reset, 2, 0, clock, 1)
			if err != nil {
				t.Fatal(err)
			}
			second, err := e.Audio(ctx, track, reset+2, 2, 0, clock, 2)
			if err != nil {
				t.Fatal(err)
			}
			assertContinuousAudioFragments(t, first, second)
			continuous, err := e.Audio(ctx, track, reset, 4, 0, clock, 1)
			if err != nil {
				t.Fatal(err)
			}
			got, want := decodeAudioFragments(t, 1, first, second), decodeAudioFragments(t, 1, continuous)
			if len(got) != len(want) {
				t.Fatalf("segmented samples %d, continuous %d", len(got), len(want))
			}
			boundary := int(audioBoundary(reset+2+clock) - audioBoundary(reset+clock))
			// Check the join and the settled waveform afterwards: a constant
			// phase shift can survive even when encoder overlap softens the click.
			for _, window := range [][2]int{{boundary - 2*audioFrameSamples, boundary + 2*audioFrameSamples}, {boundary + audioSampleRate/10, boundary + audioSampleRate/5}} {
				var squaredError, jump, referenceJump float64
				for i := window[0]; i < window[1]; i++ {
					diff := got[i] - want[i]
					squaredError += diff * diff
					jump = max(jump, math.Abs(got[i]-got[i-1]))
					referenceJump = max(referenceJump, math.Abs(want[i]-want[i-1]))
				}
				rms := math.Sqrt(squaredError / float64(window[1]-window[0]))
				if rms > .01 || jump > referenceJump+.01 {
					t.Errorf("samples %d..%d: waveform RMS error %.6f, jump %.6f (continuous %.6f)", window[0], window[1], rms, jump, referenceJump)
				}
			}
		})
	}
}

func TestGeneratedAudioHLSContextFailures(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	command(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i",
		"sine=frequency=437:sample_rate=48000:duration=8", "-c:a", "aac", "-hls_time", "2",
		"-hls_playlist_type", "vod", filepath.Join(dir, "audio.m3u8"))
	var missing atomic.Value
	missing.Store("")
	var failedReads atomic.Int64
	files := http.FileServer(http.Dir(dir))
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == missing.Load().(string) {
			failedReads.Add(1)
			http.NotFound(w, r)
			return
		}
		files.ServeHTTP(w, r)
	}))
	defer origin.Close()
	e := testEngine(t)
	a, err := e.OpenAsset(t.Context(), Origin{URL: origin.URL + "/audio.m3u8"}, true)
	if err != nil {
		t.Fatal(err)
	}
	track := Track{Asset: a, Selector: "0:a:0"}
	continuous, err := e.Audio(t.Context(), track, 0, 6, 0, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	reference := decodeAudioFragments(t, 1, continuous)
	boundary := a.HLS.Segments[1].Start
	for _, tc := range []struct {
		name, missing   string
		start, duration float64
	}{
		{"timestamp_jump_in_preroll", "", boundary + .36, 2},
		{"missing_preroll", "/audio0.ts", boundary, 1.5},
		{"missing_lookahead", "/audio2.ts", a.HLS.Segments[2].Start - 1.5, 1.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			missing.Store(tc.missing)
			failedReads.Store(0)
			data, err := e.Audio(t.Context(), track, tc.start, tc.duration, 0, 0, 2)
			if err != nil {
				t.Fatal(err)
			}
			if tc.missing != "" && failedReads.Load() == 0 {
				t.Fatal("fixture did not exercise a failed context read")
			}
			base := audioBoundary(tc.start)
			part := audioPart(t, data).Tracks[0]
			samples := audioBoundary(tc.start+tc.duration) - base
			if part.BaseTime != uint64(base) || int64(len(part.Samples))*audioFrameSamples != samples {
				t.Fatal("context changed the published clock or duration")
			}
			// Allow independent AAC startup and flush to settle, then check
			// that the retained tone stays at the same sample as continuous audio.
			got := decodeAudioFragments(t, 1, data)
			var power float64
			for i := 2 * audioFrameSamples; i < len(got)-2*audioFrameSamples; i++ {
				diff := got[i] - reference[int(base)+i]
				power += diff * diff
			}
			if rms := math.Sqrt(power / float64(len(got)-4*audioFrameSamples)); rms > .01 {
				t.Fatalf("retained waveform RMS error %.5f", rms)
			}
		})
	}
	// Rounding this start down puts real samples in the previous segment.
	// The narrower retry must still reject a failure to read those samples.
	missing.Store("/audio0.ts")
	data, err := e.Audio(t.Context(), track, boundary, 1.5, 0, .01, 2)
	if err == nil || len(data) != 0 || !strings.Contains(err.Error(), "upstream audio download failed") {
		t.Fatal("accepted a missing retained segment", err)
	}
}

func TestGeneratedAudioRetriesTemporaryHLSFailure(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	command(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=660:sample_rate=48000", "-t", "10", "-c:a", "aac", "-hls_time", "2", "-hls_playlist_type", "vod", filepath.Join(dir, "audio.m3u8"))
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty_segment=%t", empty), func(t *testing.T) {
			var requests atomic.Int64
			var recovered atomic.Bool
			files := http.FileServer(http.Dir(dir))
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/audio2.ts" {
					recovered.Store(true)
				}
				if r.URL.Path == "/audio1.ts" {
					requests.Add(1)
				}
				if r.URL.Path == "/audio1.ts" && !recovered.Load() {
					if empty {
						data, err := os.ReadFile(filepath.Join(dir, "audio1.ts"))
						if err != nil {
							t.Error(err)
							return
						}
						// A successful HTTP read with only TS headers leaves a timestamp
						// gap. Retry incomplete AAC output even without a proxy error.
						http.ServeContent(w, r, "audio1.ts", time.Time{}, bytes.NewReader(data[:564]))
						return
					}
					http.Error(w, "temporary source failure", http.StatusServiceUnavailable)
					return
				}
				files.ServeHTTP(w, r)
			}))
			defer origin.Close()
			engine := testEngine(t)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			a, err := engine.OpenAsset(ctx, Origin{URL: origin.URL + "/audio.m3u8"}, true)
			if err != nil {
				t.Fatal(err)
			}
			data, err := engine.Audio(ctx, Track{Asset: a, Selector: "0:a:0"}, 0, 6.122667, 0, 1, 1)
			if err != nil {
				t.Fatal(err)
			}
			if requests.Load() < 2 {
				t.Fatal("audio was accepted without retrying the failed source segment")
			}
			if got := len(audioPart(t, data).Tracks[0].Samples); got != 287 {
				t.Fatalf("got %d audio frames, want 287", got)
			}
			healthy, err := engine.Audio(ctx, Track{Asset: a, Selector: "0:a:0"}, 0, 6.122667, 0, 1, 1)
			if err != nil || !bytes.Equal(data, healthy) {
				t.Fatal("recovered audio differs from an uninterrupted extraction", err)
			}
		})
	}
}

func TestGeneratedAudioRejectsFailedHLSEvenWhenPadded(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	command(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=660:sample_rate=48000", "-t", "10", "-c:a", "aac", "-hls_time", "2", "-hls_playlist_type", "vod", filepath.Join(dir, "audio.m3u8"))
	for _, truncated := range []bool{false, true} {
		t.Run(fmt.Sprintf("truncated=%t", truncated), func(t *testing.T) {
			var failed atomic.Bool
			failed.Store(true)
			var starts atomic.Int64
			files := http.FileServer(http.Dir(dir))
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/audio0.ts" {
					starts.Add(1)
				}
				if r.URL.Path == "/audio3.ts" && failed.Load() {
					if !truncated {
						http.Error(w, "source unavailable", http.StatusServiceUnavailable)
						return
					}
					data, err := os.ReadFile(filepath.Join(dir, "audio3.ts"))
					if err != nil {
						t.Error(err)
						return
					}
					start, end, err := requestRange(r.Header.Get("Range"), int64(len(data)))
					if err != nil {
						t.Error(err)
						return
					}
					w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
					w.Header().Set("Content-Length", fmt.Sprint(end-start+1))
					w.WriteHeader(http.StatusPartialContent)
					// Keep the TS headers but omit nearly all audio, while claiming
					// the complete range. EOF padding must not hide the short read.
					w.Write(data[start:min(start+564, end+1)])
					return
				}
				files.ServeHTTP(w, r)
			}))
			defer origin.Close()
			engine := testEngine(t)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			a, err := engine.OpenAsset(ctx, Origin{URL: origin.URL + "/audio.m3u8"}, true)
			if err != nil {
				t.Fatal(err)
			}
			get := func() ([]byte, error) {
				return engine.Cache.Get(ctx, "audio-window", func() ([]byte, error) {
					return engine.Audio(ctx, Track{Asset: a, Selector: "0:a:0"}, 0, 6.122667, 0, 1, 1)
				})
			}
			data, err := get()
			if err == nil || len(data) != 0 || !strings.Contains(err.Error(), "upstream audio download failed") {
				t.Fatal("failed source was accepted or lost its origin error", err)
			}
			if got := starts.Load(); got != 2 {
				t.Fatalf("opened %d extraction windows, want two bounded attempts", got)
			}
			if _, ok := engine.Cache.Lookup(ctx, "audio-window"); ok {
				t.Fatal("failed audio was cached")
			}
			failed.Store(false)
			if _, err := get(); err != nil {
				t.Fatal("failed request prevented later recovery", err)
			}
		})
	}
}

func TestGeneratedAudioRejectsEmptySegmentBeforeMarker(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	command(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i",
		"sine=frequency=660:sample_rate=48000:duration=8", "-c:a", "aac", "-hls_time", "2",
		"-hls_playlist_type", "vod", filepath.Join(dir, "audio.m3u8"))
	segment := filepath.Join(dir, "audio1.ts")
	full, err := os.ReadFile(segment)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(segment, full[:3*188], 0600); err != nil {
		t.Fatal(err)
	}
	origin := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer origin.Close()
	e := testEngine(t)
	a, err := e.OpenAsset(t.Context(), Origin{URL: origin.URL + "/audio.m3u8"}, true)
	if err != nil {
		t.Fatal(err)
	}
	a.HLS.Segments[2].Discontinuity = true
	track := Track{Asset: a, Selector: "0:a:0"}
	marker := a.HLS.Segments[2].Start
	for _, window := range []struct{ start, end float64 }{{0, marker}, {0, marker + 1}, {.5, marker - .5}} {
		key := fmt.Sprintf("audio-%v", window)
		data, err := e.Cache.Get(t.Context(), key, func() ([]byte, error) {
			return e.Audio(t.Context(), track, window.start, window.end-window.start, 0, 0, 1)
		})
		if err == nil || len(data) != 0 || !strings.Contains(err.Error(), "incomplete") {
			t.Errorf("headers-only segment in window %v: got %d bytes, error %v", window, len(data), err)
		}
		if _, ok := e.Cache.Lookup(t.Context(), key); ok {
			t.Errorf("cached incomplete audio for window %v", window)
		}
	}
}

func TestGeneratedAudioRejectsPartialFinalFrame(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	const samples = 48 * audioFrameSamples
	command(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=2",
		"-af", fmt.Sprintf("atrim=end_sample=%d", samples-1), "-c:a", "alac", "-hls_segment_type", "fmp4",
		"-hls_playlist_type", "vod", filepath.Join(dir, "audio.m3u8"))
	origin := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer origin.Close()
	e := testEngine(t)
	a, err := e.OpenAsset(t.Context(), Origin{URL: origin.URL + "/audio.m3u8"}, true)
	if err != nil {
		t.Fatal(err)
	}
	// The requested window, including context, requires exactly 48 frames.
	// AAC can flush the last 1023 samples as a full packet.
	a.HLS.Duration = pcmSeconds(samples)
	a.HLS.Segments[0].Duration = a.HLS.Duration
	track := Track{Asset: a, Selector: "0:a:0"}
	data, err := e.Audio(t.Context(), track, pcmSeconds(audioContextSamples), pcmSeconds(samples-2*audioContextSamples), 0, 0, 1)
	if err == nil || len(data) != 0 {
		t.Fatal("accepted a full encoder window missing its final decoded sample")
	}
}

func TestGeneratedAudioRateLimitStopsRetryAfterMixedFailures(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	command(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=660:sample_rate=48000", "-t", "10", "-c:a", "aac", "-hls_time", "2", "-hls_playlist_type", "vod", filepath.Join(dir, "audio.m3u8"))
	for _, tc := range []struct {
		name, transient, rateLimited string
	}{
		{name: "rate_limit_only", rateLimited: "/audio3.ts"},
		{name: "after_transient_failure", transient: "/audio1.ts", rateLimited: "/audio3.ts"},
		{name: "before_transient_failure", transient: "/audio3.ts", rateLimited: "/audio1.ts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var starts, transientReads, rateLimitedReads atomic.Int64
			files := http.FileServer(http.Dir(dir))
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/audio0.ts":
					starts.Add(1)
				case tc.transient:
					transientReads.Add(1)
					http.Error(w, "temporary source failure", http.StatusServiceUnavailable)
					return
				case tc.rateLimited:
					rateLimitedReads.Add(1)
					// A delay beyond the origin retry budget must also stop the
					// outer extraction retry, regardless of other segment failures.
					w.Header().Set("Retry-After", "60")
					http.Error(w, "provider quota exhausted", http.StatusTooManyRequests)
					return
				}
				files.ServeHTTP(w, r)
			}))
			defer origin.Close()
			engine := testEngine(t)
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			a, err := engine.OpenAsset(ctx, Origin{URL: origin.URL + "/audio.m3u8"}, true)
			if err != nil {
				t.Fatal(err)
			}
			data, err := engine.Audio(ctx, Track{Asset: a, Selector: "0:a:0"}, 0, 6.122667, 0, 1, 1)
			if !errors.Is(err, errOriginRateLimited) || len(data) != 0 {
				t.Fatal("audio lost the rate limit or published failed source audio", err)
			}
			if got := starts.Load(); got != 1 {
				t.Fatalf("opened %d extraction windows after a rate limit, want one", got)
			}
			if rateLimitedReads.Load() == 0 || tc.transient != "" && transientReads.Load() == 0 {
				t.Fatal("extraction did not encounter the configured source failures")
			}
		})
	}
}

func TestGeneratedAudioCancellationStopsRetry(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	command(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "sine=frequency=660:sample_rate=48000", "-t", "10", "-c:a", "aac", "-hls_time", "2", "-hls_playlist_type", "vod", filepath.Join(dir, "audio.m3u8"))
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var starts atomic.Int64
	files := http.FileServer(http.Dir(dir))
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/audio0.ts" {
			starts.Add(1)
		}
		if r.URL.Path == "/audio1.ts" {
			cancel()
			http.Error(w, "canceled playback", http.StatusServiceUnavailable)
			return
		}
		files.ServeHTTP(w, r)
	}))
	defer origin.Close()
	engine := testEngine(t)
	a, err := engine.OpenAsset(ctx, Origin{URL: origin.URL + "/audio.m3u8"}, true)
	if err != nil {
		t.Fatal(err)
	}
	data, err := engine.Audio(ctx, Track{Asset: a, Selector: "0:a:0"}, 0, 6.122667, 0, 1, 1)
	if !errors.Is(err, context.Canceled) || len(data) != 0 || starts.Load() != 1 {
		t.Fatal("canceled audio was retried or published", err, starts.Load())
	}
	engine.mu.Lock()
	defer engine.mu.Unlock()
	if len(engine.jobs) != 0 {
		t.Fatal("canceled extraction kept its media job")
	}
}

func TestGeneratedAudioFMP4RequestsAreIndependent(t *testing.T) {
	ffmpegAvailable(t)
	s := lifecycleServer(t)
	v := s.newSession(Content{Type: "movie", ID: "tmdb:603"}, Stream{URL: "https://example.test/source.mp4"})
	v.video = &Asset{ID: "source"}
	v.clockBase = 1.4
	v.boundaries = []float64{0, .057, .913, 2.001, 3.373, 6.113}
	// A source gap exercises real AAC encoding without origin dependencies.
	v.tracks = []Track{{ID: "audio", Original: true, Asset: v.video}}
	v.prepare.Do(func() { close(v.ready) })
	base := "/media/" + v.ID + "/track/audio/"
	get := func(method, name, byteRange string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, base+name, nil)
		r.Header.Set("Range", byteRange)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	// Init must work before any media request, with no encoder or source reads.
	cfg := s.Config.Get()
	savedFFmpeg := cfg.FFmpeg
	cfg.FFmpeg = filepath.Join(t.TempDir(), "must-not-run")
	if err := s.Config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	init := get("GET", "init.mp4", "")
	if init.Code != 200 || init.Header().Get("Content-Type") != "audio/mp4" {
		t.Fatal(init.Code, init.Header(), init.Body.String())
	}
	var movie fmp4.Init
	if err := movie.Unmarshal(bytes.NewReader(init.Body.Bytes())); err != nil {
		t.Fatal(err)
	}
	if len(movie.Tracks) != 1 || movie.Tracks[0].ID != 1 || movie.Tracks[0].TimeScale != 48000 {
		t.Fatalf("invalid audio init: %+v", movie.Tracks)
	}
	aac, ok := movie.Tracks[0].Codec.(*codecs.MPEG4Audio)
	if !ok || aac.Config.SampleRate != 48000 || aac.Config.ChannelConfig != 2 || aac.Config.Type != 2 {
		t.Fatalf("unexpected audio codec: %+v", movie.Tracks[0].Codec)
	}
	if v.Position != 0 || v.Playing || s.Engine.Cache.Used() != 0 {
		t.Fatal("initialization selected playback or generated media")
	}
	cfg.FFmpeg = savedFFmpeg
	if err := s.Config.Save(cfg); err != nil {
		t.Fatal(err)
	}
	// Cold parallel requests include retries, backward seeks and forward seeks.
	order := []int{3, 1, 3, 0, 4, 2, 1, 4, 0}
	responses := make([]*httptest.ResponseRecorder, len(order))
	var wg sync.WaitGroup
	for i, n := range order {
		wg.Go(func() { responses[i] = get("GET", fmt.Sprintf("%d.m4s", n), "") })
	}
	wg.Wait()
	segments := make([][]byte, len(v.boundaries)-1)
	for i, response := range responses {
		if response.Code != 200 || response.Header().Get("Content-Type") != "audio/mp4" {
			t.Fatal(response.Code, response.Header(), response.Body.String())
		}
		n := order[i]
		if segments[n] != nil && !bytes.Equal(segments[n], response.Body.Bytes()) {
			t.Fatalf("parallel retry changed segment %d", n)
		}
		segments[n] = response.Body.Bytes()
	}
	assertContinuousAudioFragments(t, segments...)
	for n, segment := range segments {
		part := audioPart(t, segment)
		want := v.boundaries[n] + v.clockBase
		actual := float64(part.Tracks[0].BaseTime) / 48000
		if part.SequenceNumber != uint32(n+1) || actual < want-.011 || actual > want+.011 {
			t.Fatalf("segment %d clock/sequence: %.6f/%d, expected %.6f/%d", n, actual, part.SequenceNumber, want, n+1)
		}
		name := fmt.Sprintf("%d.m4s", n)
		if retry := get("GET", name, ""); retry.Code != 200 || !bytes.Equal(segment, retry.Body.Bytes()) {
			t.Fatalf("sequential retry changed segment %d", n)
		}
		if head := get("HEAD", name, ""); head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Content-Length") != strconv.Itoa(len(segment)) {
			t.Fatalf("HEAD differs for segment %d: %d %v", n, head.Code, head.Header())
		}
		if partial := get("GET", name, "bytes=8-31"); partial.Code != 206 || !bytes.Equal(partial.Body.Bytes(), segment[8:32]) {
			t.Fatalf("range differs for segment %d: %d", n, partial.Code)
		}
	}
	if got := get("GET", "0.ts", ""); got.Code != 404 {
		t.Fatal("removed MPEG-TS audio endpoint still accepts requests", got.Code)
	}
	for _, req := range []struct{ method, byteRange string }{{"GET", ""}, {"HEAD", ""}, {"GET", "bytes=8-31"}} {
		response := get(req.method, "init.mp4", req.byteRange)
		if req.method == "HEAD" {
			if response.Code != 200 || response.Body.Len() != 0 {
				t.Fatal("invalid init HEAD response")
			}
		} else if req.byteRange != "" {
			if response.Code != 206 || !bytes.Equal(response.Body.Bytes(), init.Body.Bytes()[8:32]) {
				t.Fatal("invalid init range response")
			}
		} else if !bytes.Equal(response.Body.Bytes(), init.Body.Bytes()) {
			t.Fatal("init changed after media requests")
		}
	}
	s.Engine.Cache.Clear()
	if rebuilt := get("GET", "4.m4s", ""); rebuilt.Code != 200 || !bytes.Equal(rebuilt.Body.Bytes(), segments[4]) {
		t.Fatal("audio changed after cache eviction", rebuilt.Code)
	}
	// Check the entire contiguous result with an independent demuxer/decoder.
	media := append([]byte(nil), init.Body.Bytes()...)
	for _, segment := range segments {
		media = append(media, segment...)
	}
	path := filepath.Join(t.TempDir(), "audio.mp4")
	if err := os.WriteFile(path, media, 0600); err != nil {
		t.Fatal(err)
	}
	command(t, "ffmpeg", "-v", "error", "-xerror", "-i", path, "-f", "null", "-")
}

func TestGeneratedTrackPlaylistsUseAudioInitAndPreserveDiscontinuities(t *testing.T) {
	s := &Server{}
	v := &Session{boundaries: []float64{0, 6, 12}, video: &Asset{HLS: &HLS{Segments: []HLSSegment{
		{Sequence: 17}, {Sequence: 18, Discontinuity: true},
	}}}}
	for _, subtitle := range []bool{false, true} {
		track := &Track{ID: "rendition", Subtitle: subtitle}
		playlist := s.generatedPlaylist(v, track)
		if !strings.Contains(playlist, "#EXT-X-MEDIA-SEQUENCE:17\n") || strings.Count(playlist, "#EXT-X-DISCONTINUITY\n") != 1 {
			t.Fatal("source timeline lost", playlist)
		}
		if subtitle {
			if strings.Contains(playlist, "#EXT-X-MAP:") || !strings.Contains(playlist, "rendition/0.vtt\n") {
				t.Fatal("subtitle format changed", playlist)
			}
		} else if strings.Count(playlist, "#EXT-X-MAP:") != 1 || !strings.Contains(playlist, "#EXT-X-MAP:URI=\"rendition/init.mp4\"\n") || !strings.Contains(playlist, "rendition/0.m4s\n") || strings.Contains(playlist, ".ts\n") {
			t.Fatal("missing fMP4 audio map/segments", playlist)
		}
	}
}

func TestGeneratedAudioPadsShortFileTrack(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	command(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i",
		"color=size=160x90:rate=24:duration=4", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=2",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-movflags", "+faststart", filepath.Join(dir, "source.mp4"))
	origin := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer origin.Close()
	e := testEngine(t)
	a, err := e.OpenAsset(t.Context(), Origin{URL: origin.URL + "/source.mp4"}, false)
	if err != nil {
		t.Fatal(err)
	}
	data, err := e.Audio(t.Context(), Track{Asset: a, Selector: "0:a:0"}, 1, 2, 0, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	pcm := decodeAudioFragments(t, 1, data)
	var tone, tail float64
	for _, sample := range pcm[:audioSampleRate/2] {
		tone = max(tone, math.Abs(sample))
	}
	for _, sample := range pcm[len(pcm)-audioSampleRate/2:] {
		tail = max(tail, math.Abs(sample))
	}
	if tone < .05 || tail > .001 {
		t.Fatalf("short file track lost its tone or EOF padding: peak %.5f before EOF, %.5f after", tone, tail)
	}
}

func TestGeneratedAudioShortFinalGOP(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	command(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=60", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "2.016667", "-c:v", "libx264", "-preset", "ultrafast", "-g", "120", "-keyint_min", "120", "-sc_threshold", "0", "-c:a", "aac", "-movflags", "+faststart", filepath.Join(dir, "source.mp4"))
	origin := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer origin.Close()
	s := lifecycleServer(t)
	v := s.newSession(Content{Type: "movie", ID: "tmdb:603"}, Stream{URL: origin.URL + "/source.mp4"})
	v.listedVix = []Track{} // Keep preparation entirely local.
	local := httptest.NewServer(s)
	defer local.Close()
	getBytes(t, local.URL+"/media/"+v.ID+"/master.m3u8")
	if len(v.boundaries) != 3 || v.boundaries[1] != 2 || math.Abs(v.boundaries[2]-2.017) > .001 {
		t.Fatal("fixture lost its short final GOP", v.boundaries)
	}
	base := local.URL + "/media/" + v.ID + "/track/" + v.tracks[0].ID
	playlist := getBytes(t, base+".m3u8")
	if !bytes.Contains(playlist, []byte("/1.m4s\n")) {
		t.Fatal("final segment missing from playlist", string(playlist))
	}
	first, last := getBytes(t, base+"/0.m4s"), getBytes(t, base+"/1.m4s")
	assertContinuousAudioFragments(t, first, last)
	if got := len(audioPart(t, last).Tracks[0].Samples); got != 1 {
		t.Fatalf("short final GOP has %d AAC frames, want one", got)
	}
	if retry := getBytes(t, base+"/1.m4s"); !bytes.Equal(last, retry) {
		t.Fatal("short final segment changed on retry")
	}
	media := getBytes(t, base+"/init.mp4")
	media = append(media, first...)
	media = append(media, last...)
	path := filepath.Join(dir, "audio.mp4")
	if err := os.WriteFile(path, media, 0600); err != nil {
		t.Fatal(err)
	}
	command(t, "ffmpeg", "-v", "error", "-xerror", "-i", path, "-f", "null", "-")
}

func TestGeneratedAudioWrappedHLSClock(t *testing.T) {
	ffmpegAvailable(t)
	for _, test := range []struct {
		offset int
		mapped bool
	}{{-1, false}, {0, false}, {-1, true}, {0, true}} {
		t.Run(fmt.Sprintf("offset=%d/map=%t", test.offset, test.mapped), func(t *testing.T) {
			dir := t.TempDir()
			for i, timestamp := range []string{strconv.Itoa(test.offset), strconv.Itoa(test.offset + 6)} {
				command(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "6", "-c:v", "libx264", "-preset", "ultrafast", "-g", "144", "-bf", "0", "-c:a", "aac", "-metadata:s:a:0", "language=eng", "-avoid_negative_ts", "disabled", "-output_ts_offset", timestamp, "-mpegts_copyts", "1", "-muxdelay", "0", "-muxpreload", "0", "-f", "mpegts", filepath.Join(dir, fmt.Sprintf("segment-%d.ts", i)))
			}
			// Each section crosses the MPEG-TS rollover. The second also exercises
			// sectionClock after an explicit reset to the same negative probe clock.
			playlist := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXTINF:6,\nsegment-0.ts\n#EXTINF:6,\nsegment-1.ts\n#EXT-X-DISCONTINUITY\n#EXTINF:6,\nsegment-0.ts\n#EXTINF:6,\nsegment-1.ts\n#EXT-X-ENDLIST\n"
			if test.mapped {
				// TS initialization maps carry PAT/PMT packets, not MP4 boxes.
				first, err := os.ReadFile(filepath.Join(dir, "segment-0.ts"))
				if err != nil {
					t.Fatal(err)
				}
				var init []byte
				for i := 0; i+188 <= len(first) && len(init) < 376; i += 188 {
					pid := uint16(first[i+1]&0x1f)<<8 | uint16(first[i+2])
					if pid == 0 || pid == 4096 {
						init = append(init, first[i:i+188]...)
					}
				}
				if len(init) != 376 {
					t.Fatal("fixture has no PAT/PMT initialization")
				}
				if err := os.WriteFile(filepath.Join(dir, "init.bin"), init, 0600); err != nil {
					t.Fatal(err)
				}
				playlist = strings.Replace(playlist, "#EXT-X-VERSION:3\n", "#EXT-X-VERSION:7\n#EXT-X-MAP:URI=\"init.bin\"\n", 1)
			}
			if err := os.WriteFile(filepath.Join(dir, "source.m3u8"), []byte(playlist), 0600); err != nil {
				t.Fatal(err)
			}
			origin := httptest.NewServer(http.FileServer(http.Dir(dir)))
			defer origin.Close()
			s := lifecycleServer(t)
			asset, err := s.Engine.OpenAsset(t.Context(), Origin{URL: origin.URL + "/source.m3u8"}, false)
			if err != nil {
				t.Fatal(err)
			}
			probe, err := s.Engine.Probe(t.Context(), asset)
			if err != nil {
				t.Fatal(err)
			}
			clock, err := strconv.ParseFloat(probe.Format.StartTime, 64)
			if err != nil || clock >= 0 {
				t.Fatal("fixture lost its negative presentation clock", probe.Format.StartTime, err)
			}
			subPlaylist := "#EXTM3U\n#EXT-X-TARGETDURATION:24\n#EXTINF:24,\nsub.vtt\n#EXT-X-ENDLIST\n"
			if err := os.WriteFile(filepath.Join(dir, "sub.m3u8"), []byte(subPlaylist), 0600); err != nil {
				t.Fatal(err)
			}
			subtitle := fmt.Sprintf("WEBVTT\nX-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:%d\n\n00:00:01.000 --> 00:00:02.000\nOriginal cue.\n", int64(math.Round(clock*90000))&((1<<33)-1))
			if err := os.WriteFile(filepath.Join(dir, "sub.vtt"), []byte(subtitle), 0600); err != nil {
				t.Fatal(err)
			}
			subs, err := s.loadSubtitle(t.Context(), Origin{URL: origin.URL + "/sub.m3u8"})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "official"), []byte("\ufeffWEBVTT\nX-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:888888\n\n00:05.000 --> 00:19.000\nMovy VOD cue.\n"), 0600); err != nil {
				t.Fatal(err)
			}
			v := s.newSession(Content{Type: "movie", ID: "tmdb:603"}, Stream{URL: origin.URL + "/source.m3u8", Subtitles: []Subtitle{{URL: origin.URL + "/official", Lang: "en"}}})
			v.listedVix = []Track{
				{ID: "italian", Name: "Italian · Vixsrc", Lang: "it", Asset: asset, Selector: "0:a:0"},
				{ID: "original-subs", Name: "English", Lang: "en", Asset: subs, Original: true, Subtitle: true},
			}
			local := httptest.NewServer(s)
			defer local.Close()
			master := local.URL + "/media/" + v.ID + "/master.m3u8"
			getBytes(t, master)
			const period = float64(uint64(1)<<33) / 90000
			if math.Abs(v.clockBase-clock) > .001 {
				t.Fatalf("signed source clock changed from %.6f to %.6f", clock, v.clockBase)
			}
			originalSubs := getBytes(t, local.URL+"/media/"+v.ID+"/track/original-subs/0.vtt")
			if !bytes.Contains(originalSubs, []byte("00:00:01.000 --> 00:00:02.000\nOriginal cue.")) {
				t.Fatal("wrapped audio clock changed original subtitle timing", string(originalSubs))
			}
			var official Track
			for _, track := range v.tracks {
				if track.Standalone != nil {
					official = track
				}
			}
			for _, n := range []int{2, 0, 3, 1, 0} {
				base, err := s.Engine.sectionClock(v.ctx, v.video, v.clockBase, n, mediaReadBudget())
				if err != nil {
					t.Fatal(err)
				}
				data := getBytes(t, fmt.Sprintf("%s/media/%s/track/%s/%d.vtt", local.URL, v.ID, official.ID, n))
				const want = "00:00:05.000 --> 00:00:19.000\nMovy VOD cue."
				stamp := fmt.Sprintf("MPEGTS:%d", int64(math.Round(base*90000))&((1<<33)-1))
				if !bytes.Contains(data, []byte(want)) || !bytes.Contains(data, []byte(stamp)) {
					t.Fatalf("standalone cue lost VOD timing in section %d: %s", n, data)
				}
			}
			base := local.URL + "/media/" + v.ID + "/track/italian"
			segments := make([][]byte, 4)
			// Request the reset section first and retry across the rollover. Neither
			// the clock epoch nor extraction positions may depend on request order.
			for _, n := range []int{3, 0, 2, 1} {
				segments[n] = getBytes(t, fmt.Sprintf("%s/%d.m4s", base, n))
			}
			for n, segment := range segments {
				track := audioPart(t, segment).Tracks[0]
				want := clock + period + float64(n%2)*6
				if got := float64(track.BaseTime) / audioSampleRate; math.Abs(got-want) > .011 {
					t.Fatalf("segment %d clock %.6f, want %.6f", n, got, want)
				}
				if retry := getBytes(t, fmt.Sprintf("%s/%d.m4s", base, n)); !bytes.Equal(segment, retry) {
					t.Fatalf("segment %d changed on retry", n)
				}
			}
			assertContinuousAudioFragments(t, segments[:2]...)
			assertContinuousAudioFragments(t, segments[2:]...)
			init := getBytes(t, base+"/init.mp4")
			path := filepath.Join(dir, "audio.mp4")
			if err := os.WriteFile(path, append(append(init, segments[0]...), segments[1]...), 0600); err != nil {
				t.Fatal(err)
			}
			pcm := command(t, "ffmpeg", "-v", "error", "-xerror", "-i", path, "-ac", "1", "-ar", "8000", "-f", "s16le", "pipe:1")
			if len(pcm) < 2*11*8000 {
				t.Fatal("wrapped-clock audio was truncated", len(pcm))
			}
			var power float64
			for i := 0; i+1 < len(pcm); i += 2 {
				sample := float64(int16(binary.LittleEndian.Uint16(pcm[i:])))
				power += sample * sample
			}
			if power/float64(len(pcm)/2) < 100000 {
				t.Fatal("clock normalization shifted extraction into source padding")
			}
			if os.Getenv("DUBLIFT_VLC_TESTS") == "1" {
				// VLC also fails seeking directly into the reset section of the
				// unmodified TS fixture. Check a seek across rollover within a section;
				// the fragment checks above cover the explicit discontinuity separately.
				checkVLCPlaybackAndSeek(t, master, 8)
			}
		})
	}
}
