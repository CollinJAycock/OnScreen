package linkshare

import (
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/db/gen"
	"github.com/onscreen/onscreen/internal/link"
)

// How the apps find an outpost (docs/outposts-design.md, "Finding it"). An app is signed in on
// the main server. That tells it where the outpost of its household is in the home. In the
// home the app goes there, and otherwise to the main server.
//
// The address is one on the home's own network, and on another network somebody else can have
// it. So the outpost has a key, which only the apps of its household get to know, and proves
// with it that it is the one before an app says anything to it.

const (
	// pathHome is where an outpost says where it is, and hears who couldn't reach it.
	pathHome = "/link/v1/home"
	// homeAddresses is how many it can have.
	homeAddresses = 4
	// homeProof keeps the proof from being of use for anything else.
	homeProof = "onscreen outpost at home\n"
)

var homeKey = regexp.MustCompile(`^[0-9a-f]{64}$`)

type homeRequest struct {
	Key       string   `json:"key"`
	Addresses []string `json:"addresses"`
}

type homeReply struct {
	Misses []Miss `json:"misses"`
}

// Miss is a device that is at home, and couldn't reach the outpost there.
type Miss struct {
	Device  string    `json:"device"`
	Address string    `json:"address"`
	At      time.Time `json:"at"`
}

// Home is an outpost, for the apps of its household.
type Home struct {
	ID        uuid.UUID
	Name      string
	Key       string
	Addresses []string
}

// HomeAddress checks an address in a home, http://192.168.1.20:7070, and writes it the one way
// it is written. Only the ones that lead nowhere but into the home's own network will do: the
// apps go there without asking anybody.
func HomeAddress(s string) (string, bool) {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Opaque != "" || u.Path != "" && u.Path != "/" || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if ip = ip.Unmap(); err != nil || !ip.IsPrivate() || ip.Zone() != "" {
		return "", false
	}
	port := 80
	if p := u.Port(); p != "" {
		if port, err = strconv.Atoi(p); err != nil || port < 1 || port > 65535 {
			return "", false
		}
	}
	return "http://" + netip.AddrPortFrom(ip, uint16(port)).String(), true //nolint:gosec // G115: checked
}

func cleanHomes(in []string) []string {
	out := []string{}
	for _, a := range in {
		if a, ok := HomeAddress(a); ok && !slices.Contains(out, a) && len(out) < homeAddresses {
			out = append(out, a)
		}
	}
	return out
}

// home takes in where an outpost is.
func (s *Share) home(w http.ResponseWriter, r *http.Request, p link.Peer) {
	var req homeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil || !homeKey.MatchString(req.Key) {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if err := s.write.SaveOutpostHome(r.Context(), gen.SaveOutpostHomeParams{LinkID: p.ID, HomeKey: req.Key, HomeAddresses: cleanHomes(req.Addresses)}); err != nil {
		s.fail(w, r, p, "keep where an outpost is", err)
		return
	}
	rows, err := s.write.ListOutpostMisses(r.Context(), p.ID)
	if err != nil {
		s.fail(w, r, p, "list who couldn't reach an outpost", err)
		return
	}
	out := homeReply{Misses: []Miss{}}
	for _, m := range rows {
		out.Misses = append(out.Misses, Miss{m.Device, m.Address, m.MissedAt.Time})
	}
	reply(w, r, out)
}

// Homes lists the outposts of somebody's household that have said where they are.
func (s *Share) Homes(ctx context.Context, person uuid.UUID) ([]Home, error) {
	rows, err := s.write.ListOutpostHomes(ctx, person)
	if err != nil {
		return nil, err
	}
	out := make([]Home, len(rows))
	for i, r := range rows {
		out[i] = Home{r.ID, r.Name, r.HomeKey, r.HomeAddresses}
	}
	return out, nil
}

// Missed notes that a device at home couldn't reach an outpost there. false: it isn't one of
// this person's, or was never at that address.
func (s *Share) Missed(ctx context.Context, person, outpost uuid.UUID, device, address string) (bool, error) {
	homes, err := s.Homes(ctx, person)
	if err != nil {
		return false, err
	}
	device = line(device, 80)
	i := slices.IndexFunc(homes, func(h Home) bool { return h.ID == outpost && slices.Contains(h.Addresses, address) })
	if i < 0 || device == "" {
		return false, nil
	}
	return true, s.write.NoteOutpostMiss(ctx, gen.NoteOutpostMissParams{LinkID: outpost, Device: device, Address: address})
}
