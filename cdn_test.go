package vora

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"
)

const (
	cdnVersion = "0123456789abcdef0123456789abcdef"
	cdnObject  = "fedcba9876543210fedcba9876543210"
	cdnPrefix  = "vora/"
	cdnMAC     = "3a0695fd5b72f59cb458ef4b3507085a57f6a839763227506d635689ff59d846"
)

var (
	testCDN    = CDNConfig{Host: "cdn.example.com", KeyID: "k_1", Secret: "1234567890abcdef1234567890abcdef"}
	cdnFixture = Asset{Name: "样片 100%.mp4", Kind: KindVideo, State: "ready", version: cdnVersion, key: "original/" + cdnObject, Duration: 60}
	cdnTime    = time.Unix(1800000000, 1000)
)

func TestCDNSignature(t *testing.T) {
	if err := testCDN.validate(); err != nil {
		t.Fatal(err)
	}
	play, err := testCDN.sign(cdnFixture, "play", cdnPrefix, cdnTime)
	if err != nil || play.URL != "https://cdn.example.com/vora/v1/k_1/1800003600/"+cdnMAC+"/vod/"+cdnVersion+"/master.m3u8" {
		t.Fatalf("HMAC test vector mismatch: %+v %v", play, err)
	}
	for _, tc := range []struct {
		purpose string
		seconds float64
		ttl     time.Duration
	}{
		{"play", 2, time.Hour},
		{"play", 1800, 75 * time.Minute},
		{"play", 40000, 6 * time.Hour},
		{"download", 40000, 30 * time.Minute},
		{"cover", 40000, 30 * time.Minute},
	} {
		a := cdnFixture
		a.Duration = tc.seconds
		ticket, err := testCDN.sign(a, tc.purpose, cdnPrefix, cdnTime)
		if err != nil || ticket.ExpiresAt != cdnTime.Add(tc.ttl).UTC().Truncate(time.Second) {
			t.Errorf("%+v: incorrect expiry %+v, %v", tc, ticket, err)
		}
	}
}

func TestCDNRejectsInvalidInputs(t *testing.T) {
	for _, host := range []string{"", "https://cdn.example.com", "cdn.example.com/path", "host:80", "-a.test", strings.Repeat("a", 64) + ".com"} {
		c := testCDN
		c.Host = host
		if err := c.validate(); err == nil || !strings.Contains(err.Error(), "CDN.Host") || host != "" && strings.Contains(err.Error(), host) {
			t.Error("expected a redacted CDN.Host error")
		}
	}
	for _, tc := range []struct {
		id, secret, want string
	}{
		{"", testCDN.Secret, "CDN.KeyID"},
		{"../", testCDN.Secret, "CDN.KeyID"},
		{strings.Repeat("a", 33), testCDN.Secret, "CDN.KeyID"},
		{testCDN.Secret, testCDN.Secret, "CDN.Secret must differ"},
		{"k1", "", "CDN.Secret is required"},
		{"k1", "short", "CDN.Secret must be"},
		{"k1", testCDN.Secret + "'", "CDN.Secret must be"},
		{"k1", strings.Repeat("x", 129), "CDN.Secret must be"},
	} {
		c := CDNConfig{Host: testCDN.Host, KeyID: tc.id, Secret: tc.secret}
		err := c.validate()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("expected error containing %q", tc.want)
		} else if tc.secret != "" && strings.Contains(err.Error(), tc.secret) || tc.id != "" && strings.Contains(err.Error(), tc.id) {
			t.Error("validation disclosed a configured value")
		}
	}
	for _, state := range []string{"offline", "trashed", "processing", "failed"} {
		a := cdnFixture
		a.State = state
		for _, purpose := range []string{"play", "download", "cover"} {
			if _, err := testCDN.sign(a, purpose, cdnPrefix, cdnTime); err == nil {
				t.Errorf("authorized %s for %s", purpose, state)
			}
		}
	}
	a := Asset{State: "ready", version: cdnVersion, key: cdnObject}
	for _, purpose := range []string{"download", "cover", "play", "unknown"} {
		if _, err := testCDN.sign(a, purpose, cdnPrefix, cdnTime); err == nil {
			t.Errorf("authorized %s for an invalid object", purpose)
		}
	}
	a = cdnFixture
	a.key = "task/" + cdnObject + ".json"
	if _, err := testCDN.sign(a, "download", cdnPrefix, cdnTime); err == nil {
		t.Fatal("authorized download of a private task result")
	}
}

// CDN staging rejects top-level returns during preload. The local simulation
// wraps the script in a JS function, where such returns would be valid.
func TestCDNEdgeScriptNoTopLevelReturn(t *testing.T) {
	source, err := os.ReadFile("deploy/cdn/vora.es")
	if err != nil {
		t.Fatal(err)
	}
	depth := 0
	for line := range strings.Lines(string(source)) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "}") {
			depth--
		}
		if depth == 0 && strings.HasPrefix(line, "return ") {
			t.Fatalf("keep EdgeScript returns inside a block: %s", line)
		}
		if strings.HasSuffix(line, "{") {
			depth++
		}
	}
}

// Run the actual template with local substitutes for the small EdgeScript
// vocabulary it uses. Translate comments, function and control flow syntax.
// This exercises the wire contract; CDN staging still verifies engine behavior.
func TestCDNEdgeScript(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js required for the local EdgeScript simulation")
	}
	source, err := os.ReadFile("deploy/cdn/vora.es")
	if err != nil {
		t.Fatal(err)
	}
	old := CDNConfig{Host: testCDN.Host, KeyID: "old", Secret: strings.Repeat("x", 32)}
	script := strings.NewReplacer(
		"REPLACE_HOST", testCDN.Host, "'REPLACE_KEY_ID'", "currentID", "REPLACE_SECRET", testCDN.Secret,
		"previous_kid = ''", "previous_kid = previousID",
		"previous_secret = ''", "previous_secret = '"+old.Secret+"'",
	).Replace(string(source))
	script = regexp.MustCompile(`(?m)^ *#.*$`).ReplaceAllString(script, "")
	script = regexp.MustCompile(`(?m)^( *)if (.*) \{`).ReplaceAllString(script, "${1}if (${2}) {")
	script = regexp.MustCompile(`(?m)^def `).ReplaceAllString(script, "function ")
	script = regexp.MustCompile(`for (\w+), (\w+) in (\w+) \{`).ReplaceAllString(script, "for (const [$1, $2] of $3.entries()) {")
	// EdgeScript declares a variable in the block of its first assignment.
	// Implicit JS globals would hide scope errors rejected by CDN preload.
	declared := map[string]bool{}
	script = regexp.MustCompile(`(?m)^ *\w+ = `).ReplaceAllStringFunc(script, func(line string) string {
		name := strings.TrimSpace(strings.TrimSuffix(line, " = "))
		if declared[name] {
			return line
		}
		declared[name] = true
		return "let " + strings.TrimSpace(line) + " "
	})
	script = strings.Replace(script, "vora_prefix = 'vora/'", "vora_prefix = prefix", 1)
	script = strings.Replace(script, "vora_deny_only = false", "vora_deny_only = denyOnly", 1)
	script = strings.Replace(script, "vora_type_a = false", "vora_type_a = typeA", 1)
	sign := func(c CDNConfig, purpose string, now time.Time) string {
		t.Helper()
		ticket, err := c.sign(cdnFixture, purpose, cdnPrefix, now)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimPrefix(ticket.URL, "https://"+c.Host)
	}
	master := sign(testCDN, "play", cdnTime)
	cover := sign(testCDN, "cover", cdnTime)
	original := sign(testCDN, "download", cdnTime)
	base, _ := url.Parse(master)
	variant, _ := base.Parse("v2/index.m3u8")
	segment, _ := variant.Parse("000123.ts")
	type check struct {
		Method, Host, Scheme, URI, Target string
		Now                               int64
	}
	// Each group runs under a different static deployment configuration.
	cases := map[string][]check{}
	addAt := func(prefix string, c check) {
		if strings.HasPrefix(c.Target, "/") {
			c.Target = "/" + prefix + strings.TrimPrefix(c.Target, "/")
		}
		cases[prefix] = append(cases[prefix], c)
	}
	add := func(uri, target string) {
		addAt(cdnPrefix, check{"GET", testCDN.Host, "https", uri, target, cdnTime.Unix()})
	}
	dir := "/vod/" + cdnVersion + "/"
	add(master, dir+"master.m3u8")
	add(sign(old, "play", cdnTime), dir+"master.m3u8")
	add(sign(testCDN, "play", cdnTime.Add(time.Minute)), dir+"master.m3u8")
	add(variant.Path, dir+"v2/index.m3u8")
	add(segment.Path, dir+"v2/000123.ts")
	add(cover, "/cover/"+cdnVersion+".jpg")
	add(original, "/original/"+cdnObject)
	// Same object, same second, different logical names. The cache target
	// stays identical, but a name copied from another ticket must fail.
	baseName := hex.EncodeToString([]byte(cdnFixture.Name))
	if !strings.HasSuffix(original, "/original/"+cdnObject+"/"+baseName) {
		t.Fatalf("unexpected original URL: %s", original)
	}
	for _, name := range []string{"另一空间.docx", "报告 100% + €;@{x}.pdf", strings.Repeat("a", 180)} {
		a := cdnFixture
		a.Name = name
		ticket, err := testCDN.sign(a, "download", cdnPrefix, cdnTime)
		if err != nil {
			t.Fatal(err)
		}
		uri := strings.TrimPrefix(ticket.URL, "https://"+testCDN.Host)
		token := hex.EncodeToString([]byte(name))
		if !strings.HasSuffix(uri, "/"+token) {
			t.Errorf("missing download name %q", name)
		}
		add(uri, "/original/"+cdnObject)
		addAt(cdnPrefix, check{"HEAD", testCDN.Host, "https", uri, "/original/" + cdnObject, cdnTime.Unix()})
		add(strings.TrimSuffix(original, baseName)+token, "")
	}
	add(strings.TrimSuffix(original, "/"+baseName), "")
	add(strings.Replace(original, cdnObject, cdnVersion, 1), "")
	for _, token := range []string{"", "f", "AA", "af/ab", "0g", strings.Repeat("ac", 181)} {
		ref := cdnObject + "/" + token
		mac := testCDN.signature("1800001800", cdnPrefix, "original", ref)
		add("/vora/v1/"+testCDN.KeyID+"/1800001800/"+mac+"/original/"+ref, "")
	}
	// A transcode result shares its ID with the published version. Even
	// a correct MAC for that private prefix must never trigger a rewrite.
	result := "/task/" + cdnVersion + ".json"
	resultMAC := testCDN.signature("1800003600", cdnPrefix, "task", cdnVersion)
	for _, uri := range []string{
		"/vora" + result,
		"/vora/v1/" + testCDN.KeyID + "/1800003600/" + resultMAC + result,
		strings.Replace(master, dir+"master.m3u8", result, 1),
		strings.Replace(cover, "/cover/"+cdnVersion+".jpg", result, 1),
		strings.Replace(original, "/original/", "/task/", 1) + ".json",
		strings.TrimSuffix(master, "master.m3u8") + "../.." + result,
	} {
		for _, method := range []string{"GET", "HEAD"} {
			addAt(cdnPrefix, check{method, testCDN.Host, "https", uri, "", cdnTime.Unix()})
		}
	}
	for _, uri := range []string{
		"/vora" + dir + "master.m3u8", "/vora/original/" + cdnObject, "/vora/cover/" + cdnVersion + ".jpg",
		"/vora", "/vora?list", "/vora/", "/vora//original/a", "/vora/../elsewhere",
		"/%76ora/original/a", "/%2576ora/original/a", "/vora%2Foriginal/a", "//vora/original/a", "/./vora/original/a",
		"/public/../vora/cover/a.jpg", "/public/%2e%2e/vora/task/a.json", "/vora%5coriginal/a",
		strings.Replace(master, "/vora/", "/%76ora/", 1),
		strings.Replace(master, cdnVersion, cdnObject, 1),
		strings.Replace(master, cdnMAC, strings.Repeat("a", 64), 1),
		strings.Replace(master, "k_1", "old", 1),
		strings.Replace(master, "1800003600", "1900003600", 1),
		strings.Replace(master, "vod/"+cdnVersion+"/master.m3u8", "original/"+cdnVersion, 1),
		strings.Replace(master, "vod/"+cdnVersion+"/master.m3u8", "cover/"+cdnVersion+".jpg", 1),
		original + "/master.m3u8", original + ".jpg", cover + ".ts", master + "?x=1",
		original + "?response-content-disposition=inline", cover + "?x-oss-process=image/resize,w_80",
		strings.Replace(original, "/original/", "//original/", 1), strings.Replace(cover, ".jpg", "%2ejpg", 1),
		sign(CDNConfig{Host: "other.example.com", KeyID: testCDN.KeyID, Secret: testCDN.Secret}, "play", cdnTime),
		sign(CDNConfig{Host: testCDN.Host, KeyID: "unknown", Secret: testCDN.Secret}, "play", cdnTime),
	} {
		add(uri, "")
	}
	for _, tail := range []string{"", "v3/index.m3u8", "v0/1.ts", "v0/0000000.ts", "v0/index.m3u8/../file", "%2e%2e/master.m3u8", "/master.m3u8", "v0/000000.ts?x-oss-process=x", "v0/../v1/000123.ts"} {
		add(strings.TrimSuffix(master, "master.m3u8")+tail, "")
	}
	addAt(cdnPrefix, check{"HEAD", testCDN.Host, "https", master, dir + "master.m3u8", 1800003599})
	cases[cdnPrefix] = append(cases[cdnPrefix],
		check{"GET", testCDN.Host, "https", master, "", 1800003600},
		check{"GET", testCDN.Host, "https", segment.Path, "", 1800003601},
		check{"GET", testCDN.Host, "http", master, "", cdnTime.Unix()},
		check{"GET", "other.example.com", "https", master, "", cdnTime.Unix()},
		check{"PUT", testCDN.Host, "https", original, "", cdnTime.Unix()},
		check{"OPTIONS", testCDN.Host, "https", master, "", cdnTime.Unix()},
	)
	const other = "apps/team-a/"
	for _, tc := range []struct{ purpose, uri, target string }{
		{"play", master, dir + "master.m3u8"},
		{"cover", cover, "/cover/" + cdnVersion + ".jpg"},
		{"download", original, "/original/" + cdnObject},
	} {
		ticket, err := testCDN.sign(cdnFixture, tc.purpose, other, cdnTime)
		if err != nil {
			t.Fatal(err)
		}
		uri := strings.TrimPrefix(ticket.URL, "https://"+testCDN.Host)
		if !strings.HasPrefix(uri, "/"+other+"v1/") {
			t.Fatal("ticket escaped its CDN directory")
		}
		addAt(other, check{"GET", testCDN.Host, "https", uri, tc.target, cdnTime.Unix()})
		// The same host and secret cannot be used to transplant a ticket.
		moved := strings.Replace(tc.uri, "/"+cdnPrefix, "/"+other, 1)
		addAt(other, check{"GET", testCDN.Host, "https", moved, "", cdnTime.Unix()})
		add(strings.Replace(uri, "/"+other, "/"+cdnPrefix, 1), "")
		addAt(other, check{"GET", testCDN.Host, "https", "/apps/team-a" + tc.target, "", cdnTime.Unix()})
		add(uri, "pass")
	}
	for _, uri := range []string{"/apps/team-a", "/apps/team-a/", "/apps/team-a/task/id", "/apps//team-a/vod/id", "/apps/a/../team-a/original/id", "/apps%2Fteam-a%2Foriginal/id"} {
		addAt(other, check{"GET", testCDN.Host, "https", uri, "", cdnTime.Unix()})
	}
	for _, uri := range []string{"/apps/", "/apps/team-ab/x", "/apps/team-b/a", master} {
		addAt(other, check{"GET", testCDN.Host, "https", uri, "pass", cdnTime.Unix()})
	}
	// Unrelated traffic must reach existing rules, without Vora headers.
	for _, uri := range []string{
		"/", "/other-app/catalog.json", "/v1/api", "/original/img.png", "/vod/movie", "/cover/art.jpg",
		"/task/a.json", "/voracious", "/vora-2/path", "/other/vora/a", "/other?path=/vora/original/a",
		"/images/My%20Photo.png", "/img//logo.png", "/a/../b", "/img/%E5%9B%BE.jpg",
	} {
		add(uri, "pass")
		addAt(cdnPrefix, check{"OPTIONS", testCDN.Host, "https", uri, "pass", cdnTime.Unix()})
		addAt(cdnPrefix, check{"POST", testCDN.Host, "http", uri, "pass", cdnTime.Unix()})
	}
	// A matching HMAC cannot authorize a root, ambiguous or unsafe prefix.
	cases[""] = []check{
		{"GET", testCDN.Host, "https", master, "/vora" + dir + "master.m3u8", cdnTime.Unix()},
		{"GET", testCDN.Host, "https", "/vora/original/" + cdnObject, "", cdnTime.Unix()},
		{"GET", testCDN.Host, "https", "/v1/site", "pass", cdnTime.Unix()},
	}
	cases["vora"] = cases[cdnPrefix]
	cases["apps/team-a"] = cases[other]
	for _, bad := range []string{"/", "/vora/", "a//b/", "../", "a/%2e%2e/", "a.b/", strings.Repeat("a", 128) + "/"} {
		mac := testCDN.signature("1800003600", bad, "vod", cdnVersion)
		uri := strings.NewReplacer("/"+cdnPrefix, "/"+bad, cdnMAC, mac).Replace(master)
		addAt(bad, check{"GET", testCDN.Host, "https", uri, "", cdnTime.Unix()})
	}
	type deployment struct {
		CurrentID, PreviousID string
		Groups                map[string][]check
	}
	configs := []deployment{{testCDN.KeyID, old.KeyID, cases}}
	// Present a correctly signed request for each unsafe key, including
	// either key exposed as the other version's ID during rotation.
	for _, key := range []CDNConfig{testCDN, old} {
		for _, current := range []bool{true, false} {
			cfg := deployment{testCDN.KeyID, old.KeyID, map[string][]check{}}
			if current {
				cfg.CurrentID = key.Secret
			} else {
				cfg.PreviousID = key.Secret
			}
			signer := key
			if key == testCDN {
				signer.KeyID = cfg.CurrentID
			} else {
				signer.KeyID = cfg.PreviousID
			}
			cfg.Groups[cdnPrefix] = []check{{"GET", signer.Host, "https", sign(signer, "play", cdnTime), "", cdnTime.Unix()}}
			configs = append(configs, cfg)
		}
	}
	payload, err := json.Marshal(configs)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), node, "-e", `
const crypto = require('node:crypto');
const assert = require('node:assert/strict');
const or = (...items) => items.some(Boolean), and = (...items) => items.every(Boolean), not = a => !a;
const eq = (a,b) => a === b, ne = (a,b) => a !== b, gt = (a,b) => a > b;
const tonumber = Number, concat = (...items) => items.join(''), len = s => s.length;
const substr = (s,start,end) => s.slice(start-1, end), tochar = String.fromCharCode;
const split = (s,sep) => s.split(sep), gsub_re = (s,re,repl) => s.replace(new RegExp(re,'g'),repl);
const url_unescape = s => s.replace(/%([0-9a-f]{2})/gi, (_, hex) => tochar(parseInt(hex,16)));
const capture_re = (s,re) => new RegExp(re).exec(s);
const match_re = (s,re) => !!capture_re(s,re), get = (fields,n) => fields[n];
const hmac = (key,s,alg) => crypto.createHmac(alg,key).update(s).digest();
const tohex = buf => buf.toString('hex');
function exit(code) { throw code; }
const configs = JSON.parse(require('node:fs').readFileSync(0, 'utf8'));
// Only the domain verifies Type A cryptographically, including on HLS children.
const auth = '?auth_key=1800000000-0-0-' + 'a'.repeat(32);
for (const {CurrentID: currentID, PreviousID: previousID, Groups: groups} of configs)
for (const [prefix, cases] of Object.entries(groups)) for (const item of cases)
for (const denyOnly of [false,true]) for (const typeA of [false,true]) {
  const directory = '/' + (prefix || 'vora').replace(/\/$/, '') + '/';
  const now = () => item.Now;
  const headers = {};
  const add_rsp_header = (name,value) => { headers[name] = value; return true; };
  let target = '';
  const rewrite = (uri,mode) => {
    assert.equal(mode, 'enhance_break');
    target = uri;
  };
  function run($request_method, $host, $scheme, $request_uri, $uri) {
    'use strict';
    `+script+`
  }
  const request = query => run(item.Method, item.Host, item.Scheme, item.URI + query, item.URI.split('?')[0]);
  const attempt = () => request(typeA ? auth : '');
  if (item.Target === 'pass') {
    assert.equal(request(''), false, item.URI);
    assert.equal(attempt(), false, item.URI);
    assert.equal(target, '', item.URI);
    assert.deepEqual(headers, {}, item.URI);
    // An alias rewritten into the reserved namespace still needs a ticket.
    assert.throws(() => run(item.Method, item.Host, item.Scheme, item.URI, directory+'original/x'),
                  code => code === 403, item.URI);
    assert.equal(target, '', item.URI);
    continue;
  }
  const expected = denyOnly ? '' : item.Target;
  if (expected) {
    for (const query of [typeA ? '' : auth, '?auth_key=x', auth + '&x=1', auth + '&' + auth.slice(1), '?x=1' + auth]) {
      assert.throws(() => request(query), code => code === 403, item.URI + query);
      assert.equal(target, '');
    }
  }
  if (expected) assert.equal(attempt(), true, item.URI);
  else assert.throws(attempt, code => code === 403, item.URI);
  assert.equal(target, expected, item.URI);
  assert.equal(headers['Cache-Control'], 'private, no-store');
  assert.equal(headers['Referrer-Policy'], 'no-referrer');
  assert.equal(headers['X-Content-Type-Options'], 'nosniff');
  if (target.startsWith(directory+'original/')) {
    const token = item.URI.split('/').at(-1);
    const disposition = headers['Content-Disposition'];
    const label = "attachment; filename=download; filename*=UTF-8''";
    assert.ok(disposition.startsWith(label), item.URI);
    const encoded = disposition.slice(label.length);
    assert.match(encoded, /^(%[0-9a-fA-F]{2})+$/);
    assert.equal(decodeURIComponent(encoded), Buffer.from(token,'hex').toString('utf8'));
  } else {
    assert.equal(headers['Content-Disposition'], undefined);
  }
}`)
	cmd.Stdin = bytes.NewReader(payload)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("EdgeScript simulation: %v\n%s", err, output)
	}
}
