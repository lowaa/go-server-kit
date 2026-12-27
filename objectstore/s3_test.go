package objectstore

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/endpointcreds"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// rustFS starts a disposable S3-compatible service with fresh credentials,
// over HTTPS with a client that trusts it when secure is set.
func rustFS(t *testing.T, secure bool) (S3Config, *http.Client) {
	t.Helper()
	const image = "rustfs/rustfs:1.0.7@sha256:69bd3c4d8d79b74723bfd68c9fbd9085155d4d4b44a5a136d87502f3075cc68c"
	ctx := t.Context()
	cfg := S3Config{Bucket: "objects", AccessKey: rand.Text(), SecretKey: rand.Text()}
	scheme, ready, client := "http", wait.ForHTTP("/health/ready").WithPort("9000/tcp"), (*http.Client)(nil)
	opts := []testcontainers.ContainerCustomizer{
		testcontainers.WithEnv(map[string]string{
			"RUSTFS_ACCESS_KEY": cfg.AccessKey, "RUSTFS_SECRET_KEY": cfg.SecretKey, "RUSTFS_VOLUMES": "/data",
		}), testcontainers.WithExposedPorts("9000/tcp"),
	}
	if secure {
		certPEM, keyPEM, pool := selfSigned(t)
		scheme, client = "https", &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "localhost", MinVersion: tls.VersionTLS12}}}
		ready = ready.WithTLS(true, client.Transport.(*http.Transport).TLSClientConfig)
		opts = append(opts,
			testcontainers.WithEnv(map[string]string{"RUSTFS_TLS_PATH": "/tls"}),
			testcontainers.WithFiles(
				testcontainers.ContainerFile{Reader: bytes.NewReader(certPEM), ContainerFilePath: "/tls/rustfs_cert.pem", FileMode: 0o644},
				testcontainers.ContainerFile{Reader: bytes.NewReader(keyPEM), ContainerFilePath: "/tls/rustfs_key.pem", FileMode: 0o644},
			))
	}
	ctr, err := testcontainers.Run(ctx, image, append(opts, testcontainers.WithWaitStrategy(ready))...)
	testcontainers.CleanupContainer(t, ctr)
	require.NoError(t, err)
	cfg.Endpoint, err = ctr.PortEndpoint(ctx, "9000/tcp", scheme)
	require.NoError(t, err)
	return cfg, client
}

// selfSigned makes a certificate for localhost. The client checks that
// name whichever address Docker publishes the port on.
func selfSigned(t *testing.T) (certPEM, keyPEM []byte, pool *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "localhost"},
		DNSNames:  []string{"localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	pool = x509.NewCertPool()
	pool.AddCert(cert)
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), pool
}

func TestRustFS(t *testing.T) {
	ctx := t.Context()
	cfg, _ := rustFS(t, false)
	b, err := NewS3(&cfg)
	require.NoError(t, err)
	require.ErrorIs(t, b.Check(ctx), ErrBucketNotFound)
	_, err = b.Get(ctx, "key")
	require.ErrorIs(t, err, ErrBucketNotFound)
	_, err = b.Open(ctx, "key")
	require.ErrorIs(t, err, ErrBucketNotFound)
	require.ErrorIs(t, b.PutIfAbsent(ctx, "key", strings.NewReader("x"), 1), ErrBucketNotFound)
	require.NoError(t, b.EnsureBucket(ctx))
	require.NoError(t, b.EnsureBucket(ctx))
	require.NoError(t, b.Check(ctx))
	cfg.SecretKey = rand.Text()
	wrong, err := NewS3(&cfg)
	require.NoError(t, err)
	err = wrong.Check(ctx)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrBucketNotFound)
	_, err = wrong.Get(ctx, "key")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrNotFound)
	_, err = wrong.Open(ctx, "key")
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrNotFound)
	t.Run("Conformance", func(t *testing.T) { conformance(t, &b.Store) })
}

func TestRustFSUploadChecksum(t *testing.T) {
	cfg, client := rustFS(t, true)
	cfg.UploadChecksum = true
	b, err := newS3(&cfg, client)
	require.NoError(t, err)
	ctx := t.Context()
	require.NoError(t, b.EnsureBucket(ctx))
	require.NoError(t, b.PutIfAbsent(ctx, "summed", strings.NewReader("abc"), 3))
	// The service keeps the checksum only if it read the trailer.
	head, err := b.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &b.bucket, Key: aws.String("summed"), ChecksumMode: types.ChecksumModeEnabled})
	require.NoError(t, err)
	require.Equal(t, crc32Base64("abc"), aws.ToString(head.ChecksumCRC32))
	require.NoError(t, b.Delete(ctx, "summed"))
	t.Run("Conformance", func(t *testing.T) { conformance(t, &b.Store) })
}

// Cancelling closes the connection while the source still blocks, so the
// service's answer can come with no failed read to explain it.
func TestS3UploadCancelledWhileTheSourceBlocks(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
		_, err := io.ReadFull(r.Body, make([]byte, 2))
		assert.NoError(t, err)
		cancel()
		return incompleteBody(r), nil
	})}
	b, err := newS3(&S3Config{Endpoint: "http://localhost", Bucket: "objects", AccessKey: "a", SecretKey: "b"}, client)
	require.NoError(t, err)
	err = b.PutIfAbsent(ctx, "key", strings.NewReader("abcd"), 4)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, "IncompleteBody", code(err), "the service's own error is kept")
}

func incompleteBody(r *http.Request) *http.Response {
	return &http.Response{
		StatusCode: http.StatusBadRequest, Header: http.Header{}, Request: r,
		Body: io.NopCloser(strings.NewReader("<Error><Code>IncompleteBody</Code></Error>")),
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A real service can answer a body that stopped short before the client
// reports why it stopped. Here it always does.
func TestS3UploadReportsWhyTheBodyStoppedShort(t *testing.T) {
	broken := errors.New("source broke")
	for name, tc := range map[string]struct {
		body func(cancel func()) io.Reader
		want error
	}{
		"cancelled": {func(cancel func()) io.Reader {
			return io.MultiReader(strings.NewReader("ab"), readerFunc(func([]byte) (int, error) {
				cancel()
				return 0, nil
			}))
		}, context.Canceled},
		"too short": {func(func()) io.Reader { return strings.NewReader("ab") }, ErrSize},
		"broken source": {func(func()) io.Reader {
			return io.MultiReader(strings.NewReader("ab"), iotest.ErrReader(broken))
		}, broken},
	} {
		t.Run(name, func(t *testing.T) {
			client := &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
				_, err := io.Copy(io.Discard, r.Body)
				assert.ErrorIs(t, err, tc.want)
				return incompleteBody(r), nil
			})}
			b, err := newS3(&S3Config{Endpoint: "http://localhost", Bucket: "objects", AccessKey: "a", SecretKey: "b"}, client)
			require.NoError(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			err = b.PutIfAbsent(ctx, "key", tc.body(cancel), 4)
			require.ErrorIs(t, err, tc.want)
			require.Equal(t, "IncompleteBody", code(err), "the service's own error is kept")
		})
	}
}

func crc32Base64(s string) string {
	return base64.StdEncoding.EncodeToString(binary.BigEndian.AppendUint32(nil, crc32.ChecksumIEEE([]byte(s))))
}

func TestS3Config(t *testing.T) {
	valid := func() *S3Config {
		return &S3Config{Endpoint: "https://s3.example.test", Bucket: "objects", AccessKey: "a", SecretKey: "s"}
	}
	provider := credentials.NewStaticCredentialsProvider("a", "s", "")
	for name, edit := range map[string]func(*S3Config){
		"Empty":                func(c *S3Config) { *c = S3Config{} },
		"NoSecret":             func(c *S3Config) { c.SecretKey = "" },
		"KeyAndProvider":       func(c *S3Config) { c.Credentials = provider },
		"AccessKeyAndProvider": func(c *S3Config) { c.SecretKey, c.Credentials = "", provider },
		"TokenAndProvider":     func(c *S3Config) { c.AccessKey, c.SecretKey, c.SessionToken, c.Credentials = "", "", "t", provider },
		"ChecksumWithoutTLS":   func(c *S3Config) { c.Endpoint, c.UploadChecksum = "http://s3.example.test", true },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := valid()
			edit(cfg)
			_, err := NewS3(cfg)
			require.Error(t, err)
		})
	}
	for name, edit := range map[string]func(*S3Config){
		"KeyPair":       func(*S3Config) {},
		"Provider":      func(c *S3Config) { c.AccessKey, c.SecretKey, c.Credentials = "", "", provider },
		"Cache":         func(c *S3Config) { c.AccessKey, c.SecretKey, c.Credentials = "", "", aws.NewCredentialsCache(provider) },
		"ChecksumOnTLS": func(c *S3Config) { c.UploadChecksum = true },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := valid()
			edit(cfg)
			_, err := NewS3(cfg)
			require.NoError(t, err)
		})
	}
}

// containerCredentials serves credentials the way a container role's
// endpoint does, handing out the next set on each request and refusing
// once they run out.
func containerCredentials(t *testing.T, sets ...string) (aws.CredentialsProvider, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := int(calls.Add(1)) - 1
		w.Header().Set("Content-Type", "application/json")
		if n >= len(sets) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"code":"AccessDenied","message":"role removed"}`)
			return
		}
		_, _ = io.WriteString(w, sets[n])
	}))
	t.Cleanup(server.Close)
	return endpointcreds.New(server.URL), &calls
}

func credentialSet(key string, expires time.Time) string {
	return fmt.Sprintf(`{"AccessKeyId":%q,"SecretAccessKey":"secret","Token":"token-%s","Expiration":%q}`,
		key, key, expires.UTC().Format(time.RFC3339))
}

// signingS3 records which credentials signed each request it receives.
func signingS3(t *testing.T, provider aws.CredentialsProvider) (*S3, *[]string) {
	t.Helper()
	var signed []string
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, scope, _ := strings.Cut(r.Header.Get("Authorization"), "Credential=")
		key, _, _ := strings.Cut(scope, "/")
		signed = append(signed, key+" "+r.Header.Get("X-Amz-Security-Token"))
	}))
	t.Cleanup(server.Close)
	b, err := NewS3(&S3Config{Endpoint: server.URL, Bucket: "objects", Credentials: provider})
	require.NoError(t, err)
	return b, &signed
}

func TestRenewingCredentials(t *testing.T) {
	now := time.Now()
	// The first set expires within five minutes, so it is used once and
	// replaced; the second lasts, so it is reused without asking again.
	provider, calls := containerCredentials(t,
		credentialSet("FIRST", now.Add(4*time.Minute)), credentialSet("SECOND", now.Add(time.Hour)))
	b, signed := signingS3(t, provider)
	for range 3 {
		require.NoError(t, b.Check(t.Context()))
	}
	require.Equal(t, []string{"FIRST token-FIRST", "SECOND token-SECOND", "SECOND token-SECOND"}, *signed)
	require.EqualValues(t, 2, calls.Load())
}

func TestFailedRenewal(t *testing.T) {
	provider, _ := containerCredentials(t, credentialSet("FIRST", time.Now().Add(4*time.Minute)))
	b, signed := signingS3(t, provider)
	require.NoError(t, b.Check(t.Context()))
	// Neither stale credentials nor an unsigned request go out.
	require.ErrorContains(t, b.Check(t.Context()), "role removed")
	require.Equal(t, []string{"FIRST token-FIRST"}, *signed)
}

func testS3(t *testing.T, handler http.HandlerFunc) *S3 {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	b, err := NewS3(&S3Config{Endpoint: server.URL, Bucket: "objects", Region: "eu-west-1", AccessKey: rand.Text(), SecretKey: rand.Text()})
	require.NoError(t, err)
	return b
}

func TestConditionalConflict(t *testing.T) {
	for _, present := range []bool{true, false} {
		b := testS3(t, func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/objects/v1/a+b %2F", r.URL.Path)
			switch r.Method {
			case http.MethodHead:
				if !present {
					w.WriteHeader(http.StatusNotFound)
				}
			case http.MethodPut:
				assert.Equal(t, "*", r.Header.Get("If-None-Match"))
				w.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(w, "<Error><Code>ConditionalRequestConflict</Code></Error>")
			default:
				t.Errorf("unexpected %s", r.Method)
			}
		})
		err := b.PutIfAbsent(t.Context(), "v1/a+b %2F", strings.NewReader("abc"), 3)
		require.Error(t, err)
		require.Equal(t, present, errors.Is(err, ErrExists), "%v", err)
	}
}

func TestAmbiguousNotFound(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   error
	}{
		{http.StatusOK, ErrNotFound}, {http.StatusNotFound, ErrBucketNotFound}, {http.StatusForbidden, nil},
	} {
		b := testS3(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodHead {
				assert.Equal(t, "/objects", r.URL.Path)
				w.WriteHeader(tc.status)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		})
		_, err := b.Get(t.Context(), "key")
		require.Error(t, err)
		if tc.want != nil {
			require.ErrorIs(t, err, tc.want)
		} else {
			require.NotErrorIs(t, err, ErrNotFound)
			require.NotErrorIs(t, err, ErrBucketNotFound)
		}
	}
}

func TestRegionalCreate(t *testing.T) {
	b := testS3(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		assert.Equal(t, http.MethodPut, r.Method)
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Contains(t, string(body), "<LocationConstraint>eu-west-1</LocationConstraint>")
	})
	require.NoError(t, b.EnsureBucket(t.Context()))
}

func openAt(t *testing.T, b *S3, offset int64) io.ReadSeekCloser {
	t.Helper()
	r, err := b.Open(t.Context(), "key")
	require.NoError(t, err)
	t.Cleanup(func() { _ = r.Close() })
	_, err = r.Seek(offset, io.SeekStart)
	require.NoError(t, err)
	return r
}

func TestOpenRequests(t *testing.T) {
	const data = "0123456789"
	var requests []string
	b := testS3(t, func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.Header.Get("Range"))
		w.Header().Set("ETag", `"v1"`)
		if r.Method == http.MethodGet {
			assert.Equal(t, `"v1"`, r.Header.Get("If-Match"))
		}
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(data))
	})
	r := openAt(t, b, 6)
	buf := make([]byte, 2)
	for _, want := range []string{"67", "89"} {
		_, err := io.ReadFull(r, buf)
		require.NoError(t, err)
		require.Equal(t, want, string(buf))
	}
	_, err := r.Read(buf)
	require.Equal(t, io.EOF, err)
	_, err = r.Seek(1, io.SeekStart)
	require.NoError(t, err)
	rest, err := io.ReadAll(r)
	require.NoError(t, err)
	require.Equal(t, data[1:], string(rest))
	require.Equal(t, []string{"HEAD ", "GET bytes=6-", "GET bytes=1-"}, requests)
}

func TestOpenBadResponses(t *testing.T) {
	for name, tc := range map[string]struct {
		get  http.HandlerFunc
		want error
	}{
		"IgnoredRange": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "0123456789")
		}, nil},
		"WrongRange": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Range", "bytes 50-54/10")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, "56789")
		}, nil},
		"CutShort": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Range", "bytes 5-9/10")
			w.WriteHeader(http.StatusPartialContent)
		}, io.ErrUnexpectedEOF},
		"Deleted": {func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
		}, ErrNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			b := testS3(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodHead {
					w.Header().Set("Content-Length", "10")
					return
				}
				tc.get(w, r)
			})
			got, err := io.ReadAll(openAt(t, b, 5))
			require.Error(t, err)
			require.Empty(t, got)
			if tc.want != nil {
				require.ErrorIs(t, err, tc.want)
			}
		})
	}
}

func TestOpenUnknownSize(t *testing.T) {
	b := testS3(t, func(w http.ResponseWriter, _ *http.Request) {
		w.(http.Flusher).Flush()
	})
	_, err := b.Open(t.Context(), "key")
	require.Error(t, err)
}

type upload struct {
	header http.Header
	body   string
}

// recordUploads returns a store on a TLS endpoint that keeps each PUT as
// it arrived on the wire.
func recordUploads(t *testing.T, checksum bool) (*S3, *[]upload) {
	t.Helper()
	var uploads []upload
	server := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		uploads = append(uploads, upload{r.Header.Clone(), string(body)})
	}))
	t.Cleanup(server.Close)
	b, err := newS3(&S3Config{
		Endpoint: server.URL, Bucket: "objects", AccessKey: "a", SecretKey: "s", UploadChecksum: checksum,
	}, server.Client())
	require.NoError(t, err)
	return b, &uploads
}

func TestUploadChecksumTrailer(t *testing.T) {
	b, uploads := recordUploads(t, true)
	ctx := t.Context()
	require.NoError(t, b.PutIfAbsent(ctx, "a", strings.NewReader("abc"), 3))
	require.NoError(t, b.Put(ctx, "b", strings.NewReader(""), 0, "text/plain"))
	require.Len(t, *uploads, 2)

	streamed := (*uploads)[0]
	assert.Equal(t, "STREAMING-UNSIGNED-PAYLOAD-TRAILER", streamed.header.Get("X-Amz-Content-Sha256"))
	assert.Equal(t, "aws-chunked", streamed.header.Get("Content-Encoding"))
	assert.Equal(t, "x-amz-checksum-crc32", streamed.header.Get("X-Amz-Trailer"))
	assert.Equal(t, "3", streamed.header.Get("X-Amz-Decoded-Content-Length"))
	assert.Equal(t, "*", streamed.header.Get("If-None-Match"))
	assert.Empty(t, streamed.header.Get("X-Amz-Checksum-Crc32"))
	assert.Equal(t, "3\r\nabc\r\n0\r\nx-amz-checksum-crc32:"+crc32Base64("abc")+"\r\n\r\n", streamed.body)

	// An empty body has nothing to stream, so its checksum is a header.
	empty := (*uploads)[1]
	assert.Equal(t, "AAAAAA==", empty.header.Get("X-Amz-Checksum-Crc32"))
	assert.Empty(t, empty.header.Get("Content-Encoding"))
	assert.Empty(t, empty.body)
}

func TestUploadWithoutChecksum(t *testing.T) {
	b, uploads := recordUploads(t, false)
	require.NoError(t, b.PutIfAbsent(t.Context(), "a", strings.NewReader("abc"), 3))
	require.Len(t, *uploads, 1)
	got := (*uploads)[0]
	assert.Equal(t, "UNSIGNED-PAYLOAD", got.header.Get("X-Amz-Content-Sha256"))
	assert.Empty(t, got.header.Get("Content-Encoding"))
	assert.Empty(t, got.header.Get("X-Amz-Trailer"))
	for name := range got.header {
		assert.NotContains(t, strings.ToLower(name), "checksum")
	}
	assert.Empty(t, got.header.Get("Content-Md5"))
	assert.Equal(t, "abc", got.body)
}
