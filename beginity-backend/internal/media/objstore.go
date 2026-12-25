package media

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// ObjectStore is the narrow storage interface the service depends on. The AWS
// SDK implementation works with AWS S3, SeaweedFS, MinIO, R2 and other
// S3-compatible providers; business logic never sees provider specifics.
type ObjectStore interface {
	CreateMultipart(ctx context.Context, key, contentType string) (string, error)
	PresignUploadPart(ctx context.Context, key, uploadID string, part int32, size int64, sha256 []byte, ttl time.Duration) (PresignedRequest, error)
	ListParts(ctx context.Context, key, uploadID string) ([]StoredPart, error)
	CompleteMultipart(ctx context.Context, key, uploadID string, parts []StoredPart) error
	AbortMultipart(ctx context.Context, key, uploadID string) error
	Head(ctx context.Context, key string) (size int64, exists bool, err error)
	Download(ctx context.Context, key, path string, maxBytes int64) (int64, error)
	Upload(ctx context.Context, key, path, contentType, cacheControl string) error
	PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error)
	ListMultipart(ctx context.Context, prefix string) ([]PendingMultipart, error)
	DeletePrefix(ctx context.Context, prefix string) error
	DeleteObject(ctx context.Context, key string) error
}

type PresignedRequest struct {
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	Expires time.Time         `json:"expiresAt"`
}

type StoredPart struct {
	Number int32
	Size   int64
	ETag   string
}

type PendingMultipart struct {
	Key       string
	UploadID  string
	Initiated time.Time
}

var ErrNoSuchUpload = errors.New("multipart upload not found")

type S3Config struct {
	Endpoint  string // empty for AWS; set for SeaweedFS/MinIO/R2
	Region    string
	AccessKey string
	SecretKey string
	Bucket    string
	PathStyle bool
	// PublicEndpoint is the endpoint clients reach for presigned URLs when it
	// differs from the service's private endpoint (e.g. internal DNS).
	PublicEndpoint string
}

type S3Store struct {
	bucket  string
	client  *s3.Client
	presign *s3.PresignClient
}

func NewS3Store(cfg S3Config) (*S3Store, error) {
	if cfg.Bucket == "" || cfg.Region == "" || cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, errors.New("S3 bucket, region and credentials are required")
	}
	base := s3.Options{
		Region:       cfg.Region,
		Credentials:  credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, ""),
		UsePathStyle: cfg.PathStyle,
		HTTPClient:   &http.Client{Timeout: 0, Transport: &http.Transport{MaxIdleConnsPerHost: 64, IdleConnTimeout: 90 * time.Second}},
		// Only send/require checksums where the API demands them; presigned
		// parts carry an explicit SHA-256 instead.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}
	if cfg.Endpoint != "" {
		base.BaseEndpoint = aws.String(cfg.Endpoint)
	}
	client := s3.New(base)
	presignOpts := base
	if cfg.PublicEndpoint != "" {
		presignOpts.BaseEndpoint = aws.String(cfg.PublicEndpoint)
	}
	return &S3Store{bucket: cfg.Bucket, client: client, presign: s3.NewPresignClient(s3.New(presignOpts))}, nil
}

func (s *S3Store) EnsureBucket(ctx context.Context) error {
	_, err := s.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: &s.bucket})
	if err == nil {
		return nil
	}
	_, err = s.client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &s.bucket})
	return err
}

func (s *S3Store) CreateMultipart(ctx context.Context, key, contentType string) (string, error) {
	out, err := s.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: &s.bucket, Key: &key, ContentType: aws.String(contentType),
		ServerSideEncryption: "", // SSE configured as a bucket default in production
	})
	if err != nil {
		return "", err
	}
	return aws.ToString(out.UploadId), nil
}

func (s *S3Store) PresignUploadPart(ctx context.Context, key, uploadID string, part int32, size int64, sum []byte, ttl time.Duration) (PresignedRequest, error) {
	in := &s3.UploadPartInput{
		Bucket: &s.bucket, Key: &key, UploadId: &uploadID, PartNumber: aws.Int32(part),
		ContentLength:  aws.Int64(size),
		ChecksumSHA256: aws.String(base64.StdEncoding.EncodeToString(sum)),
	}
	req, err := s.presign.PresignUploadPart(ctx, in, s3.WithPresignExpires(ttl))
	if err != nil {
		return PresignedRequest{}, err
	}
	headers := map[string]string{}
	for k, v := range req.SignedHeader {
		lk := strings.ToLower(k)
		if lk == "host" || lk == "content-length" || len(v) == 0 {
			continue // browsers set these themselves; values are bound by the signature
		}
		headers[lk] = v[0]
	}
	return PresignedRequest{Method: req.Method, URL: req.URL, Headers: headers, Expires: time.Now().Add(ttl)}, nil
}

func (s *S3Store) ListParts(ctx context.Context, key, uploadID string) ([]StoredPart, error) {
	var parts []StoredPart
	var marker *string
	for {
		out, err := s.client.ListParts(ctx, &s3.ListPartsInput{Bucket: &s.bucket, Key: &key, UploadId: &uploadID, PartNumberMarker: marker, MaxParts: aws.Int32(1000)})
		if err != nil {
			if isNoSuchUpload(err) {
				return nil, ErrNoSuchUpload
			}
			return nil, err
		}
		for _, p := range out.Parts {
			parts = append(parts, StoredPart{Number: aws.ToInt32(p.PartNumber), Size: aws.ToInt64(p.Size), ETag: aws.ToString(p.ETag)})
		}
		if !aws.ToBool(out.IsTruncated) {
			break
		}
		marker = out.NextPartNumberMarker
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].Number < parts[j].Number })
	return parts, nil
}

func (s *S3Store) CompleteMultipart(ctx context.Context, key, uploadID string, parts []StoredPart) error {
	completed := make([]types.CompletedPart, 0, len(parts))
	for _, p := range parts {
		completed = append(completed, types.CompletedPart{PartNumber: aws.Int32(p.Number), ETag: aws.String(p.ETag)})
	}
	_, err := s.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: &s.bucket, Key: &key, UploadId: &uploadID,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: completed},
	})
	if isNoSuchUpload(err) {
		return ErrNoSuchUpload
	}
	return err
}

func (s *S3Store) AbortMultipart(ctx context.Context, key, uploadID string) error {
	_, err := s.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: &s.bucket, Key: &key, UploadId: &uploadID})
	if isNoSuchUpload(err) {
		return nil
	}
	return err
}

func (s *S3Store) Head(ctx context.Context, key string) (int64, bool, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil {
		var apiErr smithy.APIError
		if errors.As(err, &apiErr) && (apiErr.ErrorCode() == "NotFound" || apiErr.ErrorCode() == "NoSuchKey") {
			return 0, false, nil
		}
		return 0, false, err
	}
	return aws.ToInt64(out.ContentLength), true, nil
}

func (s *S3Store) Download(ctx context.Context, key, path string, maxBytes int64) (int64, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil {
		return 0, err
	}
	defer out.Body.Close()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	n, err := io.Copy(f, io.LimitReader(out.Body, maxBytes+1))
	if err != nil {
		return n, err
	}
	if n > maxBytes {
		return n, fmt.Errorf("object exceeds %d bytes", maxBytes)
	}
	return n, f.Sync()
}

func (s *S3Store) Upload(ctx context.Context, key, path, contentType, cacheControl string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	_, err = s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &s.bucket, Key: &key, Body: f, ContentLength: aws.Int64(st.Size()),
		ContentType: aws.String(contentType), CacheControl: aws.String(cacheControl),
	})
	return err
}

func (s *S3Store) PresignGet(ctx context.Context, key string, ttl time.Duration) (string, error) {
	req, err := s.presign.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &key}, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", err
	}
	return req.URL, nil
}

func (s *S3Store) ListMultipart(ctx context.Context, prefix string) ([]PendingMultipart, error) {
	var out []PendingMultipart
	var keyMarker, idMarker *string
	for {
		res, err := s.client.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: &s.bucket, Prefix: aws.String(prefix), KeyMarker: keyMarker, UploadIdMarker: idMarker})
		if err != nil {
			return nil, err
		}
		for _, u := range res.Uploads {
			out = append(out, PendingMultipart{Key: aws.ToString(u.Key), UploadID: aws.ToString(u.UploadId), Initiated: aws.ToTime(u.Initiated)})
		}
		if !aws.ToBool(res.IsTruncated) {
			return out, nil
		}
		keyMarker, idMarker = res.NextKeyMarker, res.NextUploadIdMarker
	}
}

func (s *S3Store) DeletePrefix(ctx context.Context, prefix string) error {
	if prefix == "" || !strings.HasSuffix(prefix, "/") {
		return errors.New("refusing to delete a non-directory prefix")
	}
	p := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{Bucket: &s.bucket, Prefix: &prefix})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return err
		}
		for _, o := range page.Contents {
			if _, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: o.Key}); err != nil {
				return err
			}
		}
	}
	return nil
}

func isNoSuchUpload(err error) bool {
	var apiErr smithy.APIError
	return err != nil && errors.As(err, &apiErr) && apiErr.ErrorCode() == "NoSuchUpload"
}

func (s *S3Store) DeleteObject(ctx context.Context, key string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: &key})
	return err
}
