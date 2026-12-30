// Package link connects two independent OnScreen servers so they can share
// libraries (docs/federation-design.md).
//
// A server is identified by its key, never by its address: both sides pin the
// other's key when they pair, and every connection proves both keys in a TLS
// 1.3 handshake. Whichever home can reach the other opens the connection, and
// requests then flow both ways, so only one of the two needs an open port.
//
// The link is post-quantum with no classical fallback: hybrid ML-KEM for key
// agreement and ML-DSA-65 for identity. Both ends are OnScreen, so there is
// no older software to stay compatible with.
package link

import (
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// KeyTypeMLDSA65 is the only identity key type today. It is stored beside
// every key so a later type can be introduced without pairing again.
const KeyTypeMLDSA65 = "ml-dsa-65"

// Fingerprint is the SHA-256 of a server's public key (its DER-encoded
// SubjectPublicKeyInfo). It names the server: peers pin it.
type Fingerprint [sha256.Size]byte

// String is the lower-case hex form.
func (f Fingerprint) String() string { return hex.EncodeToString(f[:]) }

// Display groups the hex in fours, for two people to compare.
func (f Fingerprint) Display() string {
	s := f.String()
	groups := make([]string, 0, len(s)/4)
	for i := 0; i < len(s); i += 4 {
		groups = append(groups, s[i:i+4])
	}
	return strings.Join(groups, " ")
}

// IsZero reports whether f is unset.
func (f Fingerprint) IsZero() bool { return f == Fingerprint{} }

// ParseFingerprint reads the raw 32 bytes, as the database stores them.
func ParseFingerprint(b []byte) (Fingerprint, error) {
	var f Fingerprint
	if len(b) != len(f) {
		return f, fmt.Errorf("link: fingerprint is %d bytes, want %d", len(b), len(f))
	}
	copy(f[:], b)
	return f, nil
}

// Identity is this server's key pair, with the self-signed certificate that
// carries it in a handshake.
type Identity struct {
	Fingerprint Fingerprint
	cert        tls.Certificate
	seed        []byte
}

// NewIdentity makes a new key pair.
func NewIdentity() (*Identity, error) {
	k, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		return nil, fmt.Errorf("link: generate key: %w", err)
	}
	return identityFromKey(k)
}

// StoredIdentity is what's kept in server_settings (encrypted at rest).
type StoredIdentity struct {
	Type string `json:"type"`
	Seed string `json:"seed"` // base64
}

// Stored returns the form to persist.
func (id *Identity) Stored() StoredIdentity {
	return StoredIdentity{Type: KeyTypeMLDSA65, Seed: base64.StdEncoding.EncodeToString(id.seed)}
}

// LoadIdentity rebuilds the key pair from its stored form.
func LoadIdentity(s StoredIdentity) (*Identity, error) {
	if s.Type != KeyTypeMLDSA65 {
		return nil, fmt.Errorf("link: unsupported key type %q", s.Type)
	}
	seed, err := base64.StdEncoding.DecodeString(s.Seed)
	if err != nil {
		return nil, errors.New("link: stored key is not valid base64")
	}
	k, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed)
	if err != nil {
		return nil, fmt.Errorf("link: stored key: %w", err)
	}
	return identityFromKey(k)
}

func identityFromKey(k *mldsa.PrivateKey) (*Identity, error) {
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return nil, fmt.Errorf("link: certificate serial: %w", err)
	}
	// The certificate only carries the key. Peers compare the key's
	// fingerprint and ignore the name and the dates, so it never expires and
	// a wrong clock doesn't matter.
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "onscreen-link"},
		NotBefore:    time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:     time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, k.Public(), k)
	if err != nil {
		return nil, fmt.Errorf("link: create certificate: %w", err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("link: parse certificate: %w", err)
	}
	return &Identity{
		Fingerprint: sha256.Sum256(leaf.RawSubjectPublicKeyInfo),
		cert:        tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k, Leaf: leaf},
		seed:        k.Bytes(),
	}, nil
}

// peerFingerprint returns the fingerprint of the key the other side proved in
// the handshake, refusing any key that isn't ML-DSA-65.
func peerFingerprint(cs tls.ConnectionState) (Fingerprint, error) {
	if len(cs.PeerCertificates) == 0 {
		return Fingerprint{}, errNoKey
	}
	leaf := cs.PeerCertificates[0]
	pk, ok := leaf.PublicKey.(*mldsa.PublicKey)
	if !ok || pk.Parameters() != mldsa.MLDSA65() {
		return Fingerprint{}, errKeyType
	}
	return sha256.Sum256(leaf.RawSubjectPublicKeyInfo), nil
}
