package objectstore

import (
	"crypto/rand"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

func TestRustFS(t *testing.T) {
	const image = "rustfs/rustfs:1.0.7@sha256:69bd3c4d8d79b74723bfd68c9fbd9085155d4d4b44a5a136d87502f3075cc68c"
	ctx := t.Context()
	cfg := S3Config{Bucket: "objects", AccessKey: rand.Text(), SecretKey: rand.Text()}
	ctr, err := testcontainers.Run(ctx, image,
		testcontainers.WithEnv(map[string]string{
			"RUSTFS_ACCESS_KEY": cfg.AccessKey, "RUSTFS_SECRET_KEY": cfg.SecretKey, "RUSTFS_VOLUMES": "/data",
		}), testcontainers.WithExposedPorts("9000/tcp"),
		testcontainers.WithWaitStrategy(wait.ForHTTP("/health/ready").WithPort("9000/tcp")))
	testcontainers.CleanupContainer(t, ctr)
	require.NoError(t, err)
	cfg.Endpoint, err = ctr.PortEndpoint(ctx, "9000/tcp", "http")
	require.NoError(t, err)
	b, err := NewS3(&cfg)
	require.NoError(t, err)
	require.ErrorIs(t, b.Check(ctx), ErrBucketNotFound)
	_, err = b.Get(ctx, "key")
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
	t.Run("Conformance", func(t *testing.T) { conformance(t, &b.Store) })
}

func TestS3Config(t *testing.T) {
	_, err := NewS3(&S3Config{})
	require.Error(t, err)
}
