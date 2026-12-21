package mediastore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"

	"github.com/onscreen/onscreen/internal/safehttp"
)

// S3Config configures an S3-compatible backend (AWS S3, MinIO, Backblaze B2,
// Wasabi, Cloudflare R2 — anything speaking the S3 API). Endpoint is the host
// without a scheme (e.g. "s3.us-west-2.amazonaws.com"); UseSSL picks http vs
// https.
//
// Key mapping: a caller's key is a local absolute FilePath (the scanner's
// existing identifier). MediaRoot is stripped from its front and PathPrefix is
// prepended to form the object key — so /mnt/c/media/Movies/x.mkv with
// MediaRoot=/mnt/c/media and PathPrefix=library/ becomes library/Movies/x.mkv.
// This is the interim content-addressing scheme until a stable per-file key
// lands (HA roadmap, "Content addressing").
type S3Config struct {
	Endpoint   string
	Region     string
	Bucket     string
	AccessKey  string
	SecretKey  string
	UseSSL     bool
	MediaRoot  string
	PathPrefix string
	CDNBaseURL string
}

// S3 is an S3-compatible Store. Safe for concurrent use (minio.Client is).
type S3 struct {
	client     *minio.Client
	bucket     string
	mediaRoot  string
	pathPrefix string
	cdnBase    string
}

// compile-time assertions that S3 satisfies Store, Lister, and Putter.
var (
	_ Store  = (*S3)(nil)
	_ Lister = (*S3)(nil)
	_ Putter = (*S3)(nil)

	_ StreamPutter = (*S3)(nil)
	_ Deleter      = (*S3)(nil)
	_ Presigner    = (*S3)(nil)
)

// NewS3 builds an S3 backend. It does not perform any network I/O — call Ping to
// verify connectivity / credentials (the admin "Test connection" path).
func NewS3(cfg S3Config) (*S3, error) {
	if cfg.Endpoint == "" || cfg.Bucket == "" {
		return nil, errors.New("mediastore: s3 endpoint and bucket are required")
	}
	// Route dials through the shared SSRF guard so a misconfigured or
	// attacker-supplied endpoint can't be turned into an internal-network
	// probe or made to reach the cloud metadata endpoint. Private + loopback
	// are allowed (self-hosted MinIO commonly lives on the LAN or localhost);
	// link-local (169.254/16), CGNAT, multicast, and unspecified are refused.
	// Public S3 (AWS/R2/B2/Wasabi) resolves to public IPs and is unaffected.
	transport, err := minio.DefaultTransport(cfg.UseSSL)
	if err != nil {
		return nil, fmt.Errorf("mediastore: s3 transport: %w", err)
	}
	transport.DialContext = safehttp.NewDialer(safehttp.DialPolicy{
		AllowPrivate:  true,
		AllowLoopback: true,
	}).DialContext
	// minio's DefaultTransport honours HTTP(S)_PROXY. Through a proxy the guard
	// above only ever sees the PROXY's address, so an endpoint of
	// 169.254.169.254 would be fetched by the proxy on our behalf — exactly the
	// bypass the guard exists to stop. Dial the endpoint directly.
	transport.Proxy = nil
	client, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:     credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure:    cfg.UseSSL,
		Region:    cfg.Region,
		Transport: transport,
	})
	if err != nil {
		return nil, fmt.Errorf("mediastore: new s3 client: %w", err)
	}
	return &S3{
		client:     client,
		bucket:     cfg.Bucket,
		mediaRoot:  cfg.MediaRoot,
		pathPrefix: cfg.PathPrefix,
		cdnBase:    strings.TrimRight(cfg.CDNBaseURL, "/"),
	}, nil
}

// objectKey maps a local FilePath to a bucket object key: strip MediaRoot,
// normalise to forward slashes, prepend PathPrefix. Exported behaviour is
// covered by tests so the mapping can't drift silently.
//
// `filepath.ToSlash` only converts the host-OS separator, so backslashes that
// appear in input from a Windows-shaped FilePath survive unchanged on a Linux
// host. S3 object keys must always use forward slashes — translate explicitly.
func (s *S3) objectKey(filePath string) string {
	p := strings.ReplaceAll(filePath, `\`, "/")
	if s.mediaRoot != "" {
		root := strings.TrimRight(strings.ReplaceAll(s.mediaRoot, `\`, "/"), "/") + "/"
		p = strings.TrimPrefix(p, root)
	}
	p = strings.TrimLeft(p, "/")
	if s.pathPrefix != "" {
		p = path.Join(strings.Trim(s.pathPrefix, "/"), p)
	}
	return p
}

// filePath is the inverse of objectKey: it reconstructs a caller-facing key
// (FilePath-shaped) from a bucket object key, so Walk yields keys Open/Stat
// accept. objectKey(filePath(k)) == k for keys produced by objectKey.
func (s *S3) filePath(objKey string) string {
	p := objKey
	if s.pathPrefix != "" {
		p = strings.TrimPrefix(p, strings.Trim(s.pathPrefix, "/")+"/")
	}
	if s.mediaRoot != "" {
		return strings.TrimRight(strings.ReplaceAll(s.mediaRoot, `\`, "/"), "/") + "/" + p
	}
	return "/" + p
}

// Walk implements Lister via S3 ListObjects under the mapped prefix. Yielded keys
// are mapped back to the FilePath namespace so they can be passed to Open/Stat.
func (s *S3) Walk(ctx context.Context, prefix string, fn func(ObjectInfo) error) error {
	objPrefix := s.objectKey(prefix)
	for obj := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{
		Prefix:    objPrefix,
		Recursive: true,
	}) {
		if obj.Err != nil {
			return fmt.Errorf("mediastore: list: %w", obj.Err)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := fn(ObjectInfo{
			Key:     s.filePath(obj.Key),
			Size:    obj.Size,
			ModTime: obj.LastModified,
		}); err != nil {
			return err
		}
	}
	return nil
}

// Open implements Store. The returned *minio.Object is range-seekable; not-found
// surfaces lazily on first read, but the serving path Stats before Open so the
// 404 is caught up front.
func (s *S3) Open(ctx context.Context, key string) (io.ReadSeekCloser, error) {
	obj, err := s.client.GetObject(ctx, s.bucket, s.objectKey(key), minio.GetObjectOptions{})
	if err != nil {
		return nil, mapS3Err(err)
	}
	return obj, nil
}

// Stat implements Store.
func (s *S3) Stat(ctx context.Context, key string) (FileInfo, error) {
	info, err := s.client.StatObject(ctx, s.bucket, s.objectKey(key), minio.StatObjectOptions{})
	if err != nil {
		return FileInfo{}, mapS3Err(err)
	}
	return FileInfo{Size: info.Size, ModTime: info.LastModified}, nil
}

// Put implements Putter via S3 PutObject, mapping the key to the bucket object
// key. Overwrites any existing object.
func (s *S3) Put(ctx context.Context, key string, data []byte) error {
	_, err := s.client.PutObject(ctx, s.bucket, s.objectKey(key),
		bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{})
	if err != nil {
		return fmt.Errorf("mediastore: put: %w", err)
	}
	return nil
}

// PutStream implements StreamPutter. With size -1 the client uploads in
// parts, so the object appears only once the whole stream has arrived.
func (s *S3) PutStream(ctx context.Context, key string, r io.Reader, size int64) error {
	_, err := s.client.PutObject(ctx, s.bucket, s.objectKey(key), r, size, minio.PutObjectOptions{})
	if err != nil {
		return fmt.Errorf("mediastore: put stream: %w", err)
	}
	return nil
}

// Delete implements Deleter. S3 deletes are idempotent: a missing key is not
// an error.
func (s *S3) Delete(ctx context.Context, key string) error {
	if err := s.client.RemoveObject(ctx, s.bucket, s.objectKey(key), minio.RemoveObjectOptions{}); err != nil {
		return fmt.Errorf("mediastore: delete: %w", err)
	}
	return nil
}

// SignedURL implements Store. When a CDN base is configured the object is read
// through the CDN (cdnBase/objectKey) — the deployment is expected to front a
// public-read bucket or give the CDN origin credentials. That URL carries no
// signature and no expiry, so it is for this server's own readers only (a
// transcode worker's source); clients get PresignedURL via ClientURL.
// Without a CDN base it is PresignedURL.
func (s *S3) SignedURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	objKey := s.objectKey(key)
	if s.cdnBase != "" {
		// Percent-escape each path segment. Raw concatenation let key bytes
		// with URL meaning (#, ?, %, space) change the STRUCTURE of a URL
		// that is then handed straight to a 302 Location — a '?' turned the
		// rest of the key into a query string, a '#' truncated it at a
		// fragment. Escaping per segment keeps '/' as the separator so the
		// object hierarchy is preserved.
		segs := strings.Split(objKey, "/")
		for i, seg := range segs {
			segs[i] = url.PathEscape(seg)
		}
		return strings.TrimSuffix(s.cdnBase, "/") + "/" + strings.Join(segs, "/"), nil
	}
	return s.PresignedURL(ctx, key, ttl)
}

// HasCDNBase reports whether a CDN base is configured. ClientURL then streams
// client bytes through the app unless the operator opted in to presigned
// bucket URLs (see ClientPresigns).
func (s *S3) HasCDNBase() bool { return s.cdnBase != "" }

// PresignedURL implements Presigner: a time-limited presigned GET valid against
// the bucket directly (works with private buckets), whatever the CDN base.
func (s *S3) PresignedURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	u, err := s.client.PresignedGetObject(ctx, s.bucket, s.objectKey(key), ttl, nil)
	if err != nil {
		return "", fmt.Errorf("mediastore: presign: %w", err)
	}
	return u.String(), nil
}

// Ping verifies the bucket is reachable with the configured credentials — the
// admin "Test connection" check. BucketExists exercises auth + network without
// needing any object to be present.
func (s *S3) Ping(ctx context.Context) error {
	ok, err := s.client.BucketExists(ctx, s.bucket)
	if err != nil {
		return fmt.Errorf("mediastore: bucket check: %w", err)
	}
	if !ok {
		return fmt.Errorf("mediastore: bucket %q not found or not accessible", s.bucket)
	}
	return nil
}

// mapS3Err converts a not-found S3 response to the package's ErrNotFound so
// handlers 404 instead of 500; other errors pass through.
func mapS3Err(err error) error {
	if err == nil {
		return nil
	}
	resp := minio.ToErrorResponse(err)
	if resp.StatusCode == http.StatusNotFound || resp.Code == "NoSuchKey" || resp.Code == "NoSuchBucket" {
		return ErrNotFound
	}
	return err
}
