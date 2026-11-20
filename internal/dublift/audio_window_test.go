package dublift

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func openAudioFixture(t *testing.T, dir string) (*Engine, Track) {
	t.Helper()
	origin := httptest.NewServer(http.FileServer(http.Dir(dir)))
	t.Cleanup(origin.Close)
	e := testEngine(t)
	a, err := e.OpenAsset(t.Context(), Origin{URL: origin.URL + "/source.m3u8"}, true)
	if err != nil {
		t.Fatal(err)
	}
	return e, Track{Asset: a, Selector: "0:a:0"}
}

func TestGeneratedAudioResampledTSWindow(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	command(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=44100:duration=12",
		"-c:a", "aac", "-hls_time", "1", "-hls_playlist_type", "vod", filepath.Join(dir, "source.m3u8"))
	e, track := openAudioFixture(t, dir)
	const start, duration, offset, clock = 1.00975, 1.31, .0171, 1.4
	data, err := e.Audio(t.Context(), track, start, duration, offset, clock, 1)
	if err != nil {
		t.Fatal(err)
	}
	part := audioPart(t, data).Tracks[0]
	base := audioBoundary(start + clock)
	if part.BaseTime != uint64(base) || int64(len(part.Samples))*audioFrameSamples != audioBoundary(start+duration+clock)-base {
		t.Fatal("resampled window lost its sample clock")
	}
}

func TestGeneratedAudioRejectsEmptyFirstSegment(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	command(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=6",
		"-c:a", "aac", "-hls_time", "2", "-hls_playlist_type", "vod", filepath.Join(dir, "source.m3u8"))
	path := filepath.Join(dir, "source0.ts")
	if err := os.Truncate(path, 3*188); err != nil {
		t.Fatal(err)
	}
	e, track := openAudioFixture(t, dir)
	for _, duration := range []float64{.9, 2.25} {
		data, err := e.Audio(t.Context(), track, 0, duration, 0, 0, 1)
		if err == nil || len(data) != 0 {
			t.Errorf("%.2f-second window accepted audio from a later TS segment", duration)
		}
	}
}

// The corrupt response is a complete HTTP range. A later healthy response
// may be used by a retry, but cannot validate what the first decoder saw.
func TestGeneratedAudioRetriesEmptyLeadingRange(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	command(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i",
		"aevalsrc=0.5*sin(2*PI*(137*t+15*t*t)):s=48000:d=6", "-c:a", "aac", "-hls_time", "2",
		"-hls_playlist_type", "vod", filepath.Join(dir, "source.m3u8"))
	segment, err := os.ReadFile(filepath.Join(dir, "source0.ts"))
	if err != nil {
		t.Fatal(err)
	}
	var failed atomic.Bool
	files := http.FileServer(http.Dir(dir))
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/source0.ts" && failed.CompareAndSwap(false, true) {
			w.Header().Set("Content-Range", "bytes 0-563/564")
			w.WriteHeader(http.StatusPartialContent)
			w.(http.Flusher).Flush() // Chunked transport, no Content-Length.
			w.Write(segment[:564])
			return
		}
		files.ServeHTTP(w, r)
	}))
	defer origin.Close()
	e := testEngine(t)
	a, err := e.OpenAsset(t.Context(), Origin{URL: origin.URL + "/source.m3u8"}, true)
	if err != nil {
		t.Fatal(err)
	}
	track := Track{Asset: a, Selector: "0:a:0"}
	get := func() []byte {
		data, err := e.Audio(t.Context(), track, 0, .9, 0, 0, 1)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	if got, healthy := get(), get(); !bytes.Equal(got, healthy) {
		t.Fatal("later packets replaced the empty leading range")
	}
}

func TestGeneratedAudioMuxedTrackEOF(t *testing.T) {
	ffmpegAvailable(t)
	for _, tc := range []struct{ format, audioDuration string }{
		{"mpegts", "10"}, {"fmp4", "10"}, {"mpegts", "9.95"},
	} {
		t.Run(tc.format+"/"+tc.audioDuration, func(t *testing.T) {
			dir := t.TempDir()
			command(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=size=160x90:rate=24:duration=10",
				"-f", "lavfi", "-i", "sine=sample_rate=44100:duration="+tc.audioDuration, "-c:v", "libx264", "-preset", "ultrafast", "-g", "48",
				"-bf", "0", "-c:a", "aac", "-hls_time", "2", "-hls_playlist_type", "vod", "-hls_segment_type", tc.format, filepath.Join(dir, "source.m3u8"))
			e, track := openAudioFixture(t, dir)
			data, err := e.Audio(t.Context(), track, 8, 2.25, 0, 0, 1)
			if err != nil {
				t.Fatal(err)
			}
			pcm := decodeAudioFragments(t, 1, data)
			if int64(len(pcm)) != audioBoundary(10.25)-audioBoundary(8) {
				t.Fatalf("final fragment has %d samples", len(pcm))
			}
			var tone, tail float64
			for _, v := range pcm[audioSampleRate : audioSampleRate*3/2] {
				tone = max(tone, math.Abs(v))
			}
			for _, v := range pcm[len(pcm)-audioSampleRate/10:] {
				tail = max(tail, math.Abs(v))
			}
			if tone < .05 || tail > .001 {
				t.Errorf("final fragment tone %.4f, EOF padding %.4f", tone, tail)
			}
			if tc.format == "mpegts" {
				// A clean HTTP response can still contain a truncated mux.
				// Its last audio packet alone cannot establish a genuine EOF.
				path := filepath.Join(dir, "source4.ts")
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Truncate(path, info.Size()/(2*188)*188); err != nil {
					t.Fatal(err)
				}
				if data, err := e.Audio(t.Context(), track, 8, 2.25, 0, 0, 1); err == nil || len(data) != 0 {
					t.Fatal("padded a truncated muxed segment")
				}
			}
		})
	}
}

func TestGeneratedAudioLongFragment(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	const seconds = 200
	command(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i",
		fmt.Sprintf("aevalsrc=0.5*sin(2*PI*137*t+0.7)|0.4*sin(2*PI*173*t+1.1):s=48000:d=%d", seconds),
		"-c:a", "aac", "-b:a", "192k", "-hls_time", "200", "-hls_playlist_type", "vod", filepath.Join(dir, "source.m3u8"))
	e, track := openAudioFixture(t, dir)
	data, err := e.Audio(t.Context(), track, 0, seconds, 0, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) <= 4<<20 || int64(len(audioPart(t, data).Tracks[0].Samples))*audioFrameSamples != audioBoundary(seconds) {
		t.Fatalf("incomplete long fragment (%d bytes)", len(data))
	}
}

func muxedAudioFixture(t *testing.T, format string, audioSeconds int, flags ...string) string {
	t.Helper()
	dir := t.TempDir()
	args := []string{"-v", "error", "-f", "lavfi", "-i", "color=size=160x90:rate=24:duration=10",
		"-f", "lavfi", "-i", fmt.Sprintf("aevalsrc=0.5*sin(2*PI*137*t+0.7):s=48000:d=%d", audioSeconds),
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-bf", "0", "-c:a", "aac", "-hls_time", "2", "-hls_playlist_type", "vod", "-hls_segment_type", format}
	args = append(args, flags...)
	command(t, "ffmpeg", append(args, filepath.Join(dir, "source.m3u8"))...)
	return dir
}

// Begin with the fourth muxed cut, then reset to the original first segment.
func spliceMuxedFixture(h *HLS) {
	seg := h.Segments[3]
	seg.Start, seg.Sequence = 0, 0
	following := append([]HLSSegment(nil), h.Segments...)
	following[0].Discontinuity = true
	for i := range following {
		following[i].Start += seg.Duration
		following[i].Sequence = i + 1
	}
	h.Segments = append([]HLSSegment{seg}, following...)
	h.Duration += seg.Duration
}

func TestGeneratedAudioMuxedCutClock(t *testing.T) {
	ffmpegAvailable(t)
	for _, tc := range []struct {
		name, format string
		flags        []string
	}{
		{"mpegts", "mpegts", nil}, {"fmp4", "fmp4", nil}, {"single_file", "fmp4", []string{"-hls_flags", "single_file"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := muxedAudioFixture(t, tc.format, 10, tc.flags...)
			e, track := openAudioFixture(t, dir)
			get := func(start, duration float64, sequence uint32) []byte {
				t.Helper()
				data, err := e.Audio(t.Context(), track, start, duration, 0, 0, sequence)
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			// Preroll at 2.05 s opens segment zero. The next window starts
			// in segment one, whose first AAC packet is off the video cut.
			const start = 2.05
			first, second := get(start, 1, 1), get(start+1, 1, 2)
			assertContinuousAudioFragments(t, first, second)
			got := decodeAudioFragments(t, 1, first, second)
			want := decodeAudioFragments(t, 1, get(start, 2, 1))
			if len(got) != len(want) {
				t.Fatal("muxed cut changed the decoded duration")
			}
			cut := int(audioBoundary(start+1) - audioBoundary(start))
			for _, begin := range []int{cut - 2*audioFrameSamples, cut + audioSampleRate/10} {
				var squared float64
				for i := begin; i < begin+4*audioFrameSamples; i++ {
					d := got[i] - want[i]
					squared += d * d
				}
				if rms := math.Sqrt(squared / (4 * audioFrameSamples)); rms > .015 {
					t.Errorf("window at sample %d differs from continuous decode, RMS %.4f", begin, rms)
				}
			}
			// Splice an interior two-second video cut (93 AAC frames) before a
			// timestamp reset. Both independent sections must contribute audio.
			spliceMuxedFixture(track.Asset.HLS)
			pcm := decodeAudioFragments(t, 1, get(1.5, 1.5, 1))
			for _, at := range []int{audioSampleRate / 4, 3 * audioSampleRate / 4} {
				var peak float64
				for _, v := range pcm[at : at+audioFrameSamples] {
					peak = max(peak, math.Abs(v))
				}
				if peak < .2 {
					t.Errorf("missing tone around reset at sample %d", at)
				}
			}
		})
	}
}

// Compare presentation times on the player-facing generated track with the
// same tone in the original mux. B-frame reordering puts audio before video.
func TestGeneratedAudioMuxedPresentationClock(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "source.m3u8")
	command(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=size=160x90:rate=25:duration=6",
		"-f", "lavfi", "-i", `aevalsrc=if(between(t\,3\,3.25)\,0.5*sin(2*PI*997*t)\,0):s=48000:d=6`,
		"-c:v", "libx264", "-g", "50", "-bf", "2", "-c:a", "aac", "-hls_time", "2", "-hls_playlist_type", "vod", path)
	// Repeat the mux after a reset. The session's initial clock comes
	// from segment one, while the reset clock comes from segment zero.
	rawPlaylist, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	header, segments, ok := strings.Cut(string(rawPlaylist), "#EXTINF:")
	if !ok || strings.Count(segments, "#EXTINF:") != 2 {
		t.Fatal("expected three muxed segments")
	}
	segments = "#EXTINF:" + strings.Split(segments, "#EXT-X-ENDLIST")[0]
	repeated := header + segments + "#EXT-X-DISCONTINUITY\n" + segments + "#EXT-X-ENDLIST\n"
	if err := os.WriteFile(path, []byte(repeated), 0600); err != nil {
		t.Fatal(err)
	}
	origin := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer origin.Close()
	s := lifecycleServer(t)
	v := s.newSession(Content{Type: "movie", ID: "test"}, Stream{URL: origin.URL + "/source.m3u8"})
	v.listedVix = []Track{}
	local := httptest.NewServer(s)
	defer local.Close()
	base := local.URL + "/media/" + v.ID
	getBytes(t, base+"/master.m3u8")
	firstTone := func(samples []float64) float64 {
		t.Helper()
		for i, sample := range samples {
			if math.Abs(sample) > .1 {
				return pcmSeconds(int64(i))
			}
		}
		t.Fatal("missing tone")
		return 0
	}
	raw := command(t, "ffmpeg", "-v", "error", "-i", path, "-map", "0:a:0", "-f", "f32le", "pipe:1")
	source := make([]float64, len(raw)/4)
	for i := range source {
		source[i] = float64(math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:])))
	}
	start, _ := packetTimes(t, filepath.Join(dir, "source0.ts"), "a:0")
	want := start + firstTone(source)
	for _, n := range []int{4, 1} {
		data := getBytes(t, fmt.Sprintf("%s/track/source-1/%d.m4s", base, n))
		pts := pcmSeconds(int64(audioPart(t, data).Tracks[0].BaseTime))
		got := pts + firstTone(decodeAudioFragments(t, 1, data))
		if math.Abs(got-want) > .001 {
			t.Fatalf("fragment %d tone plays at %.6f s, source PTS %.6f s", n, got, want)
		}
	}
}

func TestGeneratedAudioMuxedRetryNeedsNextSegment(t *testing.T) {
	ffmpegAvailable(t)
	for _, tc := range []struct{ format, ext string }{{"mpegts", "ts"}, {"fmp4", "m4s"}} {
		t.Run(tc.format, func(t *testing.T) {
			dir := muxedAudioFixture(t, tc.format, 10, "-bf", "2")
			e, track := openAudioFixture(t, dir)
			// End on the AAC grid immediately before the four-second video
			// cut. The next segment already owns part of the retained audio.
			end := pcmSeconds(187 * audioFrameSamples)
			get := func(end float64) ([]byte, error) {
				return e.Audio(t.Context(), track, 2.05, end-2.05, 0, 0, 1)
			}
			healthy, err := get(end)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "source2."+tc.ext)
			if err := os.Rename(path, path+".offline"); err != nil {
				t.Fatal(err)
			}
			if data, err := get(end); err == nil || len(data) != 0 {
				t.Error("accepted silence in place of the next segment's audio")
			}
			if _, err := get(end - .2); err != nil {
				t.Errorf("failed to omit an unavailable lookahead segment: %v", err)
			}
			if err := os.Rename(path+".offline", path); err != nil {
				t.Fatal(err)
			}
			// Force a narrow retry again, this time with a readable tail and
			// a missing preroll. It must fetch and decode the early packets.
			preroll := filepath.Join(dir, "source0."+tc.ext)
			if err := os.Rename(preroll, preroll+".offline"); err != nil {
				t.Fatal(err)
			}
			data, err := get(end)
			if err != nil {
				t.Fatal(err)
			}
			got, want := decodeAudioFragments(t, 2, data), decodeAudioFragments(t, 2, healthy)
			if len(got) != len(want) {
				t.Fatal("retry changed the fragment duration")
			}
			tail := len(got) / 2
			_, _, rms := stereoWindowError(got, want, tail-3*audioFrameSamples, tail-audioFrameSamples)
			if rms > .015 {
				t.Fatalf("retried tail differs from continuous audio, RMS error %.4f", rms)
			}
		})
	}
}

func TestGeneratedAudioRoundedEXTINFJoin(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "source.m3u8")
	command(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i",
		"aevalsrc=0.5*sin(2*PI*997*t):s=48000:d=6", "-c:a", "aac", "-hls_time", "2", "-hls_playlist_type", "vod", path)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	rounded := strings.Replace(string(raw), "#EXTINF:2.005333,", "#EXTINF:2.005,", 1)
	if rounded == string(raw) {
		t.Fatal("missing 94-frame AAC segment")
	}
	if err := os.WriteFile(path, []byte(rounded), 0600); err != nil {
		t.Fatal(err)
	}
	e, track := openAudioFixture(t, dir)
	get := func(start, end float64, seq uint32) []byte {
		t.Helper()
		data, err := e.Audio(t.Context(), track, start, end-start, 0, 0, seq)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	// Seek into segment one first, then request the preceding fragment.
	second := get(3, 4, 2)
	got := decodeAudioFragments(t, 2, get(1, 3, 1), second)
	want := decodeAudioFragments(t, 2, get(1, 4, 1))
	cut := int(audioBoundary(3) - audioBoundary(1))
	jump, continuousJump, rms := stereoWindowError(got, want, cut-1024, cut+1024)
	if jump > continuousJump+.01 || rms > .01 {
		t.Fatalf("rounded join: peak jump %.4f (continuous %.4f), RMS error %.4f", jump, continuousJump, rms)
	}
}

// Compare the settled part of an independently encoded fragment with a
// continuous mono float32 decode of the original playlist.
func assertAudioWindowMatches(t *testing.T, data, raw []byte, start, duration float64) {
	t.Helper()
	base, end := audioBoundary(start), audioBoundary(start+duration)
	assertAudioSamplesMatch(t, data, raw, base, end, base)
}

func assertAudioSamplesMatch(t *testing.T, data, raw []byte, base, end, sourceAt int64) {
	t.Helper()
	got := decodeAudioFragments(t, 1, data)
	if int64(len(got)) != end-base || int64(audioPart(t, data).Tracks[0].BaseTime) != base {
		t.Fatal("seek changed the fragment time or duration")
	}
	var squared float64
	for i := audioFrameSamples; i < len(got)-audioFrameSamples; i++ {
		offset := (int(sourceAt) + i) * 4
		var want float32
		if offset >= 0 && offset < len(raw) {
			want = math.Float32frombits(binary.LittleEndian.Uint32(raw[offset:]))
		}
		diff := got[i] - float64(want)
		squared += diff * diff
	}
	if rms := math.Sqrt(squared / float64(len(got)-2*audioFrameSamples)); rms > .02 {
		t.Fatalf("seek at %.2f differs from continuous audio, RMS error %.5f", pcmSeconds(sourceAt), rms)
	}
}

func TestGeneratedAudioSeekAcrossRoundedSegments(t *testing.T) {
	ffmpegAvailable(t)
	// Rounding every 1.4 s down or every 1.6 s up puts a 15 s seek several
	// segments away from the AAC packets that own the requested samples.
	for _, segmentTime := range []string{"1.4", "1.6"} {
		t.Run(segmentTime, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "source.m3u8")
			command(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i",
				"aevalsrc=0.4*sin(2*PI*(137*t+9*t*t)):s=48000:d=34.8", "-c:a", "aac",
				"-hls_time", segmentTime, "-hls_flags", "round_durations", "-hls_playlist_type", "vod", path)
			e, track := openAudioFixture(t, dir)
			// Independent continuous decode, including AAC priming.
			raw := command(t, "ffmpeg", "-v", "error", "-i", path, "-ac", "1", "-f", "f32le", "pipe:1")
			check := func(start, duration float64) {
				t.Helper()
				data, err := e.Audio(t.Context(), track, start, duration, 0, 0, 1)
				if err != nil {
					t.Fatalf("seek at %.2f: %v", start, err)
				}
				assertAudioWindowMatches(t, data, raw, start, duration)
			}
			check(15, 2)
			// The marker changes neither the packets nor their clock. Both
			// independent and spanning reads must match the original audio.
			track.Asset.HLS.Segments[12].Discontinuity = true
			marker := track.Asset.HLS.Segments[12].Start
			check(marker+1, 2)
			check(marker-1, 4)
			track.Asset.HLS.Segments[12].Discontinuity = false

			if segmentTime == "1.4" {
				// The playlist totals 25 s, but the tone continues to 34.8 s.
				check(24, 2)
				check(26, 2)
				check(34, 2)
				check(36, 1)
				// The nominal seek estimate can itself be unavailable.
				if err := os.Rename(filepath.Join(dir, "source14.ts"), filepath.Join(dir, "offline.ts")); err != nil {
					t.Fatal(err)
				}
				check(15, 2)
				if err := os.Rename(filepath.Join(dir, "offline.ts"), filepath.Join(dir, "source14.ts")); err != nil {
					t.Fatal(err)
				}
				// Segment 9 is a probe on the way to segment 10, which owns
				// every sample at 15 s. A request spanning both still needs 9.
				if err := os.Remove(filepath.Join(dir, "source9.ts")); err != nil {
					t.Fatal(err)
				}
				check(15, .3)
				if data, err := e.Audio(t.Context(), track, 13.9, .4, 0, 0, 1); err == nil || len(data) != 0 {
					t.Fatal("skipped a missing segment inside the requested interval")
				}
				// Both conservative probe candidates precede segment 23.
				for _, n := range []int{21, 22} {
					if err := os.Remove(filepath.Join(dir, fmt.Sprintf("source%d.ts", n))); err != nil {
						t.Fatal(err)
					}
				}
				check(32.4, .3)
			} else {
				// Segment 7 owns the entire request. Segment 8 is optional.
				if err := os.Rename(filepath.Join(dir, "source8.ts"), filepath.Join(dir, "offline.ts")); err != nil {
					t.Fatal(err)
				}
				check(12.4, .3)
				if data, err := e.Audio(t.Context(), track, 12.7, .4, 0, 0, 1); err == nil || len(data) != 0 {
					t.Fatal("published audio from a missing required segment")
				}
			}
		})
	}
}

func TestGeneratedAudioRoundedMuxedPacketSeek(t *testing.T) {
	ffmpegAvailable(t)
	for _, format := range []string{"mpegts", "fmp4"} {
		for _, cut := range []string{"1.4", "1.6", "1.375"} {
			t.Run(format+"/"+cut, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "source.m3u8")
				command(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=size=96x64:rate=24000/1001:duration=33",
					"-f", "lavfi", "-i", "aevalsrc=0.4*sin(2*PI*(137*t+9*t*t)):s=48000:d=33",
					"-c:v", "libx264", "-g", "1", "-bf", "0", "-preset", "ultrafast", "-c:a", "aac",
					"-hls_time", cut, "-hls_segment_type", format, "-hls_playlist_type", "vod", path)
				e, track := openAudioFixture(t, dir)
				audioStart, _ := packetTimes(t, path, "a:0")
				videoStart, _ := packetTimes(t, path, "v:0")
				raw := command(t, "ffmpeg", "-v", "error", "-i", path, "-map", "0:a:0", "-ac", "1", "-f", "f32le", "pipe:1")

				// Repeat the mux on a reset, then mark a continuous cut on the second pass.
				h := track.Asset.HLS
				scale := 1.
				if cut == "1.375" {
					scale = 1000 // Millisecond EXTINFs can drift by less than one video frame.
				}
				h.Duration = 0
				for i := range h.Segments {
					seg := &h.Segments[i]
					seg.Start = h.Duration
					seg.Duration = math.Round(seg.Duration*scale) / scale
					seg.durationRounding = .5 / scale
					h.Duration += seg.Duration
				}
				reset := h.Duration
				repeat := append([]HLSSegment(nil), h.Segments...)
				for i := range repeat {
					repeat[i].Start += reset
					repeat[i].Sequence += len(repeat)
				}
				repeat[0].Discontinuity, repeat[9].Discontinuity = true, true
				h.Segments = append(h.Segments, repeat...)
				h.Duration += reset

				for _, mode := range []string{"source", "external"} {
					t.Run(mode, func(t *testing.T) {
						track := track
						starts := []float64{15, reset + .5, repeat[9].Start - .25, repeat[9].Start + 5}
						if mode == "source" {
							track.hlsClockBase = &audioStart
						} else if cut == "1.4" {
							starts = append(starts, reset+30) // beyond the advertised VOD end
						}
						for _, start := range starts {
							n := min(h.segmentAtSample(pcmSample(start)), len(h.Segments)-1)
							outputClock, inputClock := 0., videoStart
							if start >= reset {
								inputClock -= reset
							}
							if mode == "source" {
								var err error
								outputClock, err = e.sectionClock(t.Context(), track.Asset, audioStart, n, mediaReadBudget())
								if err != nil {
									t.Fatal(err)
								}
								inputClock = outputClock
							}
							const duration = .6
							data, err := e.Audio(t.Context(), track, start, duration, 0, outputClock, uint32(n+1))
							if err != nil {
								t.Fatalf("seek at %.2f: %v", start, err)
							}
							base := audioBoundary(start + outputClock)
							sourceAt := pcmSample(pcmSeconds(base) - outputClock + inputClock - audioStart)
							assertAudioSamplesMatch(t, data, raw, base, audioBoundary(start+duration+outputClock), sourceAt)
						}
					})
				}
			})
		}
	}
}

func TestAlignmentUsesPlaybackClockOnRoundedSegments(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	wav, path := filepath.Join(dir, "tone.wav"), filepath.Join(dir, "source.m3u8")
	writeWAV(t, wav, signalPCM(71))
	command(t, "ffmpeg", "-v", "error", "-i", wav, "-ar", "48000", "-c:a", "aac",
		"-hls_time", "1.4", "-hls_flags", "round_durations", "-hls_playlist_type", "vod", path)
	e, track := openAudioFixture(t, dir)
	extract := func(ctx context.Context, at, length float64) ([]int16, error) {
		return e.PCM(ctx, track, at, length)
	}
	anchor, err := FindAnchor(t.Context(), extract, extract, 20, 0, 10, track.Asset.Duration(), 8)
	if err != nil || math.Abs(anchor.Offset) > .01 || anchor.Confidence < .68 {
		t.Fatalf("identical audio on rounded segments: offset %.4f, confidence %.3f, error %v", anchor.Offset, anchor.Confidence, err)
	}
	t.Logf("identical audio offset %.6f s, confidence %.3f", anchor.Offset, anchor.Confidence)
	data, err := e.Audio(t.Context(), track, 20, 2, anchor.Offset, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	reference := command(t, "ffmpeg", "-v", "error", "-i", path, "-t", "23", "-ac", "1", "-f", "f32le", "pipe:1")
	assertAudioWindowMatches(t, data, reference, 20, 2)

	// Check both alignment entry points at a nonzero start against a
	// continuous decode, independent of the playlist's advertised cuts.
	raw := command(t, "ffmpeg", "-v", "error", "-i", path, "-ac", "1", "-ar", fmt.Sprint(pcmRate), "-f", "s16le", "pipe:1")
	for _, pcm := range []func(context.Context, Track, float64, float64) ([]int16, error){e.PCM, e.PCMFromZero} {
		clip, err := pcm(t.Context(), track, 20, 2)
		if err != nil || len(clip) != 2*pcmRate {
			t.Fatalf("English reference has %d samples, error %v", len(clip), err)
		}
		var squared float64
		for i := pcmRate / 4; i < len(clip)-pcmRate/4; i++ {
			want := int16(binary.LittleEndian.Uint16(raw[(20*pcmRate+i)*2:]))
			diff := (float64(clip[i]) - float64(want)) / 32768
			squared += diff * diff
		}
		if rms := math.Sqrt(squared / float64(len(clip)-2*(pcmRate/4))); rms > .015 {
			t.Fatalf("English reference differs from continuous audio, RMS error %.5f", rms)
		}
	}
}

func TestGeneratedAudioRoundedMuxedTail(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	command(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=size=160x90:rate=25:duration=7.76",
		"-f", "lavfi", "-i", "sine=sample_rate=48000:duration=7", "-c:v", "libx264", "-preset", "ultrafast",
		"-g", "50", "-bf", "0", "-c:a", "aac", "-hls_time", "2", "-hls_flags", "round_durations",
		"-hls_playlist_type", "vod", filepath.Join(dir, "source.m3u8"))
	e, track := openAudioFixture(t, dir)
	get := func() ([]byte, error) { return e.Audio(t.Context(), track, 6, 2, 0, 0, 4) }
	data, err := get()
	if err != nil {
		t.Fatal(err)
	}
	pcm := decodeAudioFragments(t, 1, data)
	if int64(len(pcm)) != audioBoundary(8)-audioBoundary(6) {
		t.Fatal("rounded final fragment lost its playback duration")
	}
	var tone, tail float64
	for i, sample := range pcm {
		switch {
		case i < audioSampleRate/2:
			tone = max(tone, math.Abs(sample))
		case i > audioSampleRate*3/2:
			tail = max(tail, math.Abs(sample))
		}
	}
	if tone < .05 || tail > .001 {
		t.Fatalf("rounded muxed tail has tone %.4f and padding %.4f", tone, tail)
	}
	// The same short final segment cannot cover a precise two-second EXTINF.
	track.Asset.HLS.Segments[3].durationRounding = .0000005
	if data, err := get(); err == nil || len(data) > 0 {
		t.Fatal("accepted a video shortfall beyond the advertised precision")
	}
}

func TestRoundedMuxedInteriorCoverage(t *testing.T) {
	// All three cuts advertise two seconds. Removing four frames can
	// leave a span shorter than, equal to, or longer than that EXTINF.
	for _, end := range []float64{1.76, 2.16, 2.4} {
		h := &HLS{Segments: []HLSSegment{{Duration: 2, durationRounding: .5}, {Start: 2}}}
		source := audioWindowSource{
			track: Track{Asset: &Asset{HLS: h}},
			probes: map[int]segmentPackets{1: {full: true,
				video: packetTimespan{present: true, start: end},
			}},
		}
		p := segmentPackets{full: true, video: packetTimespan{present: true, end: end, lastDuration: .04}}
		if err := source.verifyVideo(0, p); err != nil {
			t.Fatalf("complete %.2fs segment: %v", end, err)
		}
		p.video.end -= .16
		if err := source.verifyVideo(0, p); err == nil {
			t.Fatalf("accepted a %.2fs segment missing its last four frames", end)
		}
	}
}

func TestGeneratedAudioRoundedMuxedMissingPrefix(t *testing.T) {
	ffmpegAvailable(t)
	for _, cut := range []float64{2, 2.4} {
		t.Run(fmt.Sprint(cut), func(t *testing.T) {
			dir := t.TempDir()
			command(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=size=160x90:rate=25:duration=8",
				"-f", "lavfi", "-i", fmt.Sprintf("sine=sample_rate=48000:duration=%.2f", cut+.22), "-c:v", "libx264", "-g", "1", "-bf", "0",
				"-preset", "ultrafast", "-c:a", "aac", "-hls_time", fmt.Sprint(cut), "-hls_flags", "round_durations",
				"-hls_playlist_type", "vod", filepath.Join(dir, "source.m3u8"))
			e, track := openAudioFixture(t, dir)
			get := func() ([]byte, error) { return e.Audio(t.Context(), track, cut+.16, .07, 0, 0, 2) }
			data, err := get()
			if err != nil {
				t.Fatal(err)
			}
			var peak float64
			for _, sample := range decodeAudioFragments(t, 1, data) {
				peak = max(peak, math.Abs(sample))
			}
			if peak < .05 {
				t.Fatal("fixture lacks audio at the start of the interior segment")
			}
			// The omitted prefix contains the last audio packets. The remaining
			// video still rounds to two seconds and meets the following segment.
			path, partial := filepath.Join(dir, "source1.ts"), filepath.Join(dir, "partial.ts")
			command(t, "ffmpeg", "-v", "error", "-ss", "0.32", "-copyts", "-i", path, "-map", "0:v:0",
				"-c", "copy", "-mpegts_copyts", "1", partial)
			if err := os.Rename(partial, path); err != nil {
				t.Fatal(err)
			}
			if data, err := get(); err == nil || len(data) != 0 {
				t.Fatal("replaced a missing muxed prefix with silence")
			}
		})
	}
}

func TestGeneratedAudioDiscontinuityProbeStaysInFirstSegment(t *testing.T) {
	ffmpegAvailable(t)
	dir := muxedAudioFixture(t, "mpegts", 10, "-muxdelay", "0")
	var readAhead atomic.Int32
	files := http.FileServer(http.Dir(dir))
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/source2.ts" {
			readAhead.Add(1)
			http.NotFound(w, r)
			return
		}
		files.ServeHTTP(w, r)
	}))
	defer origin.Close()
	e := testEngine(t)
	a, err := e.OpenAsset(t.Context(), Origin{URL: origin.URL + "/source.m3u8"}, true)
	if err != nil {
		t.Fatal(err)
	}
	a.HLS.Segments[1].Discontinuity = true
	initial := 0.0
	track := Track{Asset: a, Selector: "0:1", hlsClockBase: &initial}
	data, err := e.Audio(t.Context(), track, 2.3, .5, 0, initial, 2)
	if err != nil || readAhead.Load() != 0 {
		t.Fatalf("requested the following segment %d times, error %v", readAhead.Load(), err)
	}
	audioPart(t, data)
}

func TestGeneratedAudioDiscontinuityProbeRateLimit(t *testing.T) {
	ffmpegAvailable(t)
	dir := muxedAudioFixture(t, "mpegts", 10, "-muxdelay", "0")
	files := http.FileServer(http.Dir(dir))
	var requests atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/source1.ts" {
			requests.Add(1)
			w.Header().Set("Retry-After", "60")
			http.Error(w, "provider quota exhausted", http.StatusTooManyRequests)
			return
		}
		files.ServeHTTP(w, r)
	}))
	defer origin.Close()
	e := testEngine(t)
	a, err := e.OpenAsset(t.Context(), Origin{URL: origin.URL + "/source.m3u8"}, true)
	if err != nil {
		t.Fatal(err)
	}
	// FFprobe must report the failure of the first segment in the section.
	a.HLS.Segments[1].Discontinuity = true
	initial := 0.0
	track := Track{Asset: a, Selector: "0:1", hlsClockBase: &initial}
	data, err := e.Audio(t.Context(), track, 0, 2, 0, initial, 1)
	if !errors.Is(err, errOriginRateLimited) || len(data) != 0 || requests.Load() != 1 {
		t.Fatalf("discontinuity probe made %d quota-limited requests, returned %d bytes, error %v", requests.Load(), len(data), err)
	}
}

func TestGeneratedAudioVideoOnlyTail(t *testing.T) {
	ffmpegAvailable(t)
	for _, format := range []string{"mpegts", "fmp4"} {
		t.Run(format, func(t *testing.T) {
			dir := muxedAudioFixture(t, format, 7)
			e, track := openAudioFixture(t, dir)
			for _, window := range [][2]float64{{5, 5}, {6, 2}, {8.5, 1}} {
				start, duration := window[0], window[1]
				data, err := e.Audio(t.Context(), track, start, duration, 0, 0, 1)
				if err != nil {
					t.Fatalf("window %v: %v", window, err)
				}
				pcm := decodeAudioFragments(t, 1, data)
				base := audioBoundary(start)
				if int64(len(pcm)) != audioBoundary(start+duration)-base {
					t.Fatal("wrong padded duration")
				}
				var tone, tail float64
				for i, v := range pcm {
					at := pcmSeconds(base + int64(i))
					if at < 6.9 {
						tone = max(tone, math.Abs(v))
					}
					if at > 7.1 {
						tail = max(tail, math.Abs(v))
					}
				}
				if start < 7 && tone < .2 || tail > .001 {
					t.Errorf("window %v: tone %.4f, tail %.4f", window, tone, tail)
				}
			}
			if format == "mpegts" {
				path := filepath.Join(dir, "source4.ts")
				info, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if err = os.Truncate(path, info.Size()/(2*188)*188); err != nil {
					t.Fatal(err)
				}
				if data, err := e.Audio(t.Context(), track, 5, 5, 0, 0, 1); err == nil || len(data) != 0 {
					t.Fatal("accepted truncated video-only tail")
				}
			}
			// The shortened audio track ends midway through the left cut.
			// Keep its measured tail silent up to the reset and resume on the right.
			spliceMuxedFixture(track.Asset.HLS)
			data, err := e.Audio(t.Context(), track, 0, 3, 0, 0, 1)
			if err != nil {
				t.Fatal(err)
			}
			pcm := decodeAudioFragments(t, 1, data)
			for _, test := range []struct {
				at     float64
				silent bool
			}{{.5, false}, {1.5, true}, {2.5, false}} {
				begin := pcmSample(test.at)
				var peak float64
				for _, v := range pcm[begin : begin+audioFrameSamples] {
					peak = max(peak, math.Abs(v))
				}
				if test.silent && peak > .001 || !test.silent && peak < .2 {
					t.Errorf("reset window at %.1f s, peak %.4f", test.at, peak)
				}
			}
		})
	}
}

func TestGeneratedAudioRoundedEXTINF(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "source.m3u8")
	source := filepath.Join(dir, "tone.aac")
	command(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=2", "-c:a", "aac", source)
	command(t, "ffmpeg", "-v", "error", "-i", source, "-frames:a", "92", "-c:a", "copy", "-hls_time", "2", "-hls_playlist_type", "vod", path)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		duration string
		valid    bool
	}{{"2", true}, {"1.963", true}, {"1.963000", false}, {"1.965", false}, {"3", false}} {
		playlist := strings.Replace(string(raw), "#EXTINF:1.962667,", "#EXTINF:"+test.duration+",", 1)
		if playlist == string(raw) {
			t.Fatal("fixture did not yield 92 AAC frames")
		}
		if err := os.WriteFile(path, []byte(playlist), 0600); err != nil {
			t.Fatal(err)
		}
		e, track := openAudioFixture(t, dir)
		data, err := e.Audio(t.Context(), track, 0, 2.5, 0, 0, 1)
		if !test.valid {
			if err == nil || len(data) != 0 {
				t.Errorf("accepted excessive shortfall for EXTINF %s", test.duration)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		pcm := decodeAudioFragments(t, 1, data)
		var tone, tail float64
		for _, v := range pcm[audioSampleRate : audioSampleRate*3/2] {
			tone = max(tone, math.Abs(v))
		}
		for _, v := range pcm[2*audioSampleRate:] {
			tail = max(tail, math.Abs(v))
		}
		if tone < .05 || tail > .001 {
			t.Errorf("rounded endpoint tone %.4f, tail %.4f", tone, tail)
		}
	}
}

func TestGeneratedAudioCoarseEXTINFTruncatedInterior(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "source.m3u8")
	command(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=5",
		"-c:a", "aac", "-hls_time", "2", "-hls_playlist_type", "vod", path)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// The shortened segment still rounds to two seconds, but the next
	// packet clock proves there are missing AAC frames between the cuts.
	rounded := strings.Replace(string(raw), "#EXTINF:2.005333,", "#EXTINF:2,", 1)
	if rounded == string(raw) {
		t.Fatal("missing 94-frame AAC segment")
	}
	if err := os.WriteFile(path, []byte(rounded), 0600); err != nil {
		t.Fatal(err)
	}
	first, short := filepath.Join(dir, "source0.ts"), filepath.Join(dir, "short.ts")
	command(t, "ffmpeg", "-v", "error", "-copyts", "-i", first, "-frames:a", "80", "-c:a", "copy", "-mpegts_copyts", "1", short)
	if err := os.Rename(short, first); err != nil {
		t.Fatal(err)
	}
	e, track := openAudioFixture(t, dir)
	if data, err := e.Audio(t.Context(), track, 1, .98, 0, 0, 1); err == nil || len(data) != 0 {
		t.Fatal("padded missing interior packets within whole-second EXTINF precision")
	}
}

func TestGeneratedAudioChangedLargeInput(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	command(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i", "aevalsrc=0.5*sin(2*PI*(137*t+15*t*t)):s=48000:d=6", "-c:a", "aac", "-hls_time", "2", "-hls_playlist_type", "vod", filepath.Join(dir, "source.m3u8"))
	raw, err := os.ReadFile(filepath.Join(dir, "source0.ts"))
	if err != nil {
		t.Fatal(err)
	}
	null := bytes.Repeat([]byte{0xff}, 188)
	copy(null, []byte{0x47, 0x1f, 0xff, 0x10})
	healthy := append(bytes.Clone(raw), bytes.Repeat(null, 3*1024*1024/188)...)
	empty := append(bytes.Clone(raw[:564]), bytes.Repeat(null, (len(healthy)-564)/188)...)
	// A rounded cut requires the first packet's clock. Give just the first
	// probe a different origin, with the same response size as the decoder.
	shiftedPath := filepath.Join(dir, "shifted.ts")
	command(t, "ffmpeg", "-v", "error", "-copyts", "-itsoffset", "0.3", "-i", filepath.Join(dir, "source0.ts"),
		"-c:a", "copy", "-mpegts_copyts", "1", shiftedPath)
	shifted, err := os.ReadFile(shiftedPath)
	if err != nil {
		t.Fatal(err)
	}
	shifted = append(shifted, bytes.Repeat(null, (len(healthy)-len(shifted))/188)...)
	playlist, err := os.ReadFile(filepath.Join(dir, "source.m3u8"))
	if err != nil {
		t.Fatal(err)
	}
	rounded := bytes.ReplaceAll(playlist, []byte("#EXTINF:2.005333,"), []byte("#EXTINF:2.005,"))
	if bytes.Equal(rounded, playlist) {
		t.Fatal("missing 94-frame AAC segment")
	}
	if err := os.WriteFile(filepath.Join(dir, "rounded.m3u8"), rounded, 0600); err != nil {
		t.Fatal(err)
	}
	files := http.FileServer(http.Dir(dir))
	for _, tc := range []struct {
		name, playlist string
		changed        int64
		body           []byte
	}{
		{"read_1", "source.m3u8", 1, empty},
		{"read_2", "source.m3u8", 2, empty},
		{"changed_clock", "rounded.m3u8", 1, shifted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads atomic.Int64
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/source0.ts" {
					files.ServeHTTP(w, r)
					return
				}
				data := healthy
				if reads.Add(1) == tc.changed {
					data = tc.body
				}
				http.ServeContent(w, r, "source0.ts", time.Time{}, bytes.NewReader(data))
			}))
			defer origin.Close()
			e := testEngine(t)
			asset, err := e.OpenAsset(t.Context(), Origin{URL: origin.URL + "/" + tc.playlist}, true)
			if err != nil {
				t.Fatal(err)
			}
			get := func() []byte {
				t.Helper()
				data, err := e.Audio(t.Context(), Track{Asset: asset, Selector: "0:a:0"}, 0, .9, 0, 0, 1)
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			got := get()
			if reads.Load() <= 2 {
				t.Fatal("changed large response was accepted without retry")
			}
			later := get()
			e.Cache.Clear()
			want := get()
			if !bytes.Equal(got, want) {
				t.Fatal("published audio differs from a healthy extraction")
			}
			if !bytes.Equal(later, want) {
				t.Fatal("a later request reused the failed attempt's clock")
			}
		})
	}
}
