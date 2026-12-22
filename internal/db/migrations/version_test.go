package migrations

import (
	"slices"
	"testing"
	"testing/fstest"
)

// TestNoTransactionAfter: only versions above the database's, and only
// files goose would run outside a transaction, the annotation matched as
// goose's parser matches it.
func TestNoTransactionAfter(t *testing.T) {
	fsys := fstest.MapFS{
		"00001_a.sql":       {Data: []byte("-- +goose NO TRANSACTION\n-- +goose Up\nSELECT 1;\n")},
		"00002_b.sql":       {Data: []byte("-- +goose Up\n-- mentions NO TRANSACTION in prose\nSELECT 1;\n")},
		"00003_c.sql":       {Data: []byte("-- +goose Up\nSELECT 1;\n-- +goose no transaction\r\n")},
		"00004_d.sql":       {Data: []byte("--   +goose   NO TRANSACTION  \n-- +goose Up\nSELECT 1;\n")},
		"00005_e.sql":       {Data: []byte("  -- +goose NO TRANSACTION\n-- +goose Up\nSELECT 1;\n")},
		"00006_f.sql":       {Data: []byte("-- +goose Up\nSELECT 1;\n")},
		"00010_g.sql":       {Data: []byte("-- +goose NO TRANSACTION\n-- +goose Up\nSELECT 1;\n")},
		"notes.txt":         {Data: []byte("-- +goose NO TRANSACTION\n")},
		"embed_helper.go":   {Data: []byte("package x")},
		"bad_name_000x.sql": {Data: []byte("-- +goose NO TRANSACTION\n")},
	}
	for _, tc := range []struct {
		current int64
		want    []int64
	}{
		{0, []int64{1, 3, 4, 10}},
		{1, []int64{3, 4, 10}},
		{4, []int64{10}},
		{10, nil},
	} {
		got, err := NoTransactionAfter(fsys, tc.current)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("NoTransactionAfter(%d) = %v, want %v", tc.current, got, tc.want)
		}
	}
}

// The embedded migrations: 00070 builds the "Date taken" indexes
// CONCURRENTLY, so an upgrade from before it gets the long migrate timeout,
// and one from 00070 on doesn't.
func TestNoTransactionAfter_Embedded(t *testing.T) {
	got, err := NoTransactionAfter(FS, 69)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(got, 70) {
		t.Errorf("NoTransactionAfter(FS, 69) = %v, want it to include 70", got)
	}
	if got, err := NoTransactionAfter(FS, 70); err != nil || slices.Contains(got, 70) {
		t.Errorf("NoTransactionAfter(FS, 70) = %v (err %v), want no 70", got, err)
	}
}
