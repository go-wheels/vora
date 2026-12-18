package worker

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
)

// Measure exactly the mix that reaches the AAC encoder, including any
// downmix and the part of the first audio track visible on the video timeline.
func (m mediaInfo) audioFilter() string {
	layout := "stereo"
	if m.channels == 1 {
		layout = "mono"
	}
	filter := "aresample=48000:osf=fltp:ochl=" + layout
	if m.width > 0 {
		// first_pts uses input samples. Trim early audio or fill a late
		// start, then bound both padding and excess audio at picture EOF.
		first := math.Round(m.videoOffset * float64(m.sampleRate))
		filter += fmt.Sprintf(":first_pts=%.0f,asetpts=PTS-STARTPTS,apad=whole_dur=%.6f,atrim=end=%.6f",
			first, m.duration, m.duration)
	}
	return filter
}

type loudness struct {
	integrated float64 // LUFS, with mono compensated for stereo playback
	peak       float64 // linear true-peak amplitude
	blocks     int     // complete 100 ms blocks before analysis padding
}

func measureLoudness(ctx context.Context, url string, m mediaInfo, limit durationLimit) (loudness, error) {
	// The first 100 ms flushes the last partial block. A second, peak-only
	// block drains the true-peak oversampler's delay at a block boundary.
	filter := m.audioFilter() + ",apad=pad_dur=0.2,ebur128=metadata=1:peak=true:dualmono=1,ametadata=print:file=-"
	args := append([]string{"-nostdin", "-xerror", "-filter_threads", "2"}, inputArgs(url)...)
	args = append(args, "-map", "0:a:0", "-af", filter, "-f", "null", "-")
	var levels loudness
	err := readTool(ctx, "ffmpeg", args, func(out io.Reader) error {
		return levels.read(out, limit)
	})
	return levels, err
}

// Stream the meter output: a long course produces many MiB of metadata.
func (l *loudness) read(out io.Reader, limit durationLimit) error {
	lines := bufio.NewScanner(out)
	var blocks, peaks int
	var latest float64
	for lines.Scan() {
		key, value, _ := strings.Cut(lines.Text(), "=")
		if key != "lavfi.r128.I" && key != "lavfi.r128.true_peak" {
			continue
		}
		v, err := strconv.ParseFloat(value, 64)
		if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
			return rejected("ffmpeg_failed")
		}
		if key == "lavfi.r128.I" {
			l.integrated, latest = latest, v // ignore the peak-only block
			blocks++
			// Bound this pass even for recordings without a duration header.
			if limit.exceeded(float64(blocks-2) / 10) {
				return rejected("duration_limit")
			}
		} else {
			if v < 0 {
				return rejected("ffmpeg_failed")
			}
			l.peak = max(l.peak, v)
			peaks++
		}
	}
	if err := lines.Err(); err != nil {
		return err
	}
	if blocks < 2 || peaks != blocks {
		return rejected("ffmpeg_failed")
	}
	l.blocks = blocks - 2
	return nil
}

func (l loudness) normalization() string {
	// Use one gain for the whole lesson. Silence and clips shorter than
	// the 400 ms integration window must never be boosted.
	gain := 0.0
	if l.blocks >= 4 && l.integrated > -45 {
		gain = min(-18-l.integrated, 18)
	}
	filter := fmt.Sprintf("volume=%.3fdB", gain)
	const ceiling = 0.794328 // -2 dBTP
	if l.peak*math.Pow(10, gain/20) > ceiling {
		// Limit intersample peaks at 4x. Disable automatic makeup gain
		// and compensate the lookahead to keep the audio aligned.
		filter += fmt.Sprintf(",aresample=192000,alimiter=limit=%.6f:level=false:latency=true:attack=5:release=80,aresample=48000", ceiling)
	}
	return filter
}
