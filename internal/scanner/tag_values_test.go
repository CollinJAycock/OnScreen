package scanner

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

// id3Tag is an MP3 file's ID3v2 tag with one text frame, in UTF-8 (version 4) or UTF-16 (3).
func id3Tag(version byte, frame, text string) []byte {
	size := func(n int, synchsafe bool) []byte {
		if synchsafe {
			return []byte{byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f), byte(n >> 7 & 0x7f), byte(n & 0x7f)}
		}
		return binary.BigEndian.AppendUint32(nil, uint32(n))
	}
	body := append([]byte{3}, text...)
	if version == 3 {
		body = []byte{1, 0xff, 0xfe}
		for _, unit := range utf16.Encode([]rune(text)) {
			body = binary.LittleEndian.AppendUint16(body, unit)
		}
	}
	body = slices.Concat([]byte(frame), size(len(body), version == 4), []byte{0, 0}, body)
	return slices.Concat([]byte{'I', 'D', '3', version, 0, 0}, size(len(body), true), body, make([]byte, 128))
}

// m4aWith is an M4A file's metadata with one item, which has a data atom for each value.
func m4aWith(item string, values ...string) []byte {
	atom := func(name string, parts ...[]byte) []byte {
		body := bytes.Join(parts, nil)
		return slices.Concat(binary.BigEndian.AppendUint32(nil, uint32(len(body)+8)), []byte(name), body)
	}
	var data [][]byte
	for _, value := range values {
		data = append(data, atom("data", []byte{0, 0, 0, 1, 0, 0, 0, 0}, []byte(value)))
	}
	list := atom("ilst", atom("\xa9nam", atom("data", []byte{0, 0, 0, 1, 0, 0, 0, 0}, []byte("Tonight"))), atom(item, data...))
	return slices.Concat(atom("ftyp", []byte("M4A \x00\x00\x00\x00")), atom("moov", atom("udta", atom("meta", make([]byte, 4), list))))
}

// lastValueWithSize is a file of m4aWith whose last data atom has another size in its header.
func lastValueWithSize(file []byte, size uint32) []byte {
	binary.BigEndian.PutUint32(file[bytes.LastIndex(file, []byte("data"))-4:], size)
	return file
}

func readTagsOf(t *testing.T, ext string, file []byte) *MusicTags {
	t.Helper()
	path := filepath.Join(t.TempDir(), "Elton John", "Blue Moves", "01 Tonight"+ext)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, file, 0o644); err != nil {
		t.Fatal(err)
	}
	tags, err := ReadMusicTags(path)
	if err != nil || !tags.TagsRead {
		t.Fatalf("the tags weren't read: %+v, %v", tags, err)
	}
	return tags
}

// A song can have several genres, and each format has its own way to write them.
func TestReadMusicTags_Genres(t *testing.T) {
	rock, both := []string{"Rock"}, []string{"Rock", "Pop"}
	for _, tc := range []struct {
		name, ext string
		file      []byte
		want      []string
	}{
		{"FLAC, one", ".flac", flacWithComments("GENRE=Rock"), rock},
		{"FLAC, a field for each", ".flac", flacWithComments("GENRE=Rock", "genre=Pop"), both},
		{"FLAC, in one field", ".flac", flacWithComments("GENRE=Rock; Pop"), both},
		{"FLAC, the same twice", ".flac", flacWithComments("GENRE=Rock", "GENRE=Rock"), rock},
		{"FLAC, a character that isn't UTF-8", ".flac", flacWithComments("GENRE=Rock\xe9"), rock},
		{"FLAC, an empty field", ".flac", flacWithComments("GENRE=", "GENRE=Rock"), rock},
		{"Ogg, a field for each", ".ogg", oggWithComments("GENRE=Rock", "GENRE=Pop"), both},
		{"MP3, one", ".mp3", id3Tag(4, "TCON", "Rock"), rock},
		{"MP3, ID3v2.4", ".mp3", id3Tag(4, "TCON", "Rock\x00Pop"), both},
		{"MP3, ID3v2.4, with a NUL at the end", ".mp3", id3Tag(4, "TCON", "Rock\x00Pop\x00"), both},
		{"MP3, ID3v2.3", ".mp3", id3Tag(3, "TCON", "Rock/Pop"), both},
		{"MP3, ID3v2.3, as in ID3v2.4", ".mp3", id3Tag(3, "TCON", "Rock\x00Pop"), both},
		{"MP3, by its number", ".mp3", id3Tag(3, "TCON", "(17)"), rock},
		{"MP3, by its number and name", ".mp3", id3Tag(3, "TCON", "(17)Rock"), rock},
		{"MP3, by their numbers", ".mp3", id3Tag(3, "TCON", "(17)(13)"), both},
		{"MP3, by a name and a number", ".mp3", id3Tag(3, "TCON", "Rock (13)"), both},
		{"M4A, one", ".m4a", m4aWith("\xa9gen", "Rock"), rock},
		{"M4A, a value for each", ".m4a", m4aWith("\xa9gen", "Rock", "Pop"), both},
		{"M4A, in one value", ".m4a", m4aWith("\xa9gen", "Rock, Pop"), both},
		{"M4A, a value that says it is longer", ".m4a", lastValueWithSize(m4aWith("\xa9gen", "Rock"), 1000), rock},
		{"M4A, a value that says it is shorter", ".m4a", lastValueWithSize(m4aWith("\xa9gen", "Rock"), 4), rock},
		{"none", ".mp3", id3Tag(4, "TIT2", "Tonight"), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := readTagsOf(t, tc.ext, tc.file).Genres; !slices.Equal(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// What isn't a date gives no year, and one that is unusual gives the right one.
func TestReadMusicTags_Year(t *testing.T) {
	for date, want := range map[string]int{
		"1976": 1976, "1976-10": 1976, "1976-10-22": 1976, "1976-10-22T12:00:00Z": 1976, "1976-00-00": 1976, "1976/10/22": 1976, "19761022": 1976,
		"22.10.1976": 0, "unknown": 0, "0000": 0, "0001": 0, "76": 0, "": 0,
	} {
		for format, tags := range map[string]*MusicTags{
			"FLAC":            readTagsOf(t, ".flac", flacWithComments("DATE="+date)),
			"FLAC with YEAR":  readTagsOf(t, ".flac", flacWithComments("YEAR="+date)),
			"Ogg":             readTagsOf(t, ".ogg", oggWithComments("DATE="+date)),
			"MP3 (ID3v2.4)":   readTagsOf(t, ".mp3", id3Tag(4, "TDRC", date)),
			"MP3 (ID3v2.3)":   readTagsOf(t, ".mp3", id3Tag(3, "TYER", date)),
			"M4A":             readTagsOf(t, ".m4a", m4aWith("\xa9day", date)),
			"MP3 without one": readTagsOf(t, ".mp3", id3Tag(4, "TIT2", date)),
		} {
			want := want
			if format == "MP3 without one" {
				want = 0
			}
			if tags.Year != want {
				t.Errorf("%s, %q: got the year %d, want %d", format, date, tags.Year, want)
			}
		}
	}
}

// A file can be made to have as many genres as fit into it.
func TestReadMusicTags_TooManyGenres(t *testing.T) {
	fields := make([]string, 200_000)
	for i := range fields {
		fields[i] = "GENRE=" + time.Duration(i).String()
	}
	start := time.Now()
	for name, tags := range map[string]*MusicTags{
		"in fields of their own": readTagsOf(t, ".flac", flacWithComments(fields...)),
		"in one field":           readTagsOf(t, ".flac", flacWithComments(strings.ReplaceAll(strings.Join(fields, "/"), "/GENRE=", "/"))),
	} {
		if n := len(tags.Genres); n < 10 || n > 100 {
			t.Errorf("%s: there are %d genres", name, n)
		}
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("reading them took %s", took)
	}
}
