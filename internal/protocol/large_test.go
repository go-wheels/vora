package protocol

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"testing"
	"time"
)

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// A repeatable 5 GiB boundary test, without allocating a giant fixture or using OSS.
func TestLargeSource(t *testing.T) {
	if os.Getenv("VORA_TEST_LARGE") != "1" {
		t.Skip("set VORA_TEST_LARGE=1 for 5 GiB streaming test")
	}
	const size int64 = 5 << 30
	r := func() io.Reader { return io.LimitReader(zeros{}, size) }
	key := make([]byte, 32)
	start := time.Now()
	h := hmac.New(sha256.New, key)
	n, err := io.Copy(h, r())
	if err != nil || n != size {
		t.Fatal(err, n)
	}
	proof := hex.EncodeToString(h.Sum(nil))
	start = time.Now()
	d, s, err := Fingerprint(r(), size)
	if err != nil || d == s {
		t.Fatal(err)
	}
	t.Logf("fingerprint 5 GiB: %v, %.3f s/GiB", time.Since(start), time.Since(start).Seconds()/5)
	start = time.Now()
	ok, err := Prove(r(), size, hex.EncodeToString(key), proof)
	if err != nil || !ok {
		t.Fatal(err)
	}
	t.Logf("proof 5 GiB: %v, %.3f s/GiB", time.Since(start), time.Since(start).Seconds()/5)
}
