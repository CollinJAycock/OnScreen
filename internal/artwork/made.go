package artwork

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// A scan makes the cover of an album or an audiobook from a picture in its files. Others are loaded:
// they were looked up, or somebody has chosen them. When there is another picture in the files, only
// one that was made may be replaced. So it has a comment that says what it was made from.
//
// The cover of an audiobook is only looked up if its files have none. The scan does that itself, and
// it makes way for one from the files. So it counts as made, too.
//
// One that somebody has chosen says so as well (asChosen). It stays, whatever the files have, and
// whatever is looked up.

// Made says what a cover was made from.
type Made struct {
	Of       uuid.UUID // the item whose cover it is
	Beside   bool      // the picture lies beside the files, and isn't in one
	LookedUp bool      // the files had none
	Picture  string    // PictureHash of it; "" if this version of OnScreen didn't make the cover
}

// PictureHash tells pictures apart.
func PictureHash(picture []byte) string {
	sum := sha256.Sum256(picture)
	return hex.EncodeToString(sum[:])
}

const (
	madeText   = "OnScreen cover " // followed by the ID, the place and the hash
	loadedText = "OnScreen loaded this"
	chosenText = "OnScreen: somebody has chosen this"
	// MadeHead is how much of a file MadeFrom has to see.
	MadeHead = 256
)

// madeStart is how each cover begins that a version without the comments has made: with the
// tables of Go's encoder for the quality 90, both in one segment. Files of other programs mostly
// begin with "JFIF" or "Exif".
var madeStart, _ = base64.StdEncoding.DecodeString("/9j/2wCEAAMCAgMCAgMDAwMEAwMEBQgFBQQEBQoHBwYIDAoMDAsKCwsNDhIQDQ4RDgsLEBYQERMUFRUVDA8XGBYUGBIU" +
	"FRQBAwQEBQQFCQUFCRQNCw0UFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFA==")

// MadeFrom reads what a cover was made from. head are its first MadeHead bytes, or all of it if
// it is shorter. made is false for one that was loaded.
func MadeFrom(head []byte) (m Made, made bool) {
	if bytes.HasPrefix(head, madeStart) {
		return Made{}, true
	}
	if len(head) < 6 || !bytes.HasPrefix(head, []byte{0xFF, 0xD8, 0xFF, 0xFE}) {
		return Made{}, false
	}
	size := int(binary.BigEndian.Uint16(head[4:]))
	if size < 2 || 4+size > len(head) {
		return Made{}, false
	}
	text, ok := strings.CutPrefix(string(head[6:4+size]), madeText)
	fields := strings.Fields(text)
	if !ok || len(fields) != 3 {
		return Made{}, false
	}
	id, err := uuid.Parse(fields[0])
	if err != nil {
		return Made{}, false
	}
	return Made{Of: id, Beside: fields[1] == "beside", LookedUp: fields[1] == "online", Picture: fields[2]}, true
}

// Mark returns a cover with a comment that says what it was made from, instead of the one that it
// may have. A file that isn't a JPEG can't have one, and passes for a loaded one.
func (m Made) Mark(cover []byte) []byte {
	if old, made := MadeFrom(cover); made && old.Picture != "" {
		cover = withoutComment(cover)
	}
	place := "inside"
	switch {
	case m.Beside:
		place = "beside"
	case m.LookedUp:
		place = "online"
	}
	return withComment(cover, madeText+m.Of.String()+" "+place+" "+m.Picture)
}

// asLoaded returns a picture that was loaded, so that it doesn't pass for a made or a chosen one: it
// can be a cover of this server, or of another one.
func asLoaded(picture []byte) []byte {
	if _, made := MadeFrom(picture); made || IsChosen(picture) {
		return withComment(picture, loadedText)
	}
	return picture
}

// asChosen returns a picture that somebody has chosen for an item, with a comment that says so. Only a
// JPEG has room for it, so others become one. What can't be read as a picture would never be shown: that
// is an ErrNotAPicture.
func asChosen(picture []byte) ([]byte, error) {
	encoded, err := decodeResizeEncodeJPEG(bytes.NewReader(picture), 0, 0, jpegQuality)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotAPicture, err)
	}
	if bytes.HasPrefix(picture, []byte{0xFF, 0xD8}) {
		encoded = picture // as good as it was
	}
	return withComment(encoded, chosenText), nil
}

// ErrNotAPicture is returned for a file that can't be read as a picture.
var ErrNotAPicture = errors.New("artwork: this can't be read as a picture")

// IsChosen reports whether somebody has chosen a picture for its item. head are its first MadeHead
// bytes, or all of it.
func IsChosen(head []byte) bool {
	return bytes.HasPrefix(head, withComment([]byte{0xFF, 0xD8}, chosenText))
}

// withComment puts a comment at the start of a JPEG.
func withComment(picture []byte, text string) []byte {
	if !bytes.HasPrefix(picture, []byte{0xFF, 0xD8}) {
		return picture
	}
	out := make([]byte, 0, len(picture)+len(text)+4)
	out = append(out, 0xFF, 0xD8, 0xFF, 0xFE)
	out = binary.BigEndian.AppendUint16(out, uint16(len(text)+2))
	out = append(out, text...)
	return append(out, picture[2:]...)
}

// withoutComment takes out the comment that withComment has put in.
func withoutComment(picture []byte) []byte {
	size := int(binary.BigEndian.Uint16(picture[4:]))
	return append([]byte{0xFF, 0xD8}, picture[4+size:]...)
}
