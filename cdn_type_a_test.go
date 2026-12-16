package vora

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestCDNTypeAConfiguration(t *testing.T) {
	c := testCDN
	c.KeyID = "publicKeyID"
	for _, tc := range []struct {
		key  string
		ttl  time.Duration
		want string
	}{
		{"", 0, ""},
		{"Aa1234", time.Second, ""},
		{strings.Repeat("Z", 128), 30 * time.Minute, ""},
		{"", time.Minute, "CDN.TypeAKey"},
		{"Aa1234", 0, "CDN.TypeATTL"},
		{"Aa1234", -time.Second, "CDN.TypeATTL"},
		{"Aa1234", 1500 * time.Millisecond, "CDN.TypeATTL"},
		{"Aa123", time.Minute, "CDN.TypeAKey"},
		{strings.Repeat("Z", 129), time.Minute, "CDN.TypeAKey"},
		{"bad_key", time.Minute, "CDN.TypeAKey"},
		{"bad-key", time.Minute, "CDN.TypeAKey"},
		{c.KeyID, time.Minute, "CDN.TypeAKey"},
		{c.Secret, time.Minute, "CDN.TypeAKey"},
	} {
		c.TypeAKey, c.TypeATTL = tc.key, tc.ttl
		err := c.validate()
		if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("unexpected validation for key length %d and TTL %s, wanted field %q", len(tc.key), tc.ttl, tc.want)
		}
		if err != nil && tc.key != "" && strings.Contains(err.Error(), tc.key) {
			t.Fatal("validation disclosed key")
		}
	}
	c.TypeAKey = "separateTypeAKey"
	data, err := json.Marshal(c)
	if err != nil || strings.Contains(string(data), c.Secret) || strings.Contains(string(data), c.TypeAKey) {
		t.Fatal("CDN config must omit both credentials from JSON")
	}
}

// https://help.aliyun.com/zh/cdn/user-guide/type-a-signing
func TestCDNTypeAOfficialVector(t *testing.T) {
	c := CDNConfig{TypeAKey: "aliyuncdnexp1234"}
	got, err := c.typeAAuth("/video/standard/test.mp4", time.Unix(1444435200, 0), "0")
	if err != nil || got != "1444435200-0-0-23bf85053008f5c0e791667a313e28ce" {
		t.Fatal("Type A reference vector mismatch")
	}
}

func TestCDNTypeATickets(t *testing.T) {
	const prefix = "apps/team-a/"
	c := testCDN
	c.TypeAKey = "independentTypeAKey"
	name := hex.EncodeToString([]byte(cdnFixture.Name))
	for _, tc := range []struct {
		purpose, scope, signedRef, tail string
		domainTTL, wantTTL              time.Duration
	}{
		{"play", "vod", cdnVersion, "/master.m3u8", 30 * time.Minute, 30 * time.Minute},
		{"play", "vod", cdnVersion, "/master.m3u8", 2 * time.Hour, time.Hour},
		{"cover", "cover", cdnVersion, ".jpg", 10 * time.Minute, 10 * time.Minute},
		{"download", "original", cdnObject + "/" + name, "", time.Hour, 30 * time.Minute},
	} {
		c.TypeATTL = tc.domainTTL
		ticket, err := c.sign(cdnFixture, tc.purpose, prefix, cdnTime)
		if err != nil {
			t.Fatal(err)
		}
		u, err := url.Parse(ticket.URL)
		exp := cdnTime.Add(tc.wantTTL).UTC().Truncate(time.Second)
		if err != nil || u.Host != c.Host || u.Scheme != "https" || ticket.ExpiresAt != exp {
			t.Fatalf("%s: wrong URL or expiry", tc.purpose)
		}
		seconds := strconv.FormatInt(exp.Unix(), 10)
		mac := testCDN.signature(seconds, prefix, tc.scope, tc.signedRef)
		path := "/" + prefix + "v1/" + c.KeyID + "/" + seconds + "/" + mac + "/" + tc.scope + "/" + tc.signedRef + tc.tail
		if u.EscapedPath() != path || strings.Contains(ticket.URL, c.Secret) || strings.Contains(ticket.URL, c.TypeAKey) {
			t.Fatalf("%s: Vora path signature changed or credentials disclosed", tc.purpose)
		}
		fields := strings.Split(u.Query().Get("auth_key"), "-")
		if len(fields) != 4 || fields[0] != "1800000000" || !isHex(fields[1], 32) || fields[2] != "0" {
			t.Fatalf("%s: invalid Type A fields", tc.purpose)
		}
		preamble := strings.Join(fields[:3], "-")
		sum := md5.Sum([]byte(path + "-" + preamble + "-" + c.TypeAKey))
		if u.RawQuery != "auth_key="+preamble+"-"+hex.EncodeToString(sum[:]) {
			t.Fatalf("%s: Type A must cover the entire signed path", tc.purpose)
		}
		again, err := c.sign(cdnFixture, tc.purpose, prefix, cdnTime)
		if err != nil || again.URL == ticket.URL {
			t.Fatalf("%s: Type A nonce was reused", tc.purpose)
		}
	}
	a := cdnFixture
	a.State = "offline"
	if ticket, err := c.sign(a, "play", prefix, cdnTime); err == nil || ticket != (Ticket{}) {
		t.Fatal("Type A granted offline media access")
	}
}
