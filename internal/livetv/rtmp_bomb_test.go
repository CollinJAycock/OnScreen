package livetv

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	amf0 "github.com/yutopp/go-amf0"
	rtmp "github.com/yutopp/go-rtmp"
	"github.com/yutopp/go-rtmp/handshake"
	rtmpmsg "github.com/yutopp/go-rtmp/message"
)

// ── unauthenticated decode bombs ─────────────────────────────────────────────
//
// go-rtmp decodes a peer's 'connect' body (AMF0) before OnPublish ever sees a
// stream key, and its MaxMessageSize setting is never enforced. Two ~free
// payloads used to kill the whole server with an unrecoverable runtime error:
//
//   - a 16 MB connect whose command object nests ~4M objects deep: the
//     recursive AMF0 decoder overflows the 1 GB goroutine stack
//     ("fatal error: stack overflow");
//   - a ~40-byte connect holding a strict array that declares 2^31-1
//     elements: the decoder did make([]interface{}, 2^31-1), a 32 GiB
//     allocation ("fatal error: out of memory", or an OOM kill).
//
// A fatal error can't be recovered and would take the test binary down with
// it, so each payload runs in a child copy of this test binary; the parent
// only looks at how the child exited.

const rtmpBombChildEnv = "ONSCREEN_RTMP_BOMB_CHILD"

func TestRTMPUnauthenticatedDecodeBombs(t *testing.T) {
	if os.Getenv(rtmpBombChildEnv) != "" {
		t.Skip("parent-only test")
	}
	for _, kind := range []string{"nested", "array"} {
		t.Run(kind, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^TestRTMPDecodeBombChild$", "-test.v", "-test.count=1")
			cmd.Env = append(os.Environ(), rtmpBombChildEnv+"="+kind)
			var out bytes.Buffer
			cmd.Stdout = &out
			cmd.Stderr = &out
			done := make(chan error, 1)
			if err := cmd.Start(); err != nil {
				t.Fatalf("start child: %v", err)
			}
			go func() { done <- cmd.Wait() }()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("server process did not survive the %s payload: %v\n%s", kind, err, tail(out.String(), 2000))
				}
				if !strings.Contains(out.String(), "--- PASS: TestRTMPDecodeBombChild") {
					t.Fatalf("child did not run the bomb test:\n%s", tail(out.String(), 2000))
				}
			case <-time.After(3 * time.Minute):
				_ = cmd.Process.Kill()
				t.Fatalf("child hung on the %s payload:\n%s", kind, tail(out.String(), 2000))
			}
		})
	}
}

// TestRTMPDecodeBombChild is the half that runs inside the child process.
func TestRTMPDecodeBombChild(t *testing.T) {
	kind := os.Getenv(rtmpBombChildEnv)
	if kind == "" {
		t.Skip("runs only as the child of TestRTMPUnauthenticatedDecodeBombs")
	}

	s := NewRTMPServer("127.0.0.1:0", testLogger())
	s.SetAuthorizer(func(string) bool { return false }) // nobody is authorized
	if err := s.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer s.Close()

	var body []byte
	switch kind {
	case "nested":
		body = nestedConnectBody(16_000_000)
	case "array":
		body = strictArrayConnectBody(math.MaxInt32)
	default:
		t.Fatalf("unknown bomb %q", kind)
	}

	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	conn := rtmpTestDial(t, s.Addr())
	go func() { _ = writeRTMPMessage(conn, 3, 20, body) }() // 20 = AMF0 command
	// The server must drop the connection (refused body, or the pre-auth
	// byte cap) rather than die; wait for it to hang up.
	_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	_, err := io.Copy(io.Discard, conn)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatal("server never closed the attacking connection")
	}
	_ = conn.Close()

	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 256<<20 {
		t.Fatalf("one unauthenticated connect allocated %d MiB", grew>>20)
	}

	// Still serving: a fresh peer completes the handshake.
	c2 := rtmpTestDial(t, s.Addr())
	_ = c2.Close()
}

// TestAMF0DecoderBounds pins the patched go-amf0 (third_party/go-amf0): wire
// lengths never size an allocation and nesting depth is capped.
func TestAMF0DecoderBounds(t *testing.T) {
	t.Run("strict array length is not trusted", func(t *testing.T) {
		// 1<<26 elements declared, none present: the unpatched decoder made a
		// 1 GiB []interface{} before reading the first element.
		var b bytes.Buffer
		b.WriteByte(0x0a)
		_ = binary.Write(&b, binary.BigEndian, uint32(1<<26))
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		var v interface{}
		err := amf0.NewDecoder(&b).Decode(&v)
		runtime.ReadMemStats(&after)
		if err == nil {
			t.Fatal("truncated strict array decoded without error")
		}
		if grew := after.TotalAlloc - before.TotalAlloc; grew > 16<<20 {
			t.Fatalf("decoding a 5-byte strict array header allocated %d MiB", grew>>20)
		}
	})

	t.Run("legit strict array still decodes", func(t *testing.T) {
		var b bytes.Buffer
		b.WriteByte(0x0a)
		_ = binary.Write(&b, binary.BigEndian, uint32(3))
		for _, s := range []string{"avc1", "hvc1", "av01"} {
			b.WriteByte(0x02)
			_ = binary.Write(&b, binary.BigEndian, uint16(len(s)))
			b.WriteString(s)
		}
		var v interface{}
		if err := amf0.NewDecoder(&b).Decode(&v); err != nil {
			t.Fatalf("decode: %v", err)
		}
		got, ok := v.([]interface{})
		if !ok || len(got) != 3 || got[0] != "avc1" || got[2] != "av01" {
			t.Fatalf("decoded %#v", v)
		}
		// A typed destination works the same way.
		b.Reset()
		b.WriteByte(0x0a)
		_ = binary.Write(&b, binary.BigEndian, uint32(2))
		for _, s := range []string{"x", "y"} {
			b.WriteByte(0x02)
			_ = binary.Write(&b, binary.BigEndian, uint16(len(s)))
			b.WriteString(s)
		}
		var typed []string
		if err := amf0.NewDecoder(&b).Decode(&typed); err != nil {
			t.Fatalf("decode typed: %v", err)
		}
		if len(typed) != 2 || typed[1] != "y" {
			t.Fatalf("decoded %#v", typed)
		}
	})

	t.Run("deep nesting is refused", func(t *testing.T) {
		var b bytes.Buffer
		b.WriteByte(0x03)
		for i := 0; i < 10_000; i++ {
			b.Write([]byte{0x00, 0x01, 'a', 0x03})
		}
		for i := 0; i <= 10_000; i++ {
			b.Write([]byte{0x00, 0x00, 0x09})
		}
		var v interface{}
		if err := amf0.NewDecoder(&b).Decode(&v); err == nil {
			t.Fatal("10,000-deep object decoded; nesting must be capped")
		}
	})

	// Element counts: a strict array of nulls costs 16 bytes of slice per
	// wire byte, so one container is capped at 4096 entries; objects and
	// ECMA arrays (one map entry per property) likewise.
	strictArray := func(n int) *bytes.Buffer {
		var b bytes.Buffer
		b.WriteByte(0x0a)
		_ = binary.Write(&b, binary.BigEndian, uint32(n))
		for range n {
			b.WriteByte(0x05) // null
		}
		return &b
	}
	properties := func(b *bytes.Buffer, n int) *bytes.Buffer {
		for i := range n {
			key := fmt.Sprintf("k%d", i)
			_ = binary.Write(b, binary.BigEndian, uint16(len(key)))
			b.WriteString(key)
			b.WriteByte(0x05) // null
		}
		b.Write([]byte{0x00, 0x00, 0x09})
		return b
	}
	object := func(n int) *bytes.Buffer {
		var b bytes.Buffer
		b.WriteByte(0x03)
		return properties(&b, n)
	}
	ecmaArray := func(n int) *bytes.Buffer {
		var b bytes.Buffer
		b.WriteByte(0x08)
		_ = binary.Write(&b, binary.BigEndian, uint32(n))
		return properties(&b, n)
	}
	for _, tc := range []struct {
		name  string
		build func(int) *bytes.Buffer
	}{{"strict array", strictArray}, {"object", object}, {"ECMA array", ecmaArray}} {
		t.Run(tc.name+" element count is capped", func(t *testing.T) {
			var v interface{}
			if err := amf0.NewDecoder(tc.build(4096)).Decode(&v); err != nil {
				t.Fatalf("4096 entries: %v", err)
			}
			v = nil
			if err := amf0.NewDecoder(tc.build(4097)).Decode(&v); err == nil {
				t.Fatal("4097 entries decoded; the count must be capped at 4096")
			}
		})
	}

	t.Run("shallow nesting still decodes", func(t *testing.T) {
		var b bytes.Buffer
		b.WriteByte(0x03)
		for i := 0; i < 8; i++ {
			b.Write([]byte{0x00, 0x01, 'a', 0x03})
		}
		for i := 0; i <= 8; i++ {
			b.Write([]byte{0x00, 0x00, 0x09})
		}
		dec := amf0.NewDecoder(&b)
		var v interface{}
		if err := dec.Decode(&v); err != nil {
			t.Fatalf("8-deep object: %v", err)
		}
		// The depth counter unwinds: the same decoder keeps working.
		b.Reset()
		b.Write([]byte{0x00, 0x3f, 0xf0, 0, 0, 0, 0, 0, 0})
		if err := dec.Decode(&v); err != nil || v != 1.0 {
			t.Fatalf("second decode: %v %v", v, err)
		}
	})
}

// TestRTMPPreAuthReadCap pins the byte budget an unauthenticated peer gets.
func TestRTMPPreAuthReadCap(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	c := newRTMPConn(server, nil)
	defer c.Close()

	go func() {
		chunk := make([]byte, 4096)
		for {
			if _, err := client.Write(chunk); err != nil {
				return
			}
		}
	}()

	n, err := io.Copy(io.Discard, io.LimitReader(c, rtmpPreAuthMaxBytes+1<<20))
	if !errors.Is(err, errRTMPPreAuthLimit) {
		t.Fatalf("read %d bytes, err %v; want errRTMPPreAuthLimit", n, err)
	}
	if n != rtmpPreAuthMaxBytes {
		t.Fatalf("read %d bytes before the cap, want %d", n, rtmpPreAuthMaxBytes)
	}

	// Once the publish is authorized the cap is gone.
	c.authenticated()
	n, err = io.Copy(io.Discard, io.LimitReader(c, 4<<20))
	if err != nil || n != 4<<20 {
		t.Fatalf("after auth: read %d, err %v", n, err)
	}
}

// ── how many unauthenticated connections ─────────────────────────────────────
//
// rtmpPreAuthMaxBytes bounds one unauthenticated connection; the pre-auth
// gate bounds how many there are, in total and per source address.

func TestRTMPPreAuthGate(t *testing.T) {
	tcp := func(s string) net.Addr {
		return net.TCPAddrFromAddrPort(netip.MustParseAddrPort(s))
	}

	t.Run("per address", func(t *testing.T) {
		g := newRTMPPreAuthGate(10, 2)
		r1, ok1 := g.acquire(tcp("203.0.113.7:1000"))
		_, ok2 := g.acquire(tcp("203.0.113.7:1001"))
		if !ok1 || !ok2 {
			t.Fatal("first two connections from one address refused")
		}
		if _, ok := g.acquire(tcp("203.0.113.7:1002")); ok {
			t.Fatal("third connection from one address admitted past a per-address cap of 2")
		}
		// An IPv4-mapped IPv6 peer is the same address.
		if _, ok := g.acquire(tcp("[::ffff:203.0.113.7]:1003")); ok {
			t.Fatal("IPv4-mapped form of a capped address admitted")
		}
		if _, ok := g.acquire(tcp("203.0.113.8:1000")); !ok {
			t.Fatal("another address refused")
		}
		r1()
		r1() // idempotent: must not free a second slot
		if _, ok := g.acquire(tcp("203.0.113.7:1004")); !ok {
			t.Fatal("released slot not reusable")
		}
		if _, ok := g.acquire(tcp("203.0.113.7:1005")); ok {
			t.Fatal("double release freed two slots")
		}
	})

	t.Run("IPv6 counts by /64", func(t *testing.T) {
		g := newRTMPPreAuthGate(10, 2)
		_, ok1 := g.acquire(tcp("[2001:db8:1:2::1]:1000"))
		_, ok2 := g.acquire(tcp("[2001:db8:1:2:ffff::9]:1000"))
		if !ok1 || !ok2 {
			t.Fatal("first two connections from one /64 refused")
		}
		if _, ok := g.acquire(tcp("[2001:db8:1:2:abcd::1]:1000")); ok {
			t.Fatal("third address in the same /64 admitted")
		}
		if _, ok := g.acquire(tcp("[2001:db8:1:3::1]:1000")); !ok {
			t.Fatal("a different /64 refused")
		}
	})

	t.Run("total", func(t *testing.T) {
		g := newRTMPPreAuthGate(3, 2)
		var releases []func()
		for _, a := range []string{"192.0.2.1:1", "192.0.2.2:1", "192.0.2.3:1"} {
			r, ok := g.acquire(tcp(a))
			if !ok {
				t.Fatalf("%s refused under the total cap", a)
			}
			releases = append(releases, r)
		}
		if _, ok := g.acquire(tcp("192.0.2.4:1")); ok {
			t.Fatal("fourth connection admitted past a total cap of 3")
		}
		releases[0]()
		if _, ok := g.acquire(tcp("192.0.2.4:1")); !ok {
			t.Fatal("released slot not reusable")
		}
	})
}

// TestRTMPServerPreAuthConnCap drives a real server: one address may hold
// rtmpMaxPreAuthConnsPerIP unauthenticated connections, the next is hung up
// on, and a connection gives its slot back when it closes or once its
// publish is authorized.
func TestRTMPServerPreAuthConnCap(t *testing.T) {
	s := NewRTMPServer("127.0.0.1:0", testLogger())
	s.SetAuthorizer(func(k string) bool { return k == "good" })
	if err := s.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer s.Close()

	// An authorized publisher holds a slot only until OnPublish accepts it.
	pub, err := rtmp.Dial("rtmp", s.Addr(), &rtmp.ConnConfig{})
	if err != nil {
		t.Fatalf("publisher dial: %v", err)
	}
	defer pub.Close()
	if err := pub.Connect(nil); err != nil {
		t.Fatalf("publisher connect: %v", err)
	}
	stream, err := pub.CreateStream(nil, 128)
	if err != nil {
		t.Fatalf("publisher createStream: %v", err)
	}
	if err := stream.Publish(&rtmpmsg.NetStreamPublish{PublishingName: "good", PublishingType: "live"}); err != nil {
		t.Fatalf("publish: %v", err)
	}
	waitFor(t, "publisher's pre-auth slot to be given back", func() bool {
		return s.IsLive("good") && s.preAuth.inUse() == 0
	})

	var idle []net.Conn
	defer func() {
		for _, c := range idle {
			_ = c.Close()
		}
	}()
	for i := range rtmpMaxPreAuthConnsPerIP {
		c, err := rtmpTryDial(s.Addr())
		if err != nil {
			t.Fatalf("unauthenticated connection %d of %d refused: %v", i+1, rtmpMaxPreAuthConnsPerIP, err)
		}
		idle = append(idle, c)
	}
	if c, err := rtmpTryDial(s.Addr()); err == nil {
		_ = c.Close()
		t.Fatalf("connection %d from one address completed the handshake; the per-address cap is %d",
			rtmpMaxPreAuthConnsPerIP+1, rtmpMaxPreAuthConnsPerIP)
	}

	// Closing one gives its slot back.
	_ = idle[0].Close()
	idle = idle[1:]
	waitFor(t, "a closed connection's slot to be given back", func() bool {
		c, err := rtmpTryDial(s.Addr())
		if err != nil {
			return false
		}
		idle = append(idle, c)
		return true
	})

	// The live publish is untouched by all of this, and every slot comes
	// back once the connections are gone.
	if !s.IsLive("good") {
		t.Fatal("the authorized broadcast ended")
	}
	for _, c := range idle {
		_ = c.Close()
	}
	idle = nil
	waitFor(t, "every pre-auth slot to be given back", func() bool { return s.preAuth.inUse() == 0 })
}

// inUse is how many pre-auth slots are taken.
func (g *rtmpPreAuthGate) inUse() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.total
}

// ── helpers ──────────────────────────────────────────────────────────────────

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// rtmpTryDial connects and completes the RTMP handshake, or reports why it
// couldn't (the server hung up on a refused connection).
func rtmpTryDial(addr string) (net.Conn, error) {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if err := handshake.HandshakeWithServer(conn, conn, &handshake.Config{}); err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return conn, nil
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

func rtmpTestDial(t *testing.T, addr string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := handshake.HandshakeWithServer(conn, conn, &handshake.Config{}); err != nil {
		t.Fatalf("handshake: %v", err)
	}
	_ = conn.SetDeadline(time.Time{})
	return conn
}

// amf0Connect writes the command name and transaction id every connect body
// starts with.
func amf0Connect(b *bytes.Buffer) {
	b.WriteByte(0x02)
	_ = binary.Write(b, binary.BigEndian, uint16(len("connect")))
	b.WriteString("connect")
	b.WriteByte(0x00)
	_ = binary.Write(b, binary.BigEndian, math.Float64bits(1))
}

// nestedConnectBody is a connect whose command object nests objects until
// the body is size bytes ({"a":{"a":{…}}}, 4 bytes a level).
func nestedConnectBody(size int) []byte {
	var b bytes.Buffer
	amf0Connect(&b)
	b.WriteByte(0x03)
	level := []byte{0x00, 0x01, 'a', 0x03}
	for b.Len()+len(level) <= size {
		b.Write(level)
	}
	return b.Bytes()
}

// strictArrayConnectBody is a connect whose command object holds one strict
// array declaring n elements and carrying none.
func strictArrayConnectBody(n uint32) []byte {
	var b bytes.Buffer
	amf0Connect(&b)
	b.Write([]byte{0x03, 0x00, 0x01, 'a', 0x0a})
	_ = binary.Write(&b, binary.BigEndian, n)
	return b.Bytes()
}

// writeRTMPMessage sends one message on chunk stream csid (message stream 0)
// in default 128-byte chunks: a type-0 header, then type-3 continuations.
func writeRTMPMessage(w io.Writer, csid byte, typeID byte, body []byte) error {
	const chunk = 128
	hdr := []byte{
		csid & 0x3f,
		0, 0, 0, // timestamp
		byte(len(body) >> 16), byte(len(body) >> 8), byte(len(body)),
		typeID,
		0, 0, 0, 0, // message stream id (little-endian)
	}
	var out bytes.Buffer
	out.Grow(len(body) + len(body)/chunk + len(hdr))
	out.Write(hdr)
	for off := 0; off < len(body); off += chunk {
		if off > 0 {
			out.WriteByte(0xc0 | csid&0x3f)
		}
		end := min(off+chunk, len(body))
		out.Write(body[off:end])
	}
	_, err := w.Write(out.Bytes())
	return err
}
