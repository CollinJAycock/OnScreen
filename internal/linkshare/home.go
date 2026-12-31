package linkshare

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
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
// it. So the outpost proves that it is the one, before an app says anything about itself. Each
// person has a key of their own for that, which their apps, the main server and the outpost
// know: with one for everybody, any member of the household could pose as the outpost to the
// others. What the outpost signs also says for which address, and it signs only for its own.
//
// That doesn't help against somebody who stands between an app and the outpost, in the same
// network. There the apps speak plain HTTP, as with any address that is typed in. What such a
// one can't get is anything on the main server: an app approves a code by itself only if it is
// one of this outpost (v1.PairHandler.Claim).

const (
	// pathHome is where an outpost says where it is, and hears who couldn't reach it.
	pathHome = "/link/v1/home"
	// homeAddresses is how many it can have.
	homeAddresses = 4
	// homeProof and homePerson keep what is worked out here from being of use for anything else.
	homeProof  = "onscreen outpost at home\n"
	homePerson = "onscreen outpost, for one person\n"
)

var (
	homeKey    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	homeDevice = regexp.MustCompile(`^[0-9a-zA-Z-]{8,64}$`)
)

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

// Home is an outpost, for somebody's apps.
type Home struct {
	ID   uuid.UUID
	Name string
	// Key is this person's, 32 bytes in hexadecimal.
	Key       string
	Addresses []string
}

func homeMAC(key []byte, text string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(text))
	return h.Sum(nil)
}

// personKey is the key of one person for an outpost whose key is this.
func personKey(key string, person uuid.UUID) []byte {
	b, err := hex.DecodeString(key)
	if err != nil || len(b) != sha256.Size {
		return nil
	}
	return homeMAC(b, homePerson+person.String())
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
	out := make([]Home, 0, len(rows))
	for _, r := range rows {
		if key := personKey(r.HomeKey, person); key != nil {
			out = append(out, Home{r.ID, r.Name, hex.EncodeToString(key), r.HomeAddresses})
		}
	}
	return out, nil
}

// HomeDevice is an app that looked for an outpost in the home.
type HomeDevice struct {
	ID   string // made up by the app, and kept
	Name string
	// Reached: it is there, whatever was noted before.
	Reached bool
}

// Tried notes whether a device at home could reach an outpost there. false: it isn't one of
// this person's, or was never at that address.
func (s *Share) Tried(ctx context.Context, person, outpost uuid.UUID, d HomeDevice, address string) (bool, error) {
	homes, err := s.Homes(ctx, person)
	if err != nil {
		return false, err
	}
	i := slices.IndexFunc(homes, func(h Home) bool { return h.ID == outpost })
	if i < 0 || !homeDevice.MatchString(d.ID) {
		return false, nil
	}
	if d.Reached {
		return true, s.write.DropOutpostMiss(ctx, gen.DropOutpostMissParams{LinkID: outpost, DeviceID: d.ID})
	}
	if d.Name = line(d.Name, 80); d.Name == "" || !slices.Contains(homes[i].Addresses, address) {
		return false, nil
	}
	return true, s.write.NoteOutpostMiss(ctx, gen.NoteOutpostMissParams{LinkID: outpost, DeviceID: d.ID, Device: d.Name, Address: address})
}
