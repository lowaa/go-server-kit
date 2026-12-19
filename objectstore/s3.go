package objectstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

type S3Config struct {
	Endpoint     string
	Bucket       string
	Region       string
	AccessKey    string
	SecretKey    string
	SessionToken string
}

type S3 struct {
	Store
	client *s3.Client
	bucket string
}

// NewS3 uses path-style addressing. It makes no requests until first use.
func NewS3(cfg *S3Config) (*S3, error) {
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("objectstore: expected an HTTP or HTTPS endpoint")
	}
	if cfg.Bucket == "" || cfg.Bucket == "." || cfg.Bucket == ".." || strings.ContainsAny(cfg.Bucket, "/:\\") || cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, errors.New("objectstore: bucket and credentials required")
	}
	region := cfg.Region
	if region == "" {
		region = "us-east-1"
	}
	client := s3.New(s3.Options{
		BaseEndpoint: aws.String(cfg.Endpoint), UsePathStyle: true, Region: region,
		Credentials:                credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, cfg.SessionToken),
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
	})
	b := &S3{client: client, bucket: cfg.Bucket}
	b.store = b
	return b, nil
}

func code(err error) string {
	var api smithy.APIError
	if errors.As(err, &api) {
		return api.ErrorCode()
	}
	return ""
}

func bucketError(err error) error {
	if code(err) == "NoSuchBucket" {
		return ErrBucketNotFound
	}
	return err
}

// Check verifies access without creating a bucket.
func (s *S3) Check(ctx context.Context) error {
	_, err := s.client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: &s.bucket})
	if code(err) == "NotFound" {
		return ErrBucketNotFound
	}
	return bucketError(err)
}

// EnsureBucket is for development and test setups only.
func (s *S3) EnsureBucket(ctx context.Context) error {
	if err := s.Check(ctx); !errors.Is(err, ErrBucketNotFound) {
		return err
	}
	in := &s3.CreateBucketInput{Bucket: &s.bucket}
	if region := s.client.Options().Region; region != "us-east-1" {
		in.CreateBucketConfiguration = &types.CreateBucketConfiguration{LocationConstraint: types.BucketLocationConstraint(region)}
	}
	_, err := s.client.CreateBucket(ctx, in)
	if code(err) == "BucketAlreadyOwnedByYou" {
		return s.Check(ctx)
	}
	return err
}

func (s *S3) put(ctx context.Context, key string, body io.Reader, size int64, contentType string, exclusive bool) error {
	in := &s3.PutObjectInput{Bucket: &s.bucket, Key: &key, ContentLength: &size, ContentType: &contentType}
	if size > 0 {
		in.Body = body
	}
	if exclusive {
		in.IfNoneMatch = aws.String("*")
	}
	_, err := s.client.PutObject(ctx, in, func(o *s3.Options) {
		// A non-seekable body cannot be hashed before sending or replayed.
		o.APIOptions = append(o.APIOptions, v4.SwapComputePayloadSHA256ForUnsignedPayloadMiddleware)
		o.Retryer = aws.NopRetryer{}
	})
	if exclusive {
		switch code(err) {
		case "PreconditionFailed":
			return ErrExists
		case "ConditionalRequestConflict":
			// A simultaneous delete can also conflict. Confirm there is a
			// winner before callers rely on an object being present.
			_, check := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.bucket, Key: &key})
			if check == nil {
				return ErrExists
			}
		}
	}
	return bucketError(err)
}

func (s *S3) get(ctx context.Context, key string) (io.ReadCloser, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &key})
	switch code(err) {
	case "NotFound":
		// A bodyless 404 doesn't say whether the bucket or key is missing.
		if check := s.Check(ctx); check != nil {
			return nil, check
		}
		return nil, ErrNotFound
	case "NoSuchKey":
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, bucketError(err)
	}
	return out.Body, nil
}

func (s *S3) remove(ctx context.Context, key string) error {
	_, err := s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.bucket, Key: &key})
	return bucketError(err)
}

func (s *S3) list(ctx context.Context, prefix string, visit func(Object) error) error {
	pages := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{
		Bucket: &s.bucket, Prefix: &prefix, EncodingType: types.EncodingTypeUrl,
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return bucketError(err)
		}
		for _, item := range page.Contents {
			key := aws.ToString(item.Key)
			if page.EncodingType == types.EncodingTypeUrl {
				key, err = url.PathUnescape(key)
				if err != nil {
					return fmt.Errorf("objectstore: decode key: %w", err)
				}
			}
			if err := visit(Object{Key: key, LastModified: aws.ToTime(item.LastModified)}); err != nil {
				return err
			}
		}
	}
	return nil
}
