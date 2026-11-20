package dublift

import (
	"encoding/json"
	"errors"
	"math"
	"strconv"
)

// Only the rendition's presentation origins survive a read. Coverage, packet
// endpoints and all bytes used by a decoder must be verified in its attempt.
type audioSectionOrigin struct {
	Audio, Video       float64
	HasAudio, HasVideo bool
	Format             audioFormat
	FrameSamples       int
}

func (s *audioWindowSource) sectionKey(section int) string {
	t := s.track
	return "audio-clock:" + t.Asset.ID + ":" + t.Asset.HLS.clockID + ":" + t.Selector + ":" + strconv.Itoa(section)
}

func (s *audioWindowSource) sectionOrigin(section int) (audioSectionOrigin, error) {
	var origin audioSectionOrigin
	data, err := s.clocks.get(s.sectionKey(section), func() ([]byte, error) {
		p, err := s.inspect(section, false)
		if err != nil {
			return nil, err
		}
		if !p.audio.present && !p.video.present {
			return nil, errors.New("missing section presentation clock")
		}
		rate, _ := strconv.Atoi(p.audio.format.Rate)
		return json.Marshal(audioSectionOrigin{
			Audio: p.audio.start, Video: p.video.start, HasAudio: p.audio.present, HasVideo: p.video.present,
			Format: p.audio.format, FrameSamples: int(math.Round(p.audio.lastDuration * float64(rate))),
		})
	})
	if err == nil {
		err = json.Unmarshal(data, &origin)
	}
	return origin, err
}

// At a reset the playlist supplies the new origin. Continuous AAC markers
// inherit the earlier clock. Look up the resolved marker as well as its PTS so
// adjacent fragments need neither its media nor another search through history.
func (s *audioWindowSource) audioAnchor(index int, audio packetTimespan) (int, error) {
	h := s.track.Asset.HLS
	section := h.section(index)
	if section == 0 {
		return 0, nil
	}
	if elapsed, exact := audio.sampleDuration(h.Segments[:section]); exact && pcmSample(elapsed) == pcmSample(h.Segments[section].Start) {
		return section, nil
	}
	data, err := s.clocks.get(s.sectionKey(section)+":anchor", func() ([]byte, error) {
		anchor, err := s.findAudioAnchor(section)
		if err != nil {
			return nil, err
		}
		return []byte(strconv.Itoa(anchor)), nil
	})
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(string(data))
}

// A marker's two packet clocks establish whether it can be crossed during a
// seek. Keep that decision with the playlist. Decoding across a marker still
// verifies both resources in the current attempt.
func (s *audioWindowSource) markerClock(marker int, allowProbe bool) (float64, bool, error) {
	key := s.sectionKey(marker) + ":join"
	var data []byte
	var err error
	if allowProbe {
		data, err = s.clocks.get(key, func() ([]byte, error) {
			continuous, err := s.continuousAudio(marker)
			if err != nil && s.canSkipProbe(err) {
				// A missing predecessor tail is optional if the two adjacent
				// section origins rule out continuity even at EXTINF precision.
				h := s.track.Asset.HLS
				prev := h.section(marker - 1)
				right, rightErr := s.sectionOrigin(marker)
				if rightErr != nil {
					return nil, rightErr
				}
				left, leftErr := s.sectionOrigin(prev)
				if leftErr != nil {
					return nil, leftErr
				}
				if !right.matches(left, h.Segments[prev:marker]) {
					continuous, err = false, nil
				}
			}
			if err != nil {
				return nil, err
			}
			if !continuous {
				return []byte("reset"), nil
			}
			return []byte(strconv.FormatFloat(s.probes[marker].audio.start, 'g', -1, 64)), nil
		})
	} else {
		data, _ = s.clocks.lookup(key)
	}
	if err != nil || len(data) == 0 || string(data) == "reset" {
		return 0, false, err
	}
	pts, err := strconv.ParseFloat(string(data), 64)
	return pts, err == nil, err
}

func (s *audioWindowSource) findAudioAnchor(section int) (int, error) {
	segments := s.track.Asset.HLS.Segments
	markers := []int{0}
	for i := 1; i < section; i++ {
		if segments[i].Discontinuity {
			markers = append(markers, i)
		}
	}
	// Verify the local join even when a small reset happens to lie within
	// the accumulated EXTINF error. A cached predecessor resolves it exactly.
	_, continuous, err := s.markerClock(section, true)
	if err != nil || !continuous {
		return section, err
	}
	prev := markers[len(markers)-1]
	if prev == 0 {
		return 0, nil
	}
	if data, ok := s.clocks.lookup(s.sectionKey(prev) + ":anchor"); ok {
		return strconv.Atoi(string(data))
	}
	// Only skip a run whose advertised durations each determine a unique
	// AAC frame count. A short final cut before a reset may be ambiguous
	// even when all cuts on the new timeline are precise.
	target, err := s.sectionOrigin(section)
	if err != nil {
		return 0, err
	}
	markers = append(markers, section)
	last := len(markers) - 1
	first := last
	frameRate := target.frameRate()
	for first > 0 {
		parts := segments[markers[first-1]:markers[first]]
		if _, exact := durationOnGrid(parts, frameRate, frameRate*packetClockTolerance); !exact {
			break
		}
		first--
	}

	candidate := last
	if last-first > 4 {
		// Find the earliest compatible marker in the measured run. If a
		// historical probe is unavailable, the local join checks below
		// must still establish a reset or reach a verified predecessor.
		matches := func(i int) (bool, error) {
			from := markers[i]
			origin, err := s.sectionOrigin(from)
			if err != nil {
				if s.canSkipProbe(err) {
					return false, nil
				}
				return false, err
			}
			return origin.FrameSamples == target.FrameSamples && target.matches(origin, segments[from:section]), nil
		}
		ok, err := matches(first)
		if err != nil {
			return 0, err
		}
		if ok {
			candidate = first
		} else {
			lo, hi := first, last
			for hi-lo > 1 {
				mid := lo + (hi-lo)/2
				ok, err := matches(mid)
				if err != nil {
					return 0, err
				}
				if ok {
					hi = mid
				} else {
					lo = mid
				}
			}
			candidate = hi
		}
	}
	// The join at section was already checked. Coarse clocks need each
	// intervening join verified once; a cached predecessor ends the walk.
	for i := min(candidate, last-1); i > 0; i-- {
		marker := markers[i]
		if data, ok := s.clocks.lookup(s.sectionKey(marker) + ":anchor"); ok {
			return strconv.Atoi(string(data))
		}
		_, ok, err := s.markerClock(marker, true)
		if err != nil || !ok {
			return marker, err
		}
	}
	return 0, nil
}

const packetClockTolerance = 1./90000 + packetSpanPrecision

// Only audio-only AAC playlists describe durations on the access-unit grid.
func (origin audioSectionOrigin) frameRate() float64 {
	rate, _ := strconv.Atoi(origin.Format.Rate)
	if origin.HasVideo || origin.Format.Codec != "aac" || origin.FrameSamples <= 0 {
		return 0
	}
	return float64(rate) / float64(origin.FrameSamples)
}

// Compare the two presentation clocks with the elapsed time permitted by
// EXTINF. AAC access units also constrain the phase at the later marker.
func (target audioSectionOrigin) matches(origin audioSectionOrigin, segments []HLSSegment) bool {
	if !origin.HasAudio || origin.Format != target.Format || origin.HasVideo != target.HasVideo {
		return false
	}
	end := segments[len(segments)-1]
	expected := end.Start + end.Duration - segments[0].Start
	tolerance := packetSpanPrecision
	for _, seg := range segments {
		tolerance += seg.durationRounding
	}
	rate, _ := strconv.Atoi(target.Format.Rate)
	if target.FrameSamples > 0 && target.FrameSamples == origin.FrameSamples && rate > 0 {
		frameRate := float64(rate) / float64(target.FrameSamples)
		tick := packetClockTolerance
		elapsed := packetElapsed(target.Audio, origin.Audio, expected)
		if math.Abs(elapsed-math.Round(elapsed*frameRate)/frameRate) > tick {
			return false
		}
		if !target.HasVideo {
			if duration, exact := durationOnGrid(segments, frameRate, frameRate*tick); exact {
				return math.Abs(elapsed-duration) <= tick
			}
		}
	}
	start, stop := origin.Audio, target.Audio
	if target.HasVideo {
		start, stop = origin.Video, target.Video
	}
	return math.Abs(packetElapsed(stop, start, expected)-expected) <= tolerance
}

// When the nominal seed starts late, work backwards from its measured clock.
// The shortest possible EXTINFs identify a nearby seed on or before the cut.
func (h *HLS) seekBefore(section, seed int, latest, target float64) int {
	for seed > section && pcmSample(latest-target) > 0 {
		seed--
		seg := h.Segments[seed]
		latest -= seg.Duration - seg.durationRounding - packetSpanPrecision
	}
	return seed
}
