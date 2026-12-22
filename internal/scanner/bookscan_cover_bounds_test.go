package scanner

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// readFirstEpubCover deduped candidates by raw href, then inflated each one in
// full (up to maxBookEntryBytes, 100 MB): "x1/../big.bin", "x2/../big.bin"…
// are distinct hrefs for one entry, so a ~300 KB EPUB with ~100k such items
// and one deflate-bomb entry inflated ~10 TB, hours of a scan slot.
// readFirstCBRPage read every entry that sorted before the best so far, so a
// CBR stored in descending name order was read whole, entry by entry.

func allocDuring(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestReadFirstEpubCover_SameEntryManyHrefs(t *testing.T) {
	var items strings.Builder
	for i := range 300 {
		fmt.Fprintf(&items, `<item id="i%d" href="x%d/../big.bin" media-type="image/jpeg"/>`, i, i)
	}
	p := writeCoverEPUB(t, t.TempDir(), "bomb.epub", items.String(), map[string][]byte{
		"big.bin": make([]byte, 8<<20), // zeros: deflates to a few KB
	})
	start := time.Now()
	var ok bool
	grew := allocDuring(func() { _, ok = readFirstEpubCover(p) })
	if ok {
		t.Fatal("a zero-filled entry is not a cover")
	}
	if grew > 32<<20 {
		t.Fatalf("300 hrefs to one 8 MB entry allocated %d MiB in %v", grew>>20, time.Since(start))
	}
}

func TestReadFirstEpubCover_PeeksBeforeReading(t *testing.T) {
	jpg := tinyJPEG(t)
	var items strings.Builder
	files := map[string][]byte{"images/real.jpg": jpg}
	for i := range 10 {
		fmt.Fprintf(&items, `<item id="j%d" href="images/junk%d.jpg" media-type="image/jpeg"/>`, i, i)
		files[fmt.Sprintf("images/junk%d.jpg", i)] = make([]byte, 8<<20)
	}
	items.WriteString(`<item id="real" href="images/real.jpg" media-type="image/jpeg"/>`)
	p := writeCoverEPUB(t, t.TempDir(), "junk.epub", items.String(), files)
	var data []byte
	var ok bool
	grew := allocDuring(func() { data, ok = readFirstEpubCover(p) })
	if !ok || !bytes.Equal(data, jpg) {
		t.Fatalf("want the real JPEG after the junk, got ok=%v len=%d", ok, len(data))
	}
	if grew > 32<<20 {
		t.Fatalf("ten 8 MB non-image entries allocated %d MiB", grew>>20)
	}
}

func TestReadFirstEpubCover_ResolvesOPFRelativeAndRawHref(t *testing.T) {
	jpg := tinyJPEG(t)
	// The manifest href resolves against the OPF's directory (epub/).
	p := writeCoverEPUB(t, t.TempDir(), "ok.epub",
		`<item id="cover" href="images/cover.jpg" media-type="image/jpeg" properties="cover-image"/>`,
		map[string][]byte{"images/cover.jpg": jpg})
	if data, ok := readFirstEpubCover(p); !ok || !bytes.Equal(data, jpg) {
		t.Fatalf("OPF-relative cover: ok=%v len=%d", ok, len(data))
	}
}

func TestReadFirstCBRPage_DescendingNamesBounded(t *testing.T) {
	const pages, size = 64, 1 << 20
	var entries []rarEntry
	for i := pages - 1; i >= 0; i-- {
		data := bytes.Repeat([]byte{byte(i)}, size)
		entries = append(entries, rarEntry{fmt.Sprintf("page%03d.jpg", i), data})
	}
	path := filepath.Join(t.TempDir(), "desc.cbr")
	if err := os.WriteFile(path, storedRAR(entries), 0o644); err != nil {
		t.Fatal(err)
	}
	var data []byte
	var ok bool
	grew := allocDuring(func() { data, ok = readFirstCBRPage(path) })
	if !ok || len(data) != size || data[0] != 0 {
		t.Fatalf("want page000 (%d bytes of 0x00), got ok=%v len=%d", size, ok, len(data))
	}
	if grew > 48<<20 {
		t.Fatalf("a %d-page descending CBR allocated %d MiB to find its cover", pages, grew>>20)
	}
}
