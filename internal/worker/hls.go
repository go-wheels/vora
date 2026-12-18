package worker

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/go-wheels/vora/internal/protocol"
)

const playlistMIME = "application/vnd.apple.mpegurl"
const segmentSeconds = 6
const segmentPattern = "%06d.ts"

func variantDir(i int) string { return fmt.Sprintf("v%d/", i) }

type variantOutput struct {
	playlist     []byte
	segmentBytes map[int]int
}

type hlsSink struct {
	prefix     string
	put        upload
	outputs    []variantOutput
	total      int64
	maxSeconds durationLimit
}

func (s *hlsSink) receive(ctx context.Context, index int, file string, data []byte) error {
	if index < 0 || index >= len(s.outputs) {
		return rejected("invalid_variant")
	}
	output := &s.outputs[index]
	// Separate HTTP connections can deliver the playlist before the last TS.
	// Validate completeness only after the relay has drained all handlers.
	if file == protocol.VariantPlaylist {
		if output.playlist != nil || len(data) == 0 {
			return rejected("invalid_playlist")
		}
		// FFmpeg rounds the longest segment to zero for sub-second clips.
		// Keep the actual EXTINF duration, but give players a usable target.
		output.playlist = bytes.Replace(data, []byte("#EXT-X-TARGETDURATION:0"), []byte("#EXT-X-TARGETDURATION:1"), 1)
		return nil
	}
	// ParseVariantFile has already checked the six-digit filename.
	number, err := strconv.Atoi(strings.TrimSuffix(file, ".ts"))
	if err != nil || output.segmentBytes[number] != 0 || len(data) == 0 || len(data)%188 != 0 || data[0] != 0x47 {
		return rejected("invalid_segment")
	}
	// Bound PUTs even when the container reports an incorrect duration.
	if s.maxSeconds > 0 && number > int(s.maxSeconds)/segmentSeconds {
		return rejected("duration_limit")
	}
	if err := s.put(ctx, s.prefix+variantDir(index)+file, "video/mp2t", data); err != nil {
		return err
	}
	if output.segmentBytes == nil {
		output.segmentBytes = make(map[int]int)
	}
	output.segmentBytes[number] = len(data)
	s.total += int64(len(data))
	return nil
}

// Match the complete playlist to acknowledged uploads in both directions:
// a missing upload or an omitted tail segment must both prevent publication.
func (v variantOutput) validate(limit durationLimit) (durations []int64, err error) {
	text := strings.TrimSpace(string(v.playlist))
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if !strings.HasPrefix(text, "#EXTM3U\n") || !strings.HasSuffix(text, "\n#EXT-X-ENDLIST") {
		return nil, rejected("invalid_playlist")
	}
	var duration, total float64
	durations = make([]int64, 0, len(v.segmentBytes))
	for line := range strings.SplitSeq(text, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.Contains(line, "URI="):
			return nil, rejected("external_reference")
		case strings.HasPrefix(line, "#EXTINF:"):
			if duration != 0 {
				return nil, rejected("invalid_playlist")
			}
			seconds, _, _ := strings.Cut(line[8:], ",")
			duration, err = strconv.ParseFloat(seconds, 64)
			if err != nil || !(duration >= 0.001 && duration <= 2*segmentSeconds) {
				return nil, rejected("invalid_playlist")
			}
		case strings.HasPrefix(line, "#") || line == "":
			continue
		default:
			i := len(durations)
			if v.segmentBytes[i] == 0 || line != fmt.Sprintf(segmentPattern, i) || duration == 0 {
				return nil, rejected("invalid_playlist")
			}
			total += duration
			durations = append(durations, int64(math.Round(duration*1e6)))
			duration = 0
		}
	}
	if len(durations) == 0 || len(durations) != len(v.segmentBytes) || duration != 0 {
		return nil, rejected("invalid_playlist")
	}
	if limit.exceeded(total) {
		return nil, rejected("duration_limit")
	}
	return durations, nil
}

// RFC 8216 §4.1 measures peaks over 0.5–1.5 target durations. FFmpeg
// emits full segments (within one AAC frame) except for the tail. Only
// a short tail needs a pair, as averaging two eligible segments cannot
// exceed the larger individual rate.
func (v variantOutput) bandwidth(durations []int64) (peak, average int64) {
	const halfTarget = segmentSeconds * 1e6 / 2
	rate := func(size, micros int64) int64 {
		return int64(math.Ceil(float64(size) * 8e6 / float64(micros)))
	}
	var totalBytes, totalMicros int64
	for i, micros := range durations {
		size := int64(v.segmentBytes[i])
		totalBytes += size
		totalMicros += micros
		if micros < halfTarget && i > 0 {
			micros += durations[i-1]
			size += int64(v.segmentBytes[i-1])
		}
		if micros >= halfTarget && micros <= 3*halfTarget {
			peak = max(peak, rate(size, micros))
		}
	}
	average = rate(totalBytes, totalMicros)
	if peak == 0 {
		peak = average // A short clip can end before the first half-target.
	}
	return peak, average
}

func (h handler) transcode(ctx context.Context, src source, version string, m mediaInfo, put upload) (int64, error) {
	variants := ladder(m)
	s := hlsSink{prefix: protocol.VODPrefix(version), put: put, maxSeconds: h.maxSeconds,
		outputs: make([]variantOutput, len(variants))}
	var cover []byte
	err := relay(ctx, src, s.receive, func(ctx context.Context, url string) error {
		var err error
		var levels loudness
		if m.hasAudio() {
			levels, err = measureLoudness(ctx, url, m, h.maxSeconds)
			if err != nil {
				return err
			}
		}
		cover, err = runTool(ctx, "ffmpeg", encodeArgs(url, m, variants, levels))
		return err
	})
	if err != nil {
		return 0, err
	}
	master, err := s.master(variants, m.hasAudio())
	if err != nil {
		return 0, err
	}
	if m.kind() == protocol.KindVideo {
		if !bytes.HasPrefix(cover, []byte{0xff, 0xd8}) || !bytes.HasSuffix(cover, []byte{0xff, 0xd9}) {
			return 0, rejected("invalid_cover")
		}
		if err := put(ctx, protocol.CoverKey(version), "image/jpeg", cover); err != nil {
			return 0, err
		}
		s.total += int64(len(cover))
	}
	for i, output := range s.outputs {
		name := variantDir(i) + protocol.VariantPlaylist
		if err := put(ctx, s.prefix+name, playlistMIME, output.playlist); err != nil {
			return 0, err
		}
		s.total += int64(len(output.playlist))
	}
	if err := put(ctx, s.prefix+protocol.MasterPlaylist, playlistMIME, master); err != nil {
		return 0, err
	}
	return s.total + int64(len(master)), nil
}

func (s *hlsSink) master(variants []variant, audio bool) ([]byte, error) {
	var master strings.Builder
	master.WriteString("#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-INDEPENDENT-SEGMENTS\n")
	var timeline []int64
	for i, v := range variants {
		durations, err := s.outputs[i].validate(s.maxSeconds)
		if err != nil {
			return nil, err
		}
		// All variants use the same frame rate and forced GOP boundaries.
		// Segment counts alone cannot establish safe adaptation points.
		if i > 0 && !slices.Equal(timeline, durations) {
			return nil, rejected("unaligned_variants")
		}
		timeline = durations
		name := variantDir(i) + protocol.VariantPlaylist
		peak, average := s.outputs[i].bandwidth(durations)
		fmt.Fprintf(&master, "#EXT-X-STREAM-INF:BANDWIDTH=%d,AVERAGE-BANDWIDTH=%d", peak, average)
		var codecs []string
		if v.width > 0 {
			fmt.Fprintf(&master, ",RESOLUTION=%dx%d", v.width, v.height)
			codecs = append(codecs, "avc1.640028")
		}
		if audio {
			codecs = append(codecs, "mp4a.40.2")
		}
		fmt.Fprintf(&master, ",CODECS=\"%s\"\n%s\n", strings.Join(codecs, ","), name)
	}
	return []byte(master.String()), nil
}
