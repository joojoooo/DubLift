package dublift

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"
	"sync/atomic"
)

func pcmSample(seconds float64) int64  { return int64(math.Round(seconds * audioSampleRate)) }
func pcmSeconds(samples int64) float64 { return float64(samples) / audioSampleRate }

type audioRead struct {
	lo, hi int // HLS segment indices, exclusive at hi
	// Exact playlist times keep a bounded job from opening the next section.
	start, readEnd float64
	// Position and length in the PCM buffer, including any encoder context.
	at, samples   int64
	trim          int64 // samples to skip from the first decoded audio packet
	firstPTS      float64
	clockBase     float64 // signed section clock for muxed audio
	measuredVideo bool    // segment selection used the video packet timeline
}

func (r *audioRead) clipEnd(end float64) {
	r.samples = min(r.samples, max(0, pcmSample(end)-pcmSample(r.start)))
}

func (h *HLS) segmentAtSample(sample int64) int {
	return sort.Search(len(h.Segments), func(i int) bool {
		seg := h.Segments[i]
		return pcmSample(seg.Start+seg.Duration) > sample
	})
}

func audioReads(t Track, first, end, padding int64, retry bool) []audioRead {
	h := t.Asset.HLS
	duration := t.Asset.Duration()
	if h != nil && t.hlsClockBase == nil && end > 0 && end+padding > pcmSample(duration) {
		// Include time that rounded EXTINFs could have omitted. Packet
		// placement clips the read to the selected track's actual endpoint.
		for _, seg := range h.Segments {
			duration += seg.durationRounding
		}
	}
	if max(first, 0) >= min(end, pcmSample(duration)) {
		return nil
	}
	contextStart, contextEnd := first-padding, end+padding
	read := func(lo, hi float64) audioRead {
		start := max(pcmSeconds(contextStart), lo)
		readEnd := min(pcmSeconds(contextEnd)+1, hi) // up to one second of decoder read-ahead
		startSample := max(contextStart, pcmSample(lo))
		return audioRead{
			start: start, readEnd: readEnd,
			at: startSample - contextStart, samples: min(contextEnd, pcmSample(hi)) - startSample,
		}
	}
	if h == nil {
		return []audioRead{read(0, duration)}
	}

	segments := h.Segments
	lo := h.segmentAtSample(first)
	hi := sort.Search(len(segments), func(i int) bool { return pcmSample(segments[i].Start) >= end })
	// The final packet clock can extend past the last advertised cut.
	if lo == len(segments) && lo > 0 {
		lo--
	}
	if lo >= hi {
		return nil
	}
	// Expand the first attempt for preroll, lookahead and decoder probing.
	// A retry starts at the advertised cuts. Packet probes can extend either
	// end when an adjacent segment owns published audio.
	if !retry {
		for lo > 0 && pcmSample(segments[lo].Start) > contextStart {
			lo--
		}
		for hi < len(segments) && pcmSample(segments[hi].Start) < contextEnd+audioSampleRate {
			// Probe a marker only if samples across it could reach the encoder.
			if segments[hi].Discontinuity && pcmSample(segments[hi].Start) >= contextEnd {
				break
			}
			hi++
		}
	}
	var reads []audioRead
	for i := lo + 1; i <= hi; i++ {
		if i < hi && !segments[i].Discontinuity {
			continue
		}
		limit := segments[i-1].Start + segments[i-1].Duration
		if i == len(segments) {
			limit = duration
		}
		r := read(segments[lo].Start, limit)
		r.lo, r.hi = lo, i
		if r.samples > 0 {
			reads = append(reads, r)
		}
		lo = i
	}
	return reads
}

// Audio segments share the source presentation clock. Only the middle AAC
// frames are published. Encoder context stays within each contributing section.
func (e *Engine) Audio(ctx context.Context, t Track, start, duration, offset, clockBase float64, sequence uint32) ([]byte, error) {
	return e.audioWithBudget(ctx, t, start, duration, offset, clockBase, sequence, mediaReadBudget())
}

func (e *Engine) audioWithBudget(ctx context.Context, t Track, start, duration, offset, clockBase float64, sequence uint32, budget *atomic.Int64) ([]byte, error) {
	finish := e.foregroundFile(t.Asset)
	defer finish()
	base := audioBoundary(start + clockBase)
	end := audioBoundary(start + duration + clockBase)
	if base < 0 || end < base || duration <= 0 || duration > 400 || math.IsNaN(duration) {
		return nil, errors.New("invalid audio window")
	}
	// Keep a final video GOP shorter than one AAC frame playable.
	samples := max(end-base, audioFrameSamples)
	first := pcmSample(pcmSeconds(base) - clockBase - offset)
	return e.withAudioReads(ctx, t, first, first+samples, audioContextSamples, int(sequence)-1, budget, func(s *audioWindowSource, reads []audioRead) ([]byte, error) {
		return s.encodeFragment(reads, base, samples, sequence)
	})
}

func (e *Engine) hlsReferencePCM(ctx context.Context, t Track, start, duration float64, fromZero bool) ([]byte, error) {
	at, samples := pcmSample(start), pcmSample(duration)
	first := at
	if fromZero {
		// Dashboard preparation primes the source prefix within the same
		// extraction limit as an ordinary analysis clip.
		if start+duration > 400 {
			return nil, errors.New("analysis prefix exceeds duration budget")
		}
		first = 0
	}
	segment := t.Asset.HLS.segmentAtSample(at)
	return e.withAudioReads(ctx, t, first, at+samples, 0, segment, mediaReadBudget(), func(s *audioWindowSource, reads []audioRead) ([]byte, error) {
		if len(reads) == 0 {
			return nil, errors.New("no English audio in the analysis window")
		}
		last := reads[len(reads)-1]
		end := last.at + last.samples
		if end <= at-first {
			return nil, errors.New("English audio ends before the analysis window")
		}
		ffmpeg := e.Config.Get().FFmpeg
		pcm, err := s.decodePCM(ffmpeg, reads, end, monoInt16PCM)
		if err != nil {
			return nil, err
		}
		// Resample once after placing all sections on the 48 kHz clock.
		args := []string{"-nostdin", "-v", "error", "-f", "s16le", "-ar", "48000", "-ac", "1", "-i", "pipe:0", "-ar", fmt.Sprint(pcmRate), "-f", "s16le", "pipe:1"}
		out := &limitedBuffer{limit: int(math.Ceil(duration*pcmRate)+1) * 2}
		err = runProcess(s.ctx, ffmpeg, args, bytes.NewReader(pcm[(at-first)*monoInt16PCM.frameBytes:]), out)
		return out.buf.Bytes(), err
	})
}

// Playback and English reference extraction place their samples on the same
// clock. Only playback requests extra input on each side for the AAC encoder.
func (e *Engine) withAudioReads(ctx context.Context, t Track, first, end, padding int64, playbackSegment int, budget *atomic.Int64, use func(*audioWindowSource, []audioRead) ([]byte, error)) ([]byte, error) {
	var data []byte
	var err error
	for attempt := 0; attempt < 2; attempt++ {
		if attempt != 0 {
			budget = mediaReadBudget()
		}
		s := audioWindowSource{
			engine: e, track: t, budget: budget, probes: make(map[int]segmentPackets),
			padding: padding, requiredEnd: padding + end - first, retry: attempt != 0, failure: &mediaInputFailure{audio: true},
		}
		s.ctx = context.WithValue(ctx, mediaInputFailureKey{}, s.failure)
		if t.Asset.HLS != nil {
			s.ctx = withAudioProbeInputs(s.ctx)
			s.clocks = e.Cache.beginBatch(s.ctx)
		}
		reads := audioReads(t, first, end, padding, s.retry)
		data, err = s.withPlacedReads(reads, playbackSegment, use)
		err = s.failure.audioError(err)
		if s.clocks != nil {
			// A later decoder read can invalidate an earlier successful
			// probe. Only share clocks after the entire attempt succeeds.
			s.clocks.finish(err == nil)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err == nil || errors.Is(err, errOriginRateLimited) {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	return data, nil
}

func (s *audioWindowSource) withPlacedReads(reads []audioRead, playbackSegment int, use func(*audioWindowSource, []audioRead) ([]byte, error)) ([]byte, error) {
	t := s.track
	// Resolve the same clock used to timestamp the fragment. A reset may
	// require a probe, which takes its own process slot.
	if t.hlsClockBase != nil {
		for i := range reads {
			clock, err := s.engine.sectionClockForRead(s.ctx, t.Asset, *t.hlsClockBase, reads[i].lo, s.budget, s.clocks)
			if err != nil {
				return nil, err
			}
			reads[i].clockBase = clock
		}
	}
	release, err := s.engine.processSlot(s.ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	if len(reads) > 1 {
		reads, err = s.joinContinuousAudio(reads, playbackSegment)
		if err != nil {
			return nil, err
		}
		reads = slices.DeleteFunc(reads, func(r audioRead) bool {
			return r.at+r.samples <= s.padding || r.at >= s.requiredEnd
		})
	}
	if t.Asset.HLS != nil {
		for i := range reads {
			if err := s.placeRead(&reads[i]); err != nil {
				return nil, err
			}
		}
		reads = slices.DeleteFunc(reads, func(r audioRead) bool { return r.samples == 0 })
	}
	return use(s, reads)
}

func (s *audioWindowSource) encodeFragment(reads []audioRead, base, samples int64, sequence uint32) ([]byte, error) {
	encodeSamples := samples + 2*audioContextSamples
	// AAC-LC permits 6144 bits per channel per access unit. Include both
	// stereo channels, the ADTS header and the encoder's priming packet.
	const maxADTSFrame = 2*6144/8 + 7
	encoded := &limitedBuffer{limit: int(encodeSamples/audioFrameSamples+1) * maxADTSFrame}
	encodeArgs := []string{"-t", decimal(pcmSeconds(encodeSamples)), "-vn", "-sn", "-c:a", "aac", "-profile:a", "aac_low", "-b:a", "192k", "-ac", "2", "-ar", "48000", "-f", "adts", "pipe:1"}
	ffmpeg := s.engine.Config.Get().FFmpeg
	var err error
	direct := len(reads) == 1 && (s.track.Asset.HLS == nil || reads[0].samples == encodeSamples && !s.retry)
	switch {
	case len(reads) == 0:
		args := []string{"-nostdin", "-v", "error", "-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo"}
		err = runProcess(s.ctx, ffmpeg, append(args, encodeArgs...), nil, encoded)
	case direct:
		// Drop a short final HLS frame so AAC flush padding cannot hide a
		// missing decoded sample from audioFragment's frame count.
		filter := ",asetnsamples=n=1024:p=0,aselect='eq(samples_n,1024)'"
		if s.track.Asset.HLS == nil {
			// The file index measures the movie. Its selected audio track may
			// legitimately end earlier, even after a complete file read.
			filter = fmt.Sprintf(",adelay=%dS:all=1,apad", reads[0].at)
		}
		r := reads[0]
		err = s.runRead(ffmpeg, r, filter, encodeArgs, encoded)
	default:
		// Validate each section before encoding. Offset gaps and a verified
		// muxed track end retain the zeroes in the PCM buffer.
		pcm, decodeErr := s.decodePCM(ffmpeg, reads, encodeSamples, stereoFloatPCM)
		if decodeErr != nil {
			return nil, decodeErr
		}
		args := []string{"-nostdin", "-v", "error", "-f", "f32le", "-ar", "48000", "-ac", "2", "-i", "pipe:0"}
		err = runProcess(s.ctx, ffmpeg, append(args, encodeArgs...), bytes.NewReader(pcm), encoded)
	}

	if err != nil {
		return nil, err
	}
	return audioFragment(encoded.buf.Bytes(), base, int(samples/audioFrameSamples), sequence)
}

type pcmFormat struct {
	name, channels string
	frameBytes     int64
}

var (
	stereoFloatPCM = pcmFormat{"f32le", "2", 2 * 4}
	monoInt16PCM   = pcmFormat{"s16le", "1", 2}
)

// Place each section in a single 48 kHz buffer. Verified gaps retain silence.
func (s *audioWindowSource) decodePCM(ffmpeg string, reads []audioRead, samples int64, format pcmFormat) ([]byte, error) {
	pcm := make([]byte, samples*format.frameBytes)
	for _, r := range reads {
		begin, stop := r.at*format.frameBytes, (r.at+r.samples)*format.frameBytes
		if err := s.readPCM(ffmpeg, r, pcm[begin:stop], format); err != nil {
			return nil, err
		}
	}
	return pcm, nil
}

// If the decoder ends early at a video cut, verify the packets and reopen
// the window when the following segment owns part of the published audio.
func (s *audioWindowSource) readPCM(ffmpeg string, r audioRead, dst []byte, format pcmFormat) error {
	args := []string{"-t", decimal(pcmSeconds(r.samples)), "-vn", "-sn", "-ac", format.channels, "-ar", "48000", "-f", format.name, "pipe:1"}
	for {
		out := pcmWriter(dst)
		err := s.runRead(ffmpeg, r, "", args, &out)
		if err := s.failure.audioError(err); err != nil {
			return err
		}
		if len(out) == 0 {
			return nil
		}
		missing := int64(len(out)) / format.frameBytes
		decoded := r.samples - missing
		if err := s.verifyTail(r, decoded); err != nil {
			return fmt.Errorf("%w: missing %d samples", err, missing)
		}
		required := min(r.samples, s.requiredEnd-r.at)
		if decoded >= required {
			return nil
		}
		extend, err := s.extendAudioTail(&r, required)
		if !extend || err != nil {
			return err
		}
		clear(dst)
	}
}

// pcmWriter fills a section of the encoder input without growing its backing array.
type pcmWriter []byte

func (w *pcmWriter) Write(p []byte) (int, error) {
	n := copy(*w, p)
	*w = (*w)[n:]
	if n < len(p) {
		return n, io.ErrShortWrite
	}
	return n, nil
}

func (f *mediaInputFailure) audioError(err error) error {
	// An isolated probe can exhaust the provider quota independently of
	// errors recorded by the decoder.
	if errors.Is(err, errOriginRateLimited) {
		return err
	}
	// FFmpeg can skip a failed HLS resource and still exit successfully.
	// Only failed optional file seek metadata is harmless after a full decode.
	if originErr, metadata := f.failure(); originErr != nil && (!metadata || err != nil) {
		return fmt.Errorf("upstream audio download failed: %w", originErr)
	}
	return err
}

// Place the decoded samples on the playlist timeline. A complete muxed
// segment without audio contributes silence at its own video position.
func (s *audioWindowSource) placeRead(r *audioRead) error {
	h := s.track.Asset.HLS
	if s.retry && s.track.hlsClockBase == nil {
		start, err := s.retrySeekStart(*r)
		if err != nil {
			return err
		}
		r.lo = start
	}
	if err := s.placeMuxedSegments(r); err != nil {
		return err
	}
	checkedPrevious := false
	for r.lo < r.hi && r.samples > 0 {
		seg := h.Segments[r.lo]
		p, err := s.inspect(r.lo, false)
		if err != nil {
			return fmt.Errorf("incomplete audio: %w", err)
		}
		if p.video.format.Kind != "" && (!r.measuredVideo || s.track.hlsClockBase != nil) {
			r.clipEnd(h.Duration)
			if r.samples == 0 {
				return nil
			}
		}
		if !p.audio.present {
			if err := s.verifyVideo(r.lo, p); err != nil {
				return err
			}
			if r.lo+1 == len(h.Segments) {
				r.samples = 0 // No more audio after this verified video-only tail.
				return nil
			}
			end := seg.Start + seg.Duration
			if (r.measuredVideo || s.track.hlsClockBase != nil) && !h.Segments[r.lo+1].Discontinuity {
				end = packetElapsed(p.video.end, r.clockBase, end)
			}
			gap := max(0, min(r.samples, pcmSample(end)-pcmSample(r.start)))
			r.samples -= gap
			r.at += gap
			r.start = max(r.start, end)
			r.lo++
			continue
		}
		position, err := s.locateAudioStart(r, p)
		if err != nil {
			return err
		}
		r.trim = pcmSample(r.start - position)
		if r.trim < 0 {
			// The preceding muxed segment can own packets past the video cut.
			gap := min(-r.trim, r.samples)
			if !checkedPrevious && r.lo > 0 && !h.Segments[r.lo].Discontinuity && (!s.retry || r.at+gap > s.padding) {
				checkedPrevious = true
				r.lo--
				continue
			}
			r.at += gap
			r.samples -= gap
			r.trim = 0
		}
		return nil
	}
	if r.samples != 0 {
		return errors.New("incomplete audio: window extends beyond its segments")
	}
	return nil
}

func (s *audioWindowSource) runRead(ffmpeg string, r audioRead, frameFilter string, outputArgs []string, out io.Writer) error {
	t := s.track
	h := t.Asset.HLS
	start := r.start
	if h != nil {
		section := *h
		section.Segments = h.Segments[r.lo:r.hi]
		h = &section
		// Include the leading segment even if its audio crosses a video cut.
		seg := h.Segments[0]
		start = max(seg.Start, min(start, math.Nextafter(seg.Start+seg.Duration, seg.Start)))
	}
	u, skip, cleanup, err := s.engine.windowJob(s.ctx, t.Asset, h, start, r.readEnd-start, false, s.budget)
	if err != nil {
		return err
	}
	defer cleanup()
	args := []string{"-nostdin", "-v", "error", "-threads", "1"}
	clockFilter := "asetpts=PTS-STARTPTS"
	if h == nil {
		args = append(args, "-ss", decimal(skip))
	} else {
		// Keep the same PES anchors as ffprobe. FFmpeg's input timestamp
		// repair can otherwise insert a gap after untimestamped LATM frames.
		args = append(args, "-copyts")
		// Count decoded samples across repeated TS timestamps. Snap a one-tick
		// input rounding difference before resampling, preserving larger gaps.
		clockFilter = "asettb=1/sr,asetpts='if(gt(PTS-STARTPTS-N,not(eq(SR,48000))),PTS-STARTPTS,N)'"
	}
	args = append(args, "-discard:v", "all")
	args = append(args, ffInput(u)...)
	filter := fmt.Sprintf("%s,aresample=%d,atrim=start_pts=%d:end_pts=%d,asetpts=PTS-STARTPTS%s", clockFilter, audioSampleRate, r.trim, r.trim+r.samples, frameFilter)
	args = append(args, "-map", t.Selector, "-af", filter)
	return runProcess(s.ctx, ffmpeg, append(args, outputArgs...), nil, out)
}
