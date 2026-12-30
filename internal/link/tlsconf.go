package link

import (
	"crypto/tls"
	"errors"
)

// The protocols a link connection can carry, negotiated in the handshake
// (ALPN). A server that offers none of them isn't speaking this protocol, and
// is refused before any request.
const (
	// protoForward: the side that dialled makes the requests.
	protoForward = "onscreen-link/1"
	// protoReverse: the side that dialled answers the requests. This is how a
	// home with no open port shares: it dials out, and is then asked.
	protoReverse = "onscreen-link-reverse/1"
	// protoPair: a server presents an invite. It is the only protocol a key
	// that isn't paired yet may use, and only while an invite is open.
	protoPair = "onscreen-link-pair/1"
)

var (
	errNoKey     = errors.New("link: the other server sent no key")
	errKeyType   = errors.New("link: the other server's key type isn't supported")
	errNotPaired = errors.New("link: not a paired server")
	errProtocol  = errors.New("link: the other server doesn't speak the link protocol")
	errRemoved   = errors.New("link: the main server has removed this outpost")
)

// keyAgreement lists the only key exchanges a link accepts. Each combines a
// classical and a post-quantum method. There is deliberately no classical
// entry: a peer that offers only those fails the handshake.
var keyAgreement = []tls.CurveID{tls.X25519MLKEM768, tls.SecP384r1MLKEM1024}

func baseTLS(id *Identity) *tls.Config {
	return &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: keyAgreement,
		Certificates:     []tls.Certificate{id.cert},
		ClientAuth:       tls.RequireAnyClientCert,
		// No resumption: every connection proves both keys again, so removing
		// a peer takes effect at once.
		SessionTicketsDisabled: true,
		// The chain and the name are not checked because there are none:
		// certificates are self-signed and VerifyConnection pins the key
		// itself. TLS still verifies that the peer holds that key.
		InsecureSkipVerify: true, //nolint:gosec // G402: identity is the pinned key, see VerifyConnection
	}
}

// dialTLS is the config for dialling the server whose key is want.
func dialTLS(id *Identity, want Fingerprint, proto string) *tls.Config {
	c := baseTLS(id)
	c.NextProtos = []string{proto}
	c.VerifyConnection = func(cs tls.ConnectionState) error {
		fp, err := peerFingerprint(cs)
		if err != nil {
			return err
		}
		if fp != want {
			return errNotPaired
		}
		if cs.NegotiatedProtocol != proto {
			return errProtocol
		}
		return nil
	}
	return c
}

// listenTLS is the config for the link port. It checks the kind of key and the
// protocol, and not yet whether the key is linked: TLS runs VerifyConnection
// before it has verified that the caller holds the key, so refusing here would
// tell anyone replaying a server's (public) certificate whether the two are
// linked. Manager.admit decides once the handshake has proven the key.
func listenTLS(id *Identity) *tls.Config {
	c := baseTLS(id)
	c.NextProtos = []string{protoForward, protoReverse, protoCheck, protoPair}
	c.VerifyConnection = func(cs tls.ConnectionState) error {
		if _, err := peerFingerprint(cs); err != nil {
			return err
		}
		switch cs.NegotiatedProtocol {
		case protoForward, protoReverse, protoCheck, protoPair:
			return nil
		}
		return errProtocol
	}
	return c
}
