package transcode

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/mediastore"
)

type closingReader struct{ *bytes.Reader }

func (closingReader) Close() error { return nil }

// An MKV on a linked server is planned like the same file here, from a few pieces of it. When
// the link is away, what is playing keeps its plan.
func TestLoadRemuxPlan_OnALinkedServer(t *testing.T) {
	var points [][]byte
	for i := range 40 {
		points = append(points, cuePoint(uint64(i)*2000, 1)) //nolint:gosec // G115: small
	}
	data := buildMKV(t, 1_000_000, ebmlEl(mkvIDCues, points...), true)
	const length = 80_000
	here := filepath.Join(t.TempDir(), "film.mkv")
	if err := os.WriteFile(here, data, 0o600); err != nil {
		t.Fatal(err)
	}
	want, wantOffset, ok := LoadRemuxPlan(t.Context(), here, length)
	if !ok {
		t.Fatal("the test film can't be planned")
	}

	var fail error
	opened := 0
	RemoteSource = func(context.Context, string) (Remote, error) {
		return Remote{Info: mediastore.FileInfo{Size: int64(len(data)), ModTime: time.Unix(5, 0)}, Address: here,
			Open: func(context.Context) (io.ReadSeekCloser, error) {
				opened++
				return closingReader{bytes.NewReader(data)}, nil
			}}, fail
	}
	t.Cleanup(func() { RemoteSource = nil })
	there := "link://" + uuid.NewString() + "/" + uuid.NewString()
	got, offset, ok := LoadRemuxPlan(t.Context(), there, length)
	if !ok || !reflect.DeepEqual(got, want) || offset != wantOffset {
		t.Errorf("another plan: %v %v %v, want %v %v", got, offset, ok, want, wantOffset)
	}
	fail = errors.New("the link is away")
	if got, _, ok = LoadRemuxPlan(t.Context(), there, length); !ok || !reflect.DeepEqual(got, want) || opened != 1 {
		t.Errorf("without the link: %v, opened %d times", ok, opened)
	}
	if _, _, ok = LoadRemuxPlan(t.Context(), "link://"+uuid.NewString()+"/"+uuid.NewString(), length); ok {
		t.Error("a film that was never planned")
	}

	// Something else than an MKV isn't looked at again and again.
	fail, data, opened = nil, bytes.Repeat([]byte("mp4 "), 1000), 0
	other := "link://" + uuid.NewString() + "/" + uuid.NewString()
	for range 3 {
		if _, _, ok := LoadRemuxPlan(t.Context(), other, length); ok {
			t.Error("a plan for something that is no MKV")
		}
	}
	if opened != 1 {
		t.Errorf("opened %d times", opened)
	}
}

// Only the worker in the process that has the links is given an address of its own.
func TestWorker_UseRemote(t *testing.T) {
	path := "link://" + uuid.NewString() + "/" + uuid.NewString()
	job := TranscodeJob{SessionID: "s", FilePath: path, SourceURL: "http://lan/stream"}
	(&Worker{}).useRemote(t.Context(), &job)
	if job.SourceURL != "http://lan/stream" {
		t.Errorf("another worker: %q", job.SourceURL)
	}
	w := (&Worker{}).WithRemote(func(context.Context, uuid.UUID, string) (string, error) { return "", errors.New("not asked") })
	job.FilePath = "/films/a.mkv"
	w.useRemote(t.Context(), &job)
	if job.SourceURL != "http://lan/stream" {
		t.Errorf("a file here: %q", job.SourceURL)
	}
}

// broken is a film that can't be read after so many pieces, for now.
type broken struct {
	closingReader
	left *int
}

func (b broken) Read(p []byte) (int, error) {
	if *b.left--; *b.left < 0 {
		return 0, io.ErrUnexpectedEOF
	}
	return b.closingReader.Read(p)
}

// A connection that breaks while the index is read says nothing about the film: it is planned
// the next time. And an MKV whose index is nowhere to be found isn't searched to the end.
func TestLoadRemuxPlan_BrokenOrWithoutIndex(t *testing.T) {
	var points, filler [][]byte
	for i := range 40 {
		points = append(points, cuePoint(uint64(i)*2000, 1)) //nolint:gosec // G115: small
	}
	data := buildMKV(t, 1_000_000, ebmlEl(mkvIDCues, points...), false) // found by walking
	left, reads := 0, 0
	RemoteSource = func(context.Context, string) (Remote, error) {
		return Remote{Info: mediastore.FileInfo{Size: int64(len(data)), ModTime: time.Unix(5, 0)}, Address: "/none",
			Open: func(context.Context) (io.ReadSeekCloser, error) {
				reads++
				return broken{closingReader{bytes.NewReader(data)}, &left}, nil
			}}, nil
	}
	t.Cleanup(func() { RemoteSource = nil })
	film := "link://" + uuid.NewString() + "/" + uuid.NewString()
	for range 3 {
		if _, _, ok := LoadRemuxPlan(t.Context(), film, 80_000); ok {
			t.Error("planned without reading it")
		}
	}
	left = 1000
	if _, _, ok := LoadRemuxPlan(t.Context(), film, 80_000); !ok || reads != 4 {
		t.Errorf("once it can be read: %v, tried %d times", ok, reads)
	}

	for range 400 { // clusters, and no index
		filler = append(filler, ebmlEl(mkvIDCluster, ebmlUint(0xE7, 0), bytes.Repeat([]byte{0xAA}, 100_000)))
	}
	tracks := ebmlEl(mkvIDTracks, ebmlEl(mkvIDTrackEntry, ebmlUint(mkvIDTrackNumber, 1), ebmlUint(mkvIDTrackType, 1)))
	data = append(ebmlEl(mkvIDEBML, ebmlEl(0x4282, []byte("matroska"))), ebmlEl(mkvIDSegment, append(tracks, bytes.Join(filler, nil)...))...)
	left, reads = 1_000_000, 0
	film = "link://" + uuid.NewString() + "/" + uuid.NewString()
	for range 3 {
		if _, _, ok := LoadRemuxPlan(t.Context(), film, 80_000); ok {
			t.Error("a plan without an index")
		}
	}
	if used := 1_000_000 - left; used > 2*maxPieces || reads != 1 {
		t.Errorf("%d pieces were read, %d times", used, reads)
	}
}

func TestRedact_LoopbackSecret(t *testing.T) {
	const secret = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	u := "http://127.0.0.1:4711/" + secret + "/viewer/link/file"
	for _, got := range []string{redactURLToken(u), redactArgs([]string{"-i", u})} {
		if strings.Contains(got, secret) || !strings.Contains(got, "/link/file") {
			t.Errorf("in the log: %s", got)
		}
	}
}
