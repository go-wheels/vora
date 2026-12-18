package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-wheels/vora/internal/protocol"
)

func TestLoudnessMeter(t *testing.T) {
	const frame = "lavfi.r128.I=-45.000\nlavfi.r128.true_peak=0.100\n"
	var l loudness
	// The last block is used for peak detection only. -45 LUFS is still
	// inside the near-silence guard even with a measurable signal.
	in := strings.Repeat(frame, 12) + "lavfi.r128.I=-44.000\nlavfi.r128.true_peak=0.950\n"
	if err := l.read(strings.NewReader(in), 1); err != nil || l.blocks != 11 ||
		l.integrated != -45 || l.peak != 0.95 || !strings.HasPrefix(l.normalization(), "volume=0.000dB,aresample=") {
		t.Fatalf("unexpected reading %+v, %v", l, err)
	}
	if err := new(loudness).read(strings.NewReader(in+frame), 1); err != rejected("duration_limit") {
		t.Fatalf("overlong recording: %v", err)
	}
	for _, bad := range []string{"", frame, in + "lavfi.r128.I=1\n", in + "lavfi.r128.I=NaN\nlavfi.r128.true_peak=1\n",
		in + "lavfi.r128.I=-20\nlavfi.r128.true_peak=inf\n"} {
		if err := new(loudness).read(strings.NewReader(bad), 0); err != rejected("ffmpeg_failed") {
			t.Fatalf("unexpected error for malformed meter output: %v", err)
		}
	}
}

func TestAudioLoudnessFFmpeg(t *testing.T) {
	if testing.Short() {
		t.Skip("external audio integration")
	}
	for _, tool := range []string{"ffprobe", "ffmpeg"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " unavailable")
		}
	}
	t.Run("different_recording_levels", func(t *testing.T) {
		// The same signal follows a long pause in the quiet mono recording.
		mono, _ := decodedLevels(t, "sine=r=44100:d=4,volume=-14dB,adelay=4500")
		stereo, _ := decodedLevels(t, "sine=r=44100:d=4,volume=12dB,pan=stereo|c0=c0|c1=c0")
		if math.Abs(mono+18) > 1 || math.Abs(stereo+18) > 1 || math.Abs(mono-stereo) > 1 {
			t.Fatalf("expected matching -18 LUFS, got mono %.2f and stereo %.2f", mono, stereo)
		}
	})
	t.Run("peak_in_partial_window", func(t *testing.T) {
		// Only the last fraction of a 100 ms measurement window needs limiting.
		i, peak := decodedLevels(t, "sine=r=44100:d=6.09,volume='if(gte(t,6.05),7,0.6)':eval=frame")
		if math.Abs(i+18) > 1 || peak < -3 || peak > -1 {
			t.Fatalf("got %.2f LUFS, %.2f dBTP, want -18 LUFS, -2 dBTP", i, peak)
		}
	})
	t.Run("last_sample_peak", func(t *testing.T) {
		// End one sample before a reporting boundary. The oversampler
		// reports the impulse only after the next block has started.
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		src := loudnessFixture(t, ctx, "aevalsrc='if(eq(n,23998),1,0)':s=48000:d=1,atrim=end_sample=23999")
		var levels loudness
		err := relay(ctx, src, nil, func(ctx context.Context, url string) error {
			var err error
			levels, err = measureLoudness(ctx, url, mediaInfo{channels: 1}, 0)
			return err
		})
		if err != nil || levels.blocks != 4 || levels.peak < 0.99 || !strings.Contains(levels.normalization(), "alimiter") {
			t.Fatalf("missing final peak: %+v, %v", levels, err)
		}
	})
	t.Run("gain_cap", func(t *testing.T) {
		i, _ := decodedLevels(t, "sine=r=44100:d=2,volume=-22dB")
		if math.Abs(i+22.8) > 1 { // -40.8 LUFS + 18 dB
			t.Fatalf("got %.2f LUFS, want -22.8 LUFS", i)
		}
	})
	t.Run("near_silence", func(t *testing.T) {
		i, _ := decodedLevels(t, "sine=r=44100:d=2,volume=-30dB")
		if math.Abs(i+48.8) > 1 {
			t.Fatalf("quiet tone changed to %.2f LUFS", i)
		}
	})
	t.Run("short_clip", func(t *testing.T) {
		// Analysis padding must not turn this into a measurable 400 ms clip.
		_, peak := decodedLevels(t, "sine=r=44100:d=0.35,volume=-14dB")
		if math.Abs(peak+32) > 3 {
			t.Fatalf("short tone changed to %.2f dBTP", peak)
		}
	})
	t.Run("silence", func(t *testing.T) {
		_, peak := decodedLevels(t, "anullsrc=r=44100:d=1:cl=mono")
		if !math.IsInf(peak, -1) {
			t.Fatalf("expected silence, got %.2f dBTP", peak)
		}
	})
}

func loudnessFixture(t *testing.T, ctx context.Context, lavfi string) source {
	t.Helper()
	path := filepath.Join(t.TempDir(), "input.wav")
	if out, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin", "-f", "lavfi",
		"-i", lavfi, "-c:a", "pcm_s16le", path).CombinedOutput(); err != nil {
		t.Fatalf("WAV fixture: %v %s", err, out)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return memory(data)
}

func decodedLevels(t *testing.T, lavfi string) (float64, float64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	src := loudnessFixture(t, ctx, lavfi)
	var ts bytes.Buffer
	put := func(_ context.Context, key, _ string, data []byte) error {
		if strings.HasSuffix(key, ".ts") {
			ts.Write(data)
		}
		return nil
	}
	task := protocol.Task{Kind: "transcode", MediaKind: protocol.KindAudio, Version: strings.Repeat("a", 32)}
	if err := (handler{}).process(ctx, task, src, put, &protocol.Result{}); err != nil {
		t.Fatal(err)
	}
	return measureAAC(t, ctx, ts.Bytes())
}

// Measure the decoded AAC with loudnorm's independent input statistics, so the
// assertions do not depend on the worker's own ebur128 metadata parser.
func measureAAC(t *testing.T, ctx context.Context, ts []byte) (float64, float64) {
	t.Helper()
	cmd := exec.CommandContext(ctx, "ffmpeg", "-hide_banner", "-nostats", "-f", "mpegts", "-i", "pipe:0",
		"-map", "0:a:0", "-af", "loudnorm=dual_mono=true:print_format=json", "-f", "null", "-")
	cmd.Stdin = bytes.NewReader(ts)
	out, err := cmd.CombinedOutput()
	var stats struct {
		Integrated string `json:"input_i"`
		Peak       string `json:"input_tp"`
	}
	start := bytes.LastIndexByte(out, '{')
	if err != nil || start < 0 || json.NewDecoder(bytes.NewReader(out[start:])).Decode(&stats) != nil {
		t.Fatalf("measuring AAC: %v %s", err, out)
	}
	i, errI := strconv.ParseFloat(stats.Integrated, 64)
	peak, errPeak := strconv.ParseFloat(stats.Peak, 64)
	if errI != nil || errPeak != nil || math.IsNaN(i) || math.IsNaN(peak) {
		t.Fatalf("invalid loudness stats: %+v", stats)
	}
	return i, peak
}

func checkVideoLoudness(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	// Only the quiet first seven seconds should set the gain. The loud tail
	// and the second audio track lie outside the selected presentation.
	src, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin",
		"-f", "lavfi", "-i", "color=s=1600x900:r=1:d=7",
		"-f", "lavfi", "-i", "sine=r=44100:d=12,volume='if(gte(t,7),6,0.2)':eval=frame",
		"-f", "lavfi", "-i", "anullsrc=cl=mono:r=44100:d=7",
		"-map", "0:v", "-map", "1:a", "-map", "2:a", "-c:v", "libx264", "-c:a", "pcm_s16le",
		"-f", "matroska", "pipe:1").Output()
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	task := protocol.Task{Kind: "transcode", MediaKind: protocol.KindVideo, Version: strings.Repeat("b", 32)}
	put := func(_ context.Context, key, _ string, data []byte) error {
		if strings.HasSuffix(key, ".ts") {
			files[strings.TrimPrefix(key, protocol.VODPrefix(task.Version))] = bytes.Clone(data)
		}
		return nil
	}
	if err := (handler{}).process(ctx, task, memory(src), put, &protocol.Result{}); err != nil {
		t.Fatal(err)
	}
	var reference []byte
	for i := range 3 {
		var ts bytes.Buffer
		for j := range 2 {
			ts.Write(files[fmt.Sprintf("v%d/%06d.ts", i, j)])
		}
		if i == 0 {
			if lufs, _ := measureAAC(t, ctx, ts.Bytes()); math.Abs(lufs+18) > 1 {
				t.Fatalf("video audio is %.2f LUFS, want -18 LUFS", lufs)
			}
		}
		cmd := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-f", "mpegts", "-i", "pipe:0",
			"-map", "0:a:0", "-c:a", "copy", "-f", "adts", "pipe:1")
		cmd.Stdin = &ts
		aac, err := cmd.Output()
		if err != nil || len(aac) == 0 || i > 0 && !bytes.Equal(aac, reference) {
			t.Fatalf("variant %d: missing or mismatched AAC: %v", i, err)
		}
		reference = aac
	}
}
