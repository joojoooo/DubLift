package dublift

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRoundedAACSpliceSeek(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "source.m3u8")
	command(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i",
		"aevalsrc=0.4*sin(2*PI*(137*t+0.9*t*t)):s=48000:d=36",
		"-c:a", "aac", "-hls_time", "2", "-hls_playlist_type", "vod", path)
	raw := command(t, "ffmpeg", "-v", "error", "-i", path, "-ac", "1", "-f", "f32le", "pipe:1")
	e, track := openAudioFixture(t, dir)
	h := track.Asset.HLS
	// Remove segment ten at a marked cut. The jump of one whole segment
	// fits the accumulated rounding tolerance at the later markers.
	offset := h.Segments[11].Start - 20
	h.Segments = append(h.Segments[:10], h.Segments[11:]...)
	h.Duration = 0
	for i := range h.Segments {
		seg := &h.Segments[i]
		seg.Start = h.Duration
		seg.Duration = math.Round(seg.Duration)
		seg.durationRounding = .5
		seg.Discontinuity = i > 0 && i%2 == 0
		h.Duration += seg.Duration
	}

	seek := func(at float64) []byte {
		t.Helper()
		const duration = .6
		data, err := e.Audio(t.Context(), track, at, duration, 0, 0, 1)
		if err != nil {
			t.Fatal(err)
		}
		base := audioBoundary(at)
		assertAudioSamplesMatch(t, data, raw, base, audioBoundary(at+duration), base+pcmSample(offset))
		return data
	}
	cold := seek(25.3)
	e.Cache.Clear()
	seek(21.3)
	if warm := seek(25.3); !bytes.Equal(cold, warm) {
		t.Fatal("seeking from the splice changed the later fragment")
	}
}

func TestRoundedAACUnavailablePredecessor(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "source.m3u8")
	command(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i",
		"aevalsrc=0.4*sin(2*PI*(137*t+9*t*t)):s=48000:d=21.4",
		"-c:a", "aac", "-hls_time", "2", "-hls_playlist_type", "vod", path)
	raw := command(t, "ffmpeg", "-v", "error", "-i", path, "-ac", "1", "-f", "f32le", "pipe:1")
	e, track := openAudioFixture(t, dir)
	h := track.Asset.HLS
	h.Duration = 0
	for i := range h.Segments {
		seg := &h.Segments[i]
		seg.Start = h.Duration
		seg.Duration = math.Round(seg.Duration*1000) / 1000
		seg.durationRounding = .0005
		h.Duration += seg.Duration
	}
	reset := h.Duration
	next := append([]HLSSegment(nil), h.Segments...)
	for i := range next {
		next[i].Start += reset
		next[i].Sequence += len(next)
	}
	next[0].Discontinuity = true
	h.Segments[len(h.Segments)-1].URI = h.Origin.URL + "/missing.ts"
	h.Segments = append(h.Segments, next...)
	h.Duration += reset

	at := reset + 4.4
	data, err := e.Audio(t.Context(), track, at, 1, 0, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	base := audioBoundary(at)
	assertAudioSamplesMatch(t, data, raw, base, audioBoundary(at+1), base-pcmSample(reset))
	if _, err := e.Audio(t.Context(), track, reset-.3, 1, 0, 0, 1); err == nil {
		t.Fatal("read through missing audio inside the requested interval")
	}

	// Without a provable reset, the missing left side still matters.
	e.Cache.Clear()
	h.Segments[5].Discontinuity = true
	h.Segments[4].URI = h.Origin.URL + "/missing.ts"
	if _, err := e.Audio(t.Context(), track, h.Segments[5].Start+1, .6, 0, 0, 1); err == nil {
		t.Fatal("assumed a reset at an unverifiable continuous marker")
	}
}

func TestAACSeekPaddedEXTINF(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "source.m3u8")
	command(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i",
		"aevalsrc=0.4*sin(2*PI*(137*t+0.9*t*t)):s=48000:d=36",
		"-c:a", "aac", "-hls_time", "2", "-hls_playlist_type", "vod", path)
	raw := command(t, "ffmpeg", "-v", "error", "-i", path, "-ac", "1", "-f", "f32le", "pipe:1")
	playlist, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var unpadded []byte
	for _, digits := range []int{3, 6} {
		lines := strings.Split(string(playlist), "\n")
		for i, line := range lines {
			if value, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
				d, err := strconv.ParseFloat(strings.TrimSuffix(value, ","), 64)
				if err != nil {
					t.Fatal(err)
				}
				lines[i] = fmt.Sprintf("#EXTINF:%.*f,", digits, math.Round(d*1000)/1000)
			}
		}
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0600); err != nil {
			t.Fatal(err)
		}
		e, track := openAudioFixture(t, dir)
		const at, duration = 31.2, 1.6
		data, err := e.Audio(t.Context(), track, at, duration, 0, 0, 1)
		if err != nil {
			t.Fatal(err)
		}
		assertAudioWindowMatches(t, data, raw, at, duration)
		if unpadded != nil && !bytes.Equal(data, unpadded) {
			t.Fatal("padding EXTINF with zeroes changed the fragment")
		}
		unpadded = data
	}
}

func TestCoarseAACSeekReusesMarkerClocks(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "source.m3u8")
	command(t, "ffmpeg", "-v", "error", "-f", "lavfi", "-i",
		"aevalsrc=0.4*sin(2*PI*(137*t+0.9*t*t)):s=48000:d=110",
		"-c:a", "aac", "-hls_time", "1.6", "-hls_flags", "round_durations", "-hls_playlist_type", "vod", path)
	raw := command(t, "ffmpeg", "-v", "error", "-i", path, "-ss", "99", "-t", "4", "-ac", "1", "-f", "f32le", "pipe:1")
	var reads, history atomic.Int64
	files := http.FileServer(http.Dir(dir))
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var n int
		if _, err := fmt.Sscanf(r.URL.Path, "/source%d.ts", &n); err == nil {
			reads.Add(1)
			if n < 49 {
				history.Add(1)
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
	for i := range a.HLS.Segments {
		a.HLS.Segments[i].Discontinuity = i > 0 && i%2 == 0
	}
	track := Track{Asset: a, Selector: "0:a:0"}
	for _, at := range []float64{100.3, 100.4} {
		data, err := e.Audio(t.Context(), track, at, .6, 0, 0, 1)
		if err != nil {
			t.Fatal(err)
		}
		base := audioBoundary(at)
		assertAudioSamplesMatch(t, data, raw, base, audioBoundary(at+.6), base-pcmSample(99))
		n, old := reads.Swap(0), history.Swap(0)
		t.Logf("seek %.1f: %d segment reads (%d historical)", at, n, old)
		if at == 100.4 && (n > 5 || old > 0) {
			t.Fatal("nearby seek fetched previously verified marker clocks")
		}
	}
}

func TestEmbeddedClockSharesAudioReadBudget(t *testing.T) {
	ffmpegAvailable(t)
	e, track := openAudioFixture(t, muxedAudioFixture(t, "mpegts", 10))
	track.hlsClockBase = new(float64)
	track.Asset.HLS.Segments[2].Discontinuity = true
	s := audioWindowSource{
		engine: e, track: track, budget: new(atomic.Int64), probes: make(map[int]segmentPackets),
		failure: &mediaInputFailure{audio: true},
	}
	s.ctx = withAudioProbeInputs(context.WithValue(t.Context(), mediaInputFailureKey{}, s.failure))
	reads := audioReads(track, pcmSample(4.5), pcmSample(4.6), 0, false)
	before := e.Net.Bytes.Load()
	_, err := s.withPlacedReads(reads, 2, func(*audioWindowSource, []audioRead) ([]byte, error) {
		t.Fatal("started decoding with an exhausted clock-probe budget")
		return nil, nil
	})
	if !errors.Is(err, errMediaReadBudget) || e.Net.Bytes.Load() != before {
		t.Fatalf("clock probe fetched %d bytes with an empty budget: %v", e.Net.Bytes.Load()-before, err)
	}
}
