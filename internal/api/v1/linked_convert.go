package v1

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/api/middleware"
	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/domain/media"
	"github.com/onscreen/onscreen/internal/linkshare"
	"github.com/onscreen/onscreen/internal/mediastore"
	"github.com/onscreen/onscreen/internal/transcode"
)

// A title on a linked server, or one that an outpost keeps, can be converted by the server
// it comes from (linkshare.Converter): when the line is too slow for the original, or this
// server for converting it. Everything about the session stays here.

// Elsewhere has films converted by the server they come from. *linkshare.Converter
// satisfies it.
type Elsewhere interface {
	// Original is the path of a file there; false for one that is only here.
	Original(ctx context.Context, f media.File) (key string, ok bool)
	// Room is how many kilobits a second a film may take on the way from there.
	Room(ctx context.Context, key string) (kbps int, known bool)
	// Able is what that server would do with a file for whoever ctx is.
	Able(ctx context.Context, key string) (linkshare.Able, error)
}

// WithElsewhere lets the servers that titles come from convert them.
func (h *NativeTranscodeHandler) WithElsewhere(e Elsewhere) *NativeTranscodeHandler {
	h.elsewhere = e
	return h
}

// ReasonLinkSpeed is the playback decision's reason when the line to the server that a title
// is on is too slow for the original.
const ReasonLinkSpeed = "link_speed"

// place is the server that converts a title instead of this one, if its picture has to be
// converted. nil: this one does.
type place struct {
	keys []string // the file there, or its parts
	// kbps is the most that the line has room for, 0 when nobody knows.
	kbps int
	// slow: the original is more than that, so it can't come over as it is.
	slow  bool
	asked bool
	able  linkshare.Able
	err   error // why it doesn't
}

// ask finds out what that server would do, once. It is put off until the picture really has
// to be converted: what an outpost keeps plays at once, also when nobody answers.
func (h *NativeTranscodeHandler) ask(ctx context.Context, p *place) error {
	if !p.asked {
		p.asked = true
		p.able, p.err = h.elsewhere.Able(ctx, p.keys[0])
	}
	return p.err
}

// headroom: a film needs more than its average in some places, and lines aren't steady.
func headroom(kbps int) int { return kbps * 4 / 5 }

// placeFor finds out where the picture of a title is converted, in case it has to be.
func (h *NativeTranscodeHandler) placeFor(ctx context.Context, file *media.File, parts []media.File) *place {
	if h.elsewhere == nil || file.VideoCodec == nil {
		return nil
	}
	p := &place{}
	for _, f := range sessionSources(file, parts) {
		key, ok := h.elsewhere.Original(ctx, *f)
		if !ok {
			return nil
		}
		p.keys = append(p.keys, key)
	}
	room, known := h.elsewhere.Room(ctx, p.keys[0])
	needs := 0
	if file.Bitrate != nil {
		needs = int(*file.Bitrate / 1000)
	}
	if known {
		p.kbps = headroom(room)
		p.slow = mediastore.IsRemote(file.FilePath) && needs > p.kbps
	}
	here := h.converts == nil || h.converts(*file)
	// The decision depends on whether that server can show it in ordinary colours.
	colours := transcode.DVProfileKey(*file) == "5" && !h.dvTonemapAvailable(ctx, file)
	if here && !p.slow && !colours {
		return nil
	}
	if !p.slow && !colours || h.ask(ctx, p) == nil {
		return p
	}
	var refused *mediastore.RefusedError
	if p.slow && errors.As(p.err, &refused) && refused.Reason == mediastore.RefusedDirectOnly && needs <= room {
		// It just about fits. That is worth a try when there is nothing else.
		if p.slow = false; here && !colours {
			return nil
		}
	}
	return p
}

// tonemapsDV5 reports whether Dolby Vision profile 5 can be turned into ordinary colours,
// here or there.
func (h *NativeTranscodeHandler) tonemapsDV5(ctx context.Context, file *media.File, there *place) bool {
	return h.dvTonemapAvailable(ctx, file) ||
		there != nil && transcode.DVProfileKey(*file) == "5" && h.ask(ctx, there) == nil && there.able.Has(transcode.WorkerFeatureDVTonemap)
}

// hasFeature reports whether whoever converts can do something: a worker here, or there.
func (h *NativeTranscodeHandler) hasFeature(ctx context.Context, there *place, feature string) bool {
	if there != nil {
		return there.able.Has(feature)
	}
	return h.sessions != nil && h.sessions.FleetHasFeature(ctx, feature)
}

func (h *NativeTranscodeHandler) canEncode(ctx context.Context, there *place, codec string) bool {
	if there != nil {
		return there.able.Encodes(codec)
	}
	return h.sessions.FleetCanEncode(ctx, codec)
}

// failPlace answers why a title can't be converted, which it has to be.
func (h *NativeTranscodeHandler) failPlace(w http.ResponseWriter, r *http.Request, file *media.File, there *place) {
	var refused *mediastore.RefusedError
	if errors.As(there.err, &refused) && (there.slow || refused.Reason != mediastore.RefusedDirectOnly) || there.slow {
		failRemote(w, r, h.logger, file, there.err)
		return
	}
	// The other server isn't there, or doesn't have it any more. What is left to say is
	// that this one can't.
	h.logger.InfoContext(r.Context(), "transcode: refused, this server converts too slowly", "file_id", file.ID, "err", there.err)
	respond.Fail(w, r, http.StatusConflict, "TOO_SLOW", "outposts.tooSlow", nil)
}

// most is the lower of two limits, where 0 is none.
func most(a, b int) int {
	if a == 0 || b != 0 && b < a {
		return b
	}
	return a
}

// remoteParts are the files of a session as they are called on the server that converts it.
func (p *place) remoteParts(parts []transcode.SourcePart) []transcode.SourcePart {
	out := make([]transcode.SourcePart, len(parts))
	for i, part := range parts {
		out[i] = transcode.SourcePart{FileID: part.FileID, FilePath: p.keys[i], DurationMS: part.DurationMS}
	}
	return out
}

// ── As a worker ──────────────────────────────────────────────────────────────

var linkedWorker func(addr string) (host string, ok bool)

// SetLinkedWorker says where the files of what a linked server converts are fetched from
// (linkshare.Converter.Worker).
func SetLinkedWorker(host func(addr string) (string, bool)) { linkedWorker = host }

// workerURL is the address of something on a worker (transcode.Session.WorkerAddr).
func workerURL(addr, path string) string {
	if strings.HasPrefix(addr, overLink) && linkedWorker != nil {
		if host, ok := linkedWorker(addr); ok {
			addr = host
		}
	}
	return "http://" + addr + path
}

// ── For linked servers ───────────────────────────────────────────────────────

// SendConverted answers a linked server with a file of what is converted here for it. For a
// HEAD request it says whether the file is there, and waits a moment for it.
func SendConverted(w http.ResponseWriter, r *http.Request, s *transcode.Session, name string) {
	if r.Method == http.MethodHead {
		if !workerReady(r.Context(), s.WorkerAddr, s.DirName(), name, filepath.Join(s.Dir(), name)) {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
		}
		return
	}
	if s.WorkerAddr == "" {
		http.Error(w, "not ready", http.StatusServiceUnavailable)
		return
	}
	proxyWorkerFile(w, r, s.WorkerAddr, s.DirName(), name)
}

// ConvertedHead is how far such a conversion is; -1 before its first piece.
func ConvertedHead(ctx context.Context, s *transcode.Session, ending string) int {
	return segHead(ctx, s.WorkerAddr, s.DirName(), ending)
}

// SourceFiles lets this server's own workers read a file that they convert for a linked
// server, when they can't reach its disks. For this server's viewers they use the viewer's
// stream token. A viewer of a linked server has no account here.
type SourceFiles struct {
	files  fileByID
	store  mediastore.Store
	host   func() string
	secret []byte
	log    *slog.Logger
	now    func() time.Time
}

type fileByID interface {
	GetFile(ctx context.Context, id uuid.UUID) (*media.File, error)
}

// NewSourceFiles builds it. host is where the workers reach this server (NodeHost).
func NewSourceFiles(files fileByID, store mediastore.Store, host func() string, secretKey string, log *slog.Logger) *SourceFiles {
	return &SourceFiles{files: files, store: store, host: host, secret: []byte(secretKey), log: log, now: time.Now}
}

// sourceFor is how long such an address works: longer than anybody watches one film.
const sourceFor = 24 * time.Hour

func (h *SourceFiles) sign(file uuid.UUID, until int64) string {
	m := hmac.New(sha256.New, h.secret)
	fmt.Fprintf(m, "onscreen source for a worker\x00%s\x00%d", file, until)
	return hex.EncodeToString(m.Sum(nil))
}

// Address is where a worker reads a file, "" when there is no way.
func (h *SourceFiles) Address(ctx context.Context, file uuid.UUID, path string) string {
	if signed, err := h.store.SignedURL(ctx, path, sourceFor); err == nil && signed != "" {
		return signed
	}
	host := h.host()
	if host == "" || len(h.secret) == 0 {
		return ""
	}
	until := h.now().Add(sourceFor).Unix()
	return fmt.Sprintf("http://%s/media/source/%s?until=%d&token=%s", host, file, until, url.QueryEscape(h.sign(file, until)))
}

// NodeHost is where another computer on the same network reaches this node, as host:port:
// what is configured (NODE_ADDRESS), or else its address there. "" when it has none.
func NodeHost(configured, listen string) string {
	port := "7070"
	if _, p, err := net.SplitHostPort(listen); err == nil && p != "" {
		port = p
	}
	if configured != "" {
		if _, _, err := net.SplitHostPort(configured); err == nil {
			return configured
		}
		return net.JoinHostPort(strings.Trim(configured, "[]"), port)
	}
	if lan := detectLANIP(); lan != "" {
		return net.JoinHostPort(lan, port)
	}
	return ""
}

// Serve handles GET /media/source/{id}.
func (h *SourceFiles) Serve(w http.ResponseWriter, r *http.Request) {
	id, err := parseUUID(r, "id")
	until, err2 := strconv.ParseInt(r.URL.Query().Get("until"), 10, 64)
	if err != nil || err2 != nil || len(h.secret) == 0 || h.now().Unix() > until ||
		!hmac.Equal([]byte(h.sign(id, until)), []byte(r.URL.Query().Get("token"))) {
		respond.NotFound(w, r)
		return
	}
	f, err := h.files.GetFile(r.Context(), id)
	if err != nil || f.Status != "active" || mediastore.IsRemote(f.FilePath) {
		respond.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w = middleware.StreamIdleDeadline(w, streamIdleTimeout) // a worker reads a film for hours
	if err := mediastore.ServeWithLinkCheck(w, r, h.store, f.FilePath, "", 0, linkedFileCheck(h.log, f, nil)); err != nil {
		h.log.WarnContext(r.Context(), "linked servers: send a worker a film", "file_id", id, "err", err)
		respond.NotFound(w, r)
	}
}
