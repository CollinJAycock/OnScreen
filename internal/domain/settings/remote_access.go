package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const keyRemoteAccess = "remote_access_config"

// RemoteAccessConfig is Settings ▸ Remote access: whether the server asks the
// home router to forward a port to it (UPnP IGD / PCP / NAT-PMP, see
// internal/portmap). Off by default — a mapping exposes the server to the
// whole internet, so it is only ever made when an admin turns this on.
type RemoteAccessConfig struct {
	// MapPort: "Map a port on my router automatically".
	MapPort bool `json:"map_port"`
	// ExternalPort is the public port to ask for; 0 = the same as the
	// server's listen port.
	ExternalPort int `json:"external_port"`
	// Protocol is the transport mapped. Only "TCP" — the API is HTTP(S).
	Protocol string `json:"protocol"`
}

// ErrInvalidRemoteAccessConfig is returned by RemoteAccessConfig.Validate.
var ErrInvalidRemoteAccessConfig = errors.New("settings: invalid remote access config")

// WithDefaults fills the protocol.
func (c RemoteAccessConfig) WithDefaults() RemoteAccessConfig {
	if c.Protocol == "" {
		c.Protocol = "TCP"
	}
	c.Protocol = strings.ToUpper(c.Protocol)
	return c
}

// Validate checks the port range and protocol. Call on a config that has
// been through WithDefaults.
func (c RemoteAccessConfig) Validate() error {
	if c.ExternalPort < 0 || c.ExternalPort > 65535 {
		return fmt.Errorf("%w: external_port must be 1-65535, or 0 for the listen port", ErrInvalidRemoteAccessConfig)
	}
	if c.Protocol != "TCP" {
		return fmt.Errorf("%w: protocol must be TCP", ErrInvalidRemoteAccessConfig)
	}
	return nil
}

// ErrRemoteAccessUnread is returned by RemoteAccess when the database couldn't
// be asked.
var ErrRemoteAccessUnread = errors.New("settings: the remote access setting couldn't be read")

// RemoteAccess returns the stored config; mapping off when nothing is
// stored. A failed read is an error and not "off", which would have the port
// mapper close the port on the router.
func (s *Service) RemoteAccess(ctx context.Context) (RemoteAccessConfig, error) {
	raw, ok := s.load(ctx, keyRemoteAccess)
	if !ok {
		return RemoteAccessConfig{}, ErrRemoteAccessUnread
	}
	var cfg RemoteAccessConfig
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			s.logger.ErrorContext(ctx, "parse setting", "key", keyRemoteAccess, "err", err)
		}
	}
	return cfg.WithDefaults(), nil
}

// SetRemoteAccess validates and persists the config.
func (s *Service) SetRemoteAccess(ctx context.Context, cfg RemoteAccessConfig) error {
	cfg = cfg.WithDefaults()
	if err := cfg.Validate(); err != nil {
		return err
	}
	return s.setJSON(ctx, keyRemoteAccess, cfg)
}
