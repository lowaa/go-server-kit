# Object storage

Use `objectstore.Bucket` for a component that writes each object once and
reads it back. Both backends implement the same operations.

```go
func save(ctx context.Context, bucket objectstore.Bucket, data io.Reader, size int64) error {
    return bucket.PutIfAbsent(ctx, "v2/items/42", data, size)
}
```

`Get(ctx, key)` returns an `io.ReadCloser`. Check the error before reading,
check errors from the stream too, and close it even if you stop early.
Keep the context alive until the read finishes. The caller owns the input
stream and must supply exactly `size` bytes followed by EOF. A reader that
can block needs its own way to unblock on cancellation, such as closing
the writing end of a pipe. The store checks the context between reads.

To read from the middle of an object, for example to serve HTTP range
requests, use `Open(ctx, key)`. It returns an `io.ReadSeekCloser`, and a
seek doesn't read the bytes it skips:

```go
func serve(w http.ResponseWriter, r *http.Request, objects objectstore.Opener, key string) error {
    content, err := objects.Open(r.Context(), key)
    if err != nil {
        return err
    }
    defer func() { _ = content.Close() }()
    // Set Content-Type first, or ServeContent reads the start to detect it.
    w.Header().Set("Content-Type", "video/mp4")
    http.ServeContent(w, r, "", time.Time{}, content)
    return nil
}
```

`Seek(0, io.SeekEnd)` returns the size. Seeking past the end is allowed and
reading there returns `io.EOF`, as does any read of an empty object. Seeking
before the start is an error. S3 makes a `HEAD` request on opening, then one
`GET` at the first read and at the first read after each jump, so use `Get`
to read a whole object. `Get` also verifies a checksum the service sends,
which `Open` can't do for part of an object. If the object is replaced or deleted while it is
open, local reads continue with the old bytes. S3 reads can fail, but never
mix the two versions.

## Choose a backend

For tests or local development, supply a dedicated directory on a filesystem
that supports hard links and atomic renames. No credentials or service needed.

```go
local, err := objectstore.NewLocal(t.TempDir())
require.NoError(t, err)
t.Cleanup(func() { require.NoError(t, local.Close()) })
var bucket objectstore.Bucket = local
```

For a shared bucket, configure a path-style S3-compatible endpoint that
honours conditional writes. Use an HTTPS URL in production. Load credentials
from your application's secret configuration.

```go
remote, err := objectstore.NewS3(&objectstore.S3Config{
    Endpoint: endpointURL, Bucket: bucketName, Region: region,
    AccessKey: accessKey, SecretKey: secretKey,
})
if err != nil {
    return err
}
if err := remote.Check(ctx); err != nil {
    return err
}
return save(ctx, remote, data, size)
```

The endpoint includes the scheme and optional port. The signing region
defaults to `us-east-1`. Construction makes no network requests. `Check`
checks bucket access. Provision production buckets separately. In
development and tests, `EnsureBucket(ctx)` can create a missing bucket
explicitly.

### Credentials

A fixed key pair suits a service that issues long-lived keys. Temporary
credentials in `SessionToken` stop working when they expire. Where the
platform hands out credentials that renew, such as an AWS instance
profile or container role, set `Credentials` to an
`aws.CredentialsProvider` instead of the key pair. Setting both is an
error. The SDK's default chain finds the role:

```go
awsConfig, err := config.LoadDefaultConfig(ctx) // github.com/aws/aws-sdk-go-v2/config
if err != nil {
    return err
}
remote, err := objectstore.NewS3(&objectstore.S3Config{
    Endpoint: "https://s3." + region + ".amazonaws.com", Bucket: bucketName,
    Region: region, Credentials: awsConfig.Credentials,
})
```

The store caches a provider's credentials and renews them five minutes
before they expire, so a request is never signed with credentials about
to lapse. A provider that is already an `aws.CredentialsCache`, as
`LoadDefaultConfig` returns, keeps that cache's own settings
(`config.WithCredentialsCacheOptions` sets its `ExpiryWindow`). What
happens when renewal fails is the provider's policy: most fail the
request with the provider's error, but the instance-profile provider
keeps using the old credentials for a while.

### Upload checksums

Set `UploadChecksum` to send a CRC32 of each upload, which the service
checks before storing the object. AWS S3 refuses uploads without a
checksum to a bucket with an Object Lock default retention. The body is
streamed, so the checksum goes in an `aws-chunked` trailer
(`STREAMING-UNSIGNED-PAYLOAD-TRAILER`), which needs an HTTPS endpoint;
`NewS3` refuses the option with `http://`. An empty object carries it
as a header instead. AWS S3 and RustFS accept trailers. Some other
S3-compatible services, including older Ceph RGW releases, refuse them,
so the option is off by default: check your service before turning it
on.

## Keys and access

Use nonempty, slash-separated relative UTF-8 keys up to 1,024 **bytes**.
Empty segments, dot and dot-dot segments, backslashes and NUL are invalid.
Accepted keys are never cleaned, case folded or Unicode normalized.
`a`, `a/b`, `v1/a` and `v2/a` are independent. A service can impose
additional limits, including a maximum length per segment.

For a tenant, derive the UUID from authenticated application state, then
pass `store.ForTenant(id)` to the component. This view adds the canonical
UUID and a slash to **every** key, including for overwrite and deletion.
The prefix counts toward the byte limit. Listings return only that
tenant's objects with the prefix removed. Never supply the prefix twice.
Give only trusted code the full store. Identity checks, encryption and
retention policy belong to the application.

Request the narrowest interface the component needs.

| Interface | Operations |
|---|---|
| `Bucket` | `PutIfAbsent` publishes a complete object only if the key is free. `Get` reports missing objects at open. |
| `Opener` | `Open(ctx, key)` reads from any position. It reports missing objects at open. |
| `Writer` | `Put(ctx, key, body, size, contentType)` allows replacement. Content type is sent to S3. Local storage keeps only the bytes. |
| `Deleter` | `Delete(ctx, key)` succeeds for an absent key. |
| `Lister` | `List(ctx, visit)` calls the visitor with each valid key and its modification time, stopping on the first error. Order is unspecified. |

Use listing for maintenance. It can scan the whole directory or fetch
multiple S3 pages and provides no snapshot during concurrent changes.
Keep document search and normal user-facing listings in the application
database.

## Publication and errors

Local writes stage a private file, close it and publish via a hard link
(create only) or rename (replace). Interrupted processes can leave unlisted
staging files. `Local.RemoveStaging(ctx)` removes them. Call it only while no
upload to the directory is running in any process, such as at start-up under
an exclusive lock: it can't tell a running upload's file from an abandoned
one. S3 streams a single PUT with a known length, using
`If-None-Match: *` for create only. The service's single PUT limit applies.
For an ambiguous 404 the adapter checks bucket access. For a conditional
conflict it checks whether the object exists. If the check cannot confirm
a winner, the write returns the conflict so the caller can retry with a
fresh stream.
A failed source or size mismatch cannot supply the last bytes needed to
publish. Cancellation or loss of a reply after publication can leave the
outcome uncertain. Check the stored object before assuming a retry won.

Use `errors.Is` to distinguish `ErrExists` (a conditional write lost),
`ErrNotFound` (missing object), `ErrBucketNotFound` (missing bucket or
local root), `ErrInvalidKey`, `ErrSize` and context errors. Treat other
errors, including access failures, as operational failures.

## Migration

Existing S3 objects stay in place. For a complete key, use the unscoped
store with that exact key. For existing `<uuid>/<key>` objects, use the
tenant view with just `<key>`. Replace provider-specific error checks with
the errors above. Use `Writer` only where replacement is intended.

For plain local directories, create a fresh root, stop writes, and copy
each regular file using its slash-separated relative name and
`PutIfAbsent`. Skip symlinks and review invalid keys. Verify the keys and
bytes before switching roots. Keep the old tree until verification is
complete. The new layout uses the first SHA-256 byte of the full key as
a shard (`00` through `ff`, created on demand). The key itself is hex
encoded in chunks of at most 240 characters with an `.obj` suffix on the
last chunk. Access it through the store.

## Tests

```sh
go test -count=1 -run '^TestLocal' ./objectstore
go test -count=1 -run '^TestRustFS' ./objectstore  # requires Docker
```

Both run the same conformance suite. The RustFS tests start and remove
disposable containers with fresh credentials, one over HTTPS with upload
checksums on.
