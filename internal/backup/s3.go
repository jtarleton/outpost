package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"

	"github.com/jtarleton/outpost/internal/config"
)

// EndpointEnv points the S3 client at an S3-compatible endpoint (S3Mock or MinIO in
// integration tests) with path-style addressing.
const EndpointEnv = "OUTPOST_S3_ENDPOINT"

// S3 lists and reads objects with the AWS SDK v2, which honours ~/.aws
// profiles, SSO and role chaining. It only ever calls ListObjectsV2 and
// GetObject — the whole of the IAM policy Outpost needs.
//
// The SDK reads the shared config files once, when a client is built. In DDEV
// the daemon can start before ~/.aws is linked, and an SSO login can happen
// after the daemon started, so a credential failure rebuilds the client from
// the files as they are now and retries once instead of failing until restart.
type S3 struct {
	aws    config.AWS
	mu     sync.Mutex
	client *s3.Client
}

// NewS3 builds a client for one source's aws block.
func NewS3(ctx context.Context, a config.AWS) (*S3, error) {
	client, err := buildClient(ctx, a)
	if err != nil {
		return nil, err
	}
	return &S3{aws: a, client: client}, nil
}

func buildClient(ctx context.Context, a config.AWS) (*s3.Client, error) {
	var opts []func(*awsconfig.LoadOptions) error
	if a.Profile != "" {
		opts = append(opts, awsconfig.WithSharedConfigProfile(a.Profile))
	}
	if a.Region != "" {
		opts = append(opts, awsconfig.WithRegion(a.Region))
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("load AWS config: %w", err)
	}
	endpoint := os.Getenv(EndpointEnv)
	return s3.NewFromConfig(cfg, func(o *s3.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
			o.UsePathStyle = true
		}
	}), nil
}

func (s *S3) current() *s3.Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.client
}

// retry runs call, and once more on a fresh client if the first attempt
// failed for want of credentials.
func (s *S3) retry(ctx context.Context, call func(*s3.Client) error) error {
	used := s.current()
	err := call(used)
	if err == nil || !credentialError(err) {
		return describe(err)
	}
	s.mu.Lock()
	if s.client == used {
		fresh, berr := buildClient(ctx, s.aws)
		if berr != nil {
			s.mu.Unlock()
			return describe(err)
		}
		s.client = fresh
	}
	next := s.client
	s.mu.Unlock()
	err = call(next)
	if err != nil && credentialError(err) && s.aws.Profile != "" {
		return fmt.Errorf("no usable AWS credentials for profile %q; check that profile in ~/.aws on the host (or run `aws sso login --profile %s`)", s.aws.Profile, s.aws.Profile)
	}
	return describe(err)
}

// List returns every object under prefix.
func (s *S3) List(ctx context.Context, bucket, prefix string) ([]Object, error) {
	var out []Object
	err := s.retry(ctx, func(c *s3.Client) error {
		out = nil
		p := s3.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{
			Bucket: aws.String(bucket),
			Prefix: aws.String(prefix),
		})
		for p.HasMorePages() {
			page, err := p.NextPage(ctx)
			if err != nil {
				return err
			}
			for _, o := range page.Contents {
				out = append(out, Object{
					Key:          aws.ToString(o.Key),
					Size:         aws.ToInt64(o.Size),
					LastModified: aws.ToTime(o.LastModified),
				})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Check proves the credentials can list the prefix, which is exactly the
// permission a pull needs (cheaper and more honest than sts:GetCallerIdentity,
// which a minimal policy may not grant).
func (s *S3) Check(ctx context.Context, bucket, prefix string) error {
	return s.retry(ctx, func(c *s3.Client) error {
		_, err := c.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
			Bucket: aws.String(bucket), Prefix: aws.String(prefix), MaxKeys: aws.Int32(1),
		})
		return err
	})
}

// Open streams an object. The caller reads it straight into gunzip; nothing is
// written to disk.
func (s *S3) Open(ctx context.Context, bucket, key string) (io.ReadCloser, int64, error) {
	var out *s3.GetObjectOutput
	err := s.retry(ctx, func(c *s3.Client) error {
		var err error
		out, err = c.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(bucket), Key: aws.String(key)})
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	return out.Body, aws.ToInt64(out.ContentLength), nil
}

// credentialError reports whether err means the client had no usable
// credentials, as opposed to S3 refusing or failing the request. Expired SSO
// tokens count: `aws sso login` on the host refreshes the cache the files point to.
func credentialError(err error) bool {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		switch ae.ErrorCode() {
		case "ExpiredToken", "ExpiredTokenException", "InvalidAccessKeyId":
			return true
		}
		return false
	}
	return containsAny(err.Error(), noCredentialHints...)
}

var noCredentialHints = []string{"failed to refresh cached credentials", "no EC2 IMDS role found", "get identity", "SSO"}

// describe turns SDK errors into one-line, credential-free messages with a
// hint for the usual causes.
func describe(err error) error {
	if err == nil {
		return nil
	}
	var ae smithy.APIError
	if errors.As(err, &ae) {
		switch ae.ErrorCode() {
		case "AccessDenied":
			return errors.New("access denied: the AWS identity needs s3:ListBucket and s3:GetObject on this prefix")
		case "NoSuchBucket":
			return errors.New("bucket does not exist")
		case "InvalidAccessKeyId", "SignatureDoesNotMatch":
			return errors.New("AWS rejected the credentials; check the profile")
		case "ExpiredToken", "ExpiredTokenException":
			return errors.New("AWS session expired; run `aws sso login` on the host")
		}
		return fmt.Errorf("S3 %s", ae.ErrorCode())
	}
	msg := err.Error()
	if containsAny(msg, noCredentialHints...) {
		return errors.New("no usable AWS credentials; set AWS_PROFILE (and run `aws sso login` on the host for SSO)")
	}
	return err
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// Clients caches one S3 client per (profile, region).
type Clients struct {
	mu sync.Mutex
	m  map[config.AWS]*S3
}

// For returns the client for an aws block, building it once.
func (c *Clients) For(ctx context.Context, a config.AWS) (*S3, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s, ok := c.m[a]; ok {
		return s, nil
	}
	s, err := NewS3(ctx, a)
	if err != nil {
		return nil, err
	}
	if c.m == nil {
		c.m = map[config.AWS]*S3{}
	}
	c.m[a] = s
	return s, nil
}
