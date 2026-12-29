package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/onscreen/onscreen/internal/config"
	"github.com/onscreen/onscreen/internal/domain/settings"
)

// Encoder tuning saved in Settings ▸ Transcode used to be stored and never
// read: the embedded worker and download runner kept the env values. It is
// merged at startup like the output ceilings.
func TestApplyTranscodeConfig_EncoderTuning(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.Config{
		TranscodeNVENCPreset:  "p4",
		TranscodeNVENCTune:    "hq",
		TranscodeNVENCRC:      "vbr",
		TranscodeMaxrateRatio: 1.5,
	}

	// Nothing stored: the env values stand.
	applyTranscodeConfig(cfg, settings.TranscodeConfig{}, logger)
	if cfg.TranscodeNVENCPreset != "p4" || cfg.TranscodeNVENCTune != "hq" ||
		cfg.TranscodeNVENCRC != "vbr" || cfg.TranscodeMaxrateRatio != 1.5 {
		t.Fatalf("empty TranscodeConfig changed the env values: %+v", cfg)
	}

	applyTranscodeConfig(cfg, settings.TranscodeConfig{
		NVENCPreset: "p7", NVENCTune: "ll", NVENCRC: "cbr", MaxrateRatio: 2,
	}, logger)
	if cfg.TranscodeNVENCPreset != "p7" || cfg.TranscodeNVENCTune != "ll" ||
		cfg.TranscodeNVENCRC != "cbr" || cfg.TranscodeMaxrateRatio != 2 {
		t.Errorf("stored encoder tuning not applied: %+v", cfg)
	}

	eff := transcodeEffective(cfg)
	if eff.NVENCPreset != "p7" || eff.NVENCTune != "ll" || eff.NVENCRC != "cbr" || eff.MaxrateRatio != 2 {
		t.Errorf("transcodeEffective doesn't report the running tuning: %+v", eff)
	}
}

type fakeTMDBKeyStore struct {
	key        string
	unreadable []string
	err        error
}

func (f *fakeTMDBKeyStore) TMDBAPIKey(context.Context) string { return f.key }
func (f *fakeTMDBKeyStore) SetTMDBAPIKey(_ context.Context, key string) error {
	f.key = key
	return nil
}
func (f *fakeTMDBKeyStore) Unreadable(context.Context) ([]string, error) { return f.unreadable, f.err }

// The log names what can't be read, once and at the start. An uploaded certificate
// doesn't count while certificate files are in use: Settings has no form for it then,
// so the line would come back with every start.
func TestLogUnreadableSettings(t *testing.T) {
	for _, c := range []struct {
		name  string
		store fakeTMDBKeyStore
		files bool
		want  string
	}{
		{"everything can be read", fakeTMDBKeyStore{}, false, ""},
		{"two can't", fakeTMDBKeyStore{unreadable: []string{"oidc", "tls"}}, false, `level=ERROR msg="settings are stored that can't be read with this SECRET_KEY; they are kept, see docs/key-rotation.md" settings="[oidc tls]"`},
		{"certificate files", fakeTMDBKeyStore{unreadable: []string{"oidc", "tls"}}, true, "settings=[oidc]"},
		{"certificate files, nothing else", fakeTMDBKeyStore{unreadable: []string{"tls"}}, true, ""},
		{"can't tell", fakeTMDBKeyStore{err: errors.New("database is down")}, false, `level=WARN msg="check stored settings" err="database is down"`},
	} {
		var out strings.Builder
		logUnreadableSettings(context.Background(), &c.store, c.files, slog.New(slog.NewTextHandler(&out, nil)))
		if got := out.String(); (got == "") != (c.want == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: logged %q, want %q", c.name, got, c.want)
		}
	}
}

// TMDB_API_KEY is only for the first run. A stored key that can't be opened with
// this SECRET_KEY reads as empty too, but storing over it would lose it.
func TestSeedTMDBKey(t *testing.T) {
	for _, c := range []struct {
		name, env, want string
		store           fakeTMDBKeyStore
		wantErr         bool
	}{
		{"first run", "env", "env", fakeTMDBKeyStore{}, false},
		{"another setting is unreadable", "env", "env", fakeTMDBKeyStore{unreadable: []string{"oidc"}}, false},
		{"no key in the environment", "", "", fakeTMDBKeyStore{}, false},
		{"one is stored", "env", "stored", fakeTMDBKeyStore{key: "stored"}, false},
		{"one is stored but can't be read", "env", "", fakeTMDBKeyStore{unreadable: []string{"tmdb_api_key"}}, false},
		{"can't tell", "env", "", fakeTMDBKeyStore{err: errors.New("database is down")}, true},
	} {
		err := seedTMDBKey(context.Background(), &c.store, c.env)
		if c.store.key != c.want || (err != nil) != c.wantErr {
			t.Errorf("%s: stored %q, err %v", c.name, c.store.key, err)
		}
	}
}
