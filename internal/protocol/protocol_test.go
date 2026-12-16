package protocol

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
)

func TestTaskProfile(t *testing.T) {
	id := strings.Repeat("1", 32)
	task := Task{ID: id, Key: OriginalKey(id), Size: 10, Kind: "transcode", Version: id, MediaKind: KindVideo}
	for _, name := range []string{DefaultProfile, "高清-v3", strings.Repeat("x", 128)} {
		task.Profile = name
		if !task.ValidInput() {
			t.Errorf("rejected valid profile %q", name)
		}
	}
	for _, name := range []string{"", " \u3000", "x\x00y", "\xff", strings.Repeat("视", 43)} {
		task.Profile = name
		if task.ValidInput() {
			t.Errorf("accepted invalid profile %q", name)
		}
	}
	for _, kind := range []string{"verify", "prove"} {
		task := Task{ID: id, Key: OriginalKey(id), Size: 10, Kind: kind}
		if kind == "prove" {
			task.Nonce, task.Proof = id+id, id+id
		}
		data, err := json.Marshal(task)
		if err != nil || !task.ValidInput() || bytes.Contains(data, []byte(`"profile"`)) {
			t.Errorf("unexpected %s payload", kind)
		}
		task.Profile = DefaultProfile
		if task.ValidInput() {
			t.Errorf("%s accepted a profile", kind)
		}
	}
}

func TestNormalizePrefix(t *testing.T) {
	for input, want := range map[string]string{
		"": "vora/", "vora/": "vora/", "apps/Team_1-vod": "apps/Team_1-vod/",
		strings.Repeat("x", 127): strings.Repeat("x", 127) + "/",
	} {
		if got, err := NormalizePrefix(input); err != nil || got != want {
			t.Errorf("prefix %q: got %q, %v", input, got, err)
		}
	}
	for _, input := range []string{"/", "/app", "app//", "app//original", ".", "app/../other", "a/./b",
		"app\\original", "app%2foriginal", "app/*", "a?", "a|b", " ", "vora/\n", strings.Repeat("v", 128)} {
		if _, err := NormalizePrefix(input); err == nil {
			t.Errorf("allowed unsafe prefix %q", input)
		}
	}
}

func TestWorkerVector(t *testing.T) {
	file, _ := hex.DecodeString("566f726120e99fb3e8a786e9a29120f09f93ba0074657374")
	const nonce = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	const proof = "f01a826e987cb6aed6cfe6fada531295c934a1b35a66fecf1380c38b57f7f5d0"
	const tag = "5ada1a6f48efe2e1f65104e739de4c1b5eb48e8ea9abeac93da5266ccb144b2e"
	n := int64(len(file))
	digest, secret, err := Fingerprint(bytes.NewReader(file), n)
	if err != nil || secret != "16cf148cae554ff567f6fbe6078629d8b59caa555fd5650a57264e68d94ed16d" || Index(secret) != "204dd259ccda98402574f73e148ca5503318b26587b0b877fa35b2cd43d97092" {
		t.Fatal(err)
	}
	if !CheckTag(secret, nonce, proof, tag) || CheckTag(digest, nonce, proof, tag) || CheckTag(secret, strings.Repeat("0", 64), proof, tag) {
		t.Fatal("wrong precheck")
	}
	ok, err := Prove(bytes.NewReader(file), n, nonce, proof)
	if !ok || err != nil {
		t.Fatal("proof mismatch", err)
	}
	file[0] ^= 1
	if ok, _ := Prove(bytes.NewReader(file), n, nonce, proof); ok {
		t.Fatal("content mismatch accepted")
	}
	if _, _, err = Fingerprint(bytes.NewReader(file), n-1); err == nil {
		t.Fatal("too long")
	}
	if _, _, err = Fingerprint(bytes.NewReader(file), n+1); err == nil {
		t.Fatal("too short")
	}
}
