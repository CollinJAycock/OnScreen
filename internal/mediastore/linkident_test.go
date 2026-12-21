package mediastore

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// serveChecked runs ServeWithLinkCheck for key and reports whether the
// check ran.
func serveChecked(t *testing.T, store Store, key string, check LinkCheck) (*httptest.ResponseRecorder, bool, error) {
	t.Helper()
	ran := false
	rec := httptest.NewRecorder()
	err := ServeWithLinkCheck(rec, httptest.NewRequest(http.MethodGet, "/", nil), store, key, filepath.Base(key), 0,
		func(ctx context.Context, f io.ReadSeeker, info fs.FileInfo) error {
			ran = true
			return check(ctx, f, info)
		})
	return rec, ran, err
}

// The link check runs on the handle being served, only for a file reached
// through a link, and a refusal stops the serve before any byte is written.
// The handle is rewound after a check that read it.
func TestServeWithLinkCheck(t *testing.T) {
	dir := t.TempDir()
	film := writeAt(t, filepath.Join(dir, "lib", "film.mkv"), "film bytes")
	secret := writeAt(t, filepath.Join(dir, "etc", ".env"), "SECRET_KEY=x")
	link := filepath.Join(dir, "lib", "X (2024).mkv")
	symlinkOrSkip(t, secret, link)

	readAll := func(_ context.Context, f io.ReadSeeker, info fs.FileInfo) error {
		b, err := io.ReadAll(f)
		if err != nil || int64(len(b)) != info.Size() {
			t.Errorf("check read %d bytes (%v), info says %d", len(b), err, info.Size())
		}
		return nil
	}
	refused := errors.New("refused")
	refuse := func(context.Context, io.ReadSeeker, fs.FileInfo) error { return refused }

	for _, store := range []Store{Local{}, NewProvider(Local{})} {
		rec, ran, err := serveChecked(t, store, film, refuse)
		if err != nil || ran || rec.Body.String() != "film bytes" {
			t.Errorf("%T regular file: ran=%v err=%v body %q, want served without the check", store, ran, err, rec.Body.String())
		}
		rec, ran, err = serveChecked(t, store, link, readAll)
		if err != nil || !ran || rec.Body.String() != "SECRET_KEY=x" {
			t.Errorf("%T link, check passes: ran=%v err=%v body %q, want the whole file", store, ran, err, rec.Body.String())
		}
		rec, ran, err = serveChecked(t, store, link, refuse)
		if !errors.Is(err, refused) || !ran || rec.Body.Len() != 0 {
			t.Errorf("%T link, check refuses: ran=%v err=%v body %q, want the refusal and no bytes", store, ran, err, rec.Body.String())
		}
	}
}

// Serve without a check is unchanged: a link to a regular file is served.
func TestServe_NoCheckServesLink(t *testing.T) {
	dir := t.TempDir()
	target := writeAt(t, filepath.Join(dir, "mount", "film.mkv"), "film bytes")
	link := filepath.Join(dir, "X.mkv")
	symlinkOrSkip(t, target, link)
	rec := httptest.NewRecorder()
	if err := Serve(rec, httptest.NewRequest(http.MethodGet, "/", nil), Local{}, link, "X.mkv", 0); err != nil || rec.Body.String() != "film bytes" {
		t.Fatalf("err=%v body %q", err, rec.Body.String())
	}
}

func TestLinkTarget(t *testing.T) {
	dir := t.TempDir()
	film := writeAt(t, filepath.Join(dir, "mount", "film.mkv"), "x")
	link := filepath.Join(dir, "X.mkv")
	symlinkOrSkip(t, film, link)
	want, err := filepath.EvalSymlinks(film)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := LinkTarget(Local{}, link); !ok || got != want {
		t.Errorf("link: %q, %v; want %q", got, ok, want)
	}
	if got, ok := LinkTarget(Local{}, film); ok {
		t.Errorf("regular file: %q, want not a link", got)
	}
	if _, ok := LinkTarget(&S3{}, link); ok {
		t.Error("object storage has no links")
	}
}

// LinkChangedSince: a link (or a link it leads to) made at or after t
// counts as changed; a regular file never does.
func TestLinkChangedSince(t *testing.T) {
	dir := t.TempDir()
	film := writeAt(t, filepath.Join(dir, "mount", "film.mkv"), "x")
	outer := filepath.Join(dir, "lib", "X.mkv")
	inner := filepath.Join(dir, "lib", ".inner.mkv")
	if err := os.MkdirAll(filepath.Dir(outer), 0o755); err != nil {
		t.Fatal(err)
	}
	symlinkOrSkip(t, inner, outer) // outer → inner, made before t
	time.Sleep(50 * time.Millisecond)
	tm := time.Now()
	time.Sleep(50 * time.Millisecond)
	symlinkOrSkip(t, film, inner) // inner → film, made after t

	for _, c := range []struct {
		name string
		key  string
		t    time.Time
		want bool
	}{
		{"regular file", film, tm, false},
		{"link made after t", inner, tm, true},
		{"link made before t, leading to one made after", outer, tm, true},
		{"chain made before t", outer, time.Now().Add(time.Minute), false},
		{"missing key", filepath.Join(dir, "gone.mkv"), tm, false},
	} {
		if got := LinkChangedSince(Local{}, c.key, c.t); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	if LinkChangedSince(&S3{}, outer, tm) {
		t.Error("object storage has no links")
	}
}
