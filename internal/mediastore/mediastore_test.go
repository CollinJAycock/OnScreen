package mediastore

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTemp(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "clip.mp4")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLocal_OpenStat_RoundTrip(t *testing.T) {
	const body = "hello-bytes"
	p := writeTemp(t, body)
	var s Local

	fi, err := s.Stat(context.Background(), p)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if fi.Size != int64(len(body)) {
		t.Errorf("Size = %d, want %d", fi.Size, len(body))
	}
	if fi.ModTime.IsZero() {
		t.Error("ModTime is zero")
	}

	f, err := s.Open(context.Background(), p)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer f.Close()
	got, _ := io.ReadAll(f)
	if string(got) != body {
		t.Errorf("read %q, want %q", got, body)
	}
}

func TestLocal_MissingKeyMapsToErrNotFound(t *testing.T) {
	var s Local
	missing := filepath.Join(t.TempDir(), "nope.mp4")

	if _, err := s.Open(context.Background(), missing); !errors.Is(err, ErrNotFound) {
		t.Errorf("Open missing: got %v, want ErrNotFound", err)
	}
	if _, err := s.Stat(context.Background(), missing); !errors.Is(err, ErrNotFound) {
		t.Errorf("Stat missing: got %v, want ErrNotFound", err)
	}
}

func TestLocal_Walk_YieldsFilesNotDirs(t *testing.T) {
	root := t.TempDir()
	// root/a.mkv, root/sub/b.mkv
	if err := os.WriteFile(filepath.Join(root, "a.mkv"), []byte("aa"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "b.mkv"), []byte("bbbb"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := map[string]int64{}
	err := Local{}.Walk(context.Background(), root, func(o ObjectInfo) error {
		got[filepath.Base(o.Key)] = o.Size
		return nil
	})
	if err != nil {
		t.Fatalf("Walk: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("yielded %d files, want 2 (dirs must not be yielded): %v", len(got), got)
	}
	if got["a.mkv"] != 2 || got["b.mkv"] != 4 {
		t.Errorf("sizes wrong: %v", got)
	}
}

func TestLocal_Walk_StopsOnCallbackError(t *testing.T) {
	root := t.TempDir()
	for _, n := range []string{"1", "2", "3"} {
		if err := os.WriteFile(filepath.Join(root, n+".mkv"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	stop := errors.New("stop")
	calls := 0
	err := Local{}.Walk(context.Background(), root, func(ObjectInfo) error {
		calls++
		return stop
	})
	if !errors.Is(err, stop) {
		t.Errorf("got %v, want the callback's error propagated", err)
	}
	if calls != 1 {
		t.Errorf("callback ran %d times, want 1 (walk should stop on error)", calls)
	}
}

func TestLocal_Remap_ResolvesToLocalMount(t *testing.T) {
	// Multi-site DR: a replicated DB carries the primary's absolute path; the
	// standby's Local remaps it onto its own mount.
	dir := t.TempDir()
	real := filepath.Join(dir, "Movies", "x.mkv")
	if err := os.MkdirAll(filepath.Dir(real), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(real, []byte("body"), 0o644); err != nil {
		t.Fatal(err)
	}

	l := Local{Remap: []PathMapping{{From: "/primary/media", To: dir}}}
	key := "/primary/media/Movies/x.mkv" // does not exist locally; only via remap

	fi, err := l.Stat(context.Background(), key)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if fi.Size != 4 {
		t.Errorf("size = %d, want 4", fi.Size)
	}

	f, err := l.Open(context.Background(), key)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer f.Close()
	b, _ := io.ReadAll(f)
	if string(b) != "body" {
		t.Errorf("read %q, want body", b)
	}
}

func TestLocal_Remap_NoMatchPassesThrough(t *testing.T) {
	// A key with no matching prefix is used as-is — the default behaviour, so a
	// remap configured for DR can't break unrelated paths.
	l := Local{Remap: []PathMapping{{From: "/primary", To: "/standby"}}}
	if _, err := l.Stat(context.Background(), filepath.Join(t.TempDir(), "missing.mkv")); !errors.Is(err, ErrNotFound) {
		t.Errorf("got %v, want ErrNotFound (no remap match → key as-is)", err)
	}
}

// S6: a mapping applies only to keys strictly inside From, matched on whole
// path elements — /media/a never captures /media/ab/..., and a From naming one
// file (as a mapping stored before the settings page validated them could)
// rewrites nothing, so it can't redirect that item's file to another file.
func TestPathMapping_BoundaryRule(t *testing.T) {
	cases := []struct {
		from, to, key string
		want          string
		ok            bool
	}{
		{"/media/a", "/standby/a", "/media/a/x.mkv", "/standby/a/x.mkv", true},
		{"/media/a/", "/standby/a/", "/media/a/x.mkv", "/standby/a/x.mkv", true},
		{"/media/a", "/standby/a/", "/media/a/sub/x.mkv", "/standby/a/sub/x.mkv", true},
		{"/media/a", "/standby/a", "/media/ab/x.mkv", "", false},
		{"/media/a/x.mkv", "/opt/onscreen/.env", "/media/a/x.mkv", "", false},
		{"/media/a", "/standby", "/media/a", "", false},
		{"/", "/standby", "/media/a/x.mkv", "", false},
		{"", "/standby", "/media/a/x.mkv", "", false},
		{`D:\`, `E:\`, `D:\media\x.mkv`, "", false},
		{`D:\media`, `E:\m`, `D:\media\x.mkv`, `E:\m\x.mkv`, true},
		{`D:\media`, `E:\m`, `D:\media2\x.mkv`, "", false},
		{"/mnt/site-a/media", `D:\`, "/mnt/site-a/media/Movies/x.mkv", "D:/Movies/x.mkv", true},
		{"/mnt/site-a/media", "/", "/mnt/site-a/media/x.mkv", "/x.mkv", true},
	}
	for _, tc := range cases {
		got, ok := PathMapping{From: tc.from, To: tc.to}.rewrite(tc.key)
		if ok != tc.ok || got != tc.want {
			t.Errorf("{%q→%q}.rewrite(%q) = %q, %v; want %q, %v", tc.from, tc.to, tc.key, got, ok, tc.want, tc.ok)
		}
	}

	// End to end: an old literal-prefix mapping that names one file no longer
	// serves another file in its place.
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret.env")
	if err := os.WriteFile(secret, []byte("SECRET_KEY=x"), 0o600); err != nil {
		t.Fatal(err)
	}
	l := Local{Remap: []PathMapping{{From: "/media/movies/Film.mkv", To: secret}}}
	if _, err := l.Open(context.Background(), "/media/movies/Film.mkv"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Open through a file-to-file mapping: err = %v, want ErrNotFound (not the mapped file)", err)
	}
}

func TestLocal_Put_WritesAndCreatesDirs(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "sub", "deeper", "poster.jpg") // parent dirs don't exist yet
	if err := (Local{}).Put(context.Background(), key, []byte("art-bytes")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	// Read it back through the store.
	f, err := Local{}.Open(context.Background(), key)
	if err != nil {
		t.Fatalf("Open after Put: %v", err)
	}
	defer f.Close()
	got, _ := io.ReadAll(f)
	if string(got) != "art-bytes" {
		t.Errorf("read %q, want art-bytes", got)
	}
	// No leftover temp files in the directory.
	entries, _ := os.ReadDir(filepath.Dir(key))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".mediastore-") {
			t.Errorf("leftover temp file: %s", e.Name())
		}
	}
}

func TestLocal_Put_HonoursRemap(t *testing.T) {
	dir := t.TempDir()
	l := Local{Remap: []PathMapping{{From: "/primary/media", To: dir}}}
	if err := l.Put(context.Background(), "/primary/media/x.jpg", []byte("z")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	// Landed at the remapped location.
	if _, err := os.Stat(filepath.Join(dir, "x.jpg")); err != nil {
		t.Errorf("Put did not write to the remapped path: %v", err)
	}
}

func TestLocal_PutStream_WritesAndCreatesDirs(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "Show", "2026-10-12 Episode.mp3")
	if err := (Local{}).PutStream(context.Background(), key, strings.NewReader("episode-bytes"), -1); err != nil {
		t.Fatalf("PutStream: %v", err)
	}
	got, err := os.ReadFile(key)
	if err != nil || string(got) != "episode-bytes" {
		t.Fatalf("read back %q, %v; want episode-bytes", got, err)
	}
	entries, _ := os.ReadDir(filepath.Dir(key))
	if len(entries) != 1 {
		t.Errorf("directory holds %d entries, want only the episode (no temp file)", len(entries))
	}
}

// A failed copy leaves neither the object nor a temp file behind.
func TestLocal_PutStream_FailedCopyLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "ep.mp3")
	src := io.MultiReader(strings.NewReader("partial"), errReader{})
	if err := (Local{}).PutStream(context.Background(), key, src, -1); err == nil {
		t.Fatal("PutStream succeeded on a failing reader")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Errorf("directory holds %d entries after a failed PutStream, want 0", len(entries))
	}
}

func TestLocal_PutStream_StopsOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	key := filepath.Join(t.TempDir(), "ep.mp3")
	if err := (Local{}).PutStream(ctx, key, strings.NewReader("x"), 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("PutStream on a cancelled context = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(key); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("object written despite cancel: %v", err)
	}
}

func TestLocal_Delete_RemovesAndToleratesMissing(t *testing.T) {
	p := writeTemp(t, "bytes")
	if err := (Local{}).Delete(context.Background(), p); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file still there after Delete: %v", err)
	}
	if err := (Local{}).Delete(context.Background(), p); err != nil {
		t.Errorf("Delete of a missing file = %v, want nil", err)
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("connection reset") }

func TestLocal_SignedURL_EmptyMeansNoOffload(t *testing.T) {
	// The non-breaking hinge: Local can't offload, so Serve must stream through
	// the app. An empty string with a nil error is the contract callers branch on.
	u, err := Local{}.SignedURL(context.Background(), "/any/key", time.Minute)
	if err != nil {
		t.Fatalf("SignedURL: %v", err)
	}
	if u != "" {
		t.Errorf("got %q, want empty (local FS can't offload)", u)
	}
}

func TestServe_StreamsFullBody(t *testing.T) {
	const body = "the-whole-file"
	p := writeTemp(t, body)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/media/stream/x", nil)
	if err := Serve(rec, req, Local{}, p, "clip.mp4", time.Minute); err != nil {
		t.Fatalf("Serve: %v", err)
	}

	res := rec.Result()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	got, _ := io.ReadAll(res.Body)
	if string(got) != body {
		t.Errorf("body = %q, want %q", got, body)
	}
	if ct := res.Header.Get("Content-Type"); ct == "" {
		t.Error("Content-Type not set (sniffing from name broken?)")
	}
}

func TestServe_HonoursRange(t *testing.T) {
	// Range support is the reason Serve uses ServeContent over a plain copy —
	// the desktop engine and browsers resume/seek with byte ranges.
	const body = "0123456789"
	p := writeTemp(t, body)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/media/stream/x", nil)
	req.Header.Set("Range", "bytes=2-5")
	if err := Serve(rec, req, Local{}, p, "clip.mp4", time.Minute); err != nil {
		t.Fatalf("Serve: %v", err)
	}

	res := rec.Result()
	if res.StatusCode != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", res.StatusCode)
	}
	got, _ := io.ReadAll(res.Body)
	if string(got) != "2345" {
		t.Errorf("ranged body = %q, want %q", got, "2345")
	}
}

func TestServe_MissingKeyReturnsErrNotFound(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/media/stream/x", nil)
	err := Serve(rec, req, Local{}, filepath.Join(t.TempDir(), "gone.mp4"), "gone.mp4", time.Minute)
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("got %v, want ErrNotFound (so the handler can 404)", err)
	}
}

// offloadStore hands back a signed URL so Serve redirects instead of streaming.
type offloadStore struct{ url string }

func (o offloadStore) Open(context.Context, string) (io.ReadSeekCloser, error) {
	return nil, errors.New("Open must not be called when offloading")
}
func (o offloadStore) Stat(context.Context, string) (FileInfo, error) {
	return FileInfo{}, errors.New("Stat must not be called when offloading")
}
func (o offloadStore) SignedURL(context.Context, string, time.Duration) (string, error) {
	return o.url, nil
}

// presignStore is an offloadStore that can also presign, the only kind of
// backend Serve redirects a client to.
type presignStore struct{ offloadStore }

func (o presignStore) PresignedURL(context.Context, string, time.Duration) (string, error) {
	return o.url, nil
}

func TestServe_OffloadsViaRedirect(t *testing.T) {
	// When a backend can offload, Serve must 302 to the signed URL and NOT touch
	// Open/Stat (the byte path stays off the app tier).
	const signed = "https://cdn.example/clip.mp4?sig=abc"
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/media/stream/x", nil)
	if err := Serve(rec, req, presignStore{offloadStore{url: signed}}, "key", "clip.mp4", time.Minute); err != nil {
		t.Fatalf("Serve: %v", err)
	}

	res := rec.Result()
	if res.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want 302", res.StatusCode)
	}
	if loc := res.Header.Get("Location"); loc != signed {
		t.Errorf("Location = %q, want %q", loc, signed)
	}
}

// The artwork route sets a day-long (and, with PUBLIC_ASSET_CACHE, public)
// Cache-Control before calling Serve, for the bytes it expects to stream. A
// redirect to a presigned URL valid for minutes kept that header, so a
// browser or shared cache replayed the redirect long after its target had
// expired (403). A redirect must never be stored.
func TestServe_RedirectIsNeverCached(t *testing.T) {
	rec := httptest.NewRecorder()
	rec.Header().Set("Cache-Control", "public, max-age=86400, must-revalidate")
	rec.Header().Set("ETag", `"the-picture"`)
	req := httptest.NewRequest(http.MethodGet, "/artwork/Movies/x/poster.jpg", nil)
	if err := Serve(rec, req, presignStore{offloadStore{url: "https://bucket.example/p.jpg?X-Amz-Signature=x"}}, "key", "poster.jpg", 15*time.Minute); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if rec.Code != http.StatusFound {
		t.Fatalf("status = %d, want 302", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control on the redirect = %q, want no-store", cc)
	}
	if etag := rec.Header().Get("ETag"); etag != "" {
		t.Errorf("ETag on the redirect = %s, but it is the picture's", etag)
	}

	// Streamed bytes keep the caller's headers.
	rec = httptest.NewRecorder()
	rec.Header().Set("Cache-Control", "private, max-age=86400")
	rec.Header().Set("ETag", `"the-picture"`)
	if err := Serve(rec, req, Local{}, writeTemp(t, "img"), "poster.jpg", 15*time.Minute); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if cc := rec.Header().Get("Cache-Control"); rec.Code != http.StatusOK || cc != "private, max-age=86400" {
		t.Errorf("streamed: status %d Cache-Control %q, want 200 with the caller's header", rec.Code, cc)
	}
	if etag := rec.Header().Get("ETag"); etag != `"the-picture"` {
		t.Errorf("streamed: ETag %q, want the caller's", etag)
	}
}

func TestServe_ZeroTTLStreamsInsteadOfRedirecting(t *testing.T) {
	// ttl <= 0 is the caller saying "this viewer's every Range request must
	// come back to me" (A13): Serve must stream even from a store that
	// could presign.
	p := writeTemp(t, "0123456789")
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/media/stream/x", nil)
	if err := Serve(rec, req, localPresigner{}, p, "clip.mp4", 0); err != nil {
		t.Fatalf("Serve: %v", err)
	}
	if rec.Code != http.StatusOK || rec.Body.String() != "0123456789" {
		t.Errorf("status %d body %q (Location %q), want 200 streamed",
			rec.Code, rec.Body.String(), rec.Header().Get("Location"))
	}
}

// localPresigner serves from disk but can also presign.
type localPresigner struct{ Local }

func (localPresigner) PresignedURL(context.Context, string, time.Duration) (string, error) {
	return "https://bucket.example/x?X-Amz-Signature=x", nil
}

// memObjectStore is an object-storage-shaped Store holding one object: it
// signs URLs and serves the object's bytes through Open, counting opens.
type memObjectStore struct {
	data  []byte
	opens int
}

func (m *memObjectStore) Open(context.Context, string) (io.ReadSeekCloser, error) {
	m.opens++
	return nopSeekCloser{strings.NewReader(string(m.data))}, nil
}
func (m *memObjectStore) Stat(context.Context, string) (FileInfo, error) {
	return FileInfo{Size: int64(len(m.data))}, nil
}
func (m *memObjectStore) SignedURL(context.Context, string, time.Duration) (string, error) {
	return "https://bucket.example/k?X-Amz-Signature=x", nil
}

type nopSeekCloser struct{ io.ReadSeeker }

func (nopSeekCloser) Close() error { return nil }

// A22: ffprobe / ffmpeg given a signed URL run with the http stack enabled, and
// the post-probe format check came too late: a DASH or HLS manifest stored
// under a media name made them fetch every URL it names (cloud metadata,
// internal admin endpoints). SourceURL reads the object first.
func TestSourceURL_RefusesManifestObjects(t *testing.T) {
	ctx := context.Background()
	for name, body := range map[string]string{
		"dash": `<?xml version="1.0"?><MPD><Period><AdaptationSet><Representation><BaseURL>http://169.254.169.254/latest/meta-data/</BaseURL></Representation></AdaptationSet></Period></MPD>`,
		"hls":  "#EXTM3U\n#EXTINF:10,\nhttp://10.0.0.1/admin?x.ts\n",
	} {
		u, err := SourceURL(ctx, &memObjectStore{data: []byte(body)}, "/media/Movies/x.mkv", time.Minute)
		if !errors.Is(err, ErrReferenceObject) || u != "" {
			t.Errorf("%s: SourceURL = (%q, %v), want (\"\", ErrReferenceObject)", name, u, err)
		}
	}
	media := &memObjectStore{data: []byte{0x1A, 0x45, 0xDF, 0xA3, 0x9F, 0x42, 0x86, 0x81, 0x01, 0x00, '<', 'M', 'P', 'D'}}
	if u, err := SourceURL(ctx, media, "/media/Movies/x.mkv", time.Minute); err != nil || u == "" {
		t.Errorf("matroska: SourceURL = (%q, %v), want the signed URL", u, err)
	}
	// Local can't offload: "" and no read (ffsafe sniffs the local path itself).
	if u, err := SourceURL(ctx, Local{}, filepath.Join(t.TempDir(), "x.mkv"), time.Minute); err != nil || u != "" {
		t.Errorf("Local: SourceURL = (%q, %v), want (\"\", nil)", u, err)
	}
}

// symlinkOrSkip creates link → target, skipping where the OS refuses links.
func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
}

// B2: a link planted in a library folder can point anywhere the server can
// read. Local refuses to open anything that isn't a regular file — a
// directory, a device, a FIFO (whose open would block), directly or through a
// link — and Serve and StatFile refuse it before any open, so the serve paths
// 404 instead of streaming it. Local.Stat still answers for a directory
// (IsDir), which the refresh-art folder probe and podcast downloads need.
func TestLocal_RefusesNonRegularTargets(t *testing.T) {
	dir := t.TempDir()
	assertDirRefused := func(name, key string) {
		t.Helper()
		ctx := context.Background()
		for _, s := range []Store{Local{}, NewProvider(Local{})} {
			info, err := s.Stat(ctx, key)
			if err != nil || !info.IsDir || info.Size != 0 {
				t.Errorf("%s: %T.Stat = (%+v, %v), want IsDir and no error", name, s, info, err)
			}
			if _, err := StatFile(ctx, s, key); !errors.Is(err, ErrNotRegular) || !errors.Is(err, ErrNotFound) {
				t.Errorf("%s: StatFile(%T) err = %v, want ErrNotRegular (an ErrNotFound)", name, s, err)
			}
			if f, err := s.Open(ctx, key); !errors.Is(err, ErrNotRegular) {
				if f != nil {
					f.Close()
				}
				t.Errorf("%s: %T.Open err = %v, want ErrNotRegular", name, s, err)
			}
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, "/media/stream/x", nil)
			if err := Serve(rec, req, s, key, "Movie (2024).mkv", 0); !errors.Is(err, ErrNotRegular) || rec.Body.Len() != 0 {
				t.Errorf("%s: Serve(%T) = %v with %d body bytes, want ErrNotRegular and nothing written",
					name, s, err, rec.Body.Len())
			}
		}
	}
	assertDirRefused("directory", dir)
	// A regular file still stats as a file.
	if info, err := (Local{}).Stat(context.Background(), writeTemp(t, "abc")); err != nil || info.IsDir || info.Size != 3 {
		t.Errorf("regular file: Stat = (%+v, %v), want a 3-byte file", info, err)
	}

	linkToDir := filepath.Join(dir, "Movie (2024).mkv")
	symlinkOrSkip(t, t.TempDir(), linkToDir)
	assertDirRefused("link to directory", linkToDir)

	// A link to a regular file still opens: debrid / rclone libraries are
	// built from links that leave the library root.
	target := writeTemp(t, "media-bytes")
	link := filepath.Join(dir, "Linked (2024).mkv")
	symlinkOrSkip(t, target, link)
	f, err := (Local{}).Open(context.Background(), link)
	if err != nil {
		t.Fatalf("link to a regular file: Open = %v", err)
	}
	f.Close()
	if !IsSymlink(Local{}, link) || !IsSymlink(NewProvider(Local{}), link) || IsSymlink(Local{}, target) {
		t.Error("IsSymlink misreports the link / its target")
	}
}
