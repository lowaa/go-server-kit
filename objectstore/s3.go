package objectstore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"time"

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
	// Credentials replaces the key pair with credentials that can renew
	// themselves, such as an instance profile or container role. Set one
	// or the other, not both.
	Credentials aws.CredentialsProvider
	// UploadChecksum sends a CRC32 trailer with each upload. It requires
	// an HTTPS endpoint and a service that accepts aws-chunked uploads.
	UploadChecksum bool
}

type S3 struct {
	Store
	client   *s3.Client
	bucket   string
	checksum bool
}

// NewS3 uses path-style addressing. It makes no requests until first use.
func NewS3(cfg *S3Config) (*S3, error) {
	return newS3(cfg, nil)
}

// newS3 lets tests trust their own TLS certificates.
func newS3(cfg *S3Config, httpClient *http.Client) (*S3, error) {
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("objectstore: expected an HTTP or HTTPS endpoint")
	}
	if cfg.UploadChecksum && u.Scheme != "https" {
		// The SDK sends a checksum for a body it can't rewind only as a
		// trailer, and only over TLS.
		return nil, errors.New("objectstore: upload checksums require an HTTPS endpoint")
	}
	if cfg.Bucket == "" || cfg.Bucket == "." || cfg.Bucket == ".." || strings.ContainsAny(cfg.Bucket, "/:\\") {
		return nil, errors.New("objectstore: bucket required")
	}
	creds, err := credentialsFor(cfg)
	if err != nil {
		return nil, err
	}
	region := cfg.Region
	if region == "" {
		region = "us-east-1"
	}
	options := s3.Options{
		BaseEndpoint: aws.String(cfg.Endpoint), UsePathStyle: true, Region: region, Credentials: creds,
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
	}
	if httpClient != nil {
		options.HTTPClient = httpClient
	}
	b := &S3{client: s3.New(options), bucket: cfg.Bucket, checksum: cfg.UploadChecksum}
	b.store = b
	return b, nil
}

const renewBefore = 5 * time.Minute

func credentialsFor(cfg *S3Config) (aws.CredentialsProvider, error) {
	keyed := cfg.AccessKey != "" || cfg.SecretKey != "" || cfg.SessionToken != ""
	switch {
	case cfg.Credentials != nil && keyed:
		return nil, errors.New("objectstore: set either a key pair or a credentials provider, not both")
	case cfg.Credentials != nil:
		// The S3 client asks for credentials on every request. Renewing
		// early keeps a request signed just before expiry from being
		// refused in flight. An existing cache keeps the app's settings.
		if cache, ok := cfg.Credentials.(*aws.CredentialsCache); ok {
			return cache, nil
		}
		return aws.NewCredentialsCache(cfg.Credentials, func(o *aws.CredentialsCacheOptions) {
			o.ExpiryWindow = renewBefore
		}), nil
	case cfg.AccessKey == "" || cfg.SecretKey == "":
		return nil, errors.New("objectstore: credentials required")
	}
	return credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, cfg.SessionToken), nil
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
	if s.checksum {
		// Object Lock retention requires a checksum on every upload.
		in.ChecksumAlgorithm = types.ChecksumAlgorithmCrc32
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

func (s *S3) readError(ctx context.Context, err error) error {
	switch code(err) {
	case "NotFound":
		// A bodyless 404 doesn't say whether the bucket or key is missing.
		if check := s.Check(ctx); check != nil {
			return check
		}
		return ErrNotFound
	case "NoSuchKey":
		return ErrNotFound
	}
	return bucketError(err)
}

func (s *S3) get(ctx context.Context, key string) (io.ReadCloser, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil {
		return nil, s.readError(ctx, err)
	}
	return out.Body, nil
}

func (s *S3) open(ctx context.Context, key string) (content, int64, error) {
	out, err := s.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.bucket, Key: &key})
	if err != nil {
		return nil, 0, s.readError(ctx, err)
	}
	if out.ContentLength == nil {
		return nil, 0, errors.New("objectstore: service did not report the object size")
	}
	return &s3Content{store: s, ctx: ctx, key: key, etag: out.ETag}, *out.ContentLength, nil
}

// s3Content keeps one response open for as long as the reads are sequential,
// and makes a new request when they jump.
type s3Content struct {
	store  *S3
	ctx    context.Context
	key    string
	etag   *string
	body   io.ReadCloser
	pos    int64
	closed bool
}

func (c *s3Content) ReadAt(p []byte, offset int64) (int, error) {
	if c.closed {
		return 0, fs.ErrClosed
	}
	if c.body == nil || offset != c.pos {
		if err := c.request(offset); err != nil {
			return 0, err
		}
	}
	n, err := io.ReadFull(c.body, p)
	c.pos += int64(n)
	if err == io.EOF {
		// Reads stay within the object's size, so the response was cut short.
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func (c *s3Content) request(offset int64) error {
	if c.body != nil {
		_ = c.body.Close()
		c.body = nil
	}
	// The condition stops a read from mixing two versions of a replaced object.
	in := &s3.GetObjectInput{Bucket: &c.store.bucket, Key: &c.key, IfMatch: c.etag}
	if offset > 0 {
		in.Range = aws.String(fmt.Sprintf("bytes=%d-", offset))
	}
	out, err := c.store.client.GetObject(c.ctx, in)
	if err != nil {
		return c.store.readError(c.ctx, err)
	}
	if offset > 0 && !strings.HasPrefix(aws.ToString(out.ContentRange), fmt.Sprintf("bytes %d-", offset)) {
		_ = out.Body.Close()
		return errors.New("objectstore: service did not honour the requested range")
	}
	c.body, c.pos = out.Body, offset
	return nil
}

func (c *s3Content) Close() error {
	c.closed = true
	if c.body == nil {
		return nil
	}
	return c.body.Close()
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
