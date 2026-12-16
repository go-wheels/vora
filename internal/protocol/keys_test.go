package protocol

import (
	"strings"
	"testing"
)

func TestMediaKeys(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	for _, tc := range []struct{ key, want, scope string }{
		{OriginalKey(id), "original/" + id, Original},
		{VODPrefix(id), "vod/" + id + "/", VOD},
		{CoverKey(id), "cover/" + id + ".jpg", Cover},
	} {
		scope, ref, ok := ParseMediaKey(tc.key)
		if tc.key != tc.want || !ok || scope != tc.scope || ref != id {
			t.Errorf("unexpected media key %q: %q %q %v", tc.key, scope, ref, ok)
		}
		object, original := OriginalID(tc.key)
		if original != (tc.scope == Original) || original && object != id || !original && object != "" {
			t.Errorf("unexpected original %q for %q", object, tc.key)
		}
	}
	if got := ResultKey(id); got != "task/"+id+".json" {
		t.Fatal(got)
	}
	for _, invalid := range []string{"", id[:31], id + "0", strings.ToUpper(id), "vora-" + id, id[1:] + "g", id + "\n"} {
		if ValidID(invalid) {
			t.Errorf("accepted invalid ID %q", invalid)
		}
	}
	for _, key := range []string{
		ResultKey(id), "task/" + id, "original", "original/", OriginalKey(id) + ".jpg",
		OriginalKey(strings.ToUpper(id)), OriginalKey(id) + "/41", "/" + OriginalKey(id), "vora/" + OriginalKey(id),
		"vod/" + id, VODPrefix(id) + "master.m3u8", VODPrefix(id) + "../", "cover/" + id,
		CoverKey(id) + "?test", "cover/" + id + ".JPG", "original//" + id, "original/../" + id,
	} {
		if scope, ref, ok := ParseMediaKey(key); ok || scope != "" || ref != "" {
			t.Errorf("accepted unsafe target %q", key)
		}
	}
}

func TestHLSFileBoundaries(t *testing.T) {
	for i, file := range []string{"v0/index.m3u8", "v1/000000.ts", "v2/999999.ts"} {
		if index, leaf, ok := ParseVariantFile(file); !ValidVODFile(file) || !ok || index != i || leaf != file[3:] {
			t.Errorf("rejected HLS file %q", file)
		}
	}
	if _, _, ok := ParseVariantFile("master.m3u8"); !ValidVODFile("master.m3u8") || ok {
		t.Fatal("only the worker can publish the master playlist")
	}
	for _, file := range []string{"", "v0", "v1/", "/master.m3u8", "index.m3u8", "v3/index.m3u8", "v0/1.ts", "v1/1234567.ts", "v0/../master.m3u8", "v2/000000.ts?query"} {
		if _, _, ok := ParseVariantFile(file); ValidVODFile(file) || ok {
			t.Errorf("accepted unexpected HLS file %q", file)
		}
	}
}
