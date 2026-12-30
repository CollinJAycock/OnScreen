package link

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

// InviteTTL is how long an invite works.
const InviteTTL = 24 * time.Hour

const (
	codePrefix = "osl1-"
	// maxCodeLen bounds what Accept will look at.
	maxCodeLen = 4096
	// maxAddresses is how many addresses a peer may tell us, in a code or
	// over the link.
	maxAddresses  = 8
	maxAddressLen = 255
	maxNameLen    = 64

	kindInvite byte = 1
	kindReply  byte = 2
	kindSetup  byte = 3 // for an outpost
)

// Errors a pasted code can produce. The API turns each into its own message.
var (
	ErrCodeInvalid = errors.New("link: this isn't a complete invite code")
	ErrCodeExpired = errors.New("link: the invite has expired")
	ErrCodeSelf    = errors.New("link: the invite was made by this server")
	// ErrCodeOutpost: a setup code for an outpost, on an ordinary server.
	// ErrCodeServer: an invite for another server, on an outpost.
	ErrCodeOutpost = errors.New("link: this code is for an outpost")
	ErrCodeServer  = errors.New("link: this code isn't for an outpost")
)

// Secret is an invite's one-time secret. Only its hash is stored.
type Secret [32]byte

// NewSecret makes a random secret.
func NewSecret() (Secret, error) {
	var s Secret
	if _, err := rand.Read(s[:]); err != nil {
		return s, fmt.Errorf("link: invite secret: %w", err)
	}
	return s, nil
}

// Hash is the stored form.
func (s Secret) Hash() []byte { h := sha256.Sum256(s[:]); return h[:] }

// Matches compares s with a stored hash in constant time.
func (s Secret) Matches(hash []byte) bool {
	return subtle.ConstantTimeCompare(s.Hash(), hash) == 1
}

// Code is what one admin sends the other: an invite, or the reply to one when
// the inviting server couldn't be reached. It carries the sender's fingerprint
// and not its key, which is 1,952 bytes; the key arrives in the handshake and
// must match.
type Code struct {
	// Reply marks a reply code. InviteID and Secret are then the original
	// invite's, which proves the sender holds it.
	Reply bool
	// Outpost marks a setup code: it is for an outpost, and for nothing else.
	Outpost     bool
	InviteID    uuid.UUID
	Secret      Secret
	Fingerprint Fingerprint
	Expires     time.Time
	Name        string
	Addresses   []string
}

// Encode returns the text to send.
func (c Code) Encode() string {
	var b bytes.Buffer
	kind := kindInvite
	switch {
	case c.Outpost:
		kind = kindSetup
	case c.Reply:
		kind = kindReply
	}
	b.WriteByte(kind)
	b.Write(c.InviteID[:])
	b.Write(c.Secret[:])
	b.Write(c.Fingerprint[:])
	var ts [8]byte
	binary.BigEndian.PutUint64(ts[:], uint64(max(c.Expires.Unix(), 0))) //nolint:gosec // G115: clamped to >= 0
	b.Write(ts[:])
	writeString(&b, CleanName(c.Name))
	addrs := c.Addresses
	if len(addrs) > maxAddresses {
		addrs = addrs[:maxAddresses]
	}
	b.WriteByte(byte(len(addrs)))
	for _, a := range addrs {
		writeString(&b, a)
	}
	var sum [4]byte
	binary.BigEndian.PutUint32(sum[:], crc32.ChecksumIEEE(b.Bytes()))
	b.Write(sum[:])
	return codePrefix + base64.RawURLEncoding.EncodeToString(b.Bytes())
}

// ParseCode reads a pasted code. Whitespace anywhere is ignored, since
// messengers and mail wrap long lines.
func ParseCode(text string) (Code, error) {
	var c Code
	text = strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || r == '\u200b' {
			return -1
		}
		return r
	}, text)
	if len(text) > maxCodeLen || len(text) < len(codePrefix) || !strings.EqualFold(text[:len(codePrefix)], codePrefix) {
		return c, ErrCodeInvalid
	}
	raw, err := base64.RawURLEncoding.DecodeString(text[len(codePrefix):])
	if err != nil || len(raw) < 4 {
		return c, ErrCodeInvalid
	}
	body, sum := raw[:len(raw)-4], raw[len(raw)-4:]
	if crc32.ChecksumIEEE(body) != binary.BigEndian.Uint32(sum) {
		return c, ErrCodeInvalid
	}
	r := bytes.NewReader(body)
	kind, err := r.ReadByte()
	if err != nil || kind < kindInvite || kind > kindSetup {
		return c, ErrCodeInvalid
	}
	c.Reply, c.Outpost = kind == kindReply, kind == kindSetup
	var ts [8]byte
	for _, dst := range [][]byte{c.InviteID[:], c.Secret[:], c.Fingerprint[:], ts[:]} {
		if n, _ := r.Read(dst); n != len(dst) {
			return Code{}, ErrCodeInvalid
		}
	}
	exp := binary.BigEndian.Uint64(ts[:])
	if exp > 1<<40 {
		return Code{}, ErrCodeInvalid
	}
	c.Expires = time.Unix(int64(exp), 0).UTC()
	name, ok := readString(r)
	if !ok {
		return Code{}, ErrCodeInvalid
	}
	c.Name = CleanName(name)
	n, err := r.ReadByte()
	if err != nil || int(n) > maxAddresses {
		return Code{}, ErrCodeInvalid
	}
	for range n {
		a, ok := readString(r)
		if !ok {
			return Code{}, ErrCodeInvalid
		}
		if norm, err := NormalizeAddress(a); err == nil {
			c.Addresses = append(c.Addresses, norm)
		}
	}
	if r.Len() != 0 {
		return Code{}, ErrCodeInvalid
	}
	return c, nil
}

func writeString(b *bytes.Buffer, s string) {
	if len(s) > maxAddressLen {
		s = s[:maxAddressLen]
	}
	b.WriteByte(byte(len(s)))
	b.WriteString(s)
}

func readString(r *bytes.Reader) (string, bool) {
	n, err := r.ReadByte()
	if err != nil || int(n) > r.Len() {
		return "", false
	}
	p := make([]byte, n)
	if len(p) > 0 {
		if _, err := r.Read(p); err != nil {
			return "", false
		}
	}
	return string(p), true
}

// CleanName makes a name from another server safe to show: valid UTF-8, no
// control or text-direction characters, single spaces, at most 64 characters.
// A name that would show as nothing is "".
func CleanName(s string) string {
	s = strings.ToValidUTF8(s, "")
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r), unicode.Is(unicode.Co, r):
			return -1 // Cf holds the bidi overrides and zero-width characters
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if rs := []rune(s); len(rs) > maxNameLen {
		s = strings.TrimSpace(string(rs[:maxNameLen]))
	}
	if !strings.ContainsFunc(s, visible) {
		return ""
	}
	return s
}

// visible reports whether a character shows as something on its own. The
// listed ones count as letters or symbols and are drawn blank.
func visible(r rune) bool {
	switch r {
	case '\u115f', '\u1160', '\u2800', '\u3164', '\uffa0':
		return false
	}
	return unicode.In(r, unicode.L, unicode.N, unicode.P, unicode.S)
}
