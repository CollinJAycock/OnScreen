//go:build integration

package linkshare

import (
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/link"
)

// An outpost says where it is in the home, and the apps of its household hear of it from the
// main server. Who can't reach it there is named on its page.
func TestHome(t *testing.T) {
	b := newBox(t, "movie", mb)
	ctx := t.Context()
	share := b.wire.share
	b.follow()
	homes := func(who string) []Home {
		t.Helper()
		h, err := share.Homes(ctx, b.people[who])
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	if h := homes("anna"); len(h) != 0 {
		t.Errorf("before anybody has reached it: %+v", h)
	}
	b.k.SawAt(ctx, b.people["anna"], "http://203.0.113.7:7070") // not in a home
	b.k.SawAt(ctx, b.people["kid"], "http://192.168.1.66:8080") // says somebody who doesn't look after it
	b.k.SawAt(ctx, b.people["anna"], "http://192.168.1.20:7070")
	b.k.tick(ctx)
	h := homes("anna")
	if len(h) != 1 || h[0].ID != b.linkB || h[0].Name != "Sam's server" || strings.Join(h[0].Addresses, " ") != "http://192.168.1.20:7070" {
		t.Fatalf("anna's app hears of %+v", h)
	}
	// What the box proves is what anna's app expects, and not what ben's does.
	nonce := strings.Repeat("7", 32)
	proof, ok := b.k.Prove(ctx, b.people["anna"], h[0].Addresses[0], nonce)
	expect := func(who string) string {
		key, _ := hex.DecodeString(homes(who)[0].Key)
		return hex.EncodeToString(homeMAC(key, homeProof+b.people["anna"].String()+"\n"+h[0].Addresses[0]+"\n"+nonce))
	}
	if !ok || proof != expect("anna") || proof == expect("ben") || proof == expect("kid") {
		t.Error("the proof isn't anna's alone")
	}
	if len(homes("stranger")) != 0 {
		t.Error("a stranger's app hears of it")
	}

	// Another address: the main server knows at once, and after a restart too.
	b.k.SawAt(ctx, b.people["anna"], "http://192.168.1.30:7070")
	b.k.tick(ctx)
	if h := homes("ben"); strings.Join(h[0].Addresses, " ") != "http://192.168.1.30:7070 http://192.168.1.20:7070" {
		t.Errorf("after it has moved: %v", h[0].Addresses)
	}
	key := h[0].Key
	b.start()
	if h := homes("anna"); h[0].Key != key || len(h[0].Addresses) != 2 {
		t.Errorf("after a restart: %+v", h)
	}
	// One that knows its own address goes by that alone.
	b.k.cfg.Addresses = func() []string { return []string{"http://192.168.1.40:7070"} }
	b.k.mine, b.k.homeTold = nil, time.Time{}
	b.k.tick(ctx)
	if h := homes("anna"); strings.Join(h[0].Addresses, " ") != "http://192.168.1.40:7070" {
		t.Errorf("its own: %v", h[0].Addresses)
	}

	// The main server doesn't take it: again in a minute, not in an hour.
	b.wire.down, b.k.homeTold = true, time.Time{}
	b.k.tick(ctx)
	if d := time.Until(b.k.homeTold.Add(homeEvery)); d > pinsFor+time.Second {
		t.Errorf("the next try is in %s", d)
	}
	b.wire.down = false

	// Who couldn't reach it. Two of the same name are two.
	const at = "http://192.168.1.40:7070"
	try := func(who, id, address string, reached bool, outpost uuid.UUID) bool {
		t.Helper()
		ok, err := share.Tried(ctx, b.people[who], outpost, HomeDevice{id, " Android\nTV ", reached}, address)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if try("stranger", "device-1", at, false, b.linkB) || try("anna", "device-1", at, false, uuid.New()) || try("anna", "device-1", "http://192.168.1.99:7070", false, b.linkB) || try("anna", "x", at, false, b.linkB) {
		t.Error("something was noted that can't be")
	}
	if !try("kid", "device-1", at, false, b.linkB) || !try("anna", "device-2", at, false, b.linkB) || !try("anna", "device-2", at, false, b.linkB) {
		t.Error("it wasn't noted")
	}
	page := func() []Miss {
		t.Helper()
		b.k.homeTold = time.Now().Add(-2 * pinsFor)
		home, err := b.k.AtHome(ctx)
		if err != nil || strings.Join(home.Addresses, " ") != at {
			t.Fatalf("%+v, %v", home, err)
		}
		return home.Misses
	}
	if m := page(); len(m) != 2 || m[0].Device != "Android TV" {
		t.Errorf("the page says %+v", m)
	}
	if !try("anna", "device-1", "", true, b.linkB) || len(page()) != 1 {
		t.Error("one has reached it since, and is still there")
	}
	for i := range 60 {
		try("anna", fmt.Sprintf("device-%03d", i), at, false, b.linkB)
	}
	if n := query[int](t, b.b, `SELECT count(*) FROM outpost_misses`); n > 50 {
		t.Errorf("%d are noted", n)
	}

	// The box goes to another household: nothing of this one is left on it.
	page()
	if _, err := link.NewPGStore(b.a).Remove(ctx, b.linkA); err != nil {
		t.Fatal(err)
	}
	b.follow()
	if n := query[int](t, b.a, `SELECT count(*) FROM outpost_addresses`); n != 0 || len(b.k.misses) != 0 || b.k.box.HomeKey == "" {
		t.Errorf("%d addresses, %d devices, key %q", n, len(b.k.misses), b.k.box.HomeKey)
	}
	if again := hex.EncodeToString(personKey(b.k.box.HomeKey, b.people["anna"])); again == key {
		t.Error("it has the same key as before")
	}

	// Disconnected, it is nobody's, and proves nothing of before.
	b.exec(b.b, `UPDATE links SET status = 'ended'`)
	if h := homes("anna"); len(h) != 0 {
		t.Errorf("after the end: %+v", h)
	}
}
