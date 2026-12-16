// Package aliyun connects Vora's host to OSS and FC 3.0. Media bytes stay
// between the browser, OSS and the functions.
package aliyun

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	openapi "github.com/alibabacloud-go/darabonba-openapi/v2/utils"
	fc "github.com/alibabacloud-go/fc-20230330/v4/client"
	"github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	osscred "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss/credentials"
	"github.com/aliyun/credentials-go/credentials"
	"github.com/go-wheels/vora/internal/protocol"
)

type OSSConfig struct {
	Region, Bucket string
	// Prefix reserves the same directory in OSS and on the CDN. Defaults to vora/.
	Prefix string
	// Endpoint is a regional OSS endpoint. The default uses the internal network.
	Endpoint string
	// UploadEndpoint is an HTTPS CNAME bound to Bucket. Empty uses public OSS.
	UploadEndpoint string
	// Credential defaults to the Alibaba Cloud credential chain for OSS and FC.
	// Give each Media its own provider unless it supports concurrent access.
	Credential credentials.Credential `json:"-"`
}

type FCConfig struct {
	Endpoint, VerifyFunction, TranscodeFunction string
}

type Client struct {
	bucket, prefix    string
	store, signer     *oss.Client
	functions         *fc.Client
	verify, transcode string
}

// Some credentials-go providers mutate their session cache without a lock.
// Serialize resolution across the OSS clients and FC, not the signed requests.
type sharedCredential struct {
	credentials.Credential
	mu sync.Mutex
}

func (c *sharedCredential) GetCredential() (*credentials.CredentialModel, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	model, err := c.Credential.GetCredential()
	if err != nil {
		return nil, err
	}
	if model == nil || strings.TrimSpace(oss.ToString(model.AccessKeyId)) == "" ||
		strings.TrimSpace(oss.ToString(model.AccessKeySecret)) == "" {
		return nil, errors.New("aliyun: missing credential")
	}
	// The default credential chain reports type "default" even for STS keys.
	temporary := strings.HasPrefix(oss.ToString(model.AccessKeyId), "STS.")
	switch oss.ToString(model.Type) {
	case "sts", "ram_role_arn", "ecs_ram_role", "oidc_role_arn", "credentials_uri", "credential_uri":
		temporary = true
	}
	if temporary && strings.TrimSpace(oss.ToString(model.SecurityToken)) == "" {
		return nil, errors.New("aliyun: missing session token")
	}
	return model, nil
}

var regionName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// endpoint accepts a bare host or an HTTPS origin. Paths and credentials
// must never be included in an endpoint used for signing.
func endpoint(value string) (string, error) {
	if value == "" {
		return "", nil
	}
	if !strings.Contains(value, "://") {
		value = "https://" + value
	}
	u, err := url.Parse(value)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("aliyun: expected an HTTPS endpoint without a path")
	}
	return u.Host, nil
}

func New(o OSSConfig, f FCConfig) (*Client, error) {
	if !regionName.MatchString(o.Region) || !oss.IsValidBucketName(&o.Bucket) {
		return nil, errors.New("aliyun: valid region and OSS bucket required")
	}
	prefix, err := protocol.NormalizePrefix(o.Prefix)
	if err != nil {
		return nil, err
	}
	internal, err := endpoint(o.Endpoint)
	if err != nil {
		return nil, err
	}
	upload, err := endpoint(o.UploadEndpoint)
	if err != nil {
		return nil, err
	}
	api, err := endpoint(f.Endpoint)
	if err != nil {
		return nil, err
	}
	cred := o.Credential
	if cred == nil {
		cred, err = credentials.NewCredential(nil)
		if err != nil {
			return nil, err
		}
	}
	cred = &sharedCredential{Credential: cred}
	provider := osscred.CredentialsProviderFunc(func(ctx context.Context) (osscred.Credentials, error) {
		if err := ctx.Err(); err != nil {
			return osscred.Credentials{}, err
		}
		c, err := cred.GetCredential()
		if err != nil {
			return osscred.Credentials{}, err
		}
		return osscred.Credentials{
			AccessKeyID: oss.ToString(c.AccessKeyId), AccessKeySecret: oss.ToString(c.AccessKeySecret),
			SecurityToken: oss.ToString(c.SecurityToken),
		}, nil
	})
	base := func() *oss.Config {
		return oss.LoadDefaultConfig().WithRegion(o.Region).WithCredentialsProvider(provider).
			WithSignatureVersion(oss.SignatureVersionV4).WithConnectTimeout(5 * time.Second).
			WithReadWriteTimeout(30 * time.Second)
	}
	store := base()
	if internal == "" {
		store.WithUseInternalEndpoint(true)
	} else {
		store.WithEndpoint("https://" + internal)
	}
	signer := base().WithAdditionalHeaders([]string{"content-length"})
	if upload != "" {
		signer.WithEndpoint("https://" + upload).WithUseCName(true)
	}
	cfg := &openapi.Config{
		RegionId: &o.Region, Credential: cred,
		ConnectTimeout: oss.Ptr(5000), ReadTimeout: oss.Ptr(15000),
	}
	if api != "" {
		cfg.Endpoint = &api
	}
	functions, err := fc.NewClient(cfg)
	if err != nil {
		return nil, err
	}
	functions.HttpClient = &fcHTTP{}
	// The v4.8.4 SDK ships a trailing tab on the ap-southeast-5 endpoint.
	functions.Endpoint = oss.Ptr(strings.TrimSpace(oss.ToString(functions.Endpoint)))
	if f.VerifyFunction == "" {
		f.VerifyFunction = "vora-verify"
	}
	if f.TranscodeFunction == "" {
		f.TranscodeFunction = "vora-transcode"
	}
	return &Client{
		bucket: o.Bucket, prefix: prefix, store: oss.NewClient(store),
		signer: oss.NewClient(signer), functions: functions,
		verify: f.VerifyFunction, transcode: f.TranscodeFunction,
	}, nil
}
