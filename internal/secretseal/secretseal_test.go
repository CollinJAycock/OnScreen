package secretseal

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/auth"
)

func testEnc(t *testing.T, key string) *auth.Encryptor {
	t.Helper()
	enc, err := auth.NewEncryptor(auth.DeriveKey32(key))
	if err != nil {
		t.Fatalf("encryptor: %v", err)
	}
	return enc
}

func TestSealOpen_RoundTrips(t *testing.T) {
	enc := testEnc(t, strings.Repeat("k", 32))
	ctx := TOTPContext(uuid.New())
	stored, err := Seal(enc, "JBSWY3DPEHPK3PXP", ctx)
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if !IsSealed(stored) {
		t.Fatalf("sealed value lacks %q: %q", Prefix, stored)
	}
	got, err := Open(enc, stored, ctx)
	if err != nil || got != "JBSWY3DPEHPK3PXP" {
		t.Fatalf("Open: got %q err %v", got, err)
	}
}

// The point of the package: a value moved to another row, another user or
// another column no longer opens.
func TestOpen_RefusesRelocatedValue(t *testing.T) {
	enc := testEnc(t, strings.Repeat("k", 32))
	user := uuid.New()
	stored, err := Seal(enc, "secret", TOTPContext(user))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	for name, ctx := range map[string]string{
		"other user":           TOTPContext(uuid.New()),
		"same id, webhook col": WebhookContext(user),
		"same id, LB col":      ListenBrainzContext(user),
	} {
		if _, err := Open(enc, stored, ctx); err == nil {
			t.Errorf("%s: relocated value opened", name)
		}
	}
	// Nor does the legacy no-AAD path open the inner ciphertext.
	if _, err := enc.Decrypt(strings.TrimPrefix(stored, Prefix)); err == nil {
		t.Error("bound ciphertext opened without associated data")
	}
}

// Rows written before the change (bare no-AAD ciphertext) keep working.
func TestOpen_AcceptsLegacy(t *testing.T) {
	enc := testEnc(t, strings.Repeat("k", 32))
	legacy, err := enc.Encrypt("old-token")
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if IsSealed(legacy) {
		t.Fatal("legacy ciphertext looks sealed")
	}
	got, err := Open(enc, legacy, ListenBrainzContext(uuid.New()))
	if err != nil || got != "old-token" {
		t.Fatalf("Open legacy: got %q err %v", got, err)
	}
}

func TestOpen_WrongKeyFails(t *testing.T) {
	a := testEnc(t, strings.Repeat("a", 32))
	b := testEnc(t, strings.Repeat("b", 32))
	ctx := WebhookContext(uuid.New())
	stored, _ := Seal(a, "s", ctx)
	if _, err := Open(b, stored, ctx); err == nil {
		t.Error("sealed value opened with the wrong key")
	}
	legacy, _ := a.Encrypt("s")
	if _, err := Open(b, legacy, ctx); err == nil {
		t.Error("legacy value opened with the wrong key")
	}
}

func TestNilEncryptor(t *testing.T) {
	if _, err := Seal(nil, "s", "c"); err == nil {
		t.Error("Seal with nil encryptor succeeded")
	}
	if _, err := Open(nil, Prefix+"x", "c"); err == nil {
		t.Error("Open with nil encryptor succeeded")
	}
}

// The ListenBrainz context keeps the shape of scrobble.CredentialContext
// ("user_scrobble.<column>:<user id>"), so every scrobble credential is
// bound the same way.
func TestListenBrainzContextShape(t *testing.T) {
	id := uuid.MustParse("00000000-0000-0000-0000-000000000001")
	if got, want := ListenBrainzContext(id), "user_scrobble.listenbrainz_token:"+id.String(); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestColumnSQL(t *testing.T) {
	c := Columns[0]
	if got := c.legacySelectSQL(); !strings.Contains(got, "NOT LIKE 'aad1:%'") {
		t.Errorf("legacy select does not skip sealed rows: %s", got)
	}
	if got := c.SwapSQL(); !strings.Contains(got, "WHERE id = $2 AND totp_secret = $3") {
		t.Errorf("swap is not a compare-and-swap: %s", got)
	}
	seen := map[string]bool{}
	for _, c := range Columns {
		if seen[c.Name()] {
			t.Errorf("duplicate column %s", c.Name())
		}
		seen[c.Name()] = true
	}
}
