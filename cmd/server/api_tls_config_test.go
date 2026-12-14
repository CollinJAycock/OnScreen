package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"slices"
	"testing"
	"time"
)

// selfSignedCert returns a throwaway P-256 server certificate for 127.0.0.1 and
// a pool that trusts it.
func selfSignedCert(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "onscreen-test"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, pool
}

// handshake runs a full TLS handshake between server and client over an
// in-memory pipe and returns the client's view of the connection.
func handshake(t *testing.T, server, client *tls.Config) tls.ConnectionState {
	t.Helper()
	c, s := net.Pipe()
	defer c.Close()
	defer s.Close()
	srvErr := make(chan error, 1)
	go func() { srvErr <- tls.Server(s, server).Handshake() }()
	cc := tls.Client(c, client)
	if err := cc.Handshake(); err != nil {
		t.Fatalf("client handshake: %v", err)
	}
	if err := <-srvErr; err != nil {
		t.Fatalf("server handshake: %v", err)
	}
	return cc.ConnectionState()
}

// The API listener's TLS config must keep Go's post-quantum key exchange on.
// A classical-only CurvePreferences list in apiTLSConfig, or `godebug
// tlsmlkem=0` / `tlssecpmlkem=0` in go.mod (the test binary picks those up),
// fails the first cases. The fallback cases are what keep older clients
// working.
func TestAPITLSConfig_NegotiatesPostQuantumKeyExchange(t *testing.T) {
	cert, roots := selfSignedCert(t)
	server := apiTLSConfig(cert)

	cases := []struct {
		name   string
		client func(*tls.Config)
		want   tls.CurveID
	}{
		{
			// Go's default client, like the worker fleet and any Go tooling.
			name:   "default client gets hybrid ML-KEM",
			client: func(*tls.Config) {},
			want:   tls.X25519MLKEM768,
		},
		{
			name:   "X25519MLKEM768 only",
			client: func(c *tls.Config) { c.CurvePreferences = []tls.CurveID{tls.X25519MLKEM768} },
			want:   tls.X25519MLKEM768,
		},
		{
			name:   "SecP256r1MLKEM768 only",
			client: func(c *tls.Config) { c.CurvePreferences = []tls.CurveID{tls.SecP256r1MLKEM768} },
			want:   tls.SecP256r1MLKEM768,
		},
		{
			name:   "SecP384r1MLKEM1024 only",
			client: func(c *tls.Config) { c.CurvePreferences = []tls.CurveID{tls.SecP384r1MLKEM1024} },
			want:   tls.SecP384r1MLKEM1024,
		},
		{
			name:   "classical client falls back to X25519",
			client: func(c *tls.Config) { c.CurvePreferences = []tls.CurveID{tls.X25519} },
			want:   tls.X25519,
		},
		{
			name:   "classical client falls back to P-256",
			client: func(c *tls.Config) { c.CurvePreferences = []tls.CurveID{tls.CurveP256} },
			want:   tls.CurveP256,
		},
		{
			name:   "classical client falls back to P-384",
			client: func(c *tls.Config) { c.CurvePreferences = []tls.CurveID{tls.CurveP384} },
			want:   tls.CurveP384,
		},
		{
			// ML-KEM is TLS 1.3 only; a TLS 1.2 client still connects.
			name:   "TLS 1.2 client falls back to a classical curve",
			client: func(c *tls.Config) { c.MaxVersion = tls.VersionTLS12 },
			want:   anyClassicalCurve,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &tls.Config{RootCAs: roots, ServerName: "127.0.0.1"}
			tc.client(client)
			got := handshake(t, server, client).CurveID
			if tc.want == anyClassicalCurve {
				if !slices.Contains(classicalCurves, got) {
					t.Fatalf("negotiated %v, want one of %v", got, classicalCurves)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("negotiated %v, want %v", got, tc.want)
			}
		})
	}
}

// anyClassicalCurve as a case's want accepts any of classicalCurves. Which
// one a client with Go's default curve list lands on depends on the
// toolchain: Go 1.26.12 moved P-384 and P-521 ahead of X25519 and P-256
// (GODEBUG tlsdemote256ecc), so a default TLS 1.2 client went from X25519
// to P-384.
const anyClassicalCurve tls.CurveID = 0

var classicalCurves = []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384, tls.CurveP521}
