package aliyun_test

import (
	"encoding/json"
	"encoding/xml"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/go-wheels/vora/internal/protocol"
)

func read(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

const sampleID = "0123456789abcdef0123456789abcdef"

func defaultPrefix(t *testing.T) string {
	t.Helper()
	prefix, err := protocol.NormalizePrefix("")
	if err != nil {
		t.Fatal(err)
	}
	return prefix
}

// Check the exact grants against the keys used by the host and workers.
// The shared CDN role must deny the whole task directory, including non-JSON files.
func TestSharedBucketPolicies(t *testing.T) {
	const bucket = "acs:oss:*:ACCOUNT_ID:VORA_BUCKET"
	const functions = "acs:fc:REGION:ACCOUNT_ID:functions/vora-"
	prefix := defaultPrefix(t)
	resource := func(key string) string {
		return bucket + "/" + prefix + strings.Replace(key, sampleID, "*", 1)
	}
	original := resource(protocol.OriginalKey(sampleID))
	vod := resource(protocol.VODPrefix(sampleID)) + "*"
	cover := resource(protocol.CoverKey(sampleID))
	result := resource(protocol.ResultKey(sampleID))
	taskDir := path.Dir(result) + "/*"
	listVOD := prefix + strings.Replace(protocol.VODPrefix(sampleID), sampleID, "*", 1)

	for role, want := range map[string]map[string][]string{
		"host": {
			original: {
				"Allow oss:AbortMultipartUpload", "Allow oss:DeleteObject", "Allow oss:GetObject",
				"Allow oss:ListParts", "Allow oss:PutObject",
			},
			vod:    {"Allow oss:DeleteObject"},
			cover:  {"Allow oss:DeleteObject"},
			result: {"Allow oss:DeleteObject", "Allow oss:GetObject"},
			bucket: {"Allow oss:ListObjects " + listVOD},

			functions + "verify":                       {"Allow fc:InvokeFunction"},
			functions + "verify/LATEST":                {"Allow fc:InvokeFunction"},
			functions + "transcode":                    {"Allow fc:InvokeFunction"},
			functions + "transcode/LATEST":             {"Allow fc:InvokeFunction"},
			functions + "verify/async-tasks/vora-*":    {"Allow fc:GetAsyncTask"},
			functions + "transcode/async-tasks/vora-*": {"Allow fc:GetAsyncTask"},
		},
		"verify": {
			original: {"Allow oss:GetObject"},
			result:   {"Allow oss:PutObject"},
		},
		"transcode": {
			original: {"Allow oss:GetObject"},
			vod:      {"Allow oss:PutObject"},
			cover:    {"Allow oss:PutObject"},
			result:   {"Allow oss:PutObject"},
		},
		"cdn": {
			original: {"Allow oss:GetObject"},
			vod:      {"Allow oss:GetObject"},
			cover:    {"Allow oss:GetObject"},
			taskDir:  {"Deny oss:*"},
			bucket:   {"Deny oss:ListObjects " + prefix + "*"},
		},
	} {
		t.Run(role, func(t *testing.T) {
			var policy struct {
				Statement []struct {
					Effect           string
					Action, Resource []string
					Condition        struct {
						StringLike map[string][]string
					}
				}
			}
			if err := json.Unmarshal(read(t, role+"-policy.json"), &policy); err != nil {
				t.Fatal(err)
			}
			got := map[string][]string{}
			for _, stmt := range policy.Statement {
				for _, arn := range stmt.Resource {
					for _, action := range stmt.Action {
						grant := stmt.Effect + " " + action
						if arn == bucket {
							prefixes := stmt.Condition.StringLike["oss:Prefix"]
							if len(prefixes) != 1 {
								t.Fatalf("missing or ambiguous list scope: %v", stmt)
							}
							grant += " " + prefixes[0]
						}
						got[arn] = append(got[arn], grant)
					}
				}
			}
			for _, grants := range got {
				slices.Sort(grants)
			}
			if !maps.EqualFunc(got, want, slices.Equal[[]string]) {
				t.Fatalf("policy grants mismatch\ngot  %v\nwant %v", got, want)
			}
		})
	}
}

func TestLifecyclePreservesCompletedMedia(t *testing.T) {
	type rule struct {
		Prefix, Status string
		AbortDays      int    `xml:"AbortMultipartUpload>Days"`
		ExpireDays     int    `xml:"Expiration>Days"`
		ExpireDate     string `xml:"Expiration>Date"`
	}
	var config struct {
		XMLName xml.Name `xml:"LifecycleConfiguration"`
		Rules   []rule   `xml:"Rule"`
	}
	if err := xml.Unmarshal(read(t, "lifecycle.xml"), &config); err != nil {
		t.Fatal(err)
	}
	prefix := defaultPrefix(t)
	original := prefix + path.Dir(protocol.OriginalKey(sampleID)) + "/"
	task := prefix + path.Dir(protocol.ResultKey(sampleID)) + "/"
	if len(config.Rules) != 2 ||
		!slices.Contains(config.Rules, rule{Prefix: original, Status: "Enabled", AbortDays: 3}) ||
		!slices.Contains(config.Rules, rule{Prefix: task, Status: "Enabled", ExpireDays: 7}) {
		t.Fatalf("unexpected lifecycle rules: %+v", config.Rules)
	}
}

func TestUploadCORS(t *testing.T) {
	var config struct {
		XMLName      xml.Name `xml:"CORSConfiguration"`
		ResponseVary bool
		Rules        []struct {
			AllowedOrigin, AllowedMethod, AllowedHeader, ExposeHeader []string
		} `xml:"CORSRule"`
	}
	if err := xml.Unmarshal(read(t, "media-cors.xml"), &config); err != nil {
		t.Fatal(err)
	}
	if !config.ResponseVary || len(config.Rules) != 1 {
		t.Fatal("expected one upload rule and responses varying by origin")
	}
	rule := config.Rules[0]
	if !slices.Equal(rule.AllowedOrigin, []string{"https://app.example.com"}) ||
		!slices.Equal(rule.AllowedMethod, []string{"PUT"}) ||
		!slices.Equal(rule.AllowedHeader, []string{"Content-Type"}) ||
		!slices.Equal(rule.ExposeHeader, []string{"ETag", "x-oss-request-id"}) {
		t.Fatalf("unexpected browser upload permissions: %+v", rule)
	}
}

func TestWorkerTrust(t *testing.T) {
	var policy struct {
		Statement []struct {
			Effect, Action string
			Principal      map[string][]string
		}
	}
	if err := json.Unmarshal(read(t, "fc-trust.json"), &policy); err != nil {
		t.Fatal(err)
	}
	if len(policy.Statement) != 1 {
		t.Fatal("expected one role trust statement")
	}
	s := policy.Statement[0]
	if s.Effect != "Allow" || s.Action != "sts:AssumeRole" ||
		len(s.Principal) != 1 || !slices.Equal(s.Principal["Service"], []string{"fc.aliyuncs.com"}) {
		t.Fatal("worker role must trust only FC")
	}
}
