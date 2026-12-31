package linkshare

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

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

// What the apps work out as well: the text is part of what they rely on, and can't change.
func TestProve(t *testing.T) {
	key, nonce := strings.Repeat("0f", 32), strings.Repeat("a1", 16)
	k := &Keeper{box: gen.OutpostBox{HomeKey: key}}
	raw, _ := hex.DecodeString(key)
	h := hmac.New(sha256.New, raw)
	h.Write([]byte("onscreen outpost at home\n" + nonce))
	got, ok := k.Prove(nonce)
	if !ok || got != hex.EncodeToString(h.Sum(nil)) || got != "a9903b9dc88934ce622fbe376fd8eab0d68d30eac4fbbe09b7daea4149ed1a2e" {
		t.Errorf("%s %v", got, ok)
	}
	for _, bad := range []string{"", "a1", strings.ToUpper(nonce), nonce + "g", strings.Repeat("a", 129)} {
		if _, ok := k.Prove(bad); ok {
			t.Errorf("it proves something for %q", bad)
		}
	}
	if _, ok := (&Keeper{}).Prove(nonce); ok {
		t.Error("it proves something without a key")
	}
}
