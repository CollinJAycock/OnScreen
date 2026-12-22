# github.com/yutopp/go-amf0 v0.1.0, patched

A copy of the module's non-test sources (Boost Software License 1.0, see
`LICENSE_1_0.txt`), wired in by the `replace` directive in the root `go.mod`.
OnScreen does not import it directly: `github.com/yutopp/go-rtmp` uses it to
decode the AMF0 bodies of RTMP messages, and the embedded RTMP ingest server
(`internal/livetv/rtmp.go`) decodes a peer's `connect` before any stream key is
checked.

## The patch (decoder.go only, marked "OnScreen patch")

1. **Nesting depth cap.** `decode` recursed once per nested object or array
   with no limit, so a 16 MB `connect` nesting ~4M objects overflowed the 1 GB
   goroutine stack: `fatal error: stack overflow`, which `recover()` can't
   catch, so the whole server exited. Values may now nest 64 deep; deeper
   input is a `DecodeError`.
2. **Strict-array length is not trusted.** `decodeStrictArray` did
   `make([]interface{}, length)` straight from the wire, so a 5-byte header
   declaring 2^31-1 elements allocated 32 GiB (`fatal error: out of memory`
   or an OOM kill). The slice now grows as elements actually decode.
3. **Element count cap.** A strict array may hold at most 4096 elements, and
   an object or ECMA array at most 4096 properties (`maxElements`); more is a
   `DecodeError`. Each element costs far more memory decoded than on the wire
   (a 1-byte null becomes a 16-byte interface in a slice that grows by
   doubling), so a 64 KiB `connect` of one huge array still cost megabytes per
   connection. Real command and metadata objects hold tens of entries.

Everything else is byte-for-byte upstream (the commit before the patch is the
pristine copy). The upstream tests and the testify requirement they need are
left out. The regression tests live in `internal/livetv/rtmp_bomb_test.go`.
`make fmt` and `golangci-lint fmt` skip `third_party/` so the copy stays
diffable against upstream; don't run a formatter over it by hand either.

## Updating

If upstream ships a release with equivalent bounds, drop this directory and the
`replace` line. Otherwise copy the new release's non-test `.go` files here and
re-apply the hunks above.
