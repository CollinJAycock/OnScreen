// Package api wires the HTTP router for the OnScreen API server.
package api

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/riandyrn/otelchi"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	v1 "github.com/onscreen/onscreen/internal/api/v1"
	"github.com/onscreen/onscreen/internal/artwork"
	"github.com/onscreen/onscreen/internal/contentrating"
	"github.com/onscreen/onscreen/internal/itemlabel"
	"github.com/onscreen/onscreen/internal/link"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/observability"
	"github.com/onscreen/onscreen/internal/streaming"
	"github.com/onscreen/onscreen/internal/tvui"
	"github.com/onscreen/onscreen/internal/valkey"
	"github.com/onscreen/onscreen/internal/webui"
)

// ArtworkRoot pairs a library's UUID with its scan paths so the artwork
// handler can check per-library ACL before serving. An authenticated
// user without access to the library that owns the resolved file gets
// a 404 (obfuscates existence vs. distinguishing "file not found" from
// "not allowed to see this file").
type ArtworkRoot struct {
	LibraryID uuid.UUID
	Paths     []string
	// IsPrivate mirrors the library's visibility flag. A private library's
	// artwork passed a PER-USER ACL check to be served, so its response must
	// never be marked shared-cacheable — see the PublicAssetCache handling in
	// the /artwork route.
	IsPrivate bool
	// Linked: a linked server's library. Its pictures are under the one path
	// given, in linked/<library>/, and LinkedArt fetches those not there yet.
	Linked bool
}

// Handlers groups all handler dependencies.
type Handlers struct {
	Library         *v1.LibraryHandler
	Webhook         *v1.WebhookHandler
	Auth            *v1.AuthHandler
	TOTP            *v1.TOTPHandler
	User            *v1.UserHandler
	UserSessions    *v1.UserSessionsHandler // signed-in devices; optional
	APIKeys         *v1.APIKeyHandler       // personal API keys; optional
	FS              *v1.FSHandler
	Settings        *v1.SettingsHandler
	Analytics       *v1.AnalyticsHandler
	NativeSessions  *v1.NativeSessionsHandler
	Hub             *v1.HubHandler
	Search          *v1.SearchHandler
	History         *v1.HistoryHandler
	UserStats       *v1.UserStatsHandler // the caller's own stats + Year in review; optional
	Digest          *v1.DigestHandler    // digest email opt-in, admin settings, unsubscribe; optional
	Items           *v1.ItemHandler
	ItemsAdmin      *v1.ItemBulkAdminHandler // admin bulk re-enrich / cleanup
	WatchStatus     *v1.WatchStatusHandler   // per-user Plan to Watch / Watching / etc.
	Audiobook       *v1.AudiobookHandler     // per-user audiobook speed + bookmarks
	WatchState      *v1.WatchStateHandler    // manual played/unplayed marks, CW dismiss, up-next
	Photos          *v1.PhotosHandler
	Books           *v1.BookHandler
	ReadingProgress *v1.ReadingProgressHandler // ebook position sync; optional
	OPDS            *v1.OPDSHandler            // OPDS catalog of book libraries at /opds/; optional
	UserExport      *v1.UserExportHandler      // "Download my data" ZIP; optional
	SubtitleAuto    *v1.SubtitleAutoHandler    // automatic subtitle download settings; optional
	Trickplay       *v1.TrickplayHandler
	NativeTranscode *v1.NativeTranscodeHandler
	Collections     *v1.CollectionHandler
	Playlists       *v1.PlaylistHandler
	PhotoAlbums     *v1.PhotoAlbumHandler
	PhotoPeople     *v1.PhotoPeopleHandler // photo settings, faces, people, memories; optional
	LiveTV          *v1.LiveTVHandler
	Lyrics          *v1.LyricsHandler
	Subtitles       *v1.SubtitleHandler
	Arr             *v1.ArrHandler  // incoming arr app notifications
	OIDCAuth        *v1.OIDCHandler // settings-driven, always non-nil
	SAMLAuth        *v1.SAMLHandler // settings-driven, always non-nil
	LDAPAuth        *v1.LDAPHandler // settings-driven, always non-nil
	Audit           *v1.AuditHandler
	Email           *v1.EmailHandler
	PasswordReset   *v1.PasswordResetHandler
	Invite          *v1.InviteHandler
	Notifications   *v1.NotificationHandler
	Playback        *v1.PlaybackHandler
	Favorites       *v1.FavoritesHandler
	Scrobble        *v1.ScrobbleHandler   // per-user ListenBrainz / Last.fm / Trakt links
	WatchLimit      *v1.WatchLimitHandler // per-user parental watch limits
	Maintenance     *v1.MaintenanceHandler
	Backup          *v1.BackupHandler
	Tasks           *v1.TasksHandler
	Jobs            *v1.JobsHandler
	People          *v1.PeopleHandler
	Studios         *v1.StudioHandler // studio / network browse
	Plugins         *v1.PluginHandler
	Pair            *v1.PairHandler
	Logs            *v1.LogsHandler
	Debug           *v1.DebugHandler // admin runtime + pprof
	Capabilities    *v1.CapabilitiesHandler
	ArrServices     *v1.ArrServicesHandler // outbound arr instance CRUD (admin)
	// Podcasts: admin podcast RSS subscriptions — subscribe, episodes,
	// downloads, auto-download and retention.
	Podcasts *v1.PodcastHandler
	// Downloads: converted (lower-quality) downloads — per-user jobs over a
	// shared, size-limited encode cache.
	Downloads *v1.DownloadsHandler
	// Optimize: the admin's optimized versions (Optimize…) — queue, list,
	// delete. Their stream route lives on Items.
	Optimize *v1.OptimizeHandler
	// RemoteAccess: admin Settings ▸ Remote access — automatic router port
	// mapping (UPnP IGD / NAT-PMP / PCP) and its status. Optional.
	RemoteAccess *v1.RemoteAccessHandler
	// Links: admin Settings ▸ Linked servers — other people's OnScreen
	// servers this one shares with. Optional.
	Links *v1.LinksHandler
	// Imports: admin import of watch state, ratings, playlists and play
	// history from a Plex, Jellyfin or Emby server.
	Imports       *v1.ImportHandler
	Requests      *v1.RequestHandler  // user + admin request workflow
	Discover      *v1.DiscoverHandler // TMDB-backed search for the request UI
	Upcoming      *v1.UpcomingHandler // Radarr/Sonarr calendar for the request UI
	Issues        *v1.IssueHandler    // "Report a problem" + admin Library health / re-grab
	Labels        *v1.LabelHandler    // admin item labels (label restrictions match them)
	Music         *v1.MusicHandler    // similar artists, "Appears on", instant mix
	StreamTracker *streaming.Tracker
	Artwork       *artwork.Manager
	ArtworkRoots  func() []ArtworkRoot    // per-library scan_paths for ACL-aware artwork serving
	LibraryAccess v1.LibraryAccessChecker // ACL for artwork; nil = bypass (dev setups)
	// ArtworkContentRating resolves the owning item's content rating for an
	// artwork file, keyed by (library, library-relative slash path). Lets the
	// artwork server apply the per-user content-rating ceiling — library ACL
	// alone would still leak an over-ceiling poster to a restricted profile
	// that can see the library. Returns found=false only when the path maps to
	// no item in the library at all (music backdrops, extra artwork the item
	// columns don't reference); the route treats that as unrated — i.e. rank 4,
	// most restrictive — for a capped caller and REFUSES, matching every other
	// surface. An unrated but known item comes back found=true with "".
	// nil = skip the rating gate (dev/test).
	ArtworkContentRating func(ctx context.Context, libraryID uuid.UUID, relPath string) (rating string, found bool)
	// ArtworkLabelsPermitted is the label-restriction half of the same gate:
	// true only when the path belongs to an item in the library and every
	// item it belongs to passes the caller's label restriction. Consulted
	// only for a label-restricted caller; nil refuses such a caller (fail
	// closed — unlike the rating hook, there is no dev bypass, because a
	// restriction an admin set must never silently stop applying).
	ArtworkLabelsPermitted func(ctx context.Context, libraryID uuid.UUID, relPath string, labels itemlabel.Filter) bool
	// Outpost is set on an outpost (OUTPOST=true): a small server in a
	// household's home (docs/outposts-design.md).
	Outpost *v1.OutpostHandler
	// Kept and Shelf are what it keeps on its disk, and the pages about that.
	Kept  KeptHere
	Shelf *v1.ShelfHandler
	// OutpostPins, on a main server: what outposts keep, for those who look after them.
	OutpostPins *v1.OutpostPinsHandler
	// OutpostHome, on a main server: where outposts are in their homes, for the apps.
	OutpostHome *v1.OutpostHomeHandler
	// LinkRelay makes the other nodes' requests to linked servers. Optional.
	LinkRelay *link.Relay
	// Sources sends this server's workers the films they convert for linked servers.
	Sources *v1.SourceFiles
	// Linked says what comes from linked servers. Optional.
	Linked LinkedLibraries
	// LinkedArt gets a linked title's picture onto this server's disk.
	LinkedArt func(ctx context.Context, relPath string) error
	// LabelGate is the per-item label check every handler reaches through
	// the request context (v1.ItemLabelGate). nil leaves label-restricted
	// callers refused on every single-item surface (fail closed).
	LabelGate v1.ItemLabelGate
	// PublicAssetCache reports whether to emit `Cache-Control: public` on
	// artwork so a CDN/shared cache in front can store it
	// (HA roadmap §4). Default returns false (private posture). Implemented
	// as a closure rather than a static bool so the value is read live from
	// the System settings — a toggle in the admin UI takes effect on the
	// next artwork request without needing a server restart.
	PublicAssetCache func() bool
	Logger           *slog.Logger
	Metrics          *observability.Metrics
	Auth_mw          *middleware.Authenticator
	// Impersonate is the lookup the view-as middleware uses to swap an
	// admin's claims for a target user's on read-only requests. Nil
	// disables the feature (the middleware degrades to a pass-through
	// since it short-circuits on missing param anyway, but skipping
	// the Use() call avoids the dead lookup wiring on dev setups).
	Impersonate middleware.ImpersonationLookup
	// ViewAsAuditor logs every successful impersonation so the GETs the
	// admin runs as another user are forensically attributable. Nil
	// disables audit logging for impersonation; the middleware still
	// works, just without a paper trail (acceptable in dev, not in prod).
	ViewAsAuditor middleware.ViewAsAuditor
	RateLimiter   *valkey.RateLimiter
	// CORSAllowedOrigins enables cross-origin API access for further origins
	// (third-party web front-ends). The first-party TV and desktop apps'
	// webview origins are always allowed (middleware.CORS); empty allows
	// nothing beyond them.
	CORSAllowedOrigins []string
	// DevFrontendURL, when set in a `-tags dev` build, makes the server proxy
	// all non-API/non-asset requests to the Vite dev server so the whole app
	// is reachable on the single API port. Ignored in production builds (the
	// embedded SPA is always served). See frontend_dev.go.
	DevFrontendURL string
	// TVUI overrides the filesystem the TV web app is served from at
	// tvAppPrefix. Nil (production) uses the build embedded by internal/tvui;
	// tests inject a fake so they don't depend on a real clients/xbox build.
	TVUI fs.FS
	// NotificationAgents: admin CRUD + test for the outbound Discord /
	// Telegram / ntfy / Gotify / email notification agents.
	NotificationAgents *v1.NotificationAgentHandler
}

// NewRouter builds the full Chi router.
func NewRouter(h *Handlers) http.Handler {
	r := chi.NewRouter()

	// Outermost middleware: wraps every request in a server span. Placed first
	// so the span covers all other middleware (auth, rate limit, etc.).
	// WithChiRoutes resolves the chi route template at span-time, so span names
	// like "GET /items/{id}" aggregate correctly instead of exploding by UUID.
	// When no tracer provider is registered, spans are no-op (near-zero cost).
	r.Use(otelchi.Middleware("onscreen", otelchi.WithChiRoutes(r)))

	// Global middleware (applied to all routes). TrustedRealIP rewrites
	// RemoteAddr from X-Forwarded-* only when the immediate peer is private,
	// preventing public clients from spoofing audit-log / rate-limit IPs.
	r.Use(middleware.TrustedRealIP)
	r.Use(middleware.RequestID)
	r.Use(middleware.SecurityHeaders)
	r.Use(middleware.CORS(h.CORSAllowedOrigins))
	// CSRF: block cross-site cookie-authenticated writes (SameSite is site-, not
	// origin-scoped, so a sibling subdomain could otherwise drive one). No-op for
	// Bearer clients, safe methods, and unauthenticated requests.
	r.Use(middleware.CSRFGuard(h.CORSAllowedOrigins))
	r.Use(middleware.Recover(h.Logger))
	// Per-item label restriction lookup, on every request's context so each
	// single-item gate can reach it without per-handler wiring.
	r.Use(v1.ItemLabelGateMiddleware(h.LabelGate))
	if h.Outpost == nil { // there it is the household's own server
		r.Use(hideLinked)
	}
	r.Use(middleware.Logger(h.Logger))
	if h.Metrics != nil {
		r.Use(middleware.Metrics(h.Metrics))
	}

	// ── Health endpoints ──────────────────────────────────────────────────────
	// These are on the main port for simplicity; the metrics port serves /metrics.
	r.Get("/health/live", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	// /health/ready is registered by the server after checking deps.

	// ── Media stream + subtitle endpoints ─────────────────────────────────────
	// Serves a media file by its DB UUID for direct play, plus extracted/embedded
	// and external VTT subtitles. Browser <video>/<track> can't attach
	// Authorization headers, so the auth flow accepts three carriers:
	// Bearer (programmatic clients), cookie (browser same-origin), or
	// `?token=<paseto>` query (native cross-origin where neither cookie
	// nor Bearer header is reachable from a media element).
	// RequiredAllowQueryToken's per-route documentation calls out the
	// log/Referer leak trade-off — asset routes only.
	r.Group(func(r chi.Router) {
		r.Use(h.Auth_mw.RequiredAllowQueryToken)
		r.Use(refuseLinked(h.Linked, h.LibraryAccess, h.Kept, h.Logger))
		if h.Items != nil {
			r.Get("/media/stream/{id}", h.Items.StreamFile)
			// Same auth + ACL + content-rating gate as StreamFile, plus a
			// Content-Disposition header so browsers trigger save-as.
			// Lives under the same RequiredAllowQueryToken group so a
			// stream-purpose token (24 h, file_id-bound) authenticates a
			// download from a mobile webview that can't carry cookies.
			r.Get("/media/download/{id}", h.Items.DownloadFile)
			// An optimized version (Optimize…) for direct play. Same gates
			// as /media/stream; a stream token bound to the version's id
			// (optimized_versions[].stream_token) authenticates it.
			r.Get("/media/optimized/{id}", h.Items.StreamOptimized)
		}
	})
	// The other nodes of this server ask linked servers through the one that is connected to
	// them. The requests are signed.
	if h.LinkRelay != nil {
		// Linked servers connect here while the admin gives them this server's web address.
		// Callers prove their keys inside, as on the link port.
		r.Get(link.WebPath, h.LinkRelay.Connect)
		r.Get(link.RelayWebPath, h.LinkRelay.ServeConnect)
		r.HandleFunc(link.RelayPath+"/{id}", func(w http.ResponseWriter, r *http.Request) {
			id, err := uuid.Parse(chi.URLParam(r, "id"))
			if err != nil {
				http.NotFound(w, r)
				return
			}
			h.LinkRelay.Serve(middleware.StreamIdleDeadline(w, middleware.DefaultStreamIdleTimeout), r, id)
		})
	}
	// What this server's own workers convert for a linked server, for those that can't reach
	// its disks. The address is signed, for one file and a day.
	if h.Sources != nil {
		r.Get("/media/source/{id}", h.Sources.Serve)
	}
	// Subtitle VTT routes: the same auth as the group above, behind
	// TokenURLCORS (Access-Control-Allow-Origin: *), because a Chromecast's
	// Default Media Receiver fetches a cast's text track with XHR from
	// Google's origin, authenticated by the ?token= in the URL. See
	// TokenURLCORS for why `*` is safe on token-in-URL routes. The OPTIONS
	// routes answer a preflight ahead of auth (a preflight carries no
	// credentials).
	r.Group(func(r chi.Router) {
		r.Use(middleware.TokenURLCORS)
		r.Options("/media/subtitles/{fileId}/{streamIndex}", http.NotFound)
		r.Options("/media/subtitles/{fileId}/external/{subId}", http.NotFound)
		r.Options("/media/external-subtitles/{subId}", http.NotFound)
		r.Group(func(r chi.Router) {
			r.Use(h.Auth_mw.RequiredAllowQueryToken)
			r.Use(refuseLinked(h.Linked, h.LibraryAccess, h.Kept, h.Logger))
			if h.Items != nil {
				r.Get("/media/subtitles/{fileId}/{streamIndex}", h.Items.ServeSubtitle)
			}
			if h.Subtitles != nil {
				r.Get("/media/external-subtitles/{subId}", h.Subtitles.Serve)
				// An external subtitle addressed through its file, so the
				// file-bound stream token (the one a cast already holds for
				// the video) authenticates it; the handler checks that the
				// subtitle belongs to that file.
				r.Get("/media/subtitles/{fileId}/external/{subId}", h.Subtitles.ServeForFile)
			}
		})
	})
	// Catch any /media/stream/* path that doesn't match {id} (e.g. encoded-slash
	// traversal probes producing a single path segment). Return 400 so these
	// never fall through to the SvelteKit shell.
	r.Get("/media/stream/*", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "Bad Request", http.StatusBadRequest)
	})

	// Native HLS playlist + segment endpoints — auth via segment token in query param,
	// not Bearer header, because HLS.js cannot attach arbitrary headers to segment fetches.
	if h.NativeTranscode != nil {
		// Rate-limited despite living outside the auth groups. These four are
		// the only delivery routes with no limiter at all, and an ABR segment
		// fetch is not a cheap read: an out-of-range index makes
		// ensureRungChild kill the running ffmpeg, delete its directory and
		// dispatch a fresh job, all before the blocking wait — so a client
		// that aborts after ~100 ms still queues the work. Keyed per-IP, since
		// the caller's identity here is a segment token rather than a session
		// (SessionKey falls back to IPKey anyway when no session is present).
		r.Group(func(r chi.Router) {
			// Ahead of the limiter: a cast's receiver (Google's Default Media
			// Receiver, on Google's origin) reads these with XHR, and the
			// segment token in the URL is their only credential — see
			// TokenURLCORS. It answers the OPTIONS preflights below itself.
			r.Use(middleware.TokenURLCORS)
			r.Use(middleware.RateLimit(h.RateLimiter, middleware.SessionLimit,
				middleware.IPKey("ratelimit:hls")))
			r.Options("/api/v1/transcode/sessions/{sid}/playlist.m3u8", http.NotFound)
			r.Options("/api/v1/transcode/sessions/{sid}/seg/{name}", http.NotFound)
			r.Options("/api/v1/transcode/sessions/{sid}/abr/{rung}/index.m3u8", http.NotFound)
			r.Options("/api/v1/transcode/sessions/{sid}/abr/{rung}/seg/{name}", http.NotFound)
			r.Options("/api/v1/transcode/sessions/{sid}/vr/seg/{name}", http.NotFound)
			r.Get("/api/v1/transcode/sessions/{sid}/playlist.m3u8", h.NativeTranscode.Playlist)
			r.Get("/api/v1/transcode/sessions/{sid}/seg/{name}", h.NativeTranscode.Segment)
			// Adaptive-bitrate: per-rung media playlist (server-predicted) +
			// on-demand per-rung segments. The parent playlist.m3u8 above
			// serves the master when the session is ABR.
			r.Get("/api/v1/transcode/sessions/{sid}/abr/{rung}/index.m3u8", h.NativeTranscode.ABRVariantPlaylist)
			r.Get("/api/v1/transcode/sessions/{sid}/abr/{rung}/seg/{name}", h.NativeTranscode.ABRVariantSegment)
			// VOD remux: the plan's segments, served from the child run's
			// per-keyframe pieces (transcode_vodremux.go).
			r.Get("/api/v1/transcode/sessions/{sid}/vr/seg/{name}", h.NativeTranscode.VODRemuxSegment)
		})
		// NOTE: static (pre-encoded) ABR routes are registered in the
		// RequiredAllowQueryToken group below, NOT here. Unlike the session
		// routes above (which self-authenticate via the segment token), the
		// static handlers authorize per-request (library ACL + content-rating
		// ceiling in staticFileAccess), so they need the auth middleware to
		// populate the claims context.
	}

	// ── Artwork file server ──────────────────────────────────────────────────
	// Serves poster/fanart images from library scan_paths. Requires auth
	// (cookie for browsers, Bearer for programmatic, ?token= query for
	// the Tauri native client where <img> can't carry an Authorization
	// header) and checks the caller's library ACL against whichever
	// library owns the resolved file. This was previously
	// unauthenticated — any user with a valid URL could read artwork
	// from any library, breaking content-rating confidentiality on
	// mixed-access deployments (kids vs adult library).
	if h.ArtworkRoots != nil {
		// A poster grid is a burst of these requests, each asking the same
		// (user, library) grant and, for a capped profile, the owning item's
		// rating; both are memoized for a few seconds (see the types) so the
		// burst costs a handful of queries rather than several per image.
		artAccess := v1.NewLibraryAccessMemo(h.LibraryAccess)
		artRating := newArtworkRatingCache(h.ArtworkContentRating)
		r.Group(func(r chi.Router) {
			r.Use(h.Auth_mw.RequiredAllowQueryToken)
			r.Get("/artwork/*", func(w http.ResponseWriter, req *http.Request) {
				rel := strings.TrimPrefix(req.URL.Path, "/artwork/")
				clean := filepath.Clean(rel)
				if clean == "." || strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
					http.Error(w, "forbidden", http.StatusForbidden)
					return
				}
				// This route serves IMAGES. The path used to be constrained
				// only to "somewhere under a library scan path" — and media
				// files live under library scan paths, so
				// /artwork/Movies/Film/Film.mkv streamed the full movie bytes
				// through the artwork route: no watch limits, no rating gate
				// (the rating map only knows artwork paths, and its miss
				// fails open), full Range support. An extension allowlist
				// closes the class.
				if !artworkExtAllowed(clean) {
					http.NotFound(w, req)
					return
				}

				wParam, hParam := artworkResizeDims(req)

				claims := middleware.ClaimsFromContext(req.Context())
				// Read artwork through the same backend Resize uses so artwork
				// stored next to media in object storage is served too; defaults
				// to local FS when no store is wired.
				artStore := mediastore.Store(mediastore.Local{})
				if h.Artwork != nil {
					artStore = h.Artwork.Store()
				}
				for _, root := range h.ArtworkRoots() {
					artStore, artMgr := artStore, h.Artwork
					if root.Linked {
						if h.LinkedArt == nil || len(root.Paths) == 0 || !strings.HasPrefix(filepath.ToSlash(clean), "linked/"+root.LibraryID.String()+"/") {
							continue
						}
						// Resized ones stay with the picture, and go with it.
						artStore, artMgr = mediastore.Local{}, h.Artwork.LocalIn(filepath.Join(root.Paths[0], filepath.Dir(clean)))
					}
					for _, path := range root.Paths {
						abs := filepath.Join(path, clean)
						// A file, not a directory named poster.jpg. A linked
						// title's is looked for once the caller may have it.
						file, err := mediastore.StatFile(req.Context(), artStore, abs)
						if err != nil && !root.Linked {
							continue
						}
						// File exists; check whether the caller can see the
						// owning library. Fail-closed per ROOT but keep
						// scanning: scan paths can nest or collide (two
						// libraries sharing a parent directory), and the same
						// relative path may resolve under several roots. A
						// denial under the first matching root must not veto a
						// legitimate grant under another — returning early here
						// both leaked nested-library art through whichever root
						// iterated first AND 404'd art the caller was entitled
						// to when an inaccessible root shadowed it. 404 (never
						// 403) only after every candidate denies, so absence of
						// access stays indistinguishable from a missing file.
						if artAccess != nil && claims != nil {
							ok, err := artAccess.CanAccessLibrary(req.Context(), claims.UserID, root.LibraryID, claims.IsAdmin)
							if err != nil || !ok {
								continue
							}
						}
						// Content-rating ceiling. Library ACL gets the caller into
						// the library; this stops a restricted profile from pulling
						// the poster of an over-ceiling item by direct URL. Keyed by
						// the library-relative slash path (the form stored at scan
						// time).
						//
						// FAILS CLOSED. This used to serve whenever the lookup found
						// no row, which merged three very different cases into
						// "allowed": an unrated item (rank 4 — the MOST restrictive
						// everywhere else in the product), a path whose case differs
						// from the DB copy (routine on NTFS/APFS/SMB), and extra
						// artwork the item columns never reference (banner.jpg,
						// clearlogo.png, extrafanart/*, which Kodi and the arr apps
						// write as a matter of course). A capped profile could pull
						// any of those, plus use the 200/404 split as an existence
						// oracle over guessable directory names. The query now
						// returns '' for an unrated owner and matches case-
						// insensitively, so the only remaining miss is "no owning
						// item in this library at all" — which we now also refuse
						// for a capped caller, matching trickplay.go.
						rated := false
						if artRating != nil && claims != nil && claims.MaxContentRating != "" {
							rating, found := artRating.rating(req.Context(), root.LibraryID, filepath.ToSlash(clean))
							if !found {
								// Unknown provenance under a capped profile: treat as
								// unrated, i.e. most restrictive.
								rating = ""
							}
							// Any response a ceiling was evaluated against is a
							// per-user decision and must never be shared-cached.
							rated = true
							if !contentrating.IsAllowed(rating, claims.MaxContentRating) {
								continue
							}
						}
						// Label restriction: the same per-item rule, keyed by the
						// same path, and likewise a per-user decision.
						if lf := claims.LabelFilter(); lf.Active() {
							rated = true
							if h.ArtworkLabelsPermitted == nil ||
								!h.ArtworkLabelsPermitted(req.Context(), root.LibraryID, filepath.ToSlash(clean), lf) {
								continue
							}
						}
						if root.Linked {
							if err := h.LinkedArt(req.Context(), filepath.ToSlash(clean)); err != nil {
								h.Logger.DebugContext(req.Context(), "linked servers: no picture", "path", clean, "err", err)
								continue
							}
							// It is there now, or is a newer one than before.
							if file, err = mediastore.StatFile(req.Context(), artStore, abs); err != nil {
								continue
							}
						}
						// Shared-cacheability. A response may only be marked
						// `public` when it is the SAME for every caller who could
						// legitimately request it — byte-identity is not enough,
						// entitlement-identity is what matters.
						//
						// Two things used to get this wrong. `rated` was a property
						// of the CALLER (it was only ever set for a profile that has
						// a ceiling), so for an admin or any unrestricted adult it
						// was false even for rated art, and the reassuring comment
						// here — "rated art stays private regardless of the toggle" —
						// was simply untrue for the household's main accounts. And
						// the route enforces a per-library ACL, so art from a private
						// library is entitlement-dependent no matter what its rating
						// is, while `Vary: Authorization` named neither credential
						// this route actually accepts (the onscreen_at cookie or
						// ?token=). A CDN therefore stored an admin's fetch and
						// replayed it to a capped child, a revoked member, or an
						// anonymous client, none of whom ever reached the origin.
						shareable := !rated && !root.IsPrivate &&
							h.PublicAssetCache != nil && h.PublicAssetCache()
						// Serve resized variant if dimensions requested.
						resize := (wParam > 0 || hParam > 0) && artMgr != nil
						// A symbolic link planted under a library root can
						// point at any file the server can read, and the
						// extension check says nothing about its target:
						// Movies/X/fanart.jpg → /opt/onscreen/.env was
						// served verbatim as the "original". The original
						// goes out as it is only when the link stays inside
						// this library's roots or LIBRARY_LINK_ROOTS;
						// otherwise the file is decoded and re-encoded at
						// its own size, so anything but a real image is a
						// 404. (The resize path decodes anyway.)
						if !resize && !mediastore.StaysInRoots(artStore, abs, root.Paths) {
							h.Logger.Warn("artwork: link leaves the library roots; serving it re-encoded only",
								"path", abs)
							if artMgr == nil {
								http.NotFound(w, req)
								return
							}
							resize = true
						}
						cacheControl := artworkCacheControl(req.URL.Query(), resize, shareable)
						etag := artworkETag(abs, file, wParam, hParam, resize)
						if resize {
							// Success headers (image/jpeg, Cache-Control, ETag,
							// Vary when shareable) are committed on the first body
							// byte, so a resize that fails before writing gets a
							// no-store 404 instead of a cached empty 200. See
							// resizedArtworkWriter.
							rw := &resizedArtworkWriter{w: w, cacheControl: cacheControl, etag: etag, vary: shareable}
							if hasArtwork(req, etag) {
								rw.notModified()
								return
							}
							if err := artMgr.Resize(req.Context(), rw, abs, wParam, hParam); err != nil {
								// Client navigating off mid-resize is
								// normal traffic on a TV remote (scroll
								// past a card, swap rows, etc.) — log
								// at debug so the buffer surfaces real
								// resize failures instead of being
								// drowned in broken-pipe entries.
								if respond.IsClientGone(err) {
									h.Logger.Debug("artwork resize: client gone", "path", abs, "error", err)
								} else {
									h.Logger.Error("artwork resize failed", "path", abs, "error", err)
								}
								rw.fail(req)
							}
							return
						}
						if shareable {
							w.Header().Add("Vary", "Authorization")
							w.Header().Add("Vary", "Cookie")
						}
						w.Header().Set("Cache-Control", cacheControl)
						w.Header().Set("ETag", etag)
						w.Header().Set("Content-Type", artworkContentType(clean))
						// Extend (not clear) the write deadline: the server
						// default can cut off a large original on a slow
						// link, but an unbounded deadline lets a slow reader
						// hold the connection indefinitely.
						if rc := http.NewResponseController(w); rc != nil {
							_ = rc.SetWriteDeadline(time.Now().Add(artworkWriteTimeout))
						}
						// Serve through the media store (full Range support; 302 to
						// a presigned bucket URL when the backend can presign, never
						// to the unauthenticated CDN base). 15 min bounds that URL —
						// ample for an immediate client fetch.
						if err := mediastore.Serve(w, req, artStore, abs, filepath.Base(abs), 15*time.Minute); err != nil {
							if respond.IsClientGone(err) {
								h.Logger.Debug("artwork serve: client gone", "path", abs, "error", err)
							} else {
								h.Logger.Error("artwork serve failed", "path", abs, "error", err)
							}
							// Serve only fails before it writes. An empty 200 would
							// be kept for as long as the file stays the same.
							failArtwork(w, req)
						}
						return
					}
				}
				http.NotFound(w, req)
			})
		})
	}

	// ── Trickplay file server ────────────────────────────────────────────────
	// Serves sprite_NNN.jpg + index.vtt from the trickplay cache dir. Auth
	// required + per-library ACL enforced inside the handler — sprites can
	// leak adult-library thumbnails into a kids-restricted session otherwise.
	// Filenames are regex-whitelisted (index.vtt | sprite_NNN.jpg) to block
	// path traversal. index.bif (static segment, so chi routes it ahead of
	// {file}) is the Roku BIF cut from the same sprites on first request.
	//
	// Uses RequiredAllowQueryToken because sprites are loaded via CSS
	// background-image — no Authorization header support — and the Tauri
	// cross-origin client carries auth as `?token=<paseto>`. The Roku Video
	// node fetches the BIF the same way (asset token in ?token=).
	if h.Trickplay != nil {
		r.Group(func(r chi.Router) {
			r.Use(h.Auth_mw.RequiredAllowQueryToken)
			r.Get("/trickplay/{id}/index.bif", h.Trickplay.ServeBIF)
			r.Get("/trickplay/{id}/{file}", h.Trickplay.ServeFile)
		})
	}
	// Catch any /trickplay/* path that doesn't match {id}/{file} (e.g. encoded-slash
	// traversal probes that produce a single path segment). Return 400 so these
	// never fall through to the SvelteKit shell.
	r.Get("/trickplay/*", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "Bad Request", http.StatusBadRequest)
	})

	// ── Arr notification webhook (API-key auth, outside user auth) ───────────
	if h.Arr != nil {
		r.Route("/api/v1/arr", func(r chi.Router) {
			r.Use(middleware.MaxBytesBody(1 << 20))
			// This route sits outside every user-auth group, so it had no rate
			// limit at all; an admin-chosen short X-Api-Key was guessable online.
			r.Use(middleware.RateLimit(h.RateLimiter, middleware.ArrWebhookLimit,
				middleware.IPKey("ratelimit:arrwebhook")))
			r.Post("/webhook", h.Arr.Webhook)
		})
	}

	// ── OPDS catalog (/opds/) ────────────────────────────────────────────────
	// Book libraries for e-reader apps. OPDSRequired adds HTTP Basic with a
	// personal API key as the password (never the account password) to the
	// usual carriers; it is mounted nowhere else. Every route is a GET. The
	// cover route alone also takes the file-bound ?token= stream token the
	// feed puts on its links. See docs/opds.md.
	if h.OPDS != nil {
		r.Route("/opds", func(r chi.Router) {
			r.Use(middleware.RateLimit(h.RateLimiter, middleware.SessionLimit,
				middleware.IPKey("ratelimit:opds")))
			var failures middleware.FailureCounter
			if h.RateLimiter != nil {
				failures = h.RateLimiter
			}
			r.Group(func(r chi.Router) {
				r.Use(h.Auth_mw.OPDSRequired(failures, false))
				r.Get("/", h.OPDS.Root)
				r.Get("/recent", h.OPDS.Recent)
				r.Get("/search", h.OPDS.Search)
				r.Get("/opensearch.xml", h.OPDS.OpenSearch)
				r.Get("/libraries/{id}", h.OPDS.Library)
			})
			r.Group(func(r chi.Router) {
				r.Use(h.Auth_mw.OPDSRequired(failures, true))
				r.Get("/files/{fileId}/cover", h.OPDS.Cover)
			})
		})
	}

	// ── OnScreen native API (/api/v1/) ────────────────────────────────────────
	r.Route("/api/v1", func(r chi.Router) {
		// Limit request bodies to 1 MB to prevent memory exhaustion. The DB
		// restore endpoint is exempt — it streams a large dump and caps itself
		// — and so is the M3U import, whose 1 MB file plus multipart framing
		// would not fit; it caps its own body.
		r.Use(middleware.MaxBytesBody(1<<20, "/admin/restore", "/playlists/import"))
		// Public status endpoints — no rate limit, so each must stay cheap
		// without one: the settings they read come from settings.Service's
		// short in-process cache (publicReadKeys) and /setup/status reuses
		// a "users exist" answer (setupDoneTTL), so a flood costs no
		// primary-pool query or decrypt per request.
		r.Group(func(r chi.Router) {
			r.Get("/setup/status", h.Auth.SetupStatus)
			if h.Outpost != nil {
				r.Get("/outpost/status", h.Outpost.Status)
			}
			if h.Shelf != nil {
				r.Get("/outpost/hello", h.Shelf.Hello)
			}
			r.Get("/email/enabled", h.Email.Enabled)
			r.Get("/auth/forgot-password/enabled", h.PasswordReset.Enabled)
			if h.OIDCAuth != nil {
				r.Get("/auth/oidc/enabled", h.OIDCAuth.Enabled)
			}
			if h.SAMLAuth != nil {
				r.Get("/auth/saml/enabled", h.SAMLAuth.Enabled)
			}
			if h.LDAPAuth != nil {
				r.Get("/auth/ldap/enabled", h.LDAPAuth.Enabled)
			}
			if h.Capabilities != nil {
				r.Get("/system/capabilities", h.Capabilities.Get)
			}
		})

		// Auth endpoints — rate limited by IP.
		// Optional auth is applied so /auth/register can read admin claims
		// when an admin creates a new user after initial setup.
		r.Group(func(r chi.Router) {
			// A personal API key can't sign in, refresh or register: those
			// mint sessions, and a key must never be parlayed into one.
			r.Use(middleware.RefuseAPIKey)
			r.Use(h.Auth_mw.Optional)
			r.Use(middleware.RateLimit(h.RateLimiter, middleware.AuthLimit,
				middleware.IPKey("ratelimit:auth")))
			// IPKey buckets an IPv6 client on its /64; the /48 tier stops a
			// client rotating across the subnets of its own allocation.
			r.Use(middleware.RateLimit(h.RateLimiter, middleware.SiteTier(middleware.AuthLimit),
				middleware.IPSiteKey("ratelimit:auth48")))
			// Labels the sessions row a sign-in / refresh here creates or
			// rotates with the requesting device (signed-in devices list).
			r.Use(v1.CaptureSessionClient)
			r.Use(refuseOnOutpost(h.Outpost != nil))

			if h.Outpost != nil {
				r.Post("/outpost/connect", h.Outpost.Connect)
			}
			r.Post("/auth/login", h.Auth.Login)
			r.Post("/auth/refresh", h.Auth.Refresh)
			r.Post("/auth/register", h.Auth.Register)
			r.Post("/auth/forgot-password", h.PasswordReset.ForgotPassword)
			r.Post("/auth/reset-password", h.PasswordReset.ResetPassword)
			if h.Invite != nil {
				r.Post("/invites/accept", h.Invite.Accept)
			}

			// OIDC SSO flow (settings-driven).
			if h.OIDCAuth != nil {
				r.Get("/auth/oidc", h.OIDCAuth.Redirect)
				r.Get("/auth/oidc/callback", h.OIDCAuth.Callback)
			}
			// SAML 2.0 SP-initiated SSO (settings-driven). Login redirects
			// to the IdP; ACS receives the signed POST-back. Both are
			// rate-limited under the same IP bucket as the rest of /auth.
			if h.SAMLAuth != nil {
				r.Get("/auth/saml", h.SAMLAuth.Login)
				r.Post("/auth/saml/acs", h.SAMLAuth.ACS)
			}
			if h.LDAPAuth != nil {
				r.Post("/auth/ldap/login", h.LDAPAuth.Login)
			}

			// Second step of a two-factor login: exchanges the challenge
			// token + code for a token pair. Public (no session yet) and
			// IP-rate-limited under the same /auth bucket as login so a
			// stolen challenge token can't be brute-forced for codes.
			if h.TOTP != nil {
				r.Post("/auth/totp/verify", h.TOTP.Verify)
			}
		})

		// SAML SP metadata is public so the IdP admin can register us — XML,
		// no auth required. Rate-limited per IP in its own AuthLimit bucket
		// (not the sign-in one): serving it builds the SAML middleware, which
		// fetches the IdP's metadata whenever the cached build is stale or
		// failed, so an unthrottled anonymous route was an outbound-fetch
		// amplifier while the SAML setup is broken. An IdP that polls SP
		// metadata does so a few times a day.
		if h.SAMLAuth != nil {
			r.Group(func(r chi.Router) {
				r.Use(middleware.RateLimit(h.RateLimiter, middleware.AuthLimit,
					middleware.IPKey("ratelimit:samlmeta")))
				r.Get("/auth/saml/metadata", h.SAMLAuth.Metadata)
			})
		}

		// Logout — NOT in AuthLimit's brute-force bucket. It verifies nothing
		// guessable (it only revokes the refresh token it is handed), and
		// sharing the 10/min bucket meant a household that had just logged in
		// or refreshed a few times got a 429 here: the SPA still showed
		// "signed out" but the server never deleted the session or bumped the
		// epoch. Its own per-IP bucket at the general session rate still caps
		// a flood of DB lookups.
		r.Group(func(r chi.Router) {
			r.Use(middleware.RateLimit(h.RateLimiter, middleware.SessionLimit,
				middleware.IPKey("ratelimit:logout")))
			// Optional: logout only bumps the user's session epoch (cutting
			// every device) when the signing-out device holds a pre-sid token;
			// otherwise deleting its session is enough. Never a 401 here.
			r.Use(h.Auth_mw.Optional)
			r.Post("/auth/logout", h.Auth.Logout)
		})

		// Native client device pairing — no user auth (the device_token
		// itself serves as a one-shot credential for poll). In its OWN
		// rate bucket, NOT AuthLimit's: the TV polls every 5 s (12/min)
		// for as long as the PIN is on screen, which alone exceeded
		// AuthLimit's 10/min — the household IP's login budget sat at
		// zero while any TV showed a pairing code, 429ing the very
		// phone that was trying to claim it. Polling isn't a
		// brute-force surface (the PIN claim runs on the authenticated
		// web session), so the wider bucket gives up nothing.
		if h.Pair != nil {
			r.Group(func(r chi.Router) {
				r.Use(middleware.RateLimit(h.RateLimiter, middleware.PairLimit,
					middleware.IPKey("ratelimit:pair")))
				r.Use(middleware.RateLimit(h.RateLimiter, middleware.SiteTier(middleware.PairLimit),
					middleware.IPSiteKey("ratelimit:pair48")))
				// The poll that redeems a claimed PIN mints the TV's session.
				r.Use(v1.CaptureSessionClient)
				// Each code holds a PIN for 10 minutes: cap how many one
				// prefix (and the server) can hold, not just the request rate.
				r.With(middleware.PairCodeGuard(h.RateLimiter, middleware.DefaultPairCodeLimits)).
					Post("/auth/pair/code", h.Pair.CreateCode)
				r.Get("/auth/pair/poll", h.Pair.Poll)
			})
		}

		// Digest email unsubscribe link — no sign-in; the HMAC-signed token
		// in the link is the credential and can only turn that user's digest
		// off. GET shows a confirm page, POST (the button, or a mail client's
		// RFC 8058 one-click) unsubscribes.
		if h.Digest != nil {
			r.Group(func(r chi.Router) {
				r.Use(middleware.RateLimit(h.RateLimiter, middleware.DigestUnsubscribeLimit,
					middleware.IPKey("ratelimit:digestunsub")))
				r.Get("/digest/unsubscribe", h.Digest.Unsubscribe)
				r.Post("/digest/unsubscribe", h.Digest.Unsubscribe)
			})
		}

		// SSE notification stream — sibling to the authenticated API
		// group below so it gets RequiredAllowQueryToken instead of
		// Required. EventSource can't carry an Authorization header
		// and cookies don't survive cross-origin from the Tauri
		// webview, so a `?token=<paseto>` query param is the only
		// usable carrier. Same trade-off as artwork: log/Referer
		// leaks scoped to the stream endpoint, regular API still
		// requires Bearer/cookie.
		if h.Notifications != nil {
			r.Group(func(r chi.Router) {
				r.Use(h.Auth_mw.RequiredAllowQueryToken)
				r.Get("/notifications/stream", h.Notifications.Stream)
			})
		}

		// Asset-style GETs that players / <img> load WITHOUT an
		// Authorization header — Live TV HLS (hls.js / ExoPlayer / AVPlay
		// segment fetches) and photo images (Poster / <img>). Same
		// RequiredAllowQueryToken posture as artwork / trickplay / SSE:
		// browsers ride the cookie, native clients send the asset token
		// via ?token=, and the general access token is rejected in a URL.
		// The handlers still enforce their own gates (Live TV = any
		// authenticated user; photo image = the caller's library ACL +
		// content-rating ceiling carried in the token claims). Kept out of
		// the Required group below so the query-token carrier is accepted —
		// without this, cross-origin players got a silent 401 on segments.
		//
		// Static (pre-encoded) ABR ladder. Authorizes per-request via
		// staticFileAccess (library ACL + content-rating ceiling), so it
		// rides the same query-token middleware as the other asset GETs —
		// behind TokenURLCORS, since a cast's receiver reads the ladder with
		// XHR from Google's origin (see TokenURLCORS). Segments a signed
		// object-storage/CDN URL serves need that bucket's own CORS rule.
		if h.NativeTranscode != nil {
			r.Group(func(r chi.Router) {
				r.Use(middleware.TokenURLCORS)
				r.Options("/transcode/static/{fileID}/master.m3u8", http.NotFound)
				r.Options("/transcode/static/{fileID}/{rung}/index.m3u8", http.NotFound)
				r.Options("/transcode/static/{fileID}/{rung}/seg/{name}", http.NotFound)
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.RequiredAllowQueryToken)
					r.Get("/transcode/static/{fileID}/master.m3u8", h.NativeTranscode.StaticMaster)
					r.Get("/transcode/static/{fileID}/{rung}/index.m3u8", h.NativeTranscode.StaticRung)
					r.Get("/transcode/static/{fileID}/{rung}/seg/{name}", h.NativeTranscode.StaticSegment)
				})
			})
		}
		r.Group(func(r chi.Router) {
			r.Use(h.Auth_mw.RequiredAllowQueryToken)
			if h.LiveTV != nil {
				r.Get("/tv/channels/{id}/stream.m3u8", h.LiveTV.StreamPlaylist)
				r.Get("/tv/channels/{id}/segments/{name}", h.LiveTV.StreamSegment)
			}
			if h.Photos != nil {
				r.Get("/items/{id}/image", h.Photos.Image)
			}
			// A manual collection's uploaded cover (<img> loads it); the
			// handler applies the collection's visibility rule.
			if h.Collections != nil {
				r.Get("/collections/{id}/poster", h.Collections.Poster)
			}
			// Trickplay alias: the Tizen and webOS clients fetch the VTT at
			// /api/v1/items/{id}/trickplay/index.vtt (Bearer) and sprites at
			// /api/v1/items/{id}/trickplay/sprite_NNN.jpg (?token= asset token).
			// Same handler, same RequiredAllowQueryToken posture, same item ACL
			// + rating ceiling as the canonical /trickplay/{id}/{file}; the
			// VTT's relative sprite names resolve under this path too.
			if h.Trickplay != nil {
				r.Get("/items/{id}/trickplay/index.bif", h.Trickplay.ServeBIF)
				r.Get("/items/{id}/trickplay/{file}", h.Trickplay.ServeFile)
			}
			// A ready converted download. The browser fetches it through a
			// plain link (save-as), so the cookie or an asset ?token= has to
			// authenticate it; the handler checks the job is the caller's and
			// re-applies the item gates + bitrate limit.
			if h.Downloads != nil {
				r.Get("/downloads/{job}/file", h.Downloads.File)
			}
		})

		// Stopping a transcode session: the user's credential (owner, or an
		// admin moderating), or with none at all the session's own segment
		// token in ?token= — the proof every playlist and segment fetch of
		// the session already uses. Players that can't send a bearer on
		// this call (the Roku channel through 1.1) end their sessions this
		// way instead of leaving ffmpeg to the idle sweep. Same session
		// rate limit as the authenticated group (keyed per IP without a
		// session).
		if h.NativeTranscode != nil {
			r.Group(func(r chi.Router) {
				r.Use(h.Auth_mw.RequiredOrQueryCapability)
				r.Use(middleware.RateLimit(h.RateLimiter, middleware.SessionLimit,
					middleware.SessionKey("ratelimit:session")))
				r.Delete("/transcode/sessions/{sid}", h.NativeTranscode.Stop)
			})
		}

		// Authenticated API — require valid token, rate limit by session.
		r.Group(func(r chi.Router) {
			r.Use(h.Auth_mw.Required)
			// view_as runs after Required so claims are populated, and
			// before any handler so the substitution is invisible to
			// downstream code (handlers see exactly what the target
			// user would see).
			if h.Impersonate != nil {
				r.Use(h.Auth_mw.ViewAs(h.Impersonate, h.ViewAsAuditor))
			}
			r.Use(refuseLinked(h.Linked, h.LibraryAccess, h.Kept, h.Logger))
			r.Use(refuseOnOutpost(h.Outpost != nil))
			r.Use(middleware.RateLimit(h.RateLimiter, middleware.SessionLimit,
				middleware.SessionKey("ratelimit:session")))
			if h.Shelf != nil {
				r.Use(h.Shelf.NoteDevice)
			}

			// TOTP / 2FA self-management (the verify step lives in the
			// public auth group above). Setup stages a secret, activate
			// confirms + returns recovery codes, disable turns it off.
			if h.TOTP != nil {
				r.Group(func(r chi.Router) {
					r.Use(middleware.RefuseAPIKey)
					r.Get("/auth/totp/status", h.TOTP.Status)
					r.Post("/auth/totp/setup", h.TOTP.Setup)
					r.Post("/auth/totp/activate", h.TOTP.Activate)
					r.Post("/auth/totp/disable", h.TOTP.Disable)
				})
			}

			if h.Shelf != nil {
				r.Get("/outpost/shelf", h.Shelf.Get)
				r.Put("/outpost/rules", h.Shelf.SetRules)
				r.Get("/outpost/titles/{id}", h.Shelf.Title)
				r.Put("/outpost/pins/{id}", h.Shelf.Pin)
				r.Delete("/outpost/pins/{id}", h.Shelf.Unpin)
				r.Delete("/outpost/pins/playlists/{id}", h.Shelf.UnpinPlaylist)
				r.Delete("/outpost/unpicked", h.Shelf.UnpinRest)
				r.Patch("/outpost/devices/{id}", h.Shelf.LabelDevice)
				r.Delete("/outpost/devices/{id}", h.Shelf.ForgetDevice)
				r.Put("/outpost/main", h.Shelf.SetMain)
				r.Delete("/outpost/main", h.Shelf.Disconnect)
				r.Post("/outpost/disk", h.Shelf.NewDisk)
			}
			if h.OutpostHome != nil {
				r.Get("/outposts/home", h.OutpostHome.Get)
				r.Post("/outposts/{id}/missed", h.OutpostHome.Missed)
			}
			if h.OutpostPins != nil {
				r.Get("/outposts", h.OutpostPins.Mine)
				r.Put("/outposts/{id}/pins/{kind}/{what}", h.OutpostPins.Pin)
				r.Delete("/outposts/{id}/pins/{kind}/{what}", h.OutpostPins.Unpin)
			}

			// Libraries — reads are open to all authenticated users.
			r.Get("/libraries", h.Library.List)
			r.Get("/libraries/{id}", h.Library.Get)
			r.Get("/libraries/{id}/items", h.Library.Items)
			r.Get("/libraries/{id}/items/letters", h.Library.ItemLetters)
			r.Get("/libraries/{id}/items/position", h.Library.ItemPosition)
			r.Get("/libraries/{id}/random", h.Library.Random)
			r.Get("/libraries/{id}/genres", h.Library.Genres)
			r.Get("/libraries/{id}/years", h.Library.Years)
			r.Get("/libraries/{id}/event-collections", h.Library.EventCollections)

			// Library mutations — admin only.
			r.Group(func(r chi.Router) {
				r.Use(h.Auth_mw.AdminRequired)
				r.Post("/libraries", h.Library.Create)
				r.Patch("/libraries/{id}", h.Library.Update)
				r.Delete("/libraries/{id}", h.Library.Delete)
				r.Post("/libraries/{id}/scan", h.Library.Refresh)
				r.Post("/libraries/{id}/detect-intros", h.Library.DetectIntros)
				// Seek-bar thumbnail (trickplay) generation per library.
				if h.Trickplay != nil {
					r.Post("/libraries/{id}/trickplay/generate", h.Trickplay.GenerateLibrary)
					r.Get("/libraries/{id}/trickplay/status", h.Trickplay.LibraryStatus)
				}
			})

			// Webhooks — admin only.
			r.Group(func(r chi.Router) {
				r.Use(h.Auth_mw.AdminRequired)
				r.Get("/webhooks", h.Webhook.List)
				r.Post("/webhooks", h.Webhook.Create)
				r.Patch("/webhooks/{id}", h.Webhook.Update)
				r.Delete("/webhooks/{id}", h.Webhook.Delete)
				r.Post("/webhooks/{id}/test", h.Webhook.Test)
			})

			// User profile — PIN management + user switching + preferences.
			if h.User != nil {
				// Account security: deleting the account and its PIN are
				// out of an API key's reach.
				r.With(middleware.RefuseAPIKey).Delete("/users/me", h.User.DeleteSelf)
				r.With(middleware.RefuseAPIKey).Put("/users/me/password", h.User.ChangePassword)
				r.Get("/users/me/preferences", h.User.GetPreferences)
				r.Put("/users/me/preferences", h.User.SetPreferences)
				r.Put("/users/me/hub-layout", h.User.SetHubLayout)
				r.Put("/users/me/ui-language", h.User.SetUILanguage)
				r.Put("/users/me/quality-profile", h.User.SetQualityProfile)
				// The caller's own stats (My stats) and Year in review.
				if h.UserStats != nil {
					r.Get("/users/me/stats", h.UserStats.Stats)
					r.Get("/users/me/year-in-review", h.UserStats.YearInReview)
				}
				// The caller's digest email opt-in.
				if h.Digest != nil {
					r.Get("/users/me/digest", h.Digest.GetMine)
					r.Put("/users/me/digest", h.Digest.SetMine)
				}
				// Signed-in devices: list the caller's sign-ins, sign one out,
				// or sign out everywhere else.
				if h.UserSessions != nil {
					r.Group(func(r chi.Router) {
						r.Use(middleware.RefuseAPIKey)
						r.Get("/users/me/sessions", h.UserSessions.ListMine)
						r.Delete("/users/me/sessions", h.UserSessions.RevokeOthers)
						r.Delete("/users/me/sessions/{id}", h.UserSessions.RevokeMine)
					})
				}
				r.Get("/users/switchable", h.User.ListSwitchable)
				// Tight per-session cap on top of the handler's per-target
				// lockout — bounds how fast one caller can sweep PINs across
				// many targets. PIN switching mints a session for another
				// profile, so no API key.
				r.With(middleware.RefuseAPIKey,
					middleware.RateLimit(h.RateLimiter, middleware.AuthLimit, middleware.SessionKey("pinswitch"))).
					Post("/auth/pin-switch", h.User.PINSwitch)
			}

			// Personal API keys. Managing keys needs a signed-in session:
			// a key can neither mint more keys nor revoke its siblings.
			if h.APIKeys != nil {
				r.Group(func(r chi.Router) {
					r.Use(middleware.RefuseAPIKey)
					r.Get("/users/me/api-keys", h.APIKeys.ListMine)
					r.Post("/users/me/api-keys", h.APIKeys.CreateMine)
					r.Delete("/users/me/api-keys/{id}", h.APIKeys.DeleteMine)
					r.Group(func(r chi.Router) {
						r.Use(h.Auth_mw.AdminRequired)
						r.Get("/admin/api-keys", h.APIKeys.AdminList)
						r.Delete("/admin/api-keys/{id}", h.APIKeys.AdminDelete)
					})
				})
			}

			// "Download my data". Account data: a signed-in session only, never
			// an API key. A small bucket, since each export pages through the
			// whole watch history. Admins can export anyone (data requests).
			if h.UserExport != nil {
				r.Group(func(r chi.Router) {
					r.Use(middleware.RefuseAPIKey)
					r.Use(middleware.RateLimit(h.RateLimiter, userExportLimit,
						middleware.SessionKey("ratelimit:user_export")))
					r.Post("/users/me/export", h.UserExport.ExportMine)
					r.With(h.Auth_mw.AdminRequired).Post("/users/{id}/export", h.UserExport.ExportUser)
				})
			}

			// External scrobbling — per-user ListenBrainz / Last.fm / Trakt
			// account links. The Last.fm and Trakt link calls reach the
			// service under the operator's API credentials, so they get their
			// own bucket.
			if h.Scrobble != nil {
				r.Get("/users/me/scrobble", h.Scrobble.GetStatus)
				r.Put("/users/me/scrobble/listenbrainz", h.Scrobble.SetListenBrainz)
				r.Delete("/users/me/scrobble/lastfm", h.Scrobble.UnlinkLastFM)
				r.Delete("/users/me/scrobble/trakt", h.Scrobble.UnlinkTrakt)
				r.Group(func(r chi.Router) {
					r.Use(middleware.RateLimit(h.RateLimiter, middleware.ScrobbleLinkLimit, middleware.SessionKey("scrobblelink")))
					r.Post("/users/me/scrobble/lastfm/link", h.Scrobble.StartLastFMLink)
					r.Post("/users/me/scrobble/lastfm/link/complete", h.Scrobble.CompleteLastFMLink)
					r.Post("/users/me/scrobble/trakt/link", h.Scrobble.StartTraktLink)
					r.Post("/users/me/scrobble/trakt/link/complete", h.Scrobble.CompleteTraktLink)
				})
			}

			// Parental watch limits — the caller's own policy + today's
			// usage + currently-allowed state (admin sets it below).
			if h.WatchLimit != nil {
				r.Get("/users/me/watch-limit", h.WatchLimit.Get)
			}

			// Native client device pairing — claim binds a PIN to the
			// browser-authenticated user, authorising the waiting device.
			if h.Pair != nil {
				// Claiming a PIN signs a new device in as the caller, so it
				// takes a signed-in session, never an API key.
				// Rate-limit PIN-claim guessing (6-digit code) per session.
				r.With(middleware.RefuseAPIKey,
					middleware.RateLimit(h.RateLimiter, middleware.AuthLimit, middleware.SessionKey("pairclaim"))).
					Post("/auth/pair/claim", h.Pair.Claim)
				// Attestation read for the confirmation screen: what device
				// asked for this PIN. Its own bucket of the same size: the pair
				// page looks the code up before every Authorise, so sharing the
				// claim's bucket spent it twice per pairing and a user who
				// mistyped a few codes was refused the claim itself. The lookup
				// also answers "does this PIN exist", so per-session guessing
				// is bounded at twice the claim rate, still far below what
				// covering the 10^6-PIN space would take.
				r.With(middleware.RefuseAPIKey,
					middleware.RateLimit(h.RateLimiter, middleware.AuthLimit, middleware.SessionKey("pairpending"))).
					Get("/auth/pair/pending", h.Pair.Pending)
			}

			// Notifications.
			if h.Notifications != nil {
				r.Get("/notifications", h.Notifications.List)
				r.Get("/notifications/unread-count", h.Notifications.UnreadCount)
				r.Post("/notifications/{id}/read", h.Notifications.MarkRead)
				r.Post("/notifications/read-all", h.Notifications.MarkAllRead)
				// SSE stream is wired in a separate top-level group
				// below — chi stacks middleware, so a sub-group here
				// would run Required first and 401 before our query-
				// token variant got a chance.
			}

			// User admin management — admin only.
			if h.User != nil {
				r.Group(func(r chi.Router) {
					r.Use(middleware.RefuseAPIKey)
					r.Use(h.Auth_mw.AdminRequired)
					r.Get("/users", h.User.ListUsers)
					r.Delete("/users/{id}", h.User.DeleteUser)
					r.Patch("/users/{id}", h.User.SetAdmin)
					r.Put("/users/{id}/password", h.User.ResetPassword)
					r.Put("/users/{id}/content-rating", h.User.SetContentRating)
					r.Put("/users/{id}/label-restrictions", h.User.SetLabelRestrictions)
					r.Get("/users/{id}/streaming-limits", h.User.GetStreamingLimits)
					r.Put("/users/{id}/streaming-limits", h.User.SetStreamingLimits)
					r.Put("/users/{id}/request-permissions", h.User.SetRequestPermissions)
					if h.UserSessions != nil {
						r.Get("/users/{id}/sessions", h.UserSessions.ListForUser)
						r.Delete("/users/{id}/sessions", h.UserSessions.RevokeAllForUser)
						r.Delete("/users/{id}/sessions/{sid}", h.UserSessions.RevokeForUser)
					}
					if h.WatchLimit != nil {
						r.Get("/users/{id}/watch-limit", h.WatchLimit.GetForUser)
						r.Put("/users/{id}/watch-limit", h.WatchLimit.Set)
					}
					r.Get("/users/{id}/libraries", h.User.GetUserLibraries)
					r.Put("/users/{id}/libraries", h.User.SetUserLibraries)
					// Reset another account's two-factor (with the acting
					// admin's password step-up).
					if h.TOTP != nil {
						r.Post("/users/{id}/totp/reset", h.TOTP.AdminReset)
					}
				})
			}

			// Filesystem browser — admin only (exposes server directory structure).
			if h.FS != nil {
				r.Group(func(r chi.Router) {
					// Browsing opens the path, and a UNC path makes a Windows
					// server authenticate to that host: a cross-site link
					// must not be able to drive it with an admin's cookie.
					r.Use(middleware.SameOriginCookieRead)
					r.Use(h.Auth_mw.AdminRequired)
					r.Get("/fs/browse", h.FS.Browse)
				})
			}

			// Server-wide settings — admin only.
			if h.Settings != nil {
				r.Group(func(r chi.Router) {
					// Server settings hold the sign-in configuration (SSO,
					// LDAP, SMTP) and the worker credentials: not for keys.
					r.Use(middleware.RefuseAPIKey)
					r.Use(h.Auth_mw.AdminRequired)
					r.Get("/settings", h.Settings.Get)
					r.Patch("/settings", h.Settings.Update)
					r.Get("/settings/encoders", h.Settings.GetEncoders)
					r.Get("/settings/workers", h.Settings.GetWorkers)
					r.Get("/settings/fleet", h.Settings.GetFleet)
					r.Put("/settings/fleet", h.Settings.UpdateFleet)
					r.Post("/settings/worker-credentials", h.Settings.WorkerCredentials)
					r.Get("/settings/dvr", h.Settings.GetDVR)
					r.Put("/settings/dvr", h.Settings.UpdateDVR)
					if h.Digest != nil {
						r.Get("/settings/digest", h.Digest.GetSettings)
						r.Put("/settings/digest", h.Digest.UpdateSettings)
						r.Post("/settings/digest/test", h.Digest.SendTest)
					}
					r.Get("/settings/transcode-config", h.Settings.GetTranscodeConfig)
					r.Put("/settings/transcode-config", h.Settings.UpdateTranscodeConfig)
					r.Get("/settings/storage", h.Settings.GetStorage)
					r.Put("/settings/storage", h.Settings.UpdateStorage)
					r.Post("/settings/storage/test", h.Settings.TestStorage)
					r.Get("/settings/system", h.Settings.GetSystem)
					r.Put("/settings/system", h.Settings.UpdateSystem)
					r.Get("/settings/tls", h.Settings.GetTLS)
					r.Put("/settings/tls", h.Settings.UpdateTLS)
					r.Get("/settings/nodes", h.Settings.GetNodes)
					r.Get("/settings/node/{nodeID}", h.Settings.GetNode)
					r.Put("/settings/node/{nodeID}", h.Settings.UpdateNode)
					r.Delete("/settings/node/{nodeID}", h.Settings.DeleteNode)
				})
			}

			// Optimized versions — admin only. Each request can queue an
			// encode per item of a whole library; the queue shares the
			// converted-download runner and its transcode slots.
			if h.Optimize != nil {
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					r.Get("/optimize/profiles", h.Optimize.Profiles)
					r.Post("/optimize", h.Optimize.Create)
					r.Get("/optimize/jobs", h.Optimize.ListJobs)
					r.Get("/optimize/jobs/{id}", h.Optimize.GetJob)
					r.Delete("/optimize/jobs/{id}", h.Optimize.Delete)
				})
			}

			// Remote access (automatic router port mapping) — admin only,
			// not for API keys: turning it on exposes the server to the
			// internet.
			if h.RemoteAccess != nil {
				r.Group(func(r chi.Router) {
					r.Use(middleware.RefuseAPIKey)
					r.Use(h.Auth_mw.AdminRequired)
					r.Get("/settings/remote-access", h.RemoteAccess.Get)
					r.Put("/settings/remote-access", h.RemoteAccess.Update)
				})
			}

			// Linked servers — admin only, not for API keys: a link lets
			// another household's server in.
			if h.Links != nil {
				r.Group(func(r chi.Router) {
					r.Use(middleware.RefuseAPIKey)
					r.Use(h.Auth_mw.AdminRequired)
					r.Get("/admin/links", h.Links.Get)
					r.Put("/admin/links/settings", h.Links.UpdateSettings)
					r.Post("/admin/links/invites", h.Links.CreateInvite)
					r.Delete("/admin/links/invites/{id}", h.Links.DeleteInvite)
					r.Post("/admin/links/accept", h.Links.Accept)
					r.Post("/admin/links/{id}/approve", h.Links.Approve)
					r.Patch("/admin/links/{id}", h.Links.Update)
					r.Delete("/admin/links/{id}", h.Links.Delete)
					r.Get("/admin/links/{id}/sharing", h.Links.Sharing)
					r.Put("/admin/links/{id}/shares", h.Links.UpdateShares)
					r.Post("/admin/links/{id}/libraries", h.Links.AddLibrary)
					r.Get("/admin/outposts", h.Links.Outposts)
					r.Post("/admin/outposts/codes", h.Links.CreateSetupCode)
					r.Put("/admin/outposts/speed", h.Links.SetOutpostSpeed)
					r.Delete("/admin/outposts/codes/{id}", h.Links.DeleteInvite)
					r.Patch("/admin/outposts/{id}", h.Links.UpdateOutpost)
					r.Delete("/admin/outposts/{id}", h.Links.DeleteOutpost)
				})
			}

			// Automatic subtitle download — admin only: the server-wide
			// setting and the per-library overrides.
			if h.SubtitleAuto != nil {
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					r.Get("/settings/subtitle-auto-download", h.SubtitleAuto.GetSettings)
					r.Put("/settings/subtitle-auto-download", h.SubtitleAuto.UpdateSettings)
					r.Get("/libraries/{id}/subtitle-auto-download", h.SubtitleAuto.GetLibrary)
					r.Put("/libraries/{id}/subtitle-auto-download", h.SubtitleAuto.UpdateLibrary)
				})
			}

			// Photo libraries — admin only: per-library photo options (RAW +
			// JPEG pairing) and deleting face data.
			if h.PhotoPeople != nil {
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					r.Get("/libraries/{id}/photo-settings", h.PhotoPeople.GetSettings)
					r.Put("/libraries/{id}/photo-settings", h.PhotoPeople.UpdateSettings)
					r.Delete("/admin/photos/face-data", h.PhotoPeople.DeleteFaceData)
				})
			}

			// Maintenance — admin only one-shot operations (metadata re-probe).
			if h.Maintenance != nil {
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					r.Post("/maintenance/reprobe-metadata", h.Maintenance.ReprobeMetadata)
				})
			}

			// Notification agents — admin only. Outbound Discord / Telegram /
			// ntfy / Gotify / email channels; secrets are write-only.
			if h.NotificationAgents != nil {
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					r.Get("/admin/notification-agents", h.NotificationAgents.List)
					r.Post("/admin/notification-agents", h.NotificationAgents.Create)
					r.Get("/admin/notification-agents/events", h.NotificationAgents.Events)
					r.Patch("/admin/notification-agents/{id}", h.NotificationAgents.Update)
					r.Delete("/admin/notification-agents/{id}", h.NotificationAgents.Delete)
					r.Post("/admin/notification-agents/{id}/test", h.NotificationAgents.Test)
				})
			}

			// Plugins — admin only. Outbound MCP plugin registrations.
			if h.Plugins != nil {
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					r.Get("/admin/plugins", h.Plugins.List)
					r.Post("/admin/plugins", h.Plugins.Create)
					r.Patch("/admin/plugins/{id}", h.Plugins.Update)
					r.Delete("/admin/plugins/{id}", h.Plugins.Delete)
					r.Post("/admin/plugins/{id}/test", h.Plugins.Test)
				})
			}

			// Backup / restore — admin only.
			if h.Backup != nil {
				r.Group(func(r chi.Router) {
					// A backup holds every credential hash on the server.
					r.Use(middleware.RefuseAPIKey)
					r.Use(h.Auth_mw.AdminRequired)
					// The download takes a one-time ticket from the
					// password step-up (POST /admin/backup/ticket).
					r.Post("/admin/backup/ticket", h.Backup.DownloadTicket)
					r.Get("/admin/backup", h.Backup.Download)
					r.Post("/admin/restore", h.Backup.Restore)
				})
			}

			// Server logs — admin only. Reads from the in-process
			// ring buffer attached to slog at boot.
			if h.Logs != nil {
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					r.Get("/admin/logs", h.Logs.List)
				})
			}

			// Runtime diagnostics — admin only. JSON snapshot for
			// at-a-glance leak detection + the standard pprof tree
			// so `go tool pprof` works against the public API
			// without a tunnel to the metrics port.
			if h.Debug != nil {
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					r.Get("/admin/debug/runtime", h.Debug.Runtime)
					r.Get("/admin/debug/pprof/", h.Debug.Pprof)
					// pprof.Index walks /debug/pprof/<name> via the
					// last URL segment, so the wildcard route covers
					// heap / goroutine / allocs / block / mutex /
					// threadcreate without per-name handlers.
					r.Get("/admin/debug/pprof/{name}", h.Debug.Pprof)
					r.Get("/admin/debug/pprof/cmdline", h.Debug.PprofCmdline)
					r.Get("/admin/debug/pprof/profile", h.Debug.PprofProfile)
					r.Get("/admin/debug/pprof/symbol", h.Debug.PprofSymbol)
					r.Post("/admin/debug/pprof/symbol", h.Debug.PprofSymbol)
					r.Get("/admin/debug/pprof/trace", h.Debug.PprofTrace)
					r.Get("/admin/debug/explain/{name}", h.Debug.Explain)
				})
			}

			// Bulk item admin — recovery tools that operate across the
			// library rather than on a single item. Admin only.
			if h.ItemsAdmin != nil {
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					r.Get("/admin/items/unmatched", h.ItemsAdmin.ListUnmatched)
					r.Get("/admin/items/missing-art", h.ItemsAdmin.ListMissingArt)
				})
			}

			// Scheduled tasks — admin only.
			if h.Tasks != nil {
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					r.Get("/admin/tasks", h.Tasks.List)
					// Creating, changing or running a task is refused a
					// personal API key: a backup_database task writes the
					// same dump /admin/backup refuses a key, to a directory
					// the caller picks.
					r.With(middleware.RefuseAPIKey).Post("/admin/tasks", h.Tasks.Create)
					r.Get("/admin/tasks/types", h.Tasks.ListTypes)
					r.Get("/admin/tasks/{id}", h.Tasks.Get)
					r.With(middleware.RefuseAPIKey).Patch("/admin/tasks/{id}", h.Tasks.Update)
					r.Delete("/admin/tasks/{id}", h.Tasks.Delete)
					r.With(middleware.RefuseAPIKey).Post("/admin/tasks/{id}/run", h.Tasks.RunNow)
					r.Get("/admin/tasks/{id}/runs", h.Tasks.Runs)
				})
			}

			// Email test — admin only.
			if h.Email != nil {
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					r.Post("/email/test", h.Email.SendTest)
				})
			}

			// Invites — admin only.
			if h.Invite != nil {
				r.Group(func(r chi.Router) {
					// Invites create accounts: user administration.
					r.Use(middleware.RefuseAPIKey)
					r.Use(h.Auth_mw.AdminRequired)
					r.Post("/invites", h.Invite.Create)
					r.Get("/invites", h.Invite.List)
					r.Delete("/invites/{id}", h.Invite.Delete)
				})
			}

			// Analytics — admin only.
			if h.Analytics != nil {
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					r.Get("/analytics", h.Analytics.Get)
				})
			}

			// Audit log — admin only.
			if h.Audit != nil {
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					r.Get("/audit", h.Audit.List)
				})
			}

			// Arr-services admin CRUD + probe — admin only.
			if h.ArrServices != nil {
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					r.Get("/admin/arr-services", h.ArrServices.List)
					r.Post("/admin/arr-services", h.ArrServices.Create)
					r.Post("/admin/arr-services/probe", h.ArrServices.Probe)
					r.Get("/admin/arr-services/{id}", h.ArrServices.Get)
					r.Patch("/admin/arr-services/{id}", h.ArrServices.Update)
					r.Delete("/admin/arr-services/{id}", h.ArrServices.Delete)
					r.Post("/admin/arr-services/{id}/set-default", h.ArrServices.SetDefault)
					// Reachability, the instance's own health checks, disk
					// space behind its root folders, queue size.
					r.Get("/admin/arr-services/{id}/health", h.ArrServices.Health)
				})
			}

			// Podcast feed subscriptions — admin only. Subscribing makes the
			// server fetch the feed hourly and write episodes into a library.
			if h.Podcasts != nil {
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					r.Get("/admin/podcast-feeds", h.Podcasts.List)
					r.Post("/admin/podcast-feeds", h.Podcasts.Create)
					r.Get("/admin/podcast-feeds/{id}", h.Podcasts.Get)
					r.Patch("/admin/podcast-feeds/{id}", h.Podcasts.Update)
					r.Delete("/admin/podcast-feeds/{id}", h.Podcasts.Delete)
					r.Post("/admin/podcast-feeds/{id}/refresh", h.Podcasts.Refresh)
					r.Get("/admin/podcast-feeds/{id}/episodes", h.Podcasts.Episodes)
					r.Post("/admin/podcast-episodes/{id}/download", h.Podcasts.DownloadEpisode)
					r.Delete("/admin/podcast-episodes/{id}/download", h.Podcasts.DeleteEpisodeDownload)
				})
			}

			// Imports from another media server — admin only. A run reads the
			// old server with an admin-supplied token and writes every mapped
			// user's watch state.
			if h.Imports != nil {
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					r.Post("/admin/imports/connect", h.Imports.Connect)
					r.Get("/admin/imports", h.Imports.List)
					r.Post("/admin/imports", h.Imports.Start)
					r.Get("/admin/imports/{id}", h.Imports.Get)
					r.Post("/admin/imports/{id}/cancel", h.Imports.Cancel)
				})
			}

			// Discover — TMDB-backed search powering the Request UI.
			// Per-session cap on top of SessionLimit since each call hits TMDB.
			if h.Discover != nil {
				r.With(middleware.RateLimit(h.RateLimiter, middleware.DiscoverLimit,
					middleware.SessionKey("ratelimit:discover"))).
					Get("/discover/search", h.Discover.Search)
				// A show's seasons for the request season picker (TMDB +
				// the caller's own library view + their active requests).
				r.With(middleware.RateLimit(h.RateLimiter, middleware.DiscoverLimit,
					middleware.SessionKey("ratelimit:discover"))).
					Get("/discover/tv/{tmdb_id}/seasons", h.Discover.Seasons)
			}

			// Upcoming — what the enabled Radarr/Sonarr instances expect to
			// arrive. Open to every user; the handler filters per caller and
			// caches the upstream fan-out, so SessionLimit is enough.
			if h.Upcoming != nil {
				r.Get("/upcoming", h.Upcoming.Get)
			}

			// Media requests — user-facing workflow + admin queue actions.
			if h.Requests != nil {
				r.Get("/requests", h.Requests.List)
				// Each create is a TMDB lookup + an admin-queue entry.
				r.With(middleware.RateLimit(h.RateLimiter, middleware.DiscoverLimit,
					middleware.SessionKey("ratelimit:requests"))).
					Post("/requests", h.Requests.Create)
				// The caller's own quota / can-request state (static segment, so
				// chi matches it ahead of /requests/{id}).
				r.Get("/requests/quota", h.Requests.Quota)
				r.Get("/requests/{id}", h.Requests.Get)
				r.Post("/requests/{id}/cancel", h.Requests.Cancel)
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					// Admin nav badge: requests waiting for approval.
					r.Get("/requests/pending-count", h.Requests.PendingCount)
					r.Post("/admin/requests/{id}/approve", h.Requests.Approve)
					r.Post("/admin/requests/{id}/decline", h.Requests.Decline)
					r.Delete("/admin/requests/{id}", h.Requests.Delete)
				})
			}

			// Home page hub — continue watching + recently added.
			if h.Hub != nil {
				r.Get("/hub", h.Hub.Get)
			}

			// Operational status — in-flight scans, items missing
			// art, items needing manual match. Polled by the
			// frontend status banner so users can see "scanning…"
			// without hunting through admin endpoints.
			if h.Jobs != nil {
				r.Get("/jobs", h.Jobs.Get)
			}

			// Search — full-text search across media items.
			if h.Search != nil {
				r.Get("/search", h.Search.Search)
			}

			// Watch history — per-user playback history.
			if h.History != nil {
				r.Get("/history", h.History.List)
			}

			// Active sessions.
			if h.NativeSessions != nil {
				r.Get("/sessions", h.NativeSessions.List)
				// Admin "stop this stream" (Now Playing) — works for direct
				// play too: SSE message + a short server-side refusal window.
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					r.Post("/sessions/{id}/stop", h.NativeSessions.Stop)
				})
			}

			// Managed profiles — any authenticated user can manage their own.
			if h.User != nil {
				r.Get("/profiles", h.User.ListProfiles)
				// Managed profiles are accounts (with PINs): reads only for keys.
				r.With(middleware.RefuseAPIKey).Post("/profiles", h.User.CreateProfile)
				r.With(middleware.RefuseAPIKey).Patch("/profiles/{id}", h.User.UpdateProfile)
				r.With(middleware.RefuseAPIKey).Delete("/profiles/{id}", h.User.DeleteProfile)
				r.With(middleware.RefuseAPIKey).Put("/profiles/{id}/library-inherit", h.User.SetProfileLibraryInherit)
			}

			// Collections & playlists.
			if h.Collections != nil {
				r.Get("/collections", h.Collections.List)
				r.Get("/collections/{id}", h.Collections.Get)
				r.Post("/collections", h.Collections.Create)
				r.Patch("/collections/{id}", h.Collections.Update)
				r.Delete("/collections/{id}", h.Collections.Delete)
				r.Get("/collections/{id}/items", h.Collections.Items)
				r.Post("/collections/{id}/items", h.Collections.AddItem)
				r.Delete("/collections/{id}/items/{itemId}", h.Collections.RemoveItem)
				r.Put("/collections/{id}/items/order", h.Collections.Reorder)
				// An uploaded cover (admins; GET is on the asset-token group).
				r.Post("/collections/{id}/poster", h.Collections.UploadPoster)
				r.Delete("/collections/{id}/poster", h.Collections.DeletePoster)
				// A library's franchise collections (the library page's
				// Collections tab). Library-ACL checked in the handler.
				r.Get("/libraries/{id}/collections", h.Collections.LibraryCollections)
			}

			// User playlists — ownership-checked, per-user.
			if h.Playlists != nil {
				r.Get("/playlists", h.Playlists.List)
				r.Post("/playlists", h.Playlists.Create)
				r.Patch("/playlists/{id}", h.Playlists.Update)
				r.Delete("/playlists/{id}", h.Playlists.Delete)
				r.Get("/playlists/{id}/items", h.Playlists.Items)
				r.Post("/playlists/{id}/items", h.Playlists.AddItem)
				r.Delete("/playlists/{id}/items/{itemId}", h.Playlists.RemoveItem)
				r.Put("/playlists/{id}/items/order", h.Playlists.Reorder)
				// M3U export (a download) and import (a multipart upload,
				// exempt from the 1 MB body cap above; the handler caps the
				// file itself at 1 MB and 10,000 entries). Each import runs
				// up to 10,000 name lookups and creates a playlist, so it has
				// its own small per-user bucket.
				r.Get("/playlists/{id}/export.m3u8", h.Playlists.ExportM3U)
				r.With(middleware.RateLimit(h.RateLimiter, playlistImportLimit,
					middleware.SessionKey("ratelimit:playlist_import"))).
					Post("/playlists/import", h.Playlists.ImportM3U)
			}

			// Photo albums — ownership-checked, per-user. Items must be type='photo'.
			if h.PhotoAlbums != nil {
				r.Get("/photo-albums", h.PhotoAlbums.List)
				r.Post("/photo-albums", h.PhotoAlbums.Create)
				r.Patch("/photo-albums/{id}", h.PhotoAlbums.Update)
				r.Delete("/photo-albums/{id}", h.PhotoAlbums.Delete)
				r.Get("/photo-albums/{id}/items", h.PhotoAlbums.Items)
				r.Post("/photo-albums/{id}/items", h.PhotoAlbums.AddItem)
				r.Delete("/photo-albums/{id}/items/{itemId}", h.PhotoAlbums.RemoveItem)
			}

			// Live TV — channels list + now/next available to any
			// authenticated user; tuner CRUD is admin-only and lives
			// in the admin block below.
			if h.LiveTV != nil {
				r.Get("/tv/channels", h.LiveTV.ListChannels)
				r.Get("/tv/channels/now-next", h.LiveTV.NowAndNext)
				// NOTE: /tv/channels/{id}/stream.m3u8 + /segments/{name}
				// are NOT here — players (hls.js / ExoPlayer / AVPlay)
				// can't attach an Authorization header to segment fetches,
				// so they live in the RequiredAllowQueryToken group above
				// (carry the asset token via ?token=).
				r.Get("/tv/guide", h.LiveTV.Guide)
				// DVR endpoints are user-scoped (not admin).
				r.Post("/tv/schedules", h.LiveTV.CreateSchedule)
				r.Get("/tv/schedules", h.LiveTV.ListSchedules)
				r.Delete("/tv/schedules/{id}", h.LiveTV.DeleteSchedule)
				r.Get("/tv/recordings", h.LiveTV.ListRecordings)
				r.Delete("/tv/recordings/{id}", h.LiveTV.CancelRecording)
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					r.Get("/tv/tuners", h.LiveTV.ListTuners)
					// DVR post-processing actions on a recording.
					r.Post("/tv/recordings/{id}/detect-commercials", h.LiveTV.DetectCommercials)
					r.Post("/tv/recordings/{id}/postprocess", h.LiveTV.ReprocessRecording)
					r.Post("/tv/tuners", h.LiveTV.CreateTuner)
					r.Post("/tv/tuners/discover", h.LiveTV.DiscoverTuners)
					r.Get("/tv/tuners/{id}", h.LiveTV.GetTuner)
					r.Patch("/tv/tuners/{id}", h.LiveTV.UpdateTuner)
					r.Delete("/tv/tuners/{id}", h.LiveTV.DeleteTuner)
					r.Post("/tv/tuners/{id}/rescan", h.LiveTV.RescanTuner)
					r.Patch("/tv/channels/{id}", h.LiveTV.SetChannelEnabled)
					r.Patch("/tv/channels/{id}/epg-id", h.LiveTV.SetChannelEPGID)
					r.Put("/tv/channels/order", h.LiveTV.ReorderChannels)
					r.Get("/tv/channels/unmapped", h.LiveTV.ListUnmappedChannels)
					r.Get("/tv/epg-ids", h.LiveTV.ListEPGIDs)
					r.Get("/tv/epg-sources", h.LiveTV.ListEPGSources)
					r.Post("/tv/epg-sources", h.LiveTV.CreateEPGSource)
					r.Delete("/tv/epg-sources/{id}", h.LiveTV.DeleteEPGSource)
					r.Post("/tv/epg-sources/{id}/refresh", h.LiveTV.RefreshEPGSource)
					// Live broadcasts ("go live" / RTMP ingest). A broadcast is
					// an rtmp tuner device; delete via DELETE /tv/tuners/{id}.
					r.Get("/tv/broadcasts", h.LiveTV.ListBroadcasts)
					r.Post("/tv/broadcasts", h.LiveTV.CreateBroadcast)
				})
			}

			// People (cast/crew) — lazy TMDB fetch on first /credits view.
			if h.People != nil {
				r.Get("/items/{id}/credits", h.People.Credits)
				r.Get("/people/{id}", h.People.GetPerson)
				r.Get("/people/{id}/filmography", h.People.Filmography)
				r.Get("/people", h.People.Search)
			}

			// Studios and networks — browse by who made a title.
			if h.Studios != nil {
				r.Get("/studios", h.Studios.List)
				r.Get("/studios/{id}", h.Studios.Get)
				r.Get("/studios/{id}/items", h.Studios.Items)
			}
			// Music discovery: similar artists, the artist page's "Appears on"
			// and instant mixes. Library access, the rating ceiling and label
			// restrictions apply (see v1.MusicHandler).
			if h.Music != nil {
				r.Get("/music/artists/{id}/similar", h.Music.Similar)
				r.Get("/music/artists/{id}/appears-on", h.Music.AppearsOn)
				r.Get("/music/mix", h.Music.Mix)
			}

			// Individual media items — player, children, progress, on-demand enrich.
			if h.Items != nil {
				r.Get("/items/{id}", h.Items.Get)
				r.Get("/items/{id}/children", h.Items.Children)
				r.Patch("/items/{id}", h.Items.UpdateMetadata) // admin-gated inside the handler
				// Bulk metadata edit for a library selection. chi matches the
				// static segment before {id}. Admin-gated inside the handler.
				r.Patch("/items/bulk", h.Items.BulkUpdateMetadata)
				r.Put("/items/{id}/progress", h.Items.Progress)
				r.Post("/items/{id}/enrich", h.Items.Enrich)
				r.Put("/items/{id}/episode-order", h.Items.SetEpisodeOrder) // admin-gated inside the handler
				r.Get("/items/{id}/match/search", h.Items.SearchMatch)
				r.Post("/items/{id}/match", h.Items.ApplyMatch)
				r.Get("/items/{id}/posters", h.Items.ListPosters)
				r.Post("/items/{id}/poster", h.Items.ApplyPoster)
				r.Delete("/items/{id}/poster", h.Items.ResetPoster) // back to the picture in the files
				r.Delete("/items/{id}", h.Items.Delete)
				r.Get("/items/{id}/markers", h.Items.ListMarkers)
				r.Put("/items/{id}/markers/{kind}", h.Items.UpsertMarker)
				r.Delete("/items/{id}/markers/{kind}", h.Items.DeleteMarker)
				r.Get("/items/{id}/exif", h.Items.GetEXIF)
				// Per-user star rating. The handlers and the ratings service
				// were both wired but these three lines were missing, so the
				// watch page's rating widget (itemApi.setRating / clearRating)
				// 404'd on every click while the item payload happily reported
				// a user_rating that nothing could set.
				r.Get("/items/{id}/rating", h.Items.GetRating)
				r.Put("/items/{id}/rating", h.Items.SetRating)
				r.Delete("/items/{id}/rating", h.Items.DeleteRating)
			}

			// Admin item labels — what per-user label restrictions match.
			if h.Labels != nil {
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					r.Get("/labels", h.Labels.List)
					r.Post("/labels/apply", h.Labels.Apply)
					r.Get("/items/{id}/labels", h.Labels.GetItem)
					r.Put("/items/{id}/labels", h.Labels.SetItem)
				})
			}

			// "Report a problem": any user reports an item they can see (the
			// handler applies the library ACL + rating ceiling); admins work
			// the queue on Library health and can ask Radarr/Sonarr to re-grab.
			if h.Issues != nil {
				r.Get("/items/{id}/issues", h.Issues.ListMine)
				// Each report notifies every admin: cap bursts per session on
				// top of the handler's per-user open-report cap.
				r.With(middleware.RateLimit(h.RateLimiter,
					middleware.RateLimitConfig{Limit: 20, Window: time.Minute},
					middleware.SessionKey("ratelimit:issues"))).
					Post("/items/{id}/issues", h.Issues.Create)
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					r.Get("/admin/issues", h.Issues.AdminList)
					r.Patch("/admin/issues/{id}", h.Issues.AdminUpdate)
					r.Get("/admin/library-health", h.Issues.LibraryHealth)
					r.Post("/admin/items/{id}/regrab", h.Issues.Regrab)
				})
			}

			// Per-user watching-status mirror — Plan to Watch /
			// Watching / On Hold / Completed / Dropped.
			if h.WatchStatus != nil {
				r.Get("/items/{id}/watch-status", h.WatchStatus.Get)
				r.Put("/items/{id}/watch-status", h.WatchStatus.Put)
				r.Delete("/items/{id}/watch-status", h.WatchStatus.Delete)
				// The caller's statuses as a list (the web /watchlist page).
				// A top-level per-user collection like /favorites; the
				// handler scopes it to the caller's libraries, rating
				// ceiling and label restriction.
				r.Get("/watchlist", h.WatchStatus.List)
				r.Get("/watchlist/counts", h.WatchStatus.Counts)
			}
			// Audiobook listening speed (per book) and bookmarks.
			if h.Audiobook != nil {
				r.Get("/items/{id}/playback-rate", h.Audiobook.GetPlaybackRate)
				r.Put("/items/{id}/playback-rate", h.Audiobook.SetPlaybackRate)
				r.Get("/items/{id}/bookmarks", h.Audiobook.ListBookmarks)
				r.Post("/items/{id}/bookmarks", h.Audiobook.CreateBookmark)
				r.Patch("/bookmarks/{id}", h.Audiobook.UpdateBookmark)
				r.Delete("/bookmarks/{id}", h.Audiobook.DeleteBookmark)
			}

			// Per-user manual watch state: mark played / unplayed (a show or
			// season expands to its episodes), hide from Continue Watching,
			// and which episode Play on a show / season starts.
			if h.WatchState != nil {
				// A mark on a show upserts one watch_progress row per
				// episode, so the generic session limit (1000/min) let one
				// caller rewrite tens of thousands of rows a minute by
				// toggling a long show. The writes share one tighter
				// per-user bucket; the SQL also skips rows already in the
				// requested state.
				markRL := middleware.RateLimit(h.RateLimiter, watchMarkLimit,
					middleware.SessionKey("ratelimit:watchmark"))
				r.With(markRL).Post("/items/{id}/watched", h.WatchState.MarkWatched)
				r.With(markRL).Delete("/items/{id}/watched", h.WatchState.MarkUnwatched)
				r.With(markRL).Post("/items/{id}/dismiss-continue-watching", h.WatchState.DismissContinueWatching)
				r.Get("/items/{id}/up-next", h.WatchState.UpNext)
			}

			// Cross-device "play on this device" remote control.
			// Devices lists distinct clients the user has scrobbled
			// from; Transfer broadcasts a `playback.transfer` SSE
			// event each connected client filters against its own
			// client name.
			if h.Playback != nil {
				r.Get("/playback/devices", h.Playback.Devices)
				r.Post("/playback/transfer", h.Playback.Transfer)
				// The same transfer, for a client that polls instead of
				// holding the SSE stream open (a Roku).
				r.Post("/playback/transfer/claim", h.Playback.ClaimTransfer)
			}

			// Photo browse + on-demand resize. Image endpoint shares the
			// /items/{id} prefix because it is item-scoped; List/Timeline
			// live under /photos because they aggregate across an entire
			// library.
			if h.Lyrics != nil {
				r.Get("/items/{id}/lyrics", h.Lyrics.Get)
			}

			if h.Photos != nil {
				r.Get("/photos", h.Photos.List)
				r.Get("/photos/timeline", h.Photos.Timeline)
				r.Get("/photos/map", h.Photos.Map)
				// NOTE: /items/{id}/image is NOT here — the photo viewers
				// load it via <img>/Poster with no Authorization header,
				// so it lives in the RequiredAllowQueryToken group above
				// (carries the asset token via ?token=).

				if h.Books != nil {
					r.Get("/items/{id}/book/page/{n}", h.Books.Page)
				}
			}

			// Faces, people and memories in photo libraries. Every route
			// applies the photos' library ACL, rating ceiling and label
			// restriction; naming needs an unrestricted account (see
			// PhotoPeopleHandler).
			if h.PhotoPeople != nil {
				r.Get("/photos/memories", h.PhotoPeople.Memories)
				r.Get("/photos/people", h.PhotoPeople.People)
				r.Get("/photos/people/{id}", h.PhotoPeople.Person)
				r.Get("/photos/people/{id}/items", h.PhotoPeople.PersonItems)
				r.Get("/photos/people/{id}/suggestions", h.PhotoPeople.PersonSuggestions)
				r.Patch("/photos/people/{id}", h.PhotoPeople.UpdatePerson)
				r.Delete("/photos/people/{id}", h.PhotoPeople.DeletePerson)
				r.Get("/photos/faces", h.PhotoPeople.UnnamedFaces)
				r.Put("/photos/faces/{id}", h.PhotoPeople.UpdateFace)
				r.Delete("/photos/faces/{id}", h.PhotoPeople.DeleteFace)
				r.Get("/items/{id}/faces", h.PhotoPeople.ItemFaces)
			}

			// Ebook reading position, synced across the user's devices.
			if h.ReadingProgress != nil {
				r.Get("/items/{id}/reading-progress", h.ReadingProgress.Get)
				r.Put("/items/{id}/reading-progress", h.ReadingProgress.Put)
			}

			// Trickplay (seekbar thumbnail previews).
			if h.Trickplay != nil {
				r.Get("/items/{id}/trickplay", h.Trickplay.Status)
				r.Post("/items/{id}/trickplay", h.Trickplay.Generate)
			}

			// Converted downloads: the quality menu, job create/status/list/
			// cancel. Creating a job can start an encode, so it is frequency-
			// capped like transcode start (the handler also caps how many of
			// a user's jobs may wait on an encode at once).
			if h.Downloads != nil {
				r.Get("/items/{id}/downloads", h.Downloads.Options)
				r.With(middleware.RateLimit(h.RateLimiter, middleware.TranscodeStartLimit,
					middleware.SessionKey("ratelimit:download_create"))).
					Post("/items/{id}/downloads", h.Downloads.Create)
				r.Get("/downloads/{job}", h.Downloads.Get)
				r.Delete("/downloads/{job}", h.Downloads.Delete)
				r.Get("/users/me/downloads", h.Downloads.ListMine)
			}

			// External subtitle search and download (OpenSubtitles, etc.).
			// Per-user rate limit on search/download — each call hits the
			// operator's OpenSubtitles quota and is gated by a 1 req/s
			// upstream limiter; a noisy user could stall the queue for
			// everyone otherwise. OCR / Delete don't proxy outbound and
			// stay on the wider SessionLimit.
			if h.Subtitles != nil {
				subRL := middleware.RateLimit(h.RateLimiter, middleware.SubtitlesLimit,
					middleware.SessionKey("ratelimit:subtitles"))
				r.With(subRL).Get("/items/{id}/subtitles/search", h.Subtitles.Search)
				r.With(subRL).Post("/items/{id}/subtitles/download", h.Subtitles.Download)
				// OCR start spins up ffmpeg + tesseract over a whole stream —
				// frequency-cap it like transcode-start (the per-user
				// concurrency-2 cap bounds parallelism; this bounds churn).
				r.With(middleware.RateLimit(h.RateLimiter, middleware.TranscodeStartLimit,
					middleware.SessionKey("ratelimit:ocr_start"))).
					Post("/items/{id}/subtitles/ocr", h.Subtitles.OCR)
				r.Get("/items/{id}/subtitles/ocr/{jobId}", h.Subtitles.OCRStatus)
				r.Delete("/items/{id}/subtitles/{subId}", h.Subtitles.Delete)
				// Server-wide subtitle timing offsets (admin). The WebVTT
				// routes shift the cues, so every client gets them.
				r.Group(func(r chi.Router) {
					r.Use(h.Auth_mw.AdminRequired)
					r.Put("/subtitles/{id}/offset", h.Subtitles.SetOffset)
					r.Put("/files/{file_id}/subtitle-streams/{index}/offset", h.Subtitles.SetStreamOffset)
				})
			}

			// Favorites — per-user.
			if h.Favorites != nil {
				r.Get("/favorites", h.Favorites.List)
				r.Post("/items/{id}/favorite", h.Favorites.Add)
				r.Delete("/items/{id}/favorite", h.Favorites.Remove)
			}

			// Native HLS transcode.
			// Start spins up an ffmpeg job — limited per session to keep a
			// runaway player from DoS-ing the host. Stop is a cheap teardown
			// and only protected by SessionLimit.
			if h.NativeTranscode != nil {
				r.With(middleware.RateLimit(h.RateLimiter, middleware.TranscodeStartLimit,
					middleware.SessionKey("ratelimit:transcode_start"))).
					Post("/items/{id}/transcode", h.NativeTranscode.Start)
				// Server-authoritative play decision (docs/capability-profiles.md).
				r.Post("/items/{id}/playback-decision", h.NativeTranscode.Decision)
				// DELETE /transcode/sessions/{sid} (Stop) is registered above
				// the authenticated group: it also takes the session's own
				// token alone.
			}
		})
	})

	// ── SvelteKit SPA ─────────────────────────────────────────────────────────
	// Serves the embedded frontend. Uses http.ServeContent (not FileServer) to
	// avoid redirect loops caused by FileServer's directory canonicalisation.
	//
	// In a `-tags dev` build with DEV_FRONTEND_URL set, devFrontendProxy is the
	// Vite dev server — so the live UI (HMR included) is reachable on the API
	// port instead of the stale compile-time dist. nil in production.
	devFrontendProxy := newDevFrontendProxy(h.DevFrontendURL, h.Logger)
	uiFS := webui.FS()
	serveUI := func(w http.ResponseWriter, req *http.Request, name string) {
		serveEmbeddedFile(uiFS, w, req, name)
	}

	// ── TV web app ────────────────────────────────────────────────────────────
	// The Xbox shell loads <server>/tvapp/index.html in a WebView2, so the TV
	// app (clients/xbox) runs same-origin with the API: no CORS, no mixed
	// content. The prefix is not /tv/ because the SPA above owns /tv,
	// /tv/guide, /tv/recordings and /tv/{id} (Live TV) — a hard reload of
	// those must keep loading the SPA.
	//
	// Like the SPA it is public (the app signs in with its own tokens) and
	// sits outside every auth / rate-limit group, served the same way as the
	// SPA's static files. These are real routes, so they win over the NotFound
	// fallback below; an unknown path under the prefix gets the TV shell,
	// never the SPA's. Dev builds serve it too — the Vite proxy only concerns
	// the SPA. HEAD is registered next to GET because chi doesn't map one to
	// the other.
	//
	// CSP: the shell's inline <script> tags get the nonce (serveEmbeddedFile)
	// and hls.js's MSE playback uses blob: media URLs, which media-src allows.
	// A blob: Web Worker would be BLOCKED — worker-src falls back to child-src
	// and then script-src, which has no blob: — but nothing needs one: the ESM
	// build of hls.js that Vite bundles has no inline worker, so it transmuxes
	// on the main thread anyway, and the UMD build falls back to the main
	// thread when its worker fails. Don't add blob: to script-src for this;
	// the header is shared with the SPA and would weaken its policy too.
	tvFS := h.TVUI
	if tvFS == nil {
		var present bool
		tvFS, present = tvui.FS()
		if !present {
			h.Logger.Info("TV web app not included in this build; " + tvAppPrefix + " serves a placeholder")
		}
	}
	serveTV := func(w http.ResponseWriter, req *http.Request) {
		target := strings.TrimPrefix(req.URL.Path, tvAppPrefix)
		if target != "" {
			if info, err := fs.Stat(tvFS, target); err == nil && !info.IsDir() {
				serveEmbeddedFile(tvFS, w, req, target)
				return
			}
		}
		// A hash-routed app only ever asks for the shell itself; this
		// fallback is a safety net for a mistyped or path-routed URL.
		serveEmbeddedFile(tvFS, w, req, "index.html")
	}
	// The app's asset URLs are relative (./…), so the shell must be loaded
	// from the trailing-slash URL or they would resolve against "/".
	redirectTV := func(w http.ResponseWriter, req *http.Request) {
		target := tvAppPrefix
		if req.URL.RawQuery != "" {
			target += "?" + req.URL.RawQuery
		}
		http.Redirect(w, req, target, http.StatusMovedPermanently)
	}
	tvRoot := strings.TrimSuffix(tvAppPrefix, "/")
	r.Get(tvRoot, redirectTV)
	r.Head(tvRoot, redirectTV)
	r.Get(tvAppPrefix+"*", serveTV)
	r.Head(tvAppPrefix+"*", serveTV)

	r.NotFound(func(w http.ResponseWriter, req *http.Request) {
		// API paths must NOT fall through to the SPA — clients (hls.js,
		// shaka, native players) parse the response body as JSON / a
		// manifest, and an HTML 200 looks like success until the parser
		// chokes silently. This bit a HEVC fMP4 master+children path:
		// the unrouted child playlist returned the SPA HTML and hls.js
		// stalled instead of erroring cleanly.
		if strings.HasPrefix(req.URL.Path, "/api/") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"not found"}`))
			return
		}
		// Dev builds proxy every frontend request to Vite (HMR, /@vite, /src,
		// the SPA shell) so the live UI is served on the API port. nil in prod.
		if devFrontendProxy != nil {
			devFrontendProxy.ServeHTTP(w, req)
			return
		}
		target := strings.TrimPrefix(req.URL.Path, "/")
		if target != "" {
			if info, err := fs.Stat(uiFS, target); err == nil && !info.IsDir() {
				serveUI(w, req, target)
				return
			}
		}
		serveUI(w, req, "index.html")
	})

	return r
}

// tvAppPrefix is where the TV web app (internal/tvui) is served; the Xbox
// shell loads tvAppPrefix + "index.html". Must end in "/".
const tvAppPrefix = "/tvapp/"

// serveEmbeddedFile serves one file of an embedded single-page app. It uses
// http.ServeContent (not FileServer) to avoid redirect loops caused by
// FileServer's directory canonicalisation.
func serveEmbeddedFile(fsys fs.FS, w http.ResponseWriter, req *http.Request, name string) {
	f, err := fsys.Open(name)
	if err != nil {
		http.NotFound(w, req)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		http.NotFound(w, req)
		return
	}
	// index.html is the only shell carrying inline <script> tags
	// (theme bootstrap + SvelteKit start). Stamp the per-request CSP
	// nonce onto them so they satisfy `script-src 'nonce-…'` now that
	// 'unsafe-inline' is gone. The body must NOT be cached — a cached
	// shell would carry a stale nonce that won't match the next
	// response's freshly-generated CSP header, breaking the SPA boot.
	if name == "index.html" {
		body, err := io.ReadAll(f)
		if err != nil {
			http.NotFound(w, req)
			return
		}
		if nonce := middleware.NonceFromContext(req.Context()); nonce != "" {
			body = bytes.ReplaceAll(body, []byte("<script>"), []byte(`<script nonce="`+nonce+`">`))
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(body)
		return
	}
	http.ServeContent(w, req, name, info.ModTime(), f.(io.ReadSeeker))
}

// artworkImageExts is every extension the /artwork/* route will serve. The
// route walks LIBRARY SCAN PATHS — the same directories the media itself
// lives in — so without this allowlist any file in a library was fetchable as
// "artwork": the full movie bytes, subtitles, NFO files, all with Range
// support and none of the playback gates. Artwork agents only ever write
// image formats, so the list is closed.
//
// Each extension maps to the Content-Type the route declares. It is set
// explicitly because http.ServeContent otherwise falls back to sniffing the
// bytes for extensions the mime table doesn't know (.tbn, and .bmp/.avif on
// some hosts) — a "poster" that is really HTML would be served as text/html
// on the app's own origin. nosniff only stops the BROWSER sniffing; it cannot
// stop the server declaring the sniffed type itself.
// watchMarkLimit caps the manual watch-state writes (mark played / unplayed,
// dismiss from Continue Watching) per user. Every client drives these from a
// single click, so 60/min is far above real use while bounding the per-episode
// write fan-out of show and season marks.
var watchMarkLimit = middleware.RateLimitConfig{Limit: 60, Window: time.Minute}

// playlistImportLimit caps M3U playlist imports per user. Importing is a
// click per file; each one can look up 10,000 file names and titles.
var playlistImportLimit = middleware.RateLimitConfig{Limit: 5, Window: time.Minute}

// userExportLimit caps "Download my data" archives per user. One is a click;
// five a minute leaves room for a retry while bounding the history paging.
var userExportLimit = middleware.RateLimitConfig{Limit: 5, Window: time.Minute}

var artworkImageExts = map[string]string{
	".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".tbn": "image/jpeg",
	".png": "image/png", ".webp": "image/webp", ".gif": "image/gif",
	".bmp": "image/bmp", ".avif": "image/avif",
}

// artworkExtAllowed reports whether the cleaned artwork path names an image.
func artworkExtAllowed(clean string) bool {
	return artworkContentType(clean) != ""
}

// artworkContentType returns the declared image type for an artwork path, or ""
// when the extension is not on the allowlist.
func artworkContentType(clean string) string {
	return artworkImageExts[strings.ToLower(filepath.Ext(clean))]
}

// artworkWriteTimeout bounds a full-size artwork response. The server's default
// write timeout is too short for a large original over a slow link, but these
// are single images, not decode-rate streams, so the deadline is bounded rather
// than cleared: a client reading at near-zero bytes per second can no longer
// pin a connection (and its goroutine and file handle) forever.
const artworkWriteTimeout = 5 * time.Minute

// artworkResizeDims reads the optional ?w= / ?h= resize params and snaps each
// to the artwork bucket ladder. 0 means unconstrained on that axis.
//
// This is the only path by which caller-supplied dimensions reach the resize
// cache, which is keyed by source path + WxH and is never evicted, so the snap
// is what bounds that key space — see artwork.SnapDim. It also subsumes the
// bare 1920 clamp it replaced, since the ladder tops out there.
func artworkResizeDims(req *http.Request) (width, height int) {
	q := req.URL.Query()
	w, _ := strconv.Atoi(q.Get("w"))
	h, _ := strconv.Atoi(q.Get("h"))
	return artwork.SnapDim(w), artwork.SnapDim(h)
}
