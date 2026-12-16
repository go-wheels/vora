package aliyun

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	"github.com/aliyun/credentials-go/credentials"
	"github.com/go-wheels/vora/internal/protocol"
)

func TestConcurrentSTSRotation(t *testing.T) {
	// The first session falls inside the URI provider's refresh window.
	// The next concurrent OSS and FC requests should share one refresh.
	var fetches atomic.Int32
	uri := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		key, ttl := "NEXT", time.Hour
		if fetches.Add(1) == 1 {
			key, ttl = "FIRST", time.Minute
		}
		fmt.Fprintf(w, `{"AccessKeyId":%q,"AccessKeySecret":%q,"SecurityToken":%q,"Expiration":%q}`,
			key, key+"-secret", key+"-token", time.Now().UTC().Add(ttl).Format(time.RFC3339))
	}))
	defer uri.Close()
	cred, err := credentials.NewCredential(new(credentials.Config).SetType("credentials_uri").SetURLCredential(uri.URL))
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(OSSConfig{Region: "cn-hangzhou", Bucket: "media-bucket", Credential: cred}, FCConfig{Endpoint: "fc.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	c.functions.HttpClient = transport(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.Header.Get("Authorization"), "Credential=NEXT,") || r.Header.Get("X-Acs-Security-Token") != "NEXT-token" {
			t.Error("FC used stale or inconsistent credentials")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"status":"Running","taskId":"vora-%s"}`, testTaskID)
	})
	sign := func(n int, key string) {
		part, err := c.SignPart(t.Context(), source, "session", n, 1024, 15*time.Minute)
		if err != nil {
			t.Error(err)
			return
		}
		u, err := url.Parse(part.URL)
		if err != nil || !strings.HasPrefix(u.Query().Get("x-oss-credential"), key+"/") || u.Query().Get("x-oss-security-token") != key+"-token" {
			t.Errorf("part %d used stale or inconsistent credentials", n)
		}
	}
	sign(1, "FIRST")
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			<-start
			sign(i+2, "NEXT")
		})
		wg.Go(func() {
			<-start
			if _, err := c.Poll(t.Context(), protocol.Task{ID: testTaskID, Kind: "verify"}); err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	wg.Wait()
	if n := fetches.Load(); n != 2 {
		t.Fatalf("credential endpoint received %d requests, want one initial fetch and one refresh", n)
	}
}

type missingSession struct {
	credentials.Credential
	model *credentials.CredentialModel
}

func (c missingSession) GetCredential() (*credentials.CredentialModel, error) { return c.model, nil }

func TestMissingSessionFailsClosed(t *testing.T) {
	key := &credentials.CredentialModel{AccessKeyId: oss.Ptr("TEST"), AccessKeySecret: oss.Ptr("test-secret")}
	for name, model := range map[string]*credentials.CredentialModel{
		"nil":               nil,
		"missing ID":        {AccessKeySecret: key.AccessKeySecret},
		"empty secret":      {AccessKeyId: key.AccessKeyId, AccessKeySecret: oss.Ptr("")},
		"default STS key":   {Type: oss.Ptr("default"), AccessKeyId: oss.Ptr("STS.TEST"), AccessKeySecret: key.AccessKeySecret},
		"missing STS token": {Type: oss.Ptr("sts"), AccessKeyId: key.AccessKeyId, AccessKeySecret: key.AccessKeySecret},
		"empty role token":  {Type: oss.Ptr("ram_role_arn"), AccessKeyId: key.AccessKeyId, AccessKeySecret: key.AccessKeySecret, SecurityToken: oss.Ptr("")},
	} {
		t.Run(name, func(t *testing.T) {
			checkMissingSession(t, model)
		})
	}
}

func TestAccessKeyWithoutToken(t *testing.T) {
	credential, err := credentials.NewCredential(&credentials.Config{
		Type: oss.Ptr("access_key"), AccessKeyId: oss.Ptr("TEST"), AccessKeySecret: oss.Ptr("test-secret"),
	})
	if err != nil {
		t.Fatal(err)
	}
	c := sharedCredential{Credential: credential}
	if _, err := c.GetCredential(); err != nil {
		t.Fatal(err)
	}
}

func checkMissingSession(t *testing.T, model *credentials.CredentialModel) {
	t.Helper()
	c, err := New(OSSConfig{
		Region: "cn-hangzhou", Bucket: "media-bucket", Credential: missingSession{testCredential(t), model},
	}, FCConfig{Endpoint: "fc.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	c.functions.HttpClient = transport(func(http.ResponseWriter, *http.Request) {
		t.Fatal("FC request sent without credentials")
	})
	if part, err := c.SignPart(t.Context(), source, "session", 1, 1024, time.Minute); err == nil || part.URL != "" {
		t.Fatal("missing credentials produced a signed URL")
	}
	if _, err := c.Poll(t.Context(), protocol.Task{ID: testTaskID, Kind: "verify"}); err == nil {
		t.Fatal("missing credentials accepted for FC")
	}
}
