package main

import (
	"context"
	"log/slog"
	"net/netip"

	"github.com/jackc/pgx/v5/pgxpool"

	v1 "github.com/onscreen/onscreen/internal/api/v1"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/config"
	"github.com/onscreen/onscreen/internal/domain/settings"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/portmap"
	"github.com/onscreen/onscreen/internal/valkey"
)

type linkDeps struct {
	cfg      *config.Config
	settings *settings.Service
	pool     *pgxpool.Pool
	kv       *valkey.Client
	audit    *audit.Logger
	logger   *slog.Logger
}

// buildLinks wires linked servers (Settings ▸ Linked servers). Everything is
// off until an admin turns it on: no port, no connection, no router mapping.
//
// The manager and the mapper are nil when this server's key can't be read.
// The rest of the server runs, and the page says what to do; a new key would
// silently break every existing link.
func buildLinks(ctx context.Context, d linkDeps) (*link.Manager, *portmap.Mapper, *v1.LinksHandler) {
	store := link.NewPGStore(d.pool)
	id, err := linkIdentity(ctx, d.settings)
	if err != nil {
		d.logger.ErrorContext(ctx, "linked servers are unavailable", "err", err)
		return nil, nil, v1.NewLinksHandler(d.settings, store, nil, d.cfg.ServerName, d.cfg.LinkListenAddr, d.logger).WithAudit(d.audit)
	}

	routerShared := portmap.SharedStatus{KV: d.kv, Key: "link"}
	mapper := portmap.New(portmap.Config{ListenAddr: d.cfg.LinkListenAddr, Node: d.cfg.NodeID, Description: "OnScreen linked servers"},
		func(ctx context.Context) portmap.Settings {
			c := d.settings.Links(ctx)
			return portmap.Settings{Enabled: c.Enabled && c.Accept && c.MapPort, ExternalPort: c.ExternalPort}
		},
		portmap.LANDiscoverer{Logger: d.logger}, d.logger).
		WithPublisher(routerShared.Publish)
	router := func(ctx context.Context) portmap.Status {
		if mapper.Running() {
			return mapper.Status()
		}
		if st, ok := routerShared.Load(ctx); ok {
			return st
		}
		return portmap.Status{State: portmap.StateStandby}
	}

	shared := link.SharedStatus{KV: d.kv}
	mgr := link.New(link.Config{
		Identity:   id,
		Store:      store,
		Version:    version,
		ListenAddr: d.cfg.LinkListenAddr,
		Logger:     d.logger,
		Settings: func(ctx context.Context) link.Settings {
			c := d.settings.Links(ctx)
			return link.Settings{Enabled: c.Enabled, Accept: c.Accept, Port: c.ExternalPort, Addresses: c.Addresses}
		},
		Name: func(ctx context.Context) string {
			if n := d.settings.Links(ctx).Name; n != "" {
				return n
			}
			return d.cfg.ServerName
		},
		Router: func(ctx context.Context) (netip.AddrPort, bool) {
			if !d.settings.Links(ctx).MapPort {
				return netip.AddrPort{}, false
			}
			return mappedAddress(router(ctx))
		},
		Publish: shared.Publish,
		Shared:  shared.Load,
	})
	h := v1.NewLinksHandler(d.settings, store, mgr, d.cfg.ServerName, d.cfg.LinkListenAddr, d.logger).
		WithRouter(router, mapper.Kick).
		WithAudit(d.audit)
	return mgr, mapper, h
}

// mappedAddress is the public address and port a router gave out.
func mappedAddress(st portmap.Status) (netip.AddrPort, bool) {
	if st.State != portmap.StateMapped || st.ExternalPort < 1 || st.ExternalPort > 65535 {
		return netip.AddrPort{}, false
	}
	ip, err := netip.ParseAddr(st.ExternalIP)
	if err != nil {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ip, uint16(st.ExternalPort)), true
}

// linkIdentity loads this server's key, making it on the first start.
func linkIdentity(ctx context.Context, s *settings.Service) (*link.Identity, error) {
	stored, err := s.LinkIdentityOrCreate(ctx, func() (settings.LinkIdentity, error) {
		id, err := link.NewIdentity()
		if err != nil {
			return settings.LinkIdentity{}, err
		}
		return settings.LinkIdentity(id.Stored()), nil
	})
	if err != nil {
		return nil, err
	}
	return link.LoadIdentity(link.StoredIdentity(stored))
}
