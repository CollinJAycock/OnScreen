//go:build integration

package linkshare

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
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
	b.k.SawAt(ctx, "http://203.0.113.7:7070") // not in a home
	b.k.SawAt(ctx, "http://192.168.1.20:7070")
	b.k.tick(ctx)
	h := homes("anna")
	if len(h) != 1 || h[0].ID != b.linkB || h[0].Name != "Sam's server" || strings.Join(h[0].Addresses, " ") != "http://192.168.1.20:7070" {
		t.Fatalf("anna's app hears of %+v", h)
	}
	// It is the one that the box proves itself with.
	other := *b.k
	other.box.HomeKey = h[0].Key //nolint:govet // a copy to compare with
	nonce := strings.Repeat("7", 32)
	if got, ok := b.k.Prove(nonce); !ok {
		t.Error("it proves nothing")
	} else if want, _ := other.Prove(nonce); got != want {
		t.Error("the apps have another key")
	}
	for who, n := range map[string]int{"ben": 1, "kid": 1, "stranger": 0} {
		if got := homes(who); len(got) != n {
			t.Errorf("%s's app hears of %d outposts, want %d", who, len(got), n)
		}
	}

	// Another address: the main server knows at once, and after a restart too.
	b.k.SawAt(ctx, "http://192.168.1.30:7070")
	b.k.tick(ctx)
	if h := homes("ben"); strings.Join(h[0].Addresses, " ") != "http://192.168.1.30:7070 http://192.168.1.20:7070" {
		t.Errorf("after it has moved: %v", h[0].Addresses)
	}
	key := h[0].Key
	b.start()
	if h := homes("ben"); h[0].Key != key || len(h[0].Addresses) != 2 {
		t.Errorf("after a restart: %+v", h)
	}

	// Who couldn't reach it.
	miss := func(who string, id uuid.UUID, address string) bool {
		t.Helper()
		ok, err := share.Missed(ctx, b.people[who], id, " Living\nroom TV ", address)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if miss("stranger", b.linkB, "http://192.168.1.20:7070") || miss("anna", uuid.New(), "http://192.168.1.20:7070") || miss("anna", b.linkB, "http://192.168.1.99:7070") {
		t.Error("something was noted that can't be")
	}
	if !miss("kid", b.linkB, "http://192.168.1.20:7070") {
		t.Error("a miss wasn't noted")
	}
	b.k.homeTold = time.Now().Add(-2 * pinsFor)
	at, err := b.k.AtHome(ctx)
	if err != nil || len(at.Misses) != 1 || at.Misses[0].Device != "Living room TV" || len(at.Addresses) != 2 {
		t.Errorf("the page says %+v, %v", at, err)
	}
	b.k.Saw(ctx, "webos", "Living room TV", "192.168.1.7", "videoDecoder=h264")
	if at, _ = b.k.AtHome(ctx); len(at.Misses) != 0 {
		t.Errorf("it has been here since, and the page says %+v", at.Misses)
	}
	for i := range 60 {
		_, _ = share.Missed(ctx, b.people["anna"], b.linkB, strings.Repeat("x", i+1), "http://192.168.1.20:7070")
	}
	if n := query[int](t, b.b, `SELECT count(*) FROM outpost_misses`); n > 50 {
		t.Errorf("%d are noted", n)
	}

	// Disconnected, it is nobody's, and proves nothing of before.
	b.exec(b.b, `UPDATE links SET status = 'ended'`)
	if h := homes("anna"); len(h) != 0 {
		t.Errorf("after the end: %+v", h)
	}
}
