package linkshare

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/db/gen"
)

// The apps go to such an address without asking anybody, so it has to be one in a home.
func TestHomeAddress(t *testing.T) {
	for in, want := range map[string]string{
		"http://10.0.0.122:7170": "http://10.0.0.122:7170", "http://192.168.1.20/": "http://192.168.1.20:80", "http://[FD00::7]:7070": "http://[fd00::7]:7070",
		"http://[::ffff:10.0.0.1]:7070": "http://10.0.0.1:7070",
	} {
		if got, ok := HomeAddress(in); !ok || got != want {
			t.Errorf("%q: %q %v", in, got, ok)
		}
	}
	for _, bad := range []string{"", "10.0.0.1:7070", "https://10.0.0.1:7070", "http://203.0.113.7:7070", "http://100.100.1.1:7070", "http://127.0.0.1:7070", "http://169.254.169.254", "http://[fe80::1%25eth0]:7070",
		"http://nas:7070", "http://films.example.net", "http://10.0.0.1:7070/x", "http://10.0.0.1:7070?x", "http://a:b@10.0.0.1:7070", "http://10.0.0.1:0", "http://10.0.0.1:99999", "javascript:alert(1)"} {
		if got, ok := HomeAddress(bad); ok {
			t.Errorf("%q is accepted as %q", bad, got)
		}
	}
	if got := cleanHomes([]string{"http://10.0.0.1", "http://10.0.0.1:80", "http://evil.example", "http://10.0.0.2", "http://10.0.0.3", "http://10.0.0.4", "http://10.0.0.5"}); len(got) != homeAddresses {
		t.Errorf("%v", got)
	}
}

// What the apps work out as well: this is part of what they rely on, and can't change.
func TestProve(t *testing.T) {
	ctx := t.Context()
	box, nonce := strings.Repeat("0f", 32), strings.Repeat("a1", 16)
	anna, ben := uuid.MustParse("11111111-2222-4333-8444-555555555555"), uuid.New()
	const at = "http://192.168.1.20:7070"
	k := &Keeper{box: gen.OutpostBox{HomeKey: box}, cfg: KeeperConfig{Addresses: func() []string { return []string{at} }}}
	if got := hex.EncodeToString(personKey(box, anna)); got != "481e4d02c933a41dd29ee51089dd6ea94ec5fba514b1d25687578cf74a4411e0" {
		t.Errorf("anna's key: %s", got)
	}
	got, ok := k.Prove(ctx, anna, at, nonce)
	if !ok || got != "e715a981f9acfbe238a8b5f30d237958b6b5e82be5ad38ee6385743018ca44f9" {
		t.Errorf("%s %v", got, ok)
	}
	if other, _ := k.Prove(ctx, ben, at, nonce); other == got || other == "" {
		t.Error("ben's apps get the same answer as anna's")
	}
	if _, ok := k.Prove(ctx, anna, "http://192.168.1.66:7070", nonce); ok {
		t.Error("it proves that it is somewhere else")
	}
	for _, bad := range []string{"", "a1", strings.ToUpper(nonce), nonce + "g", strings.Repeat("a", 129)} {
		if _, ok := k.Prove(ctx, anna, at, bad); ok {
			t.Errorf("it proves something for %q", bad)
		}
	}
	if _, ok := (&Keeper{cfg: k.cfg}).Prove(ctx, anna, at, nonce); ok {
		t.Error("it proves something without a key")
	}
}

func TestLocalAddress(t *testing.T) {
	for in, want := range map[string]string{"192.168.1.20:7070": "http://192.168.1.20:7070", "127.0.0.1:7070": "", "[::1]:7070": "", "203.0.113.7:7070": "", "films.example.net:7070": "", "7070": ""} {
		if got := strings.Join(LocalAddress(in), " "); got != want {
			t.Errorf("%s: %q, want %q", in, got, want)
		}
	}
	for _, a := range LocalAddress(":7070") {
		if _, ok := HomeAddress(a); !ok {
			t.Errorf("this computer: %s", a)
		}
	}
}
