# github.com/dhowden/tag (v0.0.0-20240417053706-3d75831295e8), patched

A copy of the module's root package (BSD licence, see `LICENSE`), wired in by
the `replace` directive in the root `go.mod`. The scanner reads every audio
file in music, audiobook and podcast libraries through it
(`internal/scanner/musicscan.go` `readTagFrom`), so its input is whatever lands
in a library folder.

## The patch (marked "OnScreen patch")

`readPictureBlock` (vorbis.go) read the 4-byte picture data length of a FLAC
`PICTURE` block or an Ogg `METADATA_BLOCK_PICTURE` comment and did
`make([]byte, dataLen)` before reading any data. A ~60-byte file declaring
`0xFFFFFFFF` allocated 4 GiB, twice per file (tags and embedded art are read
separately), on up to four scan slots at once: enough to get a memory-limited
container OOM-killed, or to fail Windows' commit charge with Go's fatal
`out of memory`.

1. vorbis.go: the data is read with the package's own `readBytes`, which
   allocates at most 10 MB ahead of the data and otherwise grows with what is
   actually read.
2. flac.go: the picture block is read through `io.LimitReader(r, blockLen)`,
   so its lengths can't run past the block (24-bit, at most 16 MiB). The Ogg
   path already reads from the decoded comment's bytes.

Everything else is byte-for-byte upstream (the commit before the patch is the
pristine copy). Upstream's `cmd/`, `mbz/`, tests and fixtures are left out, and
so are the requirements only `cmd/` needs. The regression tests live in
`internal/scanner/tag_bounds_test.go`. Upstream's `id3v2.go` and `tag.go` are
not gofmt-clean, so `make fmt` and `golangci-lint fmt` skip `third_party/`;
don't run a formatter over it by hand either.

## Updating

If upstream bounds the picture length itself, drop this directory and the
`replace` line. Otherwise copy the new revision's root-package `.go` files here
and re-apply the two hunks above.
