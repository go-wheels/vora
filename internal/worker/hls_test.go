package worker

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/go-wheels/vora/internal/protocol"
)

func TestHLSRejectsUnexpectedWrites(t *testing.T) {
	var uploaded []string
	s := hlsSink{
		outputs: make([]variantOutput, 1),
		put: func(_ context.Context, key, _ string, _ []byte) error {
			uploaded = append(uploaded, key)
			return nil
		},
	}
	ts := make([]byte, 188)
	ts[0] = 0x47
	playlist := []byte("#EXTM3U\n#EXTINF:1,\n000000.ts\n#EXT-X-ENDLIST\n")
	for _, step := range []struct {
		index int
		file  string
		data  []byte
		want  error
	}{
		{1, "000000.ts", ts, rejected("invalid_variant")},
		{0, "000001.ts", nil, rejected("invalid_segment")},
		{0, "000000.ts", ts, nil},
		{0, "000000.ts", ts, rejected("invalid_segment")},
		{0, protocol.VariantPlaylist, playlist, nil},
		{0, protocol.VariantPlaylist, playlist, rejected("invalid_playlist")},
	} {
		if err := s.receive(t.Context(), step.index, step.file, step.data); err != step.want {
			t.Errorf("v%d/%s: got %v, want %v", step.index, step.file, err, step.want)
		}
	}
	if len(uploaded) != 1 || uploaded[0] != "v0/000000.ts" || s.total != int64(len(ts)) {
		t.Fatalf("unexpected uploads %v (%d bytes)", uploaded, s.total)
	}
}

func TestHLSIndependentPUTOrder(t *testing.T) {
	s := hlsSink{outputs: make([]variantOutput, 1), put: func(context.Context, string, string, []byte) error { return nil }}
	playlist := []byte("#EXTM3U\n#EXTINF:6,\n000000.ts\n#EXTINF:1,\n000001.ts\n#EXT-X-ENDLIST\n")
	ts := make([]byte, 188)
	ts[0] = 0x47
	if err := s.receive(t.Context(), 0, protocol.VariantPlaylist, playlist); err != nil {
		t.Fatal(err)
	}
	if err := s.receive(t.Context(), 0, "000001.ts", ts); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.outputs[0].validate(0); err == nil {
		t.Fatal("published without the first segment")
	}
	if err := s.receive(t.Context(), 0, "000000.ts", ts); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.outputs[0].validate(0); err != nil {
		t.Fatalf("valid playlist sent before segments: %v", err)
	}
	if err := s.receive(t.Context(), 0, "000002.ts", ts); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.outputs[0].validate(0); err == nil {
		t.Fatal("unlisted segment accepted")
	}
	delete(s.outputs[0].segmentBytes, 1)
	if _, _, err := s.outputs[0].validate(0); err == nil {
		t.Fatal("equal count concealed a gap")
	}
}

func TestHLSDurationBudget(t *testing.T) {
	var uploaded []string
	s := hlsSink{
		maxSeconds: 6, outputs: make([]variantOutput, 2),
		put: func(_ context.Context, key, _ string, _ []byte) error {
			uploaded = append(uploaded, key)
			return nil
		},
	}
	ts := make([]byte, 188)
	ts[0] = 0x47
	for _, name := range []string{"v0/000000.ts", "v0/000001.ts", "v1/000000.ts"} {
		index, file, _ := protocol.ParseVariantFile(name)
		if err := s.receive(t.Context(), index, file, ts); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.receive(t.Context(), 0, "000002.ts", ts); err != rejected("duration_limit") || len(uploaded) != 3 {
		t.Fatal("limit must stop excess PUTs independently per variant", err, uploaded)
	}
	const playlist = "#EXTM3U\n#EXTINF:6.016,\n000000.ts\n#EXTINF:%s,\n000001.ts\n#EXT-X-ENDLIST\n"
	s.outputs[0].playlist = []byte(fmt.Sprintf(playlist, "0.021"))
	if _, _, err := s.outputs[0].validate(s.maxSeconds); err != nil {
		t.Fatal("rejected normal AAC padding", err)
	}
	s.outputs[0].playlist = []byte(fmt.Sprintf(playlist, "1.021"))
	if _, _, err := s.outputs[0].validate(s.maxSeconds); err != rejected("duration_limit") {
		t.Fatal("accepted an over-budget playlist", err)
	}
}

func TestHLSAlignment(t *testing.T) {
	const playlist = "#EXTM3U\n#EXTINF:6.000000,\n000000.ts\n#EXTINF:2.000000,\n000001.ts\n#EXT-X-ENDLIST\n"
	s := hlsSink{outputs: []variantOutput{
		{playlist: []byte(playlist), segmentBytes: map[int]int{0: 188, 1: 188}},
		{playlist: []byte(playlist), segmentBytes: map[int]int{0: 376, 1: 376}},
	}}
	variants := []variant{{854, 480, 800}, {1280, 720, 1800}}
	if _, err := s.master(variants, false); err != nil {
		t.Fatal(err)
	}
	for i := range s.outputs {
		s.outputs[i].playlist = []byte(strings.Replace(playlist, "#EXTINF:2.000000,\n000001.ts\n", "", 1))
	}
	if _, err := s.master(variants, false); err == nil {
		t.Error("published two aligned playlists that both omitted their final segment")
	}
	s.outputs[0].playlist = []byte(playlist)
	for name, invalid := range map[string]string{
		"shifted":            strings.NewReplacer("6.000000", "5.000000", "2.000000", "3.000000").Replace(playlist),
		"duplicate duration": strings.Replace(playlist, "000001.ts", "#EXTINF:2,\n000001.ts", 1),
		"dangling duration":  strings.Replace(playlist, "#EXT-X-ENDLIST", "#EXTINF:1,\n#EXT-X-ENDLIST", 1),
		"external reference": strings.Replace(playlist, "#EXTM3U", "#EXTM3U\n#EXT-X-KEY:URI=\"key\"", 1),
		"reordered playlist": strings.NewReplacer("000000.ts", "000001.ts", "000001.ts", "000000.ts").Replace(playlist),
		"missing segment":    strings.Replace(playlist, "000001.ts", "000002.ts", 1),
	} {
		s.outputs[1].playlist = []byte(invalid)
		if _, err := s.master(variants, false); err == nil {
			t.Errorf("accepted %s", name)
		}
	}
}
