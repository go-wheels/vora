package worker

import (
	"bufio"
	"context"
	"io"
	"math"
	"strconv"
	"strings"
)

// Scan both tracks in one demuxing pass under the probe deadline. Never
// retain the packet list or decode frames to determine their presentation span.
func measureVideo(ctx context.Context, url string, m mediaInfo) (mediaInfo, error) {
	args := append(inputArgs(url), "-show_entries", "packet=stream_index,pts_time,duration_time:packet_side_data=", "-of", "csv=p=0")
	err := readTool(ctx, "ffprobe", args, func(out io.Reader) error {
		return m.readTimeline(out)
	})
	return m, err
}

type trackSpan struct {
	first, end float64
	seen       bool
}

func (m *mediaInfo) readTimeline(out io.Reader) error {
	var video, audio trackSpan
	lines := bufio.NewScanner(out)
	for lines.Scan() {
		line := strings.TrimSpace(lines.Text())
		if line == "" {
			continue
		}
		index, rest, _ := strings.Cut(line, ",")
		i, err := strconv.Atoi(index)
		if err != nil {
			return rejected("invalid_duration")
		}
		var track *trackSpan
		switch {
		case i == m.videoIndex:
			track = &video
		case m.hasAudio() && i == m.audioIndex:
			track = &audio
		default:
			continue
		}
		pts, rest, _ := strings.Cut(rest, ",")
		dur, _, _ := strings.Cut(rest, ",")
		start, err := strconv.ParseFloat(pts, 64)
		if err != nil || math.IsNaN(start) || math.IsInf(start, 0) {
			return rejected("invalid_duration")
		}
		length, err := strconv.ParseFloat(dur, 64)
		if dur == "N/A" {
			// A recorder may only timestamp frames. Estimate the final
			// frame width without using frame count for variable-rate video.
			length = 0
			if track == &video {
				length = 1 / float64(m.fps)
			}
		} else if err != nil || !(length >= 0) {
			return rejected("invalid_duration")
		}
		// B-frames arrive in decode order, not presentation order.
		if !track.seen {
			*track = trackSpan{first: start, end: start + length, seen: true}
		} else {
			track.first = min(track.first, start)
			track.end = max(track.end, start+length)
		}
	}
	if err := lines.Err(); err != nil {
		return err
	}
	m.duration = video.end - video.first
	m.audioDuration = audio.end - audio.first
	if m.duration <= 0 || math.IsInf(m.duration, 0) || m.hasAudio() && (m.audioDuration <= 0 || math.IsInf(m.audioDuration, 0)) {
		return rejected("invalid_duration")
	}
	return nil
}
