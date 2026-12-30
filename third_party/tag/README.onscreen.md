# github.com/dhowden/tag (v0.0.0-20240417053706-3d75831295e8), patched

A copy of the module's root package (BSD licence, see `LICENSE`), wired in by
the `replace` directive in the root `go.mod`. The scanner reads every audio
file in music, audiobook and podcast libraries through it
(`internal/scanner/musicscan.go` `readTagFrom`), so its input is whatever lands
in a library folder.

## The patches (marked "OnScreen patch")

### A picture's length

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

The regression tests live in `internal/scanner/tag_bounds_test.go`.

### Several genres

A song can have several genres, and each format has its own way to write them.
The package made one of them ("RockPop" from an MP3, "Rock", a few bytes and
"Pop" from an M4A) or dropped all but the last (FLAC and Ogg). Now `Genre()` has
all of them:

1. id3v2.go: a `TCON` frame keeps the NULs between its genres, and
   `id3v2genre` puts one between those of "(17)(13)", or "(17)Rock". The other
   text frames still lose theirs, as a NUL can't be stored.
2. vorbis.go: the values of several `GENRE` fields have a NUL in between. Past
   1 KiB, the rest is dropped.
3. mp4.go: `textValues` reads the texts of an atom that has several `data`
   atoms. They get a ";" in between, as those of the "----" atoms do.

The regression tests live in `internal/scanner/tag_values_test.go`.

Everything else is byte-for-byte upstream (the commit before the patches is the
pristine copy). Upstream's `cmd/`, `mbz/`, tests and fixtures are left out, and
so are the requirements only `cmd/` needs. Upstream's `id3v2.go` and `tag.go`
are not gofmt-clean, so `make fmt` and `golangci-lint fmt` skip `third_party/`;
don't run a formatter over it by hand either.

## Updating

If upstream bounds the picture length and reads several genres itself, drop this
directory and the `replace` line. Otherwise copy the new revision's root-package
`.go` files here and re-apply the hunks above.
