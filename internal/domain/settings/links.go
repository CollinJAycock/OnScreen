package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

const (
	keyLinks        = "links_config"
	keyOutpostKbps  = "outpost_kbps"
	keyLinkIdentity = "link_identity"
)

// LinksConfig is Settings ▸ Linked servers (internal/link). Off by default:
// nothing listens and nothing connects until an admin turns it on.
type LinksConfig struct {
	Enabled bool `json:"enabled"`
	// Name is what other servers call this one; "" = SERVER_NAME.
	Name string `json:"name"`
	// Accept opens the link port (LINK_LISTEN_ADDR), so others can connect
	// to this server. A home that can't open a port leaves it off.
	Accept bool `json:"accept"`
	// Addresses are this server's public names or addresses, host[:port].
	Addresses []string `json:"addresses"`
	// MapPort asks the router to forward the link port (internal/portmap).
	MapPort bool `json:"map_port"`
	// ExternalPort is the public port; 0 = the link's listen port.
	ExternalPort int `json:"external_port"`
}

// ErrInvalidLinksConfig is returned by SetLinks.
var ErrInvalidLinksConfig = errors.New("settings: invalid linked servers config")

// Links returns the stored config.
func (s *Service) Links(ctx context.Context) LinksConfig {
	var cfg LinksConfig
	s.getJSON(ctx, keyLinks, &cfg)
	if cfg.Addresses == nil {
		cfg.Addresses = []string{}
	}
	return cfg
}

// SetLinks persists the config. The caller has normalized the addresses.
func (s *Service) SetLinks(ctx context.Context, cfg LinksConfig) error {
	if cfg.ExternalPort < 0 || cfg.ExternalPort > 65535 {
		return fmt.Errorf("%w: external_port must be 1-65535, or 0 for the listen port", ErrInvalidLinksConfig)
	}
	return s.setJSON(ctx, keyLinks, cfg)
}

// OutpostKbps is how fast files are copied to all outposts together, in kilobits a second.
// 0: no limit.
func (s *Service) OutpostKbps(ctx context.Context) int {
	n := 0
	s.getJSON(ctx, keyOutpostKbps, &n)
	return max(n, 0)
}

// SetOutpostKbps sets it.
func (s *Service) SetOutpostKbps(ctx context.Context, kbps int) error {
	return s.setJSON(ctx, keyOutpostKbps, kbps)
}

// LinkIdentity is this server's key for linked servers, encrypted at rest.
type LinkIdentity struct {
	Type string `json:"type"`
	Seed string `json:"seed"`
}

// ErrLinkIdentityUnreadable means a key is stored but can't be decrypted, normally
// because SECRET_KEY changed without running rotate-key. It must not be
// replaced: every linked server knows this one by that key.
var ErrLinkIdentityUnreadable = errors.New("settings: the linked servers key can't be read (was SECRET_KEY changed without rotate-key?)")

// LinkIdentityOrCreate returns the stored key, first storing the one create
// makes if there is none. Two nodes starting together end up with the same
// key: the first write wins and both read it back.
func (s *Service) LinkIdentityOrCreate(ctx context.Context, create func() (LinkIdentity, error)) (LinkIdentity, error) {
	read := func() (LinkIdentity, bool, error) {
		var raw string
		err := s.db.QueryRow(ctx, `SELECT value FROM server_settings WHERE key = $1`, keyLinkIdentity).Scan(&raw)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && raw == "") {
			return LinkIdentity{}, false, nil
		}
		if err != nil {
			return LinkIdentity{}, false, err
		}
		var id LinkIdentity
		if json.Unmarshal([]byte(s.decodeStored(ctx, keyLinkIdentity, raw)), &id) != nil || id.Seed == "" {
			return LinkIdentity{}, true, ErrLinkIdentityUnreadable
		}
		return id, true, nil
	}
	if id, found, err := read(); found || err != nil {
		return id, err
	}
	id, err := create()
	if err != nil {
		return LinkIdentity{}, err
	}
	b, err := json.Marshal(id)
	if err != nil {
		return LinkIdentity{}, err
	}
	stored, err := s.encodeForStore(ctx, keyLinkIdentity, string(b))
	if err != nil {
		return LinkIdentity{}, err
	}
	if _, err := s.db.Exec(ctx, `
		INSERT INTO server_settings (key, value, updated_at) VALUES ($1, $2, NOW())
		ON CONFLICT (key) DO UPDATE SET value = $2, updated_at = NOW() WHERE server_settings.value = ''
	`, keyLinkIdentity, stored); err != nil {
		return LinkIdentity{}, err
	}
	id, _, err = read()
	return id, err
}
