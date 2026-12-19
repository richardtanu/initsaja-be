// Package storage wraps S3-compatible object storage (AWS S3, Cloudflare R2,
// MinIO). Browsers upload straight to storage with a signed PUT URL, so file
// bytes never pass through the API.
package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

var ErrNotFound = errors.New("storage: object not found")

// SignedRequest is what a client needs to upload one file.
type SignedRequest struct {
	URL       string            `json:"url"`
	Method    string            `json:"method"`
	Headers   map[string]string `json:"headers"`
	ExpiresAt time.Time         `json:"expires_at"`
}

type Store interface {
	PresignPut(ctx context.Context, key, contentType string, size int64, ttl time.Duration) (SignedRequest, error)
	// Size returns the stored object's size, or ErrNotFound.
	Size(ctx context.Context, key string) (int64, error)
	Open(ctx context.Context, key string) (io.ReadCloser, error)
}

type S3Config struct {
	Endpoint       string // empty for AWS
	PublicEndpoint string // host browsers use; defaults to Endpoint
	Region         string
	Bucket         string
	AccessKey      string
	SecretKey      string
	UsePathStyle   bool
}

type S3 struct {
	bucket  string
	client  *s3.Client // internal endpoint
	presign *s3.PresignClient
}

func NewS3(cfg S3Config) *S3 {
	mk := func(endpoint string) *s3.Client {
		opts := s3.Options{
			Region:       cfg.Region,
			UsePathStyle: cfg.UsePathStyle,
		}
		if cfg.AccessKey != "" {
			opts.Credentials = credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, "")
		}
		if endpoint != "" {
			opts.BaseEndpoint = aws.String(endpoint)
		}
		return s3.New(opts)
	}
	public := cfg.PublicEndpoint
	if public == "" {
		public = cfg.Endpoint
	}
	return &S3{
		bucket:  cfg.Bucket,
		client:  mk(cfg.Endpoint),
		presign: s3.NewPresignClient(mk(public)),
	}
}

func (s *S3) PresignPut(ctx context.Context, key, contentType string, size int64, ttl time.Duration) (SignedRequest, error) {
	req, err := s.presign.PresignPutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(key),
		ContentType:   aws.String(contentType),
		ContentLength: aws.Int64(size),
	}, s3.WithPresignExpires(ttl))
	if err != nil {
		return SignedRequest{}, fmt.Errorf("presign: %w", err)
	}
	headers := map[string]string{"Content-Type": contentType}
	return SignedRequest{URL: req.URL, Method: http.MethodPut, Headers: headers, ExpiresAt: time.Now().Add(ttl)}, nil
}

func (s *S3) Size(ctx context.Context, key string) (int64, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		var nf *types.NotFound
		if errors.As(err, &nf) {
			return 0, ErrNotFound
		}
		return 0, err
	}
	return aws.ToInt64(out.ContentLength), nil
}

func (s *S3) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key)})
	if err != nil {
		var nk *types.NoSuchKey
		if errors.As(err, &nk) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return out.Body, nil
}

// Memory is an in-process Store for tests and local experiments.
type Memory struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func NewMemory() *Memory { return &Memory{objects: map[string][]byte{}} }

func (m *Memory) Put(key string, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objects[key] = append([]byte(nil), data...)
}

func (m *Memory) PresignPut(_ context.Context, key, contentType string, _ int64, ttl time.Duration) (SignedRequest, error) {
	return SignedRequest{URL: "memory://" + key, Method: http.MethodPut, Headers: map[string]string{"Content-Type": contentType}, ExpiresAt: time.Now().Add(ttl)}, nil
}

func (m *Memory) Size(_ context.Context, key string) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[key]
	if !ok {
		return 0, ErrNotFound
	}
	return int64(len(b)), nil
}

func (m *Memory) Open(_ context.Context, key string) (io.ReadCloser, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.objects[key]
	if !ok {
		return nil, ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

// SetupBucket creates the bucket if it is missing and lets the given web
// origins PUT to it with signed URLs (browser uploads need CORS). Meant for
// local stacks and first deploys; it overwrites the bucket's CORS rules.
func (s *S3) SetupBucket(ctx context.Context, origins []string) error {
	if _, err := s.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: aws.String(s.bucket)}); err != nil {
		if _, err := s.client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: aws.String(s.bucket)}); err != nil {
			var owned *types.BucketAlreadyOwnedByYou
			if !errors.As(err, &owned) {
				return fmt.Errorf("create bucket: %w", err)
			}
		}
	}
	if len(origins) == 0 {
		return nil
	}
	_, err := s.client.PutBucketCors(ctx, &s3.PutBucketCorsInput{
		Bucket: aws.String(s.bucket),
		CORSConfiguration: &types.CORSConfiguration{CORSRules: []types.CORSRule{{
			AllowedOrigins: origins,
			AllowedMethods: []string{"PUT", "GET", "HEAD"},
			AllowedHeaders: []string{"*"},
			ExposeHeaders:  []string{"ETag"},
			MaxAgeSeconds:  aws.Int32(3600),
		}}},
	})
	if err != nil {
		return fmt.Errorf("set bucket CORS: %w", err)
	}
	return nil
}
