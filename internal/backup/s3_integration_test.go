//go:build integration

package backup

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/jtarleton/outpost/internal/config"
)

// Run against an S3-compatible server (CI uses Adobe S3Mock):
//
//	docker run -d -p 9090:9090 adobe/s3mock
//	OUTPOST_S3_ENDPOINT=http://127.0.0.1:9090 AWS_ACCESS_KEY_ID=test \
//	AWS_SECRET_ACCESS_KEY=test AWS_REGION=us-east-1 \
//	go test -tags integration ./internal/backup
func s3server(t *testing.T) (*S3, string) {
	t.Helper()
	if os.Getenv(EndpointEnv) == "" {
		t.Skip(EndpointEnv + " not set; see the comment above for running S3Mock")
	}
	ctx := context.Background()
	s, err := NewS3(ctx, config.AWS{Region: "us-east-1"})
	if err != nil {
		t.Fatal(err)
	}
	bucket := fmt.Sprintf("outpost-it-%d", time.Now().UnixNano())
	if _, err := s.client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(bucket)}); err != nil {
		t.Fatal(err)
	}
	return s, bucket
}

func put(t *testing.T, s *S3, bucket, key string, body []byte) {
	t.Helper()
	_, err := s.client.PutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(bucket), Key: aws.String(key), Body: bytes.NewReader(body),
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestS3ListFindOpen(t *testing.T) {
	ctx := context.Background()
	s, bucket := s3server(t)

	put(t, s, bucket, "prod/db/site-20261215T030000.sql.gz", []byte("older"))
	put(t, s, bucket, "prod/db/site-20261216T030000.sql.gz", []byte("newest dump"))
	put(t, s, bucket, "prod/db/site-20261216T030000.sql.gz.sha256", []byte("x"))
	put(t, s, bucket, "stage/db/site-20261217T030000.sql.gz", []byte("other env"))
	// Enough objects to force pagination (default page is 1000).
	for i := 0; i < 1005; i++ {
		put(t, s, bucket, fmt.Sprintf("prod/db/noise/%04d.txt", i), nil)
	}

	objs, err := s.List(ctx, bucket, "prod/db/")
	if err != nil {
		t.Fatal(err)
	}
	if len(objs) != 1008 {
		t.Fatalf("listed %d objects, want 1008 (pagination?)", len(objs))
	}

	db := &config.DB{Bucket: bucket, Prefix: "prod/db/", Match: `\.sql\.gz$`, KeyPattern: `(?P<ts>\d{8}T\d{6})`}
	b, _, err := Find(ctx, s, db, "")
	if err != nil {
		t.Fatal(err)
	}
	if b.Key != "prod/db/site-20261216T030000.sql.gz" || b.TimeSource != TimeFromKey {
		t.Fatalf("picked %+v", b)
	}

	rc, size, err := s.Open(ctx, bucket, b.Key)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	body, _ := io.ReadAll(rc)
	if string(body) != "newest dump" || size != int64(len(body)) {
		t.Fatalf("body %q size %d", body, size)
	}

	if err := s.Check(ctx, bucket, "prod/db/"); err != nil {
		t.Fatalf("check: %v", err)
	}
}

func TestS3Errors(t *testing.T) {
	ctx := context.Background()
	s, _ := s3server(t)
	_, err := s.List(ctx, "outpost-no-such-bucket-x", "")
	if err == nil || !strings.Contains(err.Error(), "bucket does not exist") {
		t.Fatalf("got %v", err)
	}
}
