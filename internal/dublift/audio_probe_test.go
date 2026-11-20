package dublift

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// FFprobe 6.1 repeats the initial timestamp when probing this seven-packet
// final segment in isolation. Its decoded samples cover the advertised tail.
func TestGeneratedAudioShortAACTail(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "source.m3u8")
	command(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i",
		"aevalsrc=0.4*sin(2*PI*(137*t+0.9*t*t)):s=48000:d=20.12",
		"-c:a", "aac", "-hls_time", "2", "-hls_playlist_type", "vod", path)
	raw := command(t, "ffmpeg", "-v", "error", "-i", path, "-ac", "1", "-f", "f32le", "pipe:1")
	e, track := openAudioFixture(t, dir)
	data, err := e.Audio(t.Context(), track, 19, 2, 0, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	assertAudioWindowMatches(t, data, raw, 19, 2)

	// Removing a complete packet must still fail the coverage check.
	last := filepath.Join(dir, filepath.Base(track.Asset.HLS.Segments[len(track.Asset.HLS.Segments)-1].URI))
	short := filepath.Join(dir, "short.ts")
	command(t, "ffmpeg", "-v", "error", "-copyts", "-i", last, "-frames:a", "6", "-c:a", "copy", "-mpegts_copyts", "1", short)
	if err := os.Rename(short, last); err != nil {
		t.Fatal(err)
	}
	if data, err := e.Audio(t.Context(), track, 19, 2, 0, 0, 1); err == nil || len(data) != 0 {
		t.Fatal("accepted a truncated final AAC segment")
	}
}

// MPEG-TS can put several audio packets under one PES timestamp. The MP4
// demuxer can omit Opus packet durations even in a complete final segment.
func TestGeneratedAudioSparsePacketClock(t *testing.T) {
	ffmpegAvailable(t)
	for _, tc := range []struct {
		name, codec string
		options     []string
	}{
		{"OpusTS", "libopus", nil},
		{"LATM", "aac", []string{"-hls_segment_options", "mpegts_flags=latm"}},
		{"OpusMP4", "libopus", []string{"-hls_segment_type", "fmp4"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "source.m3u8")
			args := []string{"-v", "error", "-f", "lavfi", "-i",
				"aevalsrc=0.4*sin(2*PI*(137*t+9*t*t)):s=48000:d=13.01", "-c:a", tc.codec, "-hls_time", "2", "-hls_playlist_type", "vod"}
			command(t, "ffmpeg", append(append(args, tc.options...), path)...)
			e, track := openAudioFixture(t, dir)
			raw := command(t, "ffmpeg", "-v", "error", "-i", path, "-ac", "1", "-f", "f32le", "pipe:1")
			if n := len(track.Asset.HLS.Segments); n != 7 {
				t.Fatalf("fixture produced %d cuts, want 7", n)
			}
			for i, seg := range track.Asset.HLS.Segments {
				data, err := e.Audio(t.Context(), track, seg.Start, seg.Duration, 0, 0, uint32(i+1))
				if err != nil {
					t.Errorf("fragment %d: %v", i, err)
					continue
				}
				assertAudioWindowMatches(t, data, raw, seg.Start, seg.Duration)
			}
			if tc.name == "OpusMP4" {
				last := track.Asset.HLS.Segments[len(track.Asset.HLS.Segments)-1]
				file := filepath.Join(dir, filepath.Base(last.URI))
				info, err := os.Stat(file)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Truncate(file, info.Size()*3/4); err != nil {
					t.Fatal(err)
				}
				if data, err := e.Audio(t.Context(), track, last.Start, last.Duration, 0, 0, 7); err == nil || len(data) != 0 {
					t.Fatal("padded a truncated Opus fragment")
				}
			}
		})
	}
}

func TestRoundedAACSeekProbeBudget(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "source.m3u8")
	command(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i",
		"aevalsrc=0.4*sin(2*PI*(137*t+0.9*t*t)):s=48000:d=118", "-c:a", "aac", "-hls_time", "1.4", "-hls_playlist_type", "vod", path)
	raw := command(t, "ffmpeg", "-v", "error", "-i", path, "-ss", "109", "-t", "6", "-ac", "1", "-f", "f32le", "pipe:1")
	var reads, prefixReads atomic.Int64
	files := http.FileServer(http.Dir(dir))
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".ts") {
			reads.Add(1)
			var i int
			if _, err := fmt.Sscanf(r.URL.Path, "/source%d.ts", &i); err == nil && i < 70 {
				prefixReads.Add(1)
			}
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
	h := a.HLS
	h.Duration = 0
	for i := range h.Segments {
		seg := &h.Segments[i]
		seg.Start = h.Duration
		seg.Duration = math.Round(seg.Duration*1000) / 1000
		seg.durationRounding = .0005
		h.Duration += seg.Duration
		seg.Discontinuity = i > 0 && i%2 == 0
	}
	check := func(start, reset float64, maxReads int, warm bool) {
		t.Helper()
		data, err := e.Audio(t.Context(), track, start, 1, 0, 0, 1)
		if err != nil {
			t.Fatal(err)
		}
		base := audioBoundary(start)
		assertAudioSamplesMatch(t, data, raw, base, audioBoundary(start+1), base-pcmSample(109+reset))
		n, distant := reads.Swap(0), prefixReads.Swap(0)
		t.Logf("seek %.1f: %d origin reads (%d distant)", start, n, distant)
		if n > int64(maxReads) || warm && distant != 0 {
			t.Errorf("seek %.1f repeated earlier section probes", start)
		}
	}
	check(110, 0, 8, false)
	check(110.5, 0, 4, true)
	check(113, 0, 4, true)

	// Repeat the actual packets on a new timeline. The cold seek must
	// distinguish the reset from the many subsequent continuous markers.
	reset := h.Duration
	repeat := append([]HLSSegment(nil), h.Segments...)
	for i := range repeat {
		repeat[i].Start += reset
		repeat[i].Sequence += len(repeat)
	}
	repeat[0].Discontinuity = true
	h.Segments = append(h.Segments, repeat...)
	h.Duration += reset
	e.Cache.Clear()
	check(reset+110, reset, 14, false)
	check(reset+110.5, reset, 4, true)

	// The earlier timeline can go offline without invalidating a later reset.
	h.Segments[0].URI = origin.URL + "/offline.ts"
	e.Cache.Clear()
	check(reset+110, reset, 14, false)
}
