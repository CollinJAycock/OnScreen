package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	v1 "github.com/onscreen/onscreen/internal/api/v1"
	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/audit"
	"github.com/onscreen/onscreen/internal/config"
	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/domain/library"
	"github.com/onscreen/onscreen/internal/domain/settings"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/linkshare"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/portmap"
	"github.com/onscreen/onscreen/internal/streaming"
	"github.com/onscreen/onscreen/internal/transcode"
	"github.com/onscreen/onscreen/internal/valkey"
)

type linkDeps struct {
	cfg       *config.Config
	settings  *settings.Service
	pool      *pgxpool.Pool
	kv        *valkey.Client
	audit     *audit.Logger
	artwork   *artwork.Manager
	libraries *library.Service
	libList   *libraryListCache
	// copied is told when a linked library's titles changed.
	copied func(library uuid.UUID)
	// accounts answers this server's outposts about their households.
	accounts linkshare.Accounts
	pairing  linkshare.Pairing
	// files is what outposts copy from.
	files linkshare.Files
	// history is where what people watch on them goes.
	history linkshare.History
	// watching is what this server shows about what is played from here.
	watching linkshare.Watching
	// viewer is who a request is from.
	viewer func(ctx context.Context) uuid.UUID
	// thumbs is the folder of a title's seek pictures.
	thumbs func(item uuid.UUID) string
	// converting is what this server converts with for others.
	converting linkshare.Converting
	// address is where the other nodes of this server reach this one.
	address func() string
	// ended is told whose streams have to end, on an outpost.
	ended  func(ctx context.Context, people []uuid.UUID)
	logger *slog.Logger
}

// links is what linked servers are made of. manager, mapper, sync and art are
// nil when this server's key can't be read.
type links struct {
	store   *link.PGStore
	manager *link.Manager
	mapper  *portmap.Mapper
	sync    *linkshare.Syncer
	art     *linkshare.ArtCache
	handler *v1.LinksHandler
	servers *linkedServers
	share   *linkshare.Share
	// player reads films on linked servers, and extras what belongs to them.
	player *linkshare.Player
	extras *linkshare.Extras
	// converter has films converted by the servers they come from.
	converter *linkshare.Converter
	// relay makes requests to linked servers, on whichever node has the connections.
	relay *link.Relay
}

// buildLinks wires linked servers (Settings ▸ Linked servers). Everything is
// off until an admin turns it on: no port, no connection, no router mapping.
//
// The manager and the mapper are nil when this server's key can't be read.
// The rest of the server runs, and the page says what to do; a new key would
// silently break every existing link.
func buildLinks(ctx context.Context, d linkDeps) links {
	store := link.NewPGStore(d.pool)
	servers := &linkedServers{q: gen.New(d.pool), libs: d.libList, peers: store.Peers, outpost: d.cfg.Outpost}
	id, err := linkIdentity(ctx, d.settings)
	if err != nil {
		d.logger.ErrorContext(ctx, "linked servers are unavailable", "err", err)
		return links{store: store, servers: servers, handler: v1.NewLinksHandler(d.settings, store, nil, d.cfg.ServerName, d.cfg.LinkListenAddr, d.logger).WithAudit(d.audit)}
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

	// The two need each other: what this server shares is asked for over the
	// link, and what is copied from others is asked for through it.
	var syncer *linkshare.Syncer
	told := func(p link.Peer) { syncer.Told(p.ID) }
	share := linkshare.NewShare(d.pool, d.artwork, func(ctx context.Context, id uuid.UUID) []string {
		libs, err := d.libList.Libraries(ctx)
		if err != nil {
			return nil
		}
		for _, l := range libs {
			if l.ID == id {
				return l.Paths
			}
		}
		return nil
	}, told, []byte(d.cfg.SecretKey), d.logger).WithAccounts(d.accounts, d.pairing).WithFiles(d.files).WithHistory(d.history).WithWatching(d.watching).WithConverting(d.converting)

	shared := link.SharedStatus{KV: d.kv}
	mgr := link.New(link.Config{
		Serve:      share.Handler,
		Linked:     told,
		Identity:   id,
		Store:      store,
		Version:    version,
		ListenAddr: d.cfg.LinkListenAddr,
		Outpost:    d.cfg.Outpost,
		Logger:     d.logger,
		Settings: func(ctx context.Context) link.Settings {
			c := d.settings.Links(ctx)
			if d.cfg.Outpost { // always on, and it is the one that connects
				return link.Settings{Enabled: true}
			}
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
	servers.status = mgr.Status
	relay := link.NewRelay(mgr, d.kv, d.cfg.SecretKey, d.address)
	art := linkshare.NewArtCache(linkArtDir(d.cfg), d.pool, relay, d.logger)
	secret := []byte(d.cfg.SecretKey)
	if d.cfg.Outpost {
		secret = nil // its main server knows its people
	}
	player := linkshare.NewPlayer(relay, d.viewer, secret, d.logger)
	converter := linkshare.NewConverter(d.pool, player, d.converting.Sessions, d.logger)
	syncer = linkshare.NewSyncer(d.pool, store, relay, d.libraries, art, linkshare.Hooks{Changed: d.libList.Invalidate, Copied: d.copied, Ended: d.ended,
		Reached: func(id uuid.UUID) { go player.Reached(ctx, id) }}, d.logger)
	h := v1.NewLinksHandler(d.settings, store, mgr, d.cfg.ServerName, d.cfg.LinkListenAddr, d.logger).
		WithRouter(router, mapper.Kick).
		WithSharing(syncer).
		WithOutposts(store, mgr).
		WithAudit(d.audit)
	extras := linkshare.NewExtras(d.pool, store, player, d.thumbs, d.logger)
	return links{store: store, manager: mgr, mapper: mapper, sync: syncer, art: art, handler: h, servers: servers, share: share, player: player, extras: extras, converter: converter, relay: relay}
}

// linkArtDir holds the pictures fetched from linked servers.
func linkArtDir(cfg *config.Config) string { return cfg.CacheSubdir("link-art") }

// playLinked lets this server play what is on linked servers.
func (l links) playLinked(ctx context.Context, store *mediastore.Provider, sessions *transcode.SessionStore, worker *transcode.Worker, streams *v1.NativeTranscodeHandler, items *v1.ItemHandler, subs *v1.SubtitleHandler, thumbs *v1.TrickplayHandler) (serve func(), err error) {
	if l.player == nil {
		return func() {}, nil
	}
	if serve, err = l.player.Listen(ctx); err != nil {
		return nil, err
	}
	store.WithRemote(l.player)
	transcode.RemoteSource = func(ctx context.Context, path string) (transcode.Remote, error) {
		info, err := l.player.Stat(ctx, path)
		if err != nil {
			return transcode.Remote{}, err
		}
		address, err := l.player.Address(ctx, path)
		return transcode.Remote{Info: info, Address: address, Open: func(ctx context.Context) (io.ReadSeekCloser, error) { return l.player.Open(ctx, path) }}, err
	}
	if worker != nil {
		worker.WithRemote(func(ctx context.Context, viewer uuid.UUID, path string) (string, error) {
			return l.player.Address(linkshare.WithViewer(ctx, viewer), path)
		})
	}
	v1.SetLinkedWorker(l.converter.Worker)
	sessions.WithElsewhere(l.converter.Dispatch)
	killers := sessionKillers{l.converter}
	if worker != nil {
		killers = append(killers, worker)
	}
	streams.WithElsewhere(l.converter).SetSessionKiller(killers)
	items.WithRemote(v1.Remote{Prepare: l.extras.Prepare, Text: l.extras.Text})
	subs.WithRemote(l.extras.Subtitle)
	thumbs.WithRemote(l.extras.Thumb)
	return serve, nil
}

// sessionKillers end a conversion wherever it runs.
type sessionKillers []v1.SessionKiller

func (k sessionKillers) KillSession(id string) {
	for _, one := range k {
		one.KillSession(id)
	}
}

// convertForLinked is what this server converts with for linked servers: the workers it has
// for its own viewers, within the same limits.
func convertForLinked(cfg *config.Config, sessions *transcode.SessionStore, worker *transcode.Worker, sources *v1.SourceFiles) linkshare.Converting {
	c := linkshare.Converting{Sessions: sessions, Send: v1.SendConverted, Head: v1.ConvertedHead, Source: sources.Address,
		Most: func() (width, height, kbps int) {
			return cfg.TranscodeMaxWidth, cfg.TranscodeMaxHeight, cfg.TranscodeMaxBitrate
		}}
	if worker != nil {
		c.Kill = worker.KillSession
	}
	return c
}

// watchedElsewhere shows what others play from this server, and stops it when an admin says
// so.
func watchedElsewhere(tracker *streaming.Tracker, stops *v1.PlaybackStopGuard) linkshare.Watching {
	return linkshare.Watching{
		Playing: func(p link.Peer, viewer, item, file uuid.UUID, path string) {
			tracker.TouchFile(viewer, linkshare.LinkClient(p.ID), item, file, path, p.DisplayName())
		},
		Stopped: func(ctx context.Context, p link.Peer, viewer, item uuid.UUID) bool {
			_, stopped := stops.Blocked(ctx, viewer, item, linkshare.LinkClient(p.ID))
			return stopped
		},
	}
}

// linkedServers says which linked server a library comes from, and whether
// that server can be reached.
type linkedServers struct {
	q      *gen.Queries
	libs   *libraryListCache
	peers  func(ctx context.Context) ([]link.Peer, error)
	status func(ctx context.Context) link.Status // nil: no links on this server
	// outpost: this server is one. Its libraries are its own people's, not
	// somebody else's, so they aren't marked.
	outpost bool

	mu     sync.Mutex
	at     time.Time
	byLink map[uuid.UUID]v1.LinkedInfo
}

// linkedInfoFor is how long names and states are reused: every page that shows
// a title or lists the libraries asks for them.
const linkedInfoFor = 5 * time.Second

// Info describes the server behind a linked library; nil for this server's own.
func (s *linkedServers) Info(ctx context.Context, libraryID uuid.UUID) *v1.LinkedInfo {
	if s.outpost {
		return nil
	}
	libs, err := s.libs.Libraries(ctx)
	if err != nil {
		return nil
	}
	for _, l := range libs {
		if l.ID != libraryID {
			continue
		}
		if !l.Linked() {
			return nil
		}
		info := s.server(ctx, l.LinkID)
		info.Downloads, _ = s.MayDownload(ctx, l.ID)
		if l.LinkState == linkshare.StateWithdrawn {
			info.State = l.LinkState
		}
		return &info
	}
	return nil
}

func (s *linkedServers) server(ctx context.Context, id uuid.UUID) v1.LinkedInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byLink == nil || time.Since(s.at) > linkedInfoFor {
		peers, err := s.peers(ctx)
		if err != nil {
			return s.byLink[id]
		}
		online := map[uuid.UUID]bool{}
		if s.status != nil {
			for _, p := range s.status(ctx).Peers {
				online[p.ID] = p.Connected
			}
		}
		s.byLink, s.at = map[uuid.UUID]v1.LinkedInfo{}, time.Now()
		for _, p := range peers {
			s.byLink[p.ID] = v1.LinkedInfo{Server: p.DisplayName(), Online: online[p.ID] && p.Status == link.StatusActive}
		}
	}
	return s.byLink[id]
}

// LibraryOf returns the linked server's library that a library, title or file
// belongs to; false when it is this server's own, or unknown.
func (s *linkedServers) LibraryOf(ctx context.Context, id uuid.UUID) (uuid.UUID, bool, error) {
	// Most servers have none, and the check is on the path of every stream.
	if libs, err := s.libs.Libraries(ctx); err == nil && !slices.ContainsFunc(libs, library.Library.Linked) {
		return uuid.Nil, false, nil
	}
	lib, err := s.q.GetLinkedLibraryOf(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	return lib, err == nil, err
}

// MayDownload reports whether the server that a library comes from lets people take its files
// with them.
func (s *linkedServers) MayDownload(ctx context.Context, library uuid.UUID) (bool, error) {
	return s.q.MayDownloadLinked(ctx, library)
}

// IsLinked reports whether a library, title or file belongs to a linked server.
func (s *linkedServers) IsLinked(ctx context.Context, id uuid.UUID) (bool, error) {
	_, linked, err := s.LibraryOf(ctx, id)
	return linked, err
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

// homeAddresses is where an outpost can be reached in the home, as far as it can tell by
// itself: not when it speaks HTTPS, for which a number in place of a name won't do.
func homeAddresses(cfg *config.Config) func() []string {
	return func() []string {
		_, port, err := net.SplitHostPort(cfg.ListenAddr)
		if err != nil || cfg.TLSCertFile != "" {
			return nil
		}
		return linkshare.LocalAddress(port)
	}
}
