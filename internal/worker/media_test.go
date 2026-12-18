package worker

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-wheels/vora/internal/protocol"
)

func memory(data []byte) source {
	return source{int64(len(data)), func(ctx context.Context, start, end int64) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(data[start:end])), nil
	}}
}

func TestVideoLadder(t *testing.T) {
	for _, tc := range []struct {
		w, h int
		want [][2]int
	}{
		{641, 359, [][2]int{{640, 358}}},
		{854, 480, [][2]int{{854, 480}}},
		{1024, 768, [][2]int{{640, 480}, {1024, 768}}},
		{1280, 800, [][2]int{{768, 480}, {1280, 800}}},
		{1366, 768, [][2]int{{854, 480}, {1366, 768}}},
		{1600, 900, [][2]int{{854, 480}, {1280, 720}, {1600, 900}}},
		{3840, 2160, [][2]int{{854, 480}, {1280, 720}, {1920, 1080}}},
		{1080, 1920, [][2]int{{480, 854}, {720, 1280}, {1080, 1920}}},
		{1920, 1200, [][2]int{{768, 480}, {1152, 720}, {1728, 1080}}},
	} {
		var got [][2]int
		for _, v := range ladder(mediaInfo{width: tc.w, height: tc.h}) {
			got = append(got, [2]int{v.width, v.height})
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%dx%d: got %v, want %v", tc.w, tc.h, got, tc.want)
		}
	}
}

func TestCourseRateControl(t *testing.T) {
	m := mediaInfo{width: 1920, height: 1080, fps: 25, channels: 1, sampleRate: 44100, duration: 8}
	args := encodeArgs("http://localhost/", m, ladder(m), loudness{})
	for flag, want := range map[string]string{
		"-b:v":     "",
		"-crf":     "22 20 18",
		"-maxrate": "700k 1600k 3500k",
		"-bufsize": "1400k 3200k 7000k",
		"-b:a":     "80k 80k 80k",
	} {
		var values []string
		for i, arg := range args {
			if arg == flag {
				values = append(values, args[i+1])
			}
		}
		if got := strings.Join(values, " "); got != want {
			t.Errorf("%s: got %q, want %q", flag, got, want)
		}
	}
}

func TestVerification(t *testing.T) {
	data := []byte("#EXTM3U\nhttps://invalid.example/track.ts\n")
	src := memory(data)
	var result protocol.Result
	if err := (handler{}).process(t.Context(), protocol.Task{Kind: "verify"}, src, nil, &result); err != nil {
		t.Fatal(err)
	}
	if result.Kind != protocol.KindFile || result.SHA256 != fmt.Sprintf("%x", sha256.Sum256(data)) || result.Secret == "" || result.Size != src.size {
		t.Fatalf("unexpected attachment %+v", result)
	}
	nonce := bytes.Repeat([]byte{0x12}, 32)
	m := hmac.New(sha256.New, nonce)
	m.Write(data)
	task := protocol.Task{Kind: "prove", Nonce: hex.EncodeToString(nonce), Proof: hex.EncodeToString(m.Sum(nil))}
	if err := (handler{}).process(t.Context(), task, src, nil, &result); err != nil || !result.Valid {
		t.Errorf("proof rejected: %v", err)
	}
	data[0] ^= 1
	if err := (handler{}).process(t.Context(), task, src, nil, &result); err != nil || result.Valid {
		t.Errorf("changed file accepted: %v", err)
	}
}

func fixture(t *testing.T, ctx context.Context, size string, fps int, audio, rotate bool, duration string) source {
	t.Helper()
	run := func(args ...string) {
		t.Helper()
		out, err := exec.CommandContext(ctx, "ffmpeg", append([]string{"-v", "error", "-nostdin"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	path := filepath.Join(t.TempDir(), "input.mp4")
	args := []string{"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=s=%s:r=%d", size, fps)}
	if audio {
		args = append(args, "-f", "lavfi", "-i", "sine=f=440:r=48000", "-c:a", "aac")
	}
	run(append(args, "-t", duration, "-c:v", "libx264", "-preset", "ultrafast", path)...)
	if rotate {
		rotated := filepath.Join(t.TempDir(), "rotated.mp4")
		help, _ := exec.CommandContext(ctx, "ffmpeg", "-hide_banner", "-h", "full").Output()
		if bytes.Contains(help, []byte("-display_rotation")) {
			run("-display_rotation:v:0", "90", "-i", path, "-c", "copy", rotated)
		} else {
			run("-i", path, "-c", "copy", "-metadata:s:v:0", "rotate=90", rotated)
		}
		path = rotated
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return memory(data)
}

// Probe each TS independently. A continuous decode can hide missing audio
// after a seek or a timestamp gap at the first frame.
func segmentStart(t *testing.T, ctx context.Context, data []byte, fps int, audio, first bool) [2]int64 {
	t.Helper()
	cmd := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-f", "mpegts", "-show_entries",
		"stream=codec_name,profile,level,pix_fmt,r_frame_rate,sample_rate,channels,start_pts:packet=stream_index,dts,pts,flags", "-of", "json", "-i", "pipe:0")
	cmd.Stdin = bytes.NewReader(data)
	out, err := cmd.Output()
	var info struct {
		Streams []struct {
			Codec      string `json:"codec_name"`
			Profile    string
			Level      int
			PixelFmt   string `json:"pix_fmt"`
			FPS        string `json:"r_frame_rate"`
			SampleRate string `json:"sample_rate"`
			Channels   int
			Start      *int64 `json:"start_pts"`
		}
		Packets []struct {
			Index    int `json:"stream_index"`
			DTS, PTS *int64
			Flags    string
		}
	}
	want := 1
	if audio {
		want++
	}
	if err != nil || json.Unmarshal(out, &info) != nil || len(info.Streams) != want {
		t.Fatalf("cannot probe expected streams: %v", err)
	}
	v := info.Streams[0]
	if v.Codec != "h264" || v.Profile != "High" || v.Level != 40 || v.PixelFmt != "yuv420p" ||
		v.FPS != fmt.Sprintf("%d/1", fps) || v.Start == nil {
		t.Fatalf("unexpected video stream: %+v", v)
	}
	// hls.js uses the earliest DTS as time zero. TS itself can start at a
	// nonzero offset, but no priming or reordered packet may precede the IDR.
	for len(info.Packets) > 0 && info.Packets[0].Index != 0 {
		info.Packets = info.Packets[1:]
	}
	if len(info.Packets) == 0 {
		t.Fatal("missing video packets")
	}
	p := info.Packets[0]
	if p.DTS == nil || p.PTS == nil || *p.DTS != *v.Start || *p.PTS != *v.Start || !strings.Contains(p.Flags, "K") {
		t.Errorf("expected first video packet to be a keyframe with DTS = PTS = %d", *v.Start)
	}
	start := [2]int64{*v.Start}
	if audio {
		a := info.Streams[1]
		if a.Codec != "aac" || a.Profile != "LC" || a.SampleRate != "48000" || a.Channels != 1 || a.Start == nil {
			t.Fatalf("unexpected audio stream: %+v", a)
		}
		start[1] = *a.Start
		// Later segment boundaries need not fall on a 1024-sample AAC frame.
		if skew := math.Abs(float64(*a.Start-*v.Start)) / 90000; skew > 0.05 || first && skew != 0 {
			t.Errorf("audio and video start %.6fs apart", skew)
		}
	}
	return start
}

func TestFFmpeg(t *testing.T) {
	if testing.Short() {
		t.Skip("external encoder integration")
	}
	for _, tool := range []string{"ffprobe", "ffmpeg"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " unavailable")
		}
	}
	t.Run("video_loudness", checkVideoLoudness)
	for _, tc := range []struct {
		videoDelay, audioDelay string
		toneStart              float64
	}{
		{"0.25", "0", 0.25},
		{"0", "0.25", 0.75},
	} {
		t.Run("offset_video_"+tc.videoDelay+"_audio_"+tc.audioDelay, func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
			defer stop()
			// Put a tone half a second into the audio track. Its position
			// relative to the first picture must survive normalization.
			input, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin",
				"-itsoffset", tc.videoDelay, "-f", "lavfi", "-i", "testsrc2=s=320x180:r=24:d=2",
				"-itsoffset", tc.audioDelay, "-f", "lavfi", "-i", "sine=r=44100:d=1.5,volume='if(eq(n,32),7,0.4)':eval=frame,adelay=500",
				"-c:v", "libx264", "-c:a", "pcm_s16le", "-f", "matroska", "pipe:1").Output()
			if err != nil {
				t.Fatal(err)
			}
			var ts []byte
			put := func(_ context.Context, key, _ string, data []byte) error {
				if strings.HasSuffix(key, ".ts") {
					ts = bytes.Clone(data)
				}
				return nil
			}
			task := protocol.Task{Kind: "transcode", MediaKind: protocol.KindVideo, Version: strings.Repeat("a", 32)}
			if err := (handler{}).process(ctx, task, memory(input), put, &protocol.Result{}); err != nil {
				t.Fatal(err)
			}
			segmentStart(t, ctx, ts, 24, true, true)
			cmd := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-i", "pipe:0", "-vn", "-ac", "1", "-ar", "8000", "-f", "u8", "pipe:1")
			cmd.Stdin = bytes.NewReader(ts)
			pcm, err := cmd.Output()
			if err != nil || math.Abs(float64(len(pcm))/8000-2) > 0.03 {
				t.Fatalf("unexpected audio length %d: %v", len(pcm), err)
			}
			for i, sample := range pcm {
				if sample < 124 || sample > 132 {
					if onset := float64(i) / 8000; math.Abs(onset-tc.toneStart) > 0.01 {
						t.Errorf("tone starts at %.3fs, want %.3fs", onset, tc.toneStart)
					}
					return
				}
			}
			t.Fatal("missing tone")
		})
	}
	for _, tc := range []struct {
		seconds int
		format  string
	}{
		{1, "mp4"}, {37, "mp4"}, {1, "mkv"}, {37, "mkv"}, {37, "recording"},
	} {
		seconds := tc.seconds
		t.Run(fmt.Sprintf("7s_video_%ds_audio_%s", seconds, tc.format), func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
			defer stop()
			path := filepath.Join(t.TempDir(), "mixed."+tc.format)
			args := []string{"-v", "error", "-nostdin",
				"-f", "lavfi", "-i", "testsrc2=s=320x180:r=12:d=7",
				"-f", "lavfi", "-i", fmt.Sprintf("sine=f=440:r=48000:d=%d", seconds),
				"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac"}
			if tc.format == "recording" {
				args = append(args, "-f", "matroska", "-live", "1")
			}
			out, err := exec.CommandContext(ctx, "ffmpeg", append(args, path)...).CombinedOutput()
			if err != nil {
				t.Fatalf("mixed fixture: %v %s", err, out)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			src := memory(data)
			task := protocol.Task{Kind: "transcode", MediaKind: protocol.KindVideo, Version: strings.Repeat("a", 32)}
			h := handler{maxSeconds: 7}
			if seconds > 7 {
				for _, input := range []protocol.Task{{Kind: "verify"}, task} {
					if err := h.process(ctx, input, src, nil, &protocol.Result{}); err != rejected("duration_limit") {
						t.Fatalf("%s accepted oversized soundtrack: %v", input.Kind, err)
					}
				}
				h.maxSeconds = 0
			}
			var metadata protocol.Result
			if err := h.process(ctx, protocol.Task{Kind: "verify"}, src, nil, &metadata); err != nil || metadata.Duration < 6.9 || metadata.Duration > 7.1 {
				t.Fatalf("wrong video duration %f, err %v", metadata.Duration, err)
			}
			var ts bytes.Buffer
			put := func(_ context.Context, key, _ string, b []byte) error {
				if strings.HasSuffix(key, ".ts") {
					ts.Write(b)
				}
				return nil
			}
			if err := h.process(ctx, task, src, put, &protocol.Result{}); err != nil {
				t.Fatal(err)
			}
			// EXTINF follows the video. Count the actual AAC-LC frames in the
			// TS payload to catch both early silence and audio beyond the end.
			cmd := exec.CommandContext(ctx, "ffprobe", "-v", "error", "-select_streams", "a:0",
				"-show_entries", "packet=pts_time", "-of", "json", "-i", "pipe:0")
			cmd.Stdin = &ts
			packets, err := cmd.Output()
			var info struct{ Packets []struct{} }
			if err != nil || json.Unmarshal(packets, &info) != nil {
				t.Fatalf("cannot read audio packets: %v", err)
			}
			if duration := float64(len(info.Packets)*1024) / 48000; duration < 6.9 || duration > 7.1 {
				t.Fatalf("7s video contains %.3fs of audio", duration)
			}
		})
	}
	t.Run("upload error leaves no master", func(t *testing.T) {
		ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
		defer stop()
		src := fixture(t, ctx, "320x240", 12, false, false, "1")
		fault := errors.New("interrupted upload")
		put := func(ctx context.Context, key, mime string, data []byte) error {
			if strings.HasSuffix(key, ".ts") {
				return fault
			}
			t.Errorf("publishing after failure: %s", key)
			return nil
		}
		err := (handler{}).process(ctx, protocol.Task{Kind: "transcode", MediaKind: protocol.KindVideo, Version: strings.Repeat("a", 32)}, src, put, &protocol.Result{})
		if !errors.Is(err, fault) {
			t.Errorf("unexpected error: %v", err)
		}
	})
	for _, tc := range []struct {
		input, duration, display string
		fps                      int
		audio, rotate            bool
		variants, segments       int
	}{
		{"1280x720", "24", "1280x720", 1, true, false, 2, 4},
		{"1280x720", "7.25", "1280x720", 12, true, false, 2, 2},
		{"1280x720", "7.25", "1280x720", 24, true, false, 2, 2},
		{"1366x768", "1", "1366x768", 25, true, false, 2, 1},
		{"1920x1080", "1", "1920x1080", 60, false, false, 3, 1},
		{"640x360", "1", "360x640", 12, false, true, 1, 1},
	} {
		t.Run(fmt.Sprintf("%s_%dfps", tc.input, tc.fps), func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 90*time.Second)
			defer stop()
			src := fixture(t, ctx, tc.input, tc.fps, tc.audio, tc.rotate, tc.duration)
			var result protocol.Result
			if err := (handler{}).process(ctx, protocol.Task{Kind: "verify"}, src, nil, &result); err != nil {
				t.Fatal(err)
			}
			if result.Kind != protocol.KindVideo || result.Duration <= 0 || fmt.Sprintf("%dx%d", result.Width, result.Height) != tc.display {
				t.Fatalf("incorrect metadata %+v", result)
			}
			if tc.audio && (result.SampleRate != 48000 || result.Channels != 1) || !tc.audio && (result.SampleRate != 0 || result.Channels != 0) {
				t.Fatalf("incorrect audio metadata %+v", result)
			}
			const version = "0123456789abcdef0123456789abcdef"
			const prefix = "vod/" + version + "/"
			files := map[string][]byte{}
			put := func(ctx context.Context, key, mime string, data []byte) error {
				if mime == "" || files[key] != nil {
					return errors.New("invalid or duplicate output")
				}
				files[key] = bytes.Clone(data)
				return nil
			}
			task := protocol.Task{Kind: "transcode", MediaKind: protocol.KindVideo, Version: version}
			result = protocol.Result{}
			if err := (handler{}).process(ctx, task, src, put, &result); err != nil {
				t.Fatalf("encode: %v (%d outputs)", err, len(files))
			}
			if result.Kind != protocol.KindVideo {
				t.Fatalf("transcode kind %q", result.Kind)
			}
			master := string(files[prefix+"master.m3u8"])
			if strings.Count(master, "#EXT-X-STREAM-INF:") != tc.variants || !strings.Contains(master, "RESOLUTION="+tc.display) ||
				strings.Contains(master, "mp4a") != tc.audio || strings.Contains(master, "http:") {
				t.Fatal(master)
			}
			if _, err := jpeg.DecodeConfig(bytes.NewReader(files["cover/"+version+".jpg"])); err != nil {
				t.Fatal(err)
			}
			var total int64
			for _, data := range files {
				total += int64(len(data))
			}
			if total == 0 || total != result.OutputBytes {
				t.Fatalf("byte accounting got %d, want %d", result.OutputBytes, total)
			}
			starts := make([][2]int64, tc.segments)
			for i := 0; i < tc.variants; i++ {
				dir := fmt.Sprintf("%sv%d/", prefix, i)
				playlist := string(files[dir+"index.m3u8"])
				if strings.Count(playlist, "#EXTINF:") != tc.segments || (tc.segments > 1 && !strings.Contains(playlist, "#EXTINF:6.000000")) {
					t.Fatal(playlist)
				}
				for j := 0; j < tc.segments; j++ {
					name := fmt.Sprintf("%06d.ts", j)
					start := segmentStart(t, ctx, files[dir+name], min(tc.fps, 30), tc.audio, j == 0)
					if i > 0 && starts[j] != start {
						t.Errorf("%s%s: variant start times differ: %v and %v", dir, name, starts[j], start)
					}
					starts[j] = start
				}
			}
		})
	}
}
