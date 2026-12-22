package mediastore

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
)

func TestMapS3Err(t *testing.T) {
	if mapS3Err(nil) != nil {
		t.Error("nil should map to nil")
	}
	// A genuine S3 not-found (by code or 404 status) → ErrNotFound.
	for _, e := range []error{
		minio.ErrorResponse{Code: "NoSuchKey"},
		minio.ErrorResponse{Code: "NoSuchBucket"},
		minio.ErrorResponse{StatusCode: http.StatusNotFound},
	} {
		if got := mapS3Err(e); !errors.Is(got, ErrNotFound) {
			t.Errorf("mapS3Err(%v) = %v, want ErrNotFound", e, got)
		}
	}
	// Any other error passes through unchanged (not masked as not-found).
	other := errors.New("connection refused")
	if got := mapS3Err(other); !errors.Is(got, other) {
		t.Errorf("mapS3Err(%v) = %v, want passthrough", other, got)
	}
	if errors.Is(mapS3Err(minio.ErrorResponse{Code: "AccessDenied"}), ErrNotFound) {
		t.Error("AccessDenied must not be mapped to ErrNotFound")
	}
}

func TestS3_ObjectKey_MapsLocalPathToBucketKey(t *testing.T) {
	cases := []struct {
		name       string
		mediaRoot  string
		pathPrefix string
		filePath   string
		want       string
	}{
		{
			name:      "strips media root",
			mediaRoot: "/mnt/c/media",
			filePath:  "/mnt/c/media/Movies/Dune.mkv",
			want:      "Movies/Dune.mkv",
		},
		{
			name:       "strips root and prepends prefix",
			mediaRoot:  "/mnt/c/media",
			pathPrefix: "library/",
			filePath:   "/mnt/c/media/Movies/Dune.mkv",
			want:       "library/Movies/Dune.mkv",
		},
		{
			name:     "no root → leading slash trimmed",
			filePath: "/Movies/Dune.mkv",
			want:     "Movies/Dune.mkv",
		},
		{
			name:      "windows backslashes normalised to forward slashes",
			mediaRoot: "C:/media",
			filePath:  `C:\media\TV\Show\ep.mkv`,
			want:      "TV/Show/ep.mkv",
		},
		{
			name:       "prefix slashes are not doubled",
			mediaRoot:  "/m",
			pathPrefix: "/p/",
			filePath:   "/m/a/b.mkv",
			want:       "p/a/b.mkv",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &S3{mediaRoot: tc.mediaRoot, pathPrefix: tc.pathPrefix}
			if got := s.objectKey(tc.filePath); got != tc.want {
				t.Errorf("objectKey(%q) = %q, want %q", tc.filePath, got, tc.want)
			}
		})
	}
}

func TestS3_FilePathInvertsObjectKey(t *testing.T) {
	// Walk yields keys via filePath; they must round-trip back through objectKey
	// so a yielded key can be passed straight to Open/Stat.
	cases := []struct {
		mediaRoot, pathPrefix, filePath string
	}{
		{"/mnt/c/media", "library/", "/mnt/c/media/Movies/Dune.mkv"},
		{"/mnt/c/media", "", "/mnt/c/media/TV/Show/ep.mkv"},
		{"", "lib/", "/Movies/x.mkv"},
		{"", "", "/a/b/c.mkv"},
	}
	for _, tc := range cases {
		s := &S3{mediaRoot: tc.mediaRoot, pathPrefix: tc.pathPrefix}
		key := s.objectKey(tc.filePath)
		back := s.filePath(key)
		if regot := s.objectKey(back); regot != key {
			t.Errorf("round-trip broken: objectKey(%q)=%q → filePath=%q → objectKey=%q",
				tc.filePath, key, back, regot)
		}
	}
}

func TestNewS3_RequiresEndpointAndBucket(t *testing.T) {
	if _, err := NewS3(S3Config{Bucket: "b"}); err == nil {
		t.Error("missing endpoint: expected error")
	}
	if _, err := NewS3(S3Config{Endpoint: "s3.example.com"}); err == nil {
		t.Error("missing bucket: expected error")
	}
	if _, err := NewS3(S3Config{Endpoint: "s3.example.com", Bucket: "b"}); err != nil {
		t.Errorf("valid config: unexpected error %v", err)
	}
}

func TestS3_SignedURL_CDNBaseBypassesPresigning(t *testing.T) {
	// With a CDN base, SignedURL returns cdnBase/objectKey directly (no network,
	// no signature) — the bytes are served through the CDN.
	s, err := NewS3(S3Config{
		Endpoint:   "s3.example.com",
		Bucket:     "media",
		MediaRoot:  "/mnt/media",
		PathPrefix: "lib/",
		CDNBaseURL: "https://cdn.example.com/",
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.SignedURL(context.Background(), "/mnt/media/Movies/x.mkv", time.Minute)
	if err != nil {
		t.Fatalf("SignedURL: %v", err)
	}
	want := "https://cdn.example.com/lib/Movies/x.mkv"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestS3_SignedURL_PresignsWhenNoCDN(t *testing.T) {
	// Presigning is a local signature computation (no round-trip), so this runs
	// offline. The URL must carry the endpoint, the object key, and an AWS
	// signature query parameter.
	s, err := NewS3(S3Config{
		Endpoint:  "s3.example.com",
		Region:    "us-east-1",
		Bucket:    "media",
		AccessKey: "AKIAEXAMPLE",
		SecretKey: "secret",
		MediaRoot: "/mnt/media",
		UseSSL:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := s.SignedURL(context.Background(), "/mnt/media/Movies/x.mkv", 10*time.Minute)
	if err != nil {
		t.Fatalf("SignedURL: %v", err)
	}
	for _, want := range []string{"s3.example.com", "media", "Movies/x.mkv", "X-Amz-Signature"} {
		if !strings.Contains(got, want) {
			t.Errorf("presigned URL %q missing %q", got, want)
		}
	}
}

// cdnS3 is an S3 backend with a CDN base, the A2 configuration.
func cdnS3(t *testing.T) *S3 {
	t.Helper()
	s, err := NewS3(S3Config{
		Endpoint:   "s3.example.com",
		Region:     "us-east-1",
		Bucket:     "media",
		AccessKey:  "AKIAEXAMPLE",
		SecretKey:  "secret",
		MediaRoot:  "/mnt/media",
		UseSSL:     true,
		CDNBaseURL: "https://cdn.example.com",
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestServe_CDNBaseNeverReachesAClient(t *testing.T) {
	// A CDN base URL is cdnBase/objectKey: no signature, no expiry, and the key
	// is the library-relative path, so it is guessable. Serve runs behind the
	// ACL-checked routes (stream, download, artwork, OPDS cover, static ABR), and
	// redirecting them there handed a capped or revoked viewer a permanent,
	// unauthenticated URL for every file in the bucket. When the operator opted
	// in to client presigning behind a CDN (S3_CLIENT_PRESIGN), Serve must
	// redirect to a URL the bucket itself checks (a presigned GET) instead.
	s := cdnS3(t)
	store := NewProvider(s).WithClientPresignBehindCDN(true)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/media/stream/x", nil)
	if err := Serve(rec, req, store, "/mnt/media/Movies/x.mkv", "x.mkv", 10*time.Minute); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec.Code)
	}
	loc := rec.Header().Get("Location")
	if strings.Contains(loc, "cdn.example.com") {
		t.Errorf("redirected to the unauthenticated CDN URL %q", loc)
	}
	for _, want := range []string{"s3.example.com", "Movies/x.mkv", "X-Amz-Signature"} {
		if !strings.Contains(loc, want) {
			t.Errorf("Location %q missing %q (want a presigned bucket URL)", loc, want)
		}
	}
}

// A deployment with a CDN base used to send clients to the CDN, so its bucket
// endpoint is often reachable only from the LAN or the CDN (a self-hosted
// MinIO behind a tunnel, plain http) and has no CORS rule for the web app's
// static-ABR requests. Redirecting those clients to presigned bucket URLs
// broke playback on upgrade: by default they stream through the app.
func TestClientURL_CDNBaseStreamsUnlessOptedIn(t *testing.T) {
	ctx := context.Background()
	s := cdnS3(t)
	for name, store := range map[string]Store{
		"bare S3":           s,
		"provider":          NewProvider(s),
		"provider, opt-out": NewProvider(s).WithClientPresignBehindCDN(false),
	} {
		if ClientPresigns(store) {
			t.Errorf("%s: ClientPresigns = true behind a CDN base without the opt-in", name)
		}
		if got, err := ClientURL(ctx, store, "/mnt/media/Movies/x.mkv", time.Minute); err != nil || got != "" {
			t.Errorf("%s: ClientURL = (%q, %v), want (\"\", nil): stream through the app", name, got, err)
		}
	}
	if p := NewProvider(s); func() bool {
		u, _ := p.PresignedURL(ctx, "/mnt/media/Movies/x.mkv", time.Minute)
		return u != ""
	}() {
		t.Error("Provider.PresignedURL presigned behind a CDN base without the opt-in")
	}

	opted := NewProvider(s).WithClientPresignBehindCDN(true)
	if !ClientPresigns(opted) {
		t.Error("ClientPresigns = false with S3_CLIENT_PRESIGN")
	}
	got, err := ClientURL(ctx, opted, "/mnt/media/Movies/x.mkv", time.Minute)
	if err != nil {
		t.Fatalf("ClientURL: %v", err)
	}
	if strings.Contains(got, "cdn.example.com") || !strings.Contains(got, "X-Amz-Signature") {
		t.Errorf("ClientURL = %q, want a presigned bucket URL", got)
	}
	// Server-side reads (transcode workers) keep the CDN.
	if u, _ := s.SignedURL(ctx, "/mnt/media/Movies/x.mkv", time.Minute); !strings.HasPrefix(u, "https://cdn.example.com/") {
		t.Errorf("SignedURL = %q, want the CDN URL for server-side reads", u)
	}
}

// Without a CDN base, clients are redirected to presigned URLs as before,
// with or without the opt-in.
func TestClientURL_PresignsWithoutCDNBase(t *testing.T) {
	s, err := NewS3(S3Config{
		Endpoint: "s3.example.com", Region: "us-east-1", Bucket: "media",
		AccessKey: "AKIAEXAMPLE", SecretKey: "secret", MediaRoot: "/mnt/media", UseSSL: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, store := range []Store{s, NewProvider(s)} {
		if !ClientPresigns(store) {
			t.Errorf("%T: ClientPresigns = false with no CDN base", store)
		}
		got, err := ClientURL(context.Background(), store, "/mnt/media/Movies/x.mkv", time.Minute)
		if err != nil || !strings.Contains(got, "X-Amz-Signature") {
			t.Errorf("%T: ClientURL = (%q, %v), want a presigned bucket URL", store, got, err)
		}
	}
	if ClientPresigns(Local{}) || ClientPresigns(NewProvider(Local{})) {
		t.Error("ClientPresigns = true for local disk")
	}
}

func TestClientURL_StoreWithoutPresignerStreams(t *testing.T) {
	// A backend that can only hand back SignedURL (which may be a CDN URL) is
	// never offloaded to a client: ClientURL answers "" and Serve streams.
	got, err := ClientURL(context.Background(), offloadStore{url: "https://cdn.example/x"}, "k", time.Minute)
	if err != nil || got != "" {
		t.Errorf("ClientURL = (%q, %v), want (\"\", nil)", got, err)
	}
}
