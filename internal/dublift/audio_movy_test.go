package dublift

import (
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const movyItalianOffset = 15.407346938775511

// Subtracting 3272 s from the Movy timeline preserves both the 48 kHz AAC
// grid and the alternating 4.010667/3.989333 s Vixsrc segment durations.
// 34.24, 40 and 47.68 correspond to the spikes at 55:06.240, :12 and :19.680.
var movyItalianCuts = [...]float64{22.72, 28.48, 34.24, 40, 47.68, 53.44, 59.20}

func movyItalianOrigin(t *testing.T) string {
	t.Helper()
	ffmpegAvailable(t)
	dir := t.TempDir()
	// Match the captured Italian rendition: stereo AAC-LC, 48 kHz, in
	// AES-128 encrypted TS segments with a single key and explicit IV.
	key := filepath.Join(dir, "audio.key")
	if err := os.WriteFile(key, []byte("fixture key only"), 0600); err != nil {
		t.Fatal(err)
	}
	info := filepath.Join(dir, "keyinfo")
	if err := os.WriteFile(info, []byte("audio.key\n"+key+"\n00000000000000000000000000000001\n"), 0600); err != nil {
		t.Fatal(err)
	}
	command(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i",
		"aevalsrc=0.5*sin(2*PI*137*t+0.7)|0.4*sin(2*PI*173*t+1.1):s=48000:d=48",
		"-c:a", "aac", "-b:a", "192k", "-muxdelay", "0", "-hls_time", "4", "-hls_playlist_type", "vod",
		"-hls_key_info_file", info, filepath.Join(dir, "audio.m3u8"))
	return dir
}

// Measure differences between adjacent samples in the same channel, and
// RMS error against the continuous encode over the same stereo window.
func stereoWindowError(got, want []float64, start, end int) (jump, referenceJump, rms float64) {
	var squaredError float64
	for sample := start; sample < end; sample++ {
		for ch := 0; ch < 2; ch++ {
			i := sample*2 + ch
			jump = max(jump, math.Abs(got[i]-got[i-2]))
			referenceJump = max(referenceJump, math.Abs(want[i]-want[i-2]))
			diff := got[i] - want[i]
			squaredError += diff * diff
		}
	}
	return jump, referenceJump, math.Sqrt(squaredError / float64(2*(end-start)))
}

func TestGeneratedAudioMovyItalianJoins(t *testing.T) {
	dir := movyItalianOrigin(t)
	origin := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer origin.Close()
	e := testEngine(t)
	a, err := e.OpenAsset(t.Context(), Origin{URL: origin.URL + "/audio.m3u8"}, true)
	if err != nil {
		t.Fatal(err)
	}
	track := Track{Asset: a, Selector: "0:a:0"}
	for _, tc := range []struct {
		name  string
		shift float64
	}{
		{"episode", 0},
		// Same cuts and offset, 12 AAC frames earlier. The last interior
		// cut now lands within one frame after the 32 s Vixsrc boundary.
		{"source_boundary", -12.0 * audioFrameSamples / audioSampleRate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cuts := movyItalianCuts[1:6]
			if tc.shift != 0 {
				sourceCut := float64(audioBoundary(cuts[3]+tc.shift))/audioSampleRate - movyItalianOffset
				after := sourceCut - a.HLS.Segments[8].Start
				if after < 0 || after >= float64(audioFrameSamples)/audioSampleRate {
					t.Fatalf("cut %.6f is %.6f s from the source boundary", sourceCut, after)
				}
			}
			var fragments [][]byte
			for i, at := range cuts[:len(cuts)-1] {
				data, err := e.Audio(t.Context(), track, at+tc.shift, cuts[i+1]-at, movyItalianOffset, 0, uint32(i+1))
				if err != nil {
					t.Fatal(err)
				}
				part := audioPart(t, data)
				base := audioBoundary(at + tc.shift)
				samples := audioBoundary(cuts[i+1]+tc.shift) - base
				if part.Tracks[0].BaseTime != uint64(base) || int64(len(part.Tracks[0].Samples))*audioFrameSamples != samples {
					t.Fatalf("fragment %d lost its sample clock or frame count", i)
				}
				fragments = append(fragments, data)
			}
			assertContinuousAudioFragments(t, fragments...)
			continuous, err := e.Audio(t.Context(), track, cuts[0]+tc.shift, cuts[len(cuts)-1]-cuts[0], movyItalianOffset, 0, 1)
			if err != nil {
				t.Fatal(err)
			}
			// Decode the fragments together so the AAC decoder retains overlap.
			got, want := decodeAudioFragments(t, 2, fragments...), decodeAudioFragments(t, 2, continuous)
			base := audioBoundary(cuts[0] + tc.shift)
			expected := 2 * (audioBoundary(cuts[len(cuts)-1]+tc.shift) - base)
			if int64(len(got)) != expected || int64(len(want)) != expected {
				t.Fatalf("decoded samples: segmented %d, continuous %d, want %d", len(got), len(want), expected)
			}
			const radius = 2 * audioFrameSamples
			for _, at := range cuts[1 : len(cuts)-1] {
				boundary := int(audioBoundary(at+tc.shift) - base)
				jump, referenceJump, rms := stereoWindowError(got, want, boundary-radius, boundary+radius)
				// The steeper channel of the reference tone peaks near .009
				// per sample. Silence or a spike invalidates this control.
				if referenceJump < .005 || referenceJump > .015 {
					t.Fatalf("unexpected continuous tone at %.6fs: peak jump %.6f", at+tc.shift, referenceJump)
				}
				t.Logf("cut %.6fs: peak jump %.6f (continuous %.6f), RMS error %.6f", at+tc.shift, jump, referenceJump, rms)
				if jump > referenceJump+.01 || rms > .02 {
					t.Errorf("waveform at join %.6fs exceeds the continuous encode tolerance", at+tc.shift)
				}
				// A settled window provides a control for normal AAC differences.
				start := boundary + audioSampleRate/10
				jump, referenceJump, rms = stereoWindowError(got, want, start, start+2*radius)
				if jump > referenceJump+.01 || rms > .02 {
					t.Errorf("settled waveform after %.6fs: peak jump %.6f (continuous %.6f), RMS error %.6f", at+tc.shift, jump, referenceJump, rms)
				}
			}
		})
	}
}

func TestGeneratedAudioContextAtSourceEnds(t *testing.T) {
	ffmpegAvailable(t)
	dir := t.TempDir()
	// A lossless source gives us a known phase after resampling to 48 kHz.
	command(t, "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i",
		"aevalsrc=0.4*sin(2*PI*437*t)|0.4*sin(2*PI*437*t):s=44100:d=1",
		"-c:a", "alac", "-hls_segment_type", "fmp4", "-hls_playlist_type", "vod", filepath.Join(dir, "audio.m3u8"))
	origin := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer origin.Close()
	e := testEngine(t)
	a, err := e.OpenAsset(t.Context(), Origin{URL: origin.URL + "/audio.m3u8"}, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, offset := range []float64{.2134375, -.1374375} {
		t.Run(fmt.Sprintf("offset=%g", offset), func(t *testing.T) {
			data, err := e.Audio(t.Context(), Track{Asset: a, Selector: "0:a:0"}, 0, 1.5, offset, 0, 1)
			if err != nil {
				t.Fatal(err)
			}
			pcm := decodeAudioFragments(t, 2, data)
			if int64(len(pcm)) != 2*audioBoundary(1.5) {
				t.Fatal("context changed the decoded duration", len(pcm))
			}
			var squaredError float64
			var count int
			for i := 0; i < len(pcm); i += 2 {
				at := float64(i/2)/audioSampleRate - offset
				// Allow AAC startup and overlap at the two hard tone/silence cuts.
				const margin = 2.0 * audioFrameSamples / audioSampleRate
				if i/2 < 2*audioFrameSamples || math.Abs(at) < margin || math.Abs(at-1) < margin {
					continue
				}
				if at < 0 || at >= 1 {
					if math.Abs(pcm[i]) > .001 {
						t.Fatalf("non-silent padding at source time %.6f", at)
					}
					continue
				}
				diff := pcm[i] - .4*math.Sin(2*math.Pi*437*at)
				squaredError += diff * diff
				count++
			}
			if rms := math.Sqrt(squaredError / float64(count)); rms > .02 {
				t.Errorf("retained tone RMS error %.6f", rms)
			}
		})
	}
}

type audioOriginWriter struct {
	http.ResponseWriter
	bytes int64
}

func (w *audioOriginWriter) Write(data []byte) (int, error) {
	n, err := w.ResponseWriter.Write(data)
	w.bytes += int64(n)
	return n, err
}

func TestGeneratedTrackMovyItalianRequestBudget(t *testing.T) {
	dir := movyItalianOrigin(t)
	files := http.FileServer(http.Dir(dir))
	for _, scenario := range []string{"cold", "sequential"} {
		t.Run(scenario, func(t *testing.T) {
			var mu sync.Mutex
			requests := make(map[string]int)
			var total int
			var served int64
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				meter := &audioOriginWriter{ResponseWriter: w}
				files.ServeHTTP(meter, r)
				mu.Lock()
				requests[strings.TrimSpace(r.Method+" "+r.URL.RequestURI()+" "+r.Header.Get("Range"))]++
				total++
				served += meter.bytes
				mu.Unlock()
			}))
			t.Cleanup(origin.Close)
			s := lifecycleServer(t)
			a, err := s.Engine.OpenAsset(t.Context(), Origin{URL: origin.URL + "/audio.m3u8"}, true)
			if err != nil {
				t.Fatal(err)
			}
			v := s.newSession(Content{Type: "series", ID: "tt7366338:1:3"}, Stream{URL: "https://example.test/movy"})
			v.video = &Asset{ID: "movy"}
			v.tracks = []Track{{ID: "vix-it", Lang: "it", Asset: a, Selector: "0:a:0"}}
			v.boundaries = append([]float64{0}, movyItalianCuts[:]...)
			v.prepare.Do(func() { close(v.ready) })
			if err := s.Alignments.Update(v.Key, func(a *Alignment) {
				offset := movyItalianOffset
				a.Manual = &offset
			}); err != nil {
				t.Fatal(err)
			}
			local := httptest.NewServer(s)
			defer local.Close()
			base := local.URL + "/media/" + v.ID + "/track/vix-it"
			getBytes(t, base+".m3u8")
			getBytes(t, base+"/init.mp4")
			last := len(v.boundaries) - 2
			waitForPrefetch := func() {
				t.Helper()
				deadline := time.Now().Add(15 * time.Second)
				for time.Now().Before(deadline) {
					p := &v.audioPrefetch
					p.mu.Lock()
					complete := p.next == last+1 && p.end == last+1
					p.mu.Unlock()
					if complete {
						return
					}
					time.Sleep(10 * time.Millisecond)
				}
				t.Fatal("audio prefetch did not finish the playback horizon")
			}
			if scenario == "sequential" {
				// Play the preceding Movy cut and let the normal producer warm
				// the same target sequence requested from cold below.
				getBytes(t, base+"/1.m4s")
				waitForPrefetch()
			}
			var fragments [][]byte
			for n := 2; n < last; n++ {
				fragments = append(fragments, getBytes(t, fmt.Sprintf("%s/%d.m4s", base, n)))
			}
			// The player never requests the trailing fragment. Its successful
			// prefetch, including all origin retries, belongs to both budgets.
			waitForPrefetch()
			assertContinuousAudioFragments(t, fragments...)
			origin.Close() // Wait for every origin handler to account for its last write.
			t.Logf("origin requests %d, bytes %d, by method/URL/range: %v", total, served, requests)
			// Successful reads on 3c939ad. Each media GET served bytes=0-.
			// Price the same reads using this FFmpeg build's fixture sizes.
			parentReads := map[string]int{
				"audio.m3u8": 1, "audio.key": 5,
				"audio3.ts": 1, "audio4.ts": 2, "audio5.ts": 1, "audio6.ts": 2,
				"audio7.ts": 1, "audio8.ts": 2, "audio9.ts": 2, "audio10.ts": 1,
			}
			if scenario == "sequential" {
				parentReads["audio.key"]++
				parentReads["audio1.ts"]++
				parentReads["audio2.ts"]++
				parentReads["audio3.ts"]++
			}
			var maxRequests int
			var maxBytes int64
			for name, count := range parentReads {
				info, err := os.Stat(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				maxRequests += count
				maxBytes += int64(count) * info.Size()
			}
			if total > maxRequests || served > maxBytes {
				t.Errorf("Vixsrc traffic exceeded parent: %d/%d requests, %d/%d bytes", total, maxRequests, served, maxBytes)
			}
		})
	}
}
