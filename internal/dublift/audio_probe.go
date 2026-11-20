package dublift

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
)

// A window's clock probes and decoders share one origin budget and immutable
// views of the HLS resources. Nothing in this state survives an attempt.
type audioWindowSource struct {
	ctx                  context.Context
	engine               *Engine
	track                Track
	budget               *atomic.Int64
	probes               map[int]segmentPackets
	clocks               *cacheBatch
	padding, requiredEnd int64 // requested interval in the PCM buffer
	retry                bool
	failedSeekProbes     int
	failure              *mediaInputFailure
}

type audioFormat struct {
	Index          int    `json:"index"`
	Kind           string `json:"codec_type"`
	Codec          string `json:"codec_name"`
	Profile        string `json:"profile"`
	Rate           string `json:"sample_rate"`
	Channels       int    `json:"channels"`
	Layout         string `json:"channel_layout"`
	InitialPadding int    `json:"initial_padding"`
	Extra          string `json:"extradata"`
}

type packetTimespan struct {
	format                   audioFormat
	timeBase                 string
	start, end, lastDuration float64
	decodeLead               float64 // packet origin to the first decoded sample
	present                  bool
}

type segmentPackets struct {
	audio, video packetTimespan
	full         bool
}

// ffprobe prints each packet's PTS and duration to the nearest microsecond.
const packetSpanPrecision = 1.5e-6

var errMissingAudioFrameClock = errors.New("missing decoded audio clock")

func (s *audioWindowSource) verifyVideo(index int, p segmentPackets) error {
	segments := s.track.Asset.HLS.Segments
	seg := segments[index]
	v := p.video
	if !p.full || !v.present || v.lastDuration <= 0 {
		return errors.New("incomplete video packet clock")
	}
	shortfall := seg.Duration - (v.end - v.start)
	// Even a span longer than EXTINF can be missing a frame if the true
	// duration rounded down. Use the longest duration EXTINF permits.
	if shortfall+seg.durationRounding <= v.lastDuration/2 {
		return nil
	}
	if shortfall > seg.durationRounding+packetSpanPrecision {
		return errors.New("video ends before its advertised duration")
	}
	// Rounding can hide missing packets at either end. Check the adjacent
	// presentation clocks wherever the video timeline continues.
	if index > 0 && !seg.Discontinuity {
		prev, err := s.inspect(index-1, true)
		if err != nil {
			return err
		}
		if !prev.video.present || prev.video.lastDuration <= 0 || math.Abs(packetElapsed(v.start, prev.video.end, 0)) > prev.video.lastDuration/2 {
			return errors.New("incomplete video between segments")
		}
	}
	if index+1 < len(segments) && !segments[index+1].Discontinuity {
		next, err := s.inspect(index+1, false)
		if err != nil {
			return err
		}
		if !next.video.present || math.Abs(packetElapsed(next.video.start, v.end, 0)) > v.lastDuration/2 {
			return errors.New("incomplete video between segments")
		}
	}
	return nil
}

// Probe an isolated segment so the demuxer cannot borrow packets from its
// neighbor. A short probe establishes both presentation origins. Only a full
// probe can establish an endpoint or the absence of the selected stream.
func (s *audioWindowSource) inspect(index int, full bool) (segmentPackets, error) {
	if p, ok := s.probes[index]; ok && (p.full || !full) {
		return p, nil
	}
	h := *s.track.Asset.HLS
	h.Segments = h.Segments[index : index+1]
	seg := h.Segments[0]
	// A seek may probe outside the decoded interval. Keep this job's
	// origin error with its result, including when ffprobe exits successfully.
	failure := &mediaInputFailure{audio: true}
	ctx := context.WithValue(s.ctx, mediaInputFailureKey{}, failure)
	u, _, cleanup, err := s.engine.windowJob(ctx, s.track.Asset, &h, seg.Start, seg.Duration, false, s.budget)
	if err != nil {
		return segmentPackets{}, err
	}
	defer cleanup()
	args := []string{"-v", "error", "-show_entries", "stream=index,codec_type,codec_name,profile,sample_rate,time_base,channels,channel_layout,initial_padding,extradata:packet=stream_index,pts_time,duration_time", "-show_data", "-of", "json=compact=1"}
	if !full {
		args = append(args, "-read_intervals", "%+#64")
	}
	args = append(args, ffInput(u)...)
	out := &limitedBuffer{limit: 8 << 20}
	err = runProcess(ctx, s.engine.Config.Get().FFprobe, args, nil, out)
	if err := failure.audioError(err); err != nil {
		return segmentPackets{}, err
	}
	var report struct {
		Streams []struct {
			audioFormat
			TimeBase string `json:"time_base"`
		}
		Packets []struct {
			Index    int         `json:"stream_index"`
			PTS      json.Number `json:"pts_time"`
			Duration json.Number `json:"duration_time"`
		}
	}
	if err = json.Unmarshal(out.buf.Bytes(), &report); err != nil {
		return segmentPackets{}, err
	}
	p := segmentPackets{full: full}
	selector := strings.TrimPrefix(s.track.Selector, "0:")
	audioOrdinal := 0
	for _, f := range report.Streams {
		switch f.Kind {
		case "video":
			if p.video.format.Kind == "" {
				p.video.format, p.video.timeBase = f.audioFormat, f.TimeBase
			}
		case "audio":
			if selector == "a:"+strconv.Itoa(audioOrdinal) || selector == strconv.Itoa(f.Index) {
				p.audio.format, p.audio.timeBase = f.audioFormat, f.TimeBase
			}
			audioOrdinal++
		}
	}
	var needFrameClock bool
	var lastAudioPTS float64
	for _, packet := range report.Packets {
		var span *packetTimespan
		switch {
		case p.audio.format.Kind != "" && packet.Index == p.audio.format.Index:
			span = &p.audio
		case p.video.format.Kind != "" && packet.Index == p.video.format.Index:
			span = &p.video
		default:
			continue
		}
		pts, err := packet.PTS.Float64()
		if err != nil {
			if span == &p.audio {
				needFrameClock = true
				continue
			}
			return segmentPackets{}, errors.New("incomplete HLS packet clock")
		}
		if span == &p.audio {
			// A TS demuxer can repeat the first PES timestamp for two AAC
			// packets. A short probe still gives a lower bound, but the
			// endpoint of a full probe must count both decoded frames.
			if full && span.present && pts == lastAudioPTS {
				needFrameClock = true
			}
			lastAudioPTS = pts
		}
		if !span.present || span == &p.video && pts < span.start {
			span.start = pts
		}
		if !span.present || span == &p.audio || pts >= span.end-span.lastDuration {
			d, _ := packet.Duration.Float64()
			span.end, span.lastDuration = pts+d, d
		}
		span.present = true
	}
	if needFrameClock || p.audio.present && (p.audio.format.InitialPadding > 0 || full && p.audio.lastDuration <= 0) {
		err := failure.audioError(s.inspectAudioFrames(ctx, u, full, &p.audio))
		if !full && errors.Is(err, errMissingAudioFrameClock) {
			// A later timestamp can anchor the leading decoded samples.
			return s.inspect(index, true)
		}
		if err != nil {
			return segmentPackets{}, err
		}
	}
	if !full && (!p.audio.present || p.video.format.Kind != "" && !p.video.present) {
		return s.inspect(index, true)
	}
	s.probes[index] = p
	return p, nil
}

// PES packets may timestamp only the first of several access units, and
// some demuxers omit the final packet duration. Decode the selected stream
// of this same isolated segment to measure the samples between clock ticks.
func (s *audioWindowSource) inspectAudioFrames(ctx context.Context, u string, full bool, span *packetTimespan) error {
	args := []string{"-v", "error", "-select_streams", strconv.Itoa(span.format.Index),
		"-show_entries", "frame=pts_time,nb_samples", "-of", "json=compact=1"}
	if !full {
		args = append(args, "-read_intervals", "%+#64")
	}
	out := &limitedBuffer{limit: 8 << 20}
	if err := runProcess(ctx, s.engine.Config.Get().FFprobe, append(args, ffInput(u)...), nil, out); err != nil {
		return err
	}
	var report struct {
		Frames []struct {
			PTS     json.Number `json:"pts_time"`
			Samples int         `json:"nb_samples"`
		}
	}
	if err := json.Unmarshal(out.buf.Bytes(), &report); err != nil {
		return err
	}
	rate, _ := strconv.Atoi(span.format.Rate)
	if rate <= 0 || len(report.Frames) == 0 {
		return errMissingAudioFrameClock
	}
	var origin, lastPTS float64
	var anchored bool
	var samples int64
	for _, frame := range report.Frames {
		if frame.Samples <= 0 {
			return errors.New("missing decoded audio samples")
		}
		if pts, err := frame.PTS.Float64(); err == nil {
			elapsed := float64(samples) / float64(rate)
			if !anchored {
				origin, anchored = pts-elapsed, true
			} else if packetElapsed(pts, lastPTS, 0) < -packetSpanPrecision ||
				packetElapsed(pts, origin, elapsed)-elapsed > 1.0/90000+packetSpanPrecision {
				// LATM may repeat a PES timestamp while the parser acquires
				// its configuration. Samples cover a lagging clock, but
				// cannot fill a forward gap or bridge a timestamp reset.
				return errors.New("inconsistent decoded audio clock")
			}
			lastPTS = pts
		}
		samples += int64(frame.Samples)
	}
	if !anchored {
		return errMissingAudioFrameClock
	}
	// Demuxers with codec pre-skip can emit a shortened first frame.
	// Its timestamp measures the actual delay applied by this decoder.
	var lead float64
	if span.present && span.start <= origin {
		lead = origin - span.start
		if lead > float64(span.format.InitialPadding)/float64(rate)+packetSpanPrecision {
			return errors.New("missing leading decoded audio")
		}
	}
	span.present, span.start, span.decodeLead = true, origin-lead, lead
	span.end = origin + float64(samples)/float64(rate)
	span.lastDuration = float64(report.Frames[len(report.Frames)-1].Samples) / float64(rate)
	return nil
}

// Isolated TS probes can report either side of the 33-bit rollover. Choose
// the epoch nearest the expected elapsed playlist time.
func packetElapsed(pts, origin, expected float64) float64 {
	const period = float64(uint64(1)<<33) / 90000
	return expected + math.Remainder(pts-origin-expected, period)
}

// A rounded playlist's nominal segment can be entirely outside the
// published samples. On retry, start an audio-only seek from its anchor
// instead of requiring that same, potentially unavailable segment again.
func (s *audioWindowSource) retrySeekStart(r audioRead) (int, error) {
	h := s.track.Asset.HLS
	section := h.section(r.lo)
	seg := h.Segments[r.lo]
	var rounding float64
	for _, part := range h.Segments[section:r.lo] {
		rounding += part.durationRounding
	}
	first := r.start + pcmSeconds(max(0, s.padding-r.at))
	end := r.start + pcmSeconds(min(r.samples, s.requiredEnd-r.at))
	latestStart := seg.Start + rounding
	earliestEnd := seg.Start + seg.Duration - rounding - seg.durationRounding
	if section == r.lo || latestStart < end && earliestEnd > first {
		return r.lo, nil
	}
	p, err := s.inspect(section, false)
	if err != nil {
		return 0, err
	}
	if p.audio.present && p.video.format.Kind == "" {
		if _, exact := p.audio.sampleDuration(h.Segments[section:r.hi]); !exact {
			return section, nil
		}
	}
	return r.lo, nil
}

func (s *audioWindowSource) locateAudioStart(r *audioRead, p segmentPackets) (float64, error) {
	h := s.track.Asset.HLS
	seg := h.Segments[r.lo]
	r.firstPTS = p.audio.start
	if s.track.hlsClockBase != nil || r.measuredVideo {
		return packetElapsed(p.audio.start, r.clockBase, seg.Start), nil
	}
	if p.video.present {
		return seg.Start + p.audio.start - p.video.start, nil
	}
	section, err := s.audioAnchor(r.lo, p.audio)
	if err != nil {
		return 0, err
	}
	at := h.Segments[section].Start
	// Precise EXTINFs identify individual source samples, including every
	// cut inside this window. No further packet probes are needed.
	if elapsed, exact := p.audio.sampleDuration(h.Segments[section:r.lo]); exact {
		if span, exact := p.audio.sampleDuration(h.Segments[r.lo:r.hi]); exact {
			if r.hi == len(h.Segments) {
				r.clipEnd(at + elapsed + span)
			}
			return at + elapsed, nil
		}
	}
	anchor, err := s.sectionOrigin(section)
	if err != nil {
		return 0, err
	}
	if !anchor.HasAudio {
		return 0, errors.New("missing audio section clock")
	}
	position := func(index int, pts float64) float64 {
		return at + packetElapsed(pts, anchor.Audio, h.Segments[index].Start-at)
	}
	firstTime, lastTime := s.seekTimes(*r)
	seed := h.seekBefore(section, r.lo, position(r.lo, p.audio.start), firstTime)
	seek := packetSeek{position: position}
	first, last, err := s.locatePacketWindow(seek, seed, firstTime, lastTime)
	if err != nil {
		return 0, err
	}
	// A short probe already establishes a lower bound. Read to EOF only
	// when the requested samples might actually reach the last packet.
	if last == len(h.Segments)-1 && pcmSample(r.start)+r.samples > pcmSample(position(last, s.probes[last].audio.end)) {
		tail, err := s.inspect(last, true)
		if err != nil {
			return 0, err
		}
		end := position(last, tail.audio.end) - s.probes[first].audio.decodeLead
		if pcmSample(r.start)+r.samples > pcmSample(end) {
			if !tail.audioComplete(h.Segments[last]) {
				return 0, errors.New("incomplete final audio packet span")
			}
			r.clipEnd(end)
		}
	}
	r.selectSegments(h, first, last)
	r.firstPTS = s.probes[first].audio.start
	return position(first, r.firstPTS), nil
}

func (s *audioWindowSource) seekTimes(r audioRead) (float64, float64) {
	first, last := r.at, r.at+r.samples-1
	if s.retry {
		first = max(first, s.padding)
		last = min(last, s.requiredEnd-1)
	}
	return r.start + pcmSeconds(first-r.at), r.start + pcmSeconds(last-r.at)
}

func (r *audioRead) selectSegments(h *HLS, first, last int) {
	r.lo, r.hi = first, last+1
	r.readEnd = max(h.Segments[first].Start+h.Segments[first].Duration, math.Nextafter(h.Segments[last].Start, math.Inf(1)))
}

type packetSeek struct {
	position func(int, float64) float64
	video    bool
}

func (q packetSeek) span(p segmentPackets) packetTimespan {
	if q.video {
		return p.video
	}
	return p.audio
}

func (s *audioWindowSource) locatePacketWindow(q packetSeek, seed int, start, end float64) (int, int, error) {
	first, err := s.roundedSegmentAt(seed, start, q)
	if err != nil {
		return 0, 0, err
	}
	last, err := s.roundedSegmentAt(first, end, q)
	return first, last, err
}

// Coarse video EXTINFs can put the nominal cut several segments away.
// Find the containing video on its packet clock before accounting for
// audio packets that lead or trail the video cut.
func (s *audioWindowSource) placeMuxedSegments(r *audioRead) error {
	h := s.track.Asset.HLS
	section := h.section(r.lo)
	from := section
	if s.track.hlsClockBase == nil {
		from = 0 // An external rendition may inherit the clock across markers.
	}
	var rounding float64
	for _, seg := range h.Segments[from:r.hi] {
		rounding += seg.durationRounding
	}
	if rounding < .5/audioSampleRate {
		return nil
	}
	seed := r.lo
	p, err := s.inspect(seed, false)
	if err != nil {
		if !s.retry || seed == section || !s.canSkipProbe(err) {
			return err
		}
		seed = section
		p, err = s.inspect(seed, false)
		if err != nil {
			return err
		}
	}
	if !p.video.present {
		return nil
	}
	if seed == r.lo && rounding <= p.video.lastDuration/2 {
		// A sub-frame error cannot move the cut beyond the neighboring
		// segments. Embedded audio already has an absolute clock. An
		// external rendition also needs the correct sub-frame trim.
		if s.track.hlsClockBase != nil {
			return nil
		}
		if scale, ok := strings.CutPrefix(p.video.timeBase, "1/"); ok {
			rate, _ := strconv.Atoi(scale)
			elapsed, exact := durationOnGrid(h.Segments[:seed], float64(rate), 0)
			if exact && pcmSample(elapsed) == pcmSample(h.Segments[seed].Start) {
				return nil
			}
		}
	}
	if s.track.hlsClockBase == nil {
		// An external muxed rendition is relative to the video presentation
		// origin of its section. Continuous markers inherit that origin.
		section, err = s.audioAnchor(seed, p.audio)
		if err != nil {
			return err
		}
		origin, err := s.sectionOrigin(section)
		if err != nil {
			return err
		}
		if !origin.HasVideo {
			return errors.New("missing muxed section clock")
		}
		r.clockBase = origin.Video - h.Segments[section].Start
	}
	position := func(index int, pts float64) float64 {
		return packetElapsed(pts, r.clockBase, h.Segments[index].Start)
	}
	firstTime, lastTime := s.seekTimes(*r)
	seed = h.seekBefore(section, seed, position(seed, p.video.start), firstTime)
	q := packetSeek{position: position, video: true}
	first, last, err := s.locatePacketWindow(q, seed, firstTime, lastTime)
	if err != nil {
		return err
	}
	r.selectSegments(h, first, last)
	r.measuredVideo = true
	return nil
}

func (s *audioWindowSource) canSkipProbe(err error) bool {
	return s.ctx.Err() == nil && s.budget.Load() > 0 &&
		!errors.Is(err, errOriginRateLimited) && !errors.Is(err, errAudioInputChanged) && !errors.Is(err, errMediaReadBudget)
}

// On a narrow retry, a readable successor on the same timeline can prove
// that one or more failed probes precede the target. Cap failed lookups
// per attempt because HTTP errors can consume no media-byte budget.
func (s *audioWindowSource) seekSuccessor(index int, target float64, q packetSeek, probeErr error) (int, segmentPackets, error) {
	const maxFailedSeekProbes = 8
	segments := s.track.Asset.HLS.Segments
	for next := index + 1; s.retry && next < len(segments) && !segments[next].Discontinuity; next++ {
		if !s.canSkipProbe(probeErr) || s.failedSeekProbes >= maxFailedSeekProbes {
			break
		}
		s.failedSeekProbes++
		p, err := s.inspect(next, false)
		if err != nil {
			probeErr = err
			continue
		}
		span := q.span(p)
		if span.present && (q.video || p.video.format.Kind == "") && pcmSample(q.position(next, span.start)-target) <= 0 {
			return next, p, nil
		}
		break
	}
	return 0, segmentPackets{}, probeErr
}

// Start on or before the target. Jump over segments whose longest possible
// advertised durations cannot reach it. At an ambiguous cut, measure the
// current endpoint before depending on the availability of its neighbor.
func (s *audioWindowSource) roundedSegmentAt(index int, target float64, q packetSeek) (int, error) {
	segments := s.track.Asset.HLS.Segments
	full := false
	for {
		p, err := s.inspect(index, full)
		if err != nil {
			index, p, err = s.seekSuccessor(index, target, q, err)
			if err != nil {
				return 0, err
			}
		}
		span := q.span(p)
		if !span.present {
			return 0, errors.New("missing packet clock during seek")
		}
		if pcmSample(q.position(index, span.start)-target) > 0 {
			// Audio can precede the first video frame of a muxed section.
			if q.video && (index == 0 || segments[index].Discontinuity) {
				return index, nil
			}
			return 0, errors.New("incomplete media between segments")
		}
		if index+1 == len(segments) || span.lastDuration > 0 && pcmSample(q.position(index, span.end)-target) > 0 {
			return index, nil
		}
		next := index
		latest := q.position(index, span.start)
		for next+1 < len(segments) {
			latest += segments[next].Duration + segments[next].durationRounding + packetSpanPrecision
			if segments[next+1].Discontinuity {
				// A verified marker gives an exact audio position as well as
				// continuity. Reuse it even when rounding makes the cut
				// uncertain, but don't fetch an optional neighbor here.
				pts, continuous, err := s.markerClock(next+1, pcmSample(latest-target) <= 0)
				if err != nil {
					return 0, err
				}
				if !continuous {
					break
				}
				if !q.video {
					latest = q.position(next+1, pts)
				}
			}
			if pcmSample(latest-target) > 0 {
				break
			}
			next++
		}
		if next == index {
			if !p.full {
				full = true
				continue
			}
			if span.lastDuration <= 0 {
				return 0, errors.New("incomplete audio packet endpoint")
			}
			next++
			if segments[next].Discontinuity {
				_, continuous, err := s.markerClock(next, true)
				if err != nil {
					return 0, err
				}
				if !continuous {
					return index, nil
				}
			}
		}
		index, full = next, false
	}
}

func (p packetTimespan) sampleDuration(segments []HLSSegment) (float64, bool) {
	rate, _ := strconv.Atoi(p.format.Rate)
	// A TS muxer can derive EXTINF from the difference of two rounded
	// 90 kHz timestamps. Allow one tick if the sample count is unique.
	var tickError float64
	if p.timeBase == "1/90000" {
		tickError = float64(rate) / 90000
	}
	elapsed, exact := durationOnGrid(segments, float64(rate), tickError)
	if exact && p.format.Codec == "aac" {
		// An interior AAC cut contains whole access units. Milliseconds
		// padded to six decimal places can appear exact on the sample grid.
		frame := math.Round(p.lastDuration * float64(rate))
		if frame == 1024 || frame == 960 {
			frames, ok := durationOnGrid(segments, float64(rate)/frame, tickError/frame)
			exact = ok && pcmSample(frames) == pcmSample(elapsed)
		}
	}
	return elapsed, exact
}

func durationOnGrid(segments []HLSSegment, rate, tickError float64) (float64, bool) {
	if rate <= 0 {
		return 0, false
	}
	var samples int64
	for _, seg := range segments {
		count := seg.Duration * rate
		nearest := math.Round(count)
		tolerance := seg.durationRounding * rate
		if nearest < 1 || tolerance >= .5 {
			return 0, false
		}
		delta := math.Abs(count - nearest)
		if delta > tolerance+1e-6 {
			tolerance += tickError + 1e-6
			if delta > tolerance || 1-delta <= tolerance {
				return 0, false
			}
		}
		samples += int64(nearest)
	}
	return float64(samples) / rate, true
}

func (p segmentPackets) audioComplete(seg HLSSegment) bool {
	return p.full && p.audio.present && p.audio.lastDuration > 0 &&
		seg.Duration-(p.audio.end-p.audio.start) <= seg.durationRounding+packetSpanPrecision
}

// Verify every video-only segment after the last audio packet, including a
// tail at a discontinuity. Missing samples inside the packet span are fatal.
func (s *audioWindowSource) verifyTail(r audioRead, decoded int64) error {
	h := s.track.Asset.HLS
	lead := s.probes[r.lo].audio.decodeLead
	for index := r.hi - 1; index >= r.lo; index-- {
		p, err := s.inspect(index, true)
		if err != nil {
			return err
		}
		seg := h.Segments[index]
		if p.video.format.Kind != "" {
			if err := s.verifyVideo(index, p); err != nil {
				return err
			}
			if !p.audio.present {
				continue
			}
		} else {
			// An audio-only EXTINF may round up. Verify the packet span
			// against its precision plus ffprobe’s microsecond formatting error.
			// The decoder must also reach the measured packet endpoint.
			var rounding float64
			for _, part := range h.Segments[h.section(r.lo):r.hi] {
				rounding += part.durationRounding
			}
			if !p.audioComplete(seg) || r.samples-decoded > pcmSample(rounding+lead) {
				break
			}
		}
		span := packetElapsed(p.audio.end, r.firstPTS, seg.Start-r.start)
		if p.audio.lastDuration > 0 && span > 0 {
			available := pcmSample(span-lead) - r.trim
			if available < r.samples && decoded >= available-1 {
				return nil
			}
		}
		break
	}
	return errors.New("incomplete decoded audio section")
}

// At an interior video cut, the next segment may already own published
// samples. Only omit it after its first packet or a complete video-only
// segment establishes that the shortfall is a gap.
func (s *audioWindowSource) extendAudioTail(r *audioRead, required int64) (bool, error) {
	segments := s.track.Asset.HLS.Segments
	if r.hi == len(segments) || segments[r.hi].Discontinuity {
		return false, nil
	}
	next, err := s.inspect(r.hi, false)
	if err != nil {
		return false, err
	}
	seg := segments[r.hi]
	if !next.audio.present {
		if err := s.verifyVideo(r.hi, next); err != nil {
			return false, err
		}
		return false, nil
	}
	// verifyTail has measured the preceding endpoint. A forward gap
	// between audio-only segments is missing media even if the truncated
	// segment still rounds to its advertised duration.
	left := s.probes[r.hi-1]
	if !left.video.present && packetElapsed(next.audio.start, left.audio.end, 0) > 1.0/audioSampleRate {
		return false, errors.New("incomplete audio between segments")
	}
	start := packetElapsed(next.audio.start, r.firstPTS, seg.Start-r.start)
	if pcmSample(start) >= r.trim+required {
		return false, nil
	}
	r.hi++
	r.readEnd = math.Nextafter(seg.Start, math.Inf(1))
	return true, nil
}

func (s *audioWindowSource) continuousAudio(marker int) (bool, error) {
	left, err := s.inspect(marker-1, true)
	if err != nil {
		return false, err
	}
	a := left.audio
	if a.lastDuration <= 0 || a.format.Codec != "aac" || a.format.Channels == 0 || a.format.Rate == "" {
		return false, nil
	}
	right, err := s.inspect(marker, false)
	if err != nil {
		return false, err
	}
	b := right.audio
	return b.present && a.format == b.format && math.Abs(packetElapsed(b.start, a.end, 0)) <= 1.0/audioSampleRate, nil
}

// Keep decoder overlap across a marker only when the stream format and
// packet clocks continue without a reset.
func (s *audioWindowSource) joinContinuousAudio(reads []audioRead, playbackSegment int) ([]audioRead, error) {
	joined := reads[:1]
	for _, next := range reads[1:] {
		prev := &joined[len(joined)-1]
		if prev.hi == next.lo {
			continuous, err := s.continuousAudio(next.lo)
			if err != nil {
				return nil, err
			}
			if continuous {
				// Use the timestamp origin of the fragment being published.
				if next.lo <= playbackSegment {
					prev.clockBase = next.clockBase
				}
				prev.hi, prev.readEnd = next.hi, next.readEnd
				prev.samples += next.samples
				continue
			}
		}
		joined = append(joined, next)
	}
	return joined, nil
}
