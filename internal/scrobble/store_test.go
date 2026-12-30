package scrobble

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/secretseal"
)

// A credential that was stored under another SECRET_KEY counts as not linked and
// leaves the other services alone. The log says so once: every play reads them.
func TestStoreSettings_CredentialThatDoesntOpen(t *testing.T) {
	ctx, user := context.Background(), uuid.New()
	key := func(s string) *auth.Encryptor {
		enc, err := auth.NewEncryptor(auth.DeriveKey32(strings.Repeat(s, 32)))
		if err != nil {
			t.Fatal(err)
		}
		return enc
	}
	mine, other := key("m"), key("o")
	sealed := func(enc *auth.Encryptor, column string) *string {
		ct, err := enc.EncryptContext("secret-"+column, CredentialContext(column, user))
		if column == columnListenBrainzToken {
			ct, err = secretseal.Seal(enc, "secret-"+column, secretseal.ListenBrainzContext(user))
		}
		if err != nil {
			t.Fatal(err)
		}
		return &ct
	}
	str := func(s string) *string { return &s }
	all := Settings{
		ListenBrainzToken: "secret-listenbrainz_token", ListenBrainzEnabled: true,
		LastFMSessionKey: "secret-lastfm_session_key", LastFMUsername: "rj",
		Trakt: TraktLink{AccessToken: "secret-trakt_access_token", RefreshToken: "secret-trakt_refresh_token", Username: "tr"},
	}

	for _, c := range []struct {
		foreign string // the columns stored under the other key
		without func(*Settings)
	}{
		{"", func(*Settings) {}},
		{columnListenBrainzToken, func(s *Settings) { s.ListenBrainzToken, s.ListenBrainzEnabled = "", false }},
		{ColumnLastFMSessionKey, func(s *Settings) { s.LastFMSessionKey, s.LastFMUsername = "", "" }},
		{ColumnTraktAccessToken, func(s *Settings) { s.Trakt = TraktLink{} }},
		{ColumnTraktRefreshToken, func(s *Settings) { s.Trakt = TraktLink{} }},
		{"listenbrainz_token lastfm_session_key trakt_access_token trakt_refresh_token", func(s *Settings) { *s = Settings{} }},
	} {
		column := func(name string) *string {
			if strings.Contains(c.foreign, name) {
				return sealed(other, name)
			}
			return sealed(mine, name)
		}
		stored := row{
			lbToken: column(columnListenBrainzToken), lbEnabled: true,
			lfmKey: column(ColumnLastFMSessionKey), lfmUser: str("rj"),
			traktAccess: column(ColumnTraktAccessToken), traktRefresh: column(ColumnTraktRefreshToken), traktUser: str("tr"),
		}
		want := all
		c.without(&want)
		var log bytes.Buffer
		s := NewStore(nil, mine, slog.New(slog.NewTextHandler(&log, nil)))
		for range 3 {
			if got := s.settings(ctx, user, stored); got != want {
				t.Errorf("%q under the other key:\n got  %+v\n want %+v", c.foreign, got, want)
			}
		}
		for _, name := range strings.Fields(c.foreign) {
			if n := strings.Count(log.String(), "column="+name+" user_id="+user.String()); n != 1 {
				t.Errorf("%s: named %d times in the log, want once:\n%s", name, n, log.String())
			}
		}
		if n := strings.Count(log.String(), "\n"); n != len(strings.Fields(c.foreign)) || strings.Contains(log.String(), "secret-") {
			t.Errorf("log:\n%s", log.String())
		}
	}

	// Nothing linked is nothing to report.
	var log bytes.Buffer
	s := NewStore(nil, mine, slog.New(slog.NewTextHandler(&log, nil)))
	if got := s.settings(ctx, user, row{lbToken: str("")}); got != (Settings{}) || log.Len() > 0 {
		t.Errorf("empty row: %+v, log %q", got, log.String())
	}
}
