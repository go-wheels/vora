package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/go-wheels/vora/internal/protocol"
)

// Only deterministic input failures are reported as completed jobs.
// A failed upstream read or write must instead be retried by the host.
type rejected string

func (e rejected) Error() string { return string(e) }

type probeHint uint8

const (
	skipProbe probeHint = iota
	probeContainer
	probeRawFrame // A short frame sync word can also occur in ordinary binary data.
)

func sniff(b []byte) (mime string, hint probeHint) {
	switch {
	case bytes.HasPrefix(b, []byte("fLaC")):
		return "audio/flac", probeContainer
	case len(b) >= 12 && (string(b[:4]) == "RIFF" || string(b[:4]) == "RF64") && string(b[8:12]) == "WAVE":
		return "audio/wav", probeContainer
	case len(b) >= 10 && string(b[:3]) == "ID3" && b[3] >= 2 && b[3] <= 4:
		// ID3 is metadata and can even precede a video transport stream.
		return "application/octet-stream", probeContainer
	case len(b) >= 7 && b[0] == 0xff && b[1]&0xf6 == 0xf0 && (b[2]>>2)&15 < 13:
		return "application/octet-stream", probeRawFrame
	case len(b) >= 4 && b[0] == 0xff && b[1]&0xe6 == 0xe2 && b[1]&0x18 != 0x08 &&
		b[2]&0xf0 != 0xf0 && b[2]&0x0c != 0x0c:
		// MPEG audio layer III without an ID3 tag.
		return "application/octet-stream", probeRawFrame
	case len(b) >= 8 && (string(b[4:8]) == "ftyp" || string(b[4:8]) == "moov" || string(b[4:8]) == "mdat"):
		switch string(b[8:min(12, len(b))]) {
		case "avif", "avis":
			return "image/avif", skipProbe
		case "heic", "heix", "mif1":
			return "image/heif", skipProbe
		case "qt  ":
			return "video/quicktime", probeContainer
		}
		return "video/mp4", probeContainer
	case bytes.HasPrefix(b, []byte{0x1a, 0x45, 0xdf, 0xa3}):
		if bytes.Contains(b, []byte("webm")) {
			return "video/webm", probeContainer
		}
		return "video/x-matroska", probeContainer
	case bytes.HasPrefix(b, []byte("FLV\x01")):
		return "video/x-flv", probeContainer
	case len(b) > 376 && b[0] == 0x47 && b[188] == 0x47 && b[376] == 0x47:
		return "video/mp2t", probeContainer
	case bytes.HasPrefix(b, []byte{0, 0, 1, 0xba}):
		return "video/mpeg", probeContainer
	case bytes.HasPrefix(b, []byte{0x30, 0x26, 0xb2, 0x75, 0x8e, 0x66, 0xcf, 0x11}):
		return "video/x-ms-asf", probeContainer
	}
	mime = http.DetectContentType(b)
	if strings.HasPrefix(mime, "video/") || mime == "application/ogg" {
		return mime, probeContainer
	}
	return mime, skipProbe
}

type mediaInfo struct {
	width, height, fps     int
	duration               float64
	audioDuration          float64 // Selected audio track when video drives the presentation.
	videoOffset            float64 // First video frame relative to the input timeline, in seconds.
	sampleRate, channels   int
	videoIndex, audioIndex int // Selected FFprobe streams, excluding attached pictures.
	format                 string
}

func (m mediaInfo) hasAudio() bool { return m.channels > 0 }

func (m mediaInfo) kind() protocol.MediaKind {
	if m.width > 0 {
		return protocol.KindVideo
	}
	if m.hasAudio() {
		return protocol.KindAudio
	}
	return protocol.KindFile
}

// FFprobe reports comma-separated aliases for shared demuxers. Use the
// header only to distinguish members of the confirmed container family.
func (m mediaInfo) mediaMIME(hint string) string {
	format, _, _ := strings.Cut(m.format, ",")
	var subtype string
	switch format {
	case "mov", "mp4", "m4a", "3gp", "3g2", "mj2":
		subtype = "mp4"
		if hint == "video/quicktime" {
			subtype = "quicktime"
		}
	case "matroska", "webm":
		subtype = "x-matroska"
		if hint == "video/webm" || format == "webm" {
			subtype = "webm"
		}
	case "mp3", "mpeg":
		subtype = "mpeg"
	case "mpegts":
		subtype = "mp2t"
	case "flv":
		subtype = "x-flv"
	case "asf":
		subtype = "x-ms-asf"
		if m.kind() == protocol.KindAudio {
			subtype = "x-ms-wma"
		}
	case "aac", "flac", "wav", "ogg", "avi":
		subtype = format
	default:
		return "application/octet-stream"
	}
	return string(m.kind()) + "/" + subtype
}

// Bound the decoder before ffprobe opens a stream, including resolution
// changes after probing. -max_alloc alone only limits single allocations.
const maxPixels = 8192 * 4320

func ratio(v, sep string, fallback float64) float64 {
	a, b, _ := strings.Cut(v, sep)
	n, _ := strconv.ParseUint(a, 10, 32)
	d, _ := strconv.ParseUint(b, 10, 32)
	if n == 0 || d == 0 {
		return fallback
	}
	return float64(n) / float64(d)
}

// Keep the demuxers restricted to self-contained formats. In particular do
// not enable playlists, concat, image sequences, external MOV data references
// or file access. The URL here is always a private, ephemeral loopback address.
func inputArgs(url string) []string {
	return []string{
		"-v", "error", "-max_alloc", "268435456", "-max_streams", "32",
		"-max_pixels", strconv.Itoa(maxPixels),
		"-protocol_whitelist", "http,tcp", "-rw_timeout", "60000000",
		"-format_whitelist", "mov,mp4,m4a,3gp,3g2,mj2,matroska,webm,avi,flv,mpegts,mpeg,ogg,asf,mp3,wav,flac,aac",
		"-threads", "2", "-i", url + "source",
	}
}

func runTool(ctx context.Context, tool string, args []string) ([]byte, error) {
	var data []byte
	err := readTool(ctx, tool, args, func(out io.Reader) error {
		const limit = 2 << 20
		var err error
		data, err = io.ReadAll(io.LimitReader(out, limit+1))
		if len(data) > limit {
			return rejected("output_limit")
		}
		return err
	})
	return data, err
}

// Consumers either read to EOF or stop the tool before waiting, so a full
// stdout pipe can never strand an encoder after a size or parsing failure.
func readTool(ctx context.Context, tool string, args []string, consume func(io.Reader) error) error {
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.Env = []string{"LANG=C"}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	readErr := consume(out)
	if readErr != nil {
		_ = cmd.Cancel()
	}
	err = cmd.Wait()
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	if readErr != nil {
		return readErr
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() > 0 {
		return rejected(tool + "_failed")
	}
	return err
}

func probe(ctx context.Context, url string, needDuration bool) (mediaInfo, error) {
	ctx, stop := context.WithTimeout(ctx, 90*time.Second)
	defer stop()
	args := append(inputArgs(url), "-of", "json", "-show_entries",
		"format=format_name,start_time,duration:stream=index,codec_type,width,height,avg_frame_rate,sample_aspect_ratio,start_time,duration,sample_rate,channels:stream_disposition=attached_pic:stream_side_data=rotation")
	data, err := runTool(ctx, "ffprobe", args)
	if err != nil {
		return mediaInfo{}, err
	}
	m, err := parseProbe(data)
	if err != nil {
		return mediaInfo{}, err
	}
	if m.kind() == protocol.KindVideo && (m.duration == 0 || m.hasAudio() && m.audioDuration == 0) {
		return measureVideo(ctx, url, m)
	}
	// Recordings can lack a duration. ADTS and MP3 without a duration
	// index can report a grossly inaccurate estimate after leading silence.
	if m.kind() != protocol.KindAudio || (m.duration > 0 && m.format != "aac" && m.format != "mp3") {
		return m, nil
	}
	if !needDuration {
		m.duration = 0
		return m, nil
	}
	measured, err := measureAudio(ctx, url)
	if err != nil {
		return mediaInfo{}, err
	}
	// Indexed MP3 duration excludes final encoder padding. Keep that
	// precision when the packet scan agrees to within one Layer III frame.
	if m.format == "mp3" && m.duration > 0 && measured >= m.duration {
		frameSamples := 1152
		if m.sampleRate <= 24000 {
			frameSamples = 576
		}
		if math.Round((measured-m.duration)*float64(m.sampleRate)) <= float64(frameSamples) {
			return m, nil
		}
	}
	m.duration = measured
	return m, nil
}

// Copy the selected packets to the null muxer under the original probe
// deadline. No decoding, temporary files or second scan during transcoding.
func measureAudio(ctx context.Context, url string) (float64, error) {
	args := append([]string{"-nostdin", "-xerror", "-nostats"}, inputArgs(url)...)
	args = append(args, "-map", "0:a:0", "-c:a", "copy", "-progress", "pipe:1", "-f", "null", "-")
	progress, err := runTool(ctx, "ffmpeg", args)
	if err != nil {
		return 0, err
	}
	var micros int64
	for line := range bytes.Lines(progress) {
		key, value, _ := strings.Cut(string(bytes.TrimSpace(line)), "=")
		switch key {
		case "out_time_us":
			micros, err = strconv.ParseInt(value, 10, 64)
		case "progress":
			if value == "end" && err == nil && micros > 0 {
				return float64(micros) / 1e6, nil
			}
			micros = 0
		}
	}
	return 0, rejected("invalid_duration")
}

// A missing duration is distinct from an invalid numeric duration. Some
// audio recordings need a packet scan when neither field is present.
func trackSeconds(stream, container string) (float64, error) {
	if stream == "" || stream == "N/A" {
		stream = container
	}
	if stream == "" || stream == "N/A" {
		return 0, nil
	}
	d, err := strconv.ParseFloat(stream, 64)
	if err == nil && d == 0 && container != "" {
		d, err = strconv.ParseFloat(container, 64)
	}
	if err != nil || d <= 0 || math.IsNaN(d) || math.IsInf(d, 0) {
		return 0, rejected("invalid_duration")
	}
	return d, nil
}

func parseProbe(data []byte) (mediaInfo, error) {
	var details struct {
		Format struct {
			Name     string   `json:"format_name"`
			Start    *float64 `json:"start_time,string"`
			Duration string
		}
		Streams []struct {
			Index         int
			Type          string `json:"codec_type"`
			Width, Height int
			SampleRate    string `json:"sample_rate"`
			Channels      int
			FPS           string   `json:"avg_frame_rate"`
			SAR           string   `json:"sample_aspect_ratio"`
			Start         *float64 `json:"start_time,string"`
			Duration      string
			Disposition   struct {
				Cover int `json:"attached_pic"`
			}
			SideData []struct{ Rotation int } `json:"side_data_list"`
		}
	}
	if json.Unmarshal(data, &details) != nil {
		return mediaInfo{}, rejected("invalid_media")
	}
	m := mediaInfo{format: details.Format.Name}
	var audioDuration, videoDuration string
	for _, s := range details.Streams {
		// Mirror the encoder's first audio track and first non-cover video.
		if s.Type == "audio" && !m.hasAudio() {
			rate, err := strconv.Atoi(s.SampleRate)
			if err != nil || !protocol.ValidAudio(rate, s.Channels) {
				return mediaInfo{}, rejected("invalid_audio")
			}
			m.sampleRate, m.channels, audioDuration = rate, s.Channels, s.Duration
			m.audioIndex = s.Index
		}
		if s.Type != "video" || s.Disposition.Cover != 0 || m.width != 0 {
			continue
		}
		m.width, m.height = int(math.Round(float64(s.Width)*ratio(s.SAR, ":", 1))), s.Height
		if max(s.Width, s.Height, m.width) > 8192 || min(s.Width, s.Height, m.width) < 2 || s.Width*s.Height > maxPixels {
			return mediaInfo{}, rejected("invalid_dimensions")
		}
		for _, side := range s.SideData {
			if side.Rotation%180 != 0 {
				if side.Rotation%90 != 0 {
					return mediaInfo{}, rejected("unsupported_rotation")
				}
				m.width, m.height = m.height, m.width
			}
		}
		m.fps = min(30, max(1, int(math.Round(ratio(s.FPS, "/", 30)))))
		videoDuration = s.Duration
		// FFmpeg subtracts the container start before filtering. Missing
		// timestamps must not turn an absolute TS clock into an offset.
		if s.Start != nil && details.Format.Start != nil {
			m.videoOffset = *s.Start - *details.Format.Start
		}
		m.videoIndex = s.Index
	}
	// In Matroska/WebM the container duration is often the longer track.
	// Never pad audio to it when no separate video duration was provided.
	fallback := details.Format.Duration
	if m.width != 0 && m.hasAudio() && (strings.HasPrefix(m.format, "matroska") || m.format == "webm") {
		fallback = ""
	}
	if m.hasAudio() {
		seconds, err := trackSeconds(audioDuration, fallback)
		if err != nil {
			return mediaInfo{}, err
		}
		if m.width == 0 {
			m.duration = seconds
			return m, nil
		}
		m.audioDuration = seconds
	}
	if m.width != 0 {
		seconds, err := trackSeconds(videoDuration, fallback)
		if err != nil {
			return mediaInfo{}, err
		}
		m.duration = seconds
	}
	return m, nil
}

type variant struct {
	width, height int
	crf, maxKbps  int
}

func ladder(m mediaInfo) []variant {
	if m.kind() == protocol.KindAudio {
		// A single AAC stream has no video dimensions or video bitrate.
		return []variant{{}}
	}
	tiers := [...]variant{
		{854, 480, 22, 700},
		{1280, 720, 20, 1600},
		{1920, 1080, 18, 3500},
	}
	var out []variant
	for i, p := range tiers {
		if m.height > m.width {
			p.width, p.height = p.height, p.width
		}
		f := min(float64(p.width)/float64(m.width), float64(p.height)/float64(m.height))
		// Avoid resampling slide text for a near-duplicate rung (e.g.
		// 1366x768 and 1280x720). The 1080p envelope remains a hard cap.
		if i < len(tiers)-1 && f >= 0.9 {
			f = 1
		}
		// Round to even dimensions for 4:2:0 without upscaling either axis.
		scale := func(n int) int {
			return max(1, min(n/2, int(math.Round(float64(n)*f/2)))) * 2
		}
		p.width, p.height = scale(m.width), scale(m.height)
		out = append(out, p)
		if f >= 1 {
			break
		}
	}
	return out
}

func encodeArgs(url string, m mediaInfo, variants []variant) []string {
	args := append([]string{"-nostdin", "-xerror", "-filter_threads", "2"}, inputArgs(url)...)
	video := m.kind() == protocol.KindVideo
	channels, audioRate := "2", "128k"
	if m.channels == 1 {
		channels, audioRate = "1", "80k"
	}
	for i, v := range variants {
		dest := url + variantDir(i)
		if video {
			args = append(args, "-map", "0:V:0")
		}
		if m.hasAudio() {
			args = append(args, "-map", "0:a:0", "-c:a", "aac", "-profile:a", "aac_low", "-ac", channels, "-ar", "48000", "-b:a", audioRate)
			if video {
				// Align to the first picture, trimming early audio or filling
				// a late start with silence. Bound padding and trim excess
				// audio explicitly: the HLS muxer can queue it past video EOF.
				first := math.Round(m.videoOffset * float64(m.sampleRate))
				filter := fmt.Sprintf("aresample=48000:first_pts=%.0f,asetpts=PTS-STARTPTS,"+
					"apad=whole_dur=%.6f,atrim=end=%.6f", first, m.duration, m.duration)
				// TS cannot signal AAC priming. Drop only the encoder's
				// leading packet so playback starts at the first video frame.
				args = append(args, "-af", filter, "-shortest", "-bsf:a", "noise=drop=not(n)")
			}
		}
		args = append(args, "-map_metadata", "-1", "-map_chapters", "-1")
		if video {
			// Downscale after dropping excess frames. Capped CRF spends
			// fewer bits on static slides and gives motion a 2 s VBV buffer.
			args = append(args,
				"-vf", fmt.Sprintf("setpts=PTS-STARTPTS,fps=%d,scale=%d:%d:flags=lanczos,setsar=1", m.fps, v.width, v.height),
				"-c:v", "libx264", "-pix_fmt", "yuv420p", "-profile:v", "high", "-level:v", "4.0",
				"-preset", "veryfast", "-threads:v", "2", "-crf", strconv.Itoa(v.crf),
				// Keep fine strokes and colored annotations legible against flat backgrounds.
				"-aq-strength", "0.7", "-chromaoffset", "-2",
				"-maxrate", fmt.Sprintf("%dk", v.maxKbps), "-bufsize", fmt.Sprintf("%dk", 2*v.maxKbps),
				// hls.js anchors playback to the earliest DTS. Reordered
				// frames would leave a gap before the first visible frame.
				"-bf", "0", "-g", strconv.Itoa(segmentSeconds*m.fps), "-flags", "+cgop", "-sc_threshold", "0")
			if m.fps < 20 {
				// At 1 fps encoder lookahead can outlast the muxer's default
				// 10 s queue and flush audio into the previous segment.
				args = append(args, "-max_interleave_delta", "30000000")
			}
		}
		args = append(args,
			"-f", "hls", "-hls_time", strconv.Itoa(segmentSeconds), "-hls_playlist_type", "vod", "-hls_flags", "independent_segments",
			"-method", "PUT", "-hls_segment_filename", dest+segmentPattern, dest+protocol.VariantPlaylist)
	}
	if !video {
		return args
	}
	cover := variants[0]
	return append(args, "-map", "0:V:0", "-map_metadata", "-1", "-map_chapters", "-1", "-vf", fmt.Sprintf("scale=%d:%d,setsar=1", cover.width, cover.height),
		"-c:v", "mjpeg", "-frames:v", "1", "-q:v", "3", "-threads:v", "1", "-f", "image2pipe", "pipe:1")
}
