package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

func TestWithinAny(t *testing.T) {
	root, _ := filepath.Abs("media")
	disk := filepath.VolumeName(root) + string(filepath.Separator)
	for _, tc := range []struct {
		folders []string
		path    string
		want    bool
	}{
		{[]string{root}, filepath.Join(root, "dvr", "News.mp4"), true},
		{[]string{"elsewhere", root + string(filepath.Separator)}, filepath.Join(root, "News.mp4"), true},
		{[]string{root}, root, true},
		{[]string{disk}, filepath.Join(root, "News.mp4"), true},
		{[]string{root}, root + "2" + string(filepath.Separator) + "News.mp4", false},
		{[]string{filepath.Join(root, "dvr")}, filepath.Join(root, "News.mp4"), false},
		{nil, filepath.Join(root, "News.mp4"), false},
	} {
		if got := withinAny(tc.folders, tc.path); got != tc.want {
			t.Errorf("withinAny(%q, %q) = %v, want %v", tc.folders, tc.path, got, tc.want)
		}
	}
}

// An import has the recording's folder scanned if the library covers it.
func TestScanRecording(t *testing.T) {
	root, _ := filepath.Abs("dvr")
	path, down := filepath.Join(root, "News.mp4"), errors.New("db down")
	for name, tc := range map[string]struct {
		roots    []string
		err      error
		wantScan bool
	}{
		"inside the library": {roots: []string{root}, wantScan: true},
		"outside":            {roots: []string{root + "2"}},
		"library unknown":    {err: down},
	} {
		t.Run(name, func(t *testing.T) {
			lib := uuid.New()
			var scanned []string
			scan := scanRecording(
				func(_ context.Context, id uuid.UUID) ([]string, error) {
					if id != lib {
						t.Errorf("asked for library %v", id)
					}
					return tc.roots, tc.err
				},
				func(_ context.Context, id uuid.UUID, dir string) error {
					scanned = append(scanned, id.String()+" "+dir)
					return nil
				})
			if err := scan(context.Background(), lib, path); !errors.Is(err, tc.err) {
				t.Errorf("err = %v, want %v", err, tc.err)
			}
			if want := lib.String() + " " + root; (len(scanned) == 1 && scanned[0] == want) != tc.wantScan || len(scanned) > 1 {
				t.Errorf("scanned %q, want the folder = %v", scanned, tc.wantScan)
			}
		})
	}
}
