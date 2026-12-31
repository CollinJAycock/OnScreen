package linkshare

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/onscreen/onscreen/internal/link"
)

// homeEvery is how often an outpost says where it is without a reason to.
const homeEvery = time.Hour

var homeNonce = regexp.MustCompile(`^[0-9a-f]{32,128}$`)

// makeHomeKey makes the key that this outpost proves with who it is, unless it has one.
func (k *Keeper) makeHomeKey(ctx context.Context) error {
	k.mu.Lock()
	has := k.box.HomeKey != ""
	k.mu.Unlock()
	if has {
		return nil
	}
	b := make([]byte, sha256.Size)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	key := hex.EncodeToString(b)
	if err := k.s.q.SetOutpostHomeKey(ctx, key); err != nil {
		return err
	}
	k.mu.Lock()
	k.box.HomeKey = key
	k.mu.Unlock()
	return nil
}

// Prove answers an app that wants to know whether this is the outpost of its household. The
// answer says for whom and for which address it is, and there is none for an address that isn't
// this outpost's. false: no answer.
func (k *Keeper) Prove(ctx context.Context, person uuid.UUID, address, nonce string) (string, bool) {
	k.mu.Lock()
	key := personKey(k.box.HomeKey, person)
	k.mu.Unlock()
	if key == nil || !homeNonce.MatchString(nonce) {
		return "", false
	}
	mine, err := k.homeAddresses(ctx)
	if err != nil || !slices.Contains(mine, address) {
		return "", false
	}
	return hex.EncodeToString(homeMAC(key, homeProof+person.String()+"\n"+address+"\n"+nonce)), true
}

// SawAt notes an address at which somebody has reached this outpost, as their request says. That
// can say anything, so it counts only from the one who looks after the box. It is for a box
// that can't tell its own address, in a container with a network of its own.
func (k *Keeper) SawAt(ctx context.Context, person uuid.UUID, address string) {
	address, ok := HomeAddress(address)
	if !ok {
		return
	}
	who := person.String() + " " + address
	k.mu.Lock()
	last, known := k.at[who]
	if known && time.Since(last) < time.Hour {
		k.mu.Unlock()
		return
	}
	if len(k.at) > 200 {
		clear(k.at)
	}
	k.at[who] = time.Now()
	k.mu.Unlock()
	caretaker, err := k.Caretaker(ctx, person)
	if err == nil && !caretaker {
		return
	}
	if err == nil {
		err = k.s.q.SawOutpostAddress(ctx, address)
	}
	if err != nil {
		k.warn(ctx, "note an address", err)
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	k.mine = nil
	if !known {
		k.homeTold = time.Time{} // the main server should know at once
	}
}

// HomeInfo is where this outpost is in the home, and who couldn't reach it there.
type HomeInfo struct {
	Addresses []string
	// Secure: it speaks HTTPS, which the apps can't use with a number for an address. They
	// don't find it by themselves then.
	Secure bool
	Misses []Miss
}

// homeAddresses is where this outpost is. What it knows about itself is better than where it
// was seen, which may be an address from last week.
func (k *Keeper) homeAddresses(ctx context.Context) ([]string, error) {
	k.mu.Lock()
	mine, at := k.mine, k.mineAt
	k.mu.Unlock()
	if mine != nil && time.Since(at) < pinsFor {
		return mine, nil
	}
	var all []string
	if k.cfg.Addresses != nil {
		all = k.cfg.Addresses()
	}
	if len(all) == 0 && !k.cfg.Secure {
		rows, err := k.s.q.ListOutpostAddresses(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			all = append(all, r.Address)
		}
	}
	mine = cleanHomes(all)
	k.mu.Lock()
	k.mine, k.mineAt = mine, time.Now()
	k.mu.Unlock()
	return mine, nil
}

// AtHome says where this outpost is and who couldn't reach it, as of a minute ago at most
// while the main server is there.
func (k *Keeper) AtHome(ctx context.Context) (HomeInfo, error) {
	k.mu.Lock()
	due := k.online && time.Since(k.homeTold) > pinsFor
	k.mu.Unlock()
	if due {
		k.tellHome(ctx)
	}
	addresses, err := k.homeAddresses(ctx)
	if err != nil {
		return HomeInfo{}, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return HomeInfo{Addresses: addresses, Secure: k.cfg.Secure, Misses: slices.Clone(k.misses)}, nil
}

// tellHome tells the main server where this outpost is.
func (k *Keeper) tellHome(ctx context.Context) {
	k.mu.Lock()
	key := k.box.HomeKey
	k.homeTold = time.Now() // before the addresses are read: one that is new after that counts
	k.mu.Unlock()
	in, err := k.askHome(ctx, key)
	k.mu.Lock()
	defer k.mu.Unlock()
	if err != nil {
		// Again in a minute. The apps go by what the main server knows.
		if again := time.Now().Add(pinsFor - homeEvery); k.homeTold.After(again) {
			k.homeTold = again
		}
		if !errors.Is(err, link.ErrNotConnected) && ctx.Err() == nil {
			k.log.WarnContext(ctx, "outpost: tell the main server where it is", "err", err)
		}
		return
	}
	k.misses = nil
	for _, m := range first(in.Misses, 50) {
		k.misses = append(k.misses, Miss{line(m.Device, 80), line(m.Address, 80), m.At})
	}
}

func (k *Keeper) askHome(ctx context.Context, key string) (in homeReply, err error) {
	addresses, err := k.homeAddresses(ctx)
	if err != nil {
		return in, err
	}
	ctx, cancel := context.WithTimeout(ctx, pairTime)
	defer cancel()
	return in, k.s.askMain(ctx, pathHome, homeRequest{Key: key, Addresses: addresses}, &in, 64<<10)
}

// LocalAddress is where this server is in the home, by the address that it listens at: on the
// network that leads to the internet when that is every one. Nothing for a container with a
// network of its own, whose address leads nowhere outside, and for a server that only programs
// on the same computer can reach, such as a proxy.
func LocalAddress(listen string) []string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return nil
	}
	ip, err := netip.ParseAddr(host)
	if host != "" && err != nil {
		return nil
	}
	if host == "" || ip.IsUnspecified() {
		c, err := net.Dial("udp4", "192.0.2.1:9") //nolint:noctx // it sends nothing
		if err != nil {
			return nil
		}
		defer c.Close()
		a, err := netip.ParseAddrPort(c.LocalAddr().String())
		if err != nil {
			return nil
		}
		ip = a.Addr()
	}
	if _, err := os.Stat("/.dockerenv"); err == nil && (dockerNet.Contains(ip) || dockerDesktop.Contains(ip)) {
		return nil
	}
	return cleanHomes([]string{"http://" + net.JoinHostPort(ip.String(), port)})
}

var (
	dockerNet     = netip.MustParsePrefix("172.16.0.0/12")
	dockerDesktop = netip.MustParsePrefix("192.168.65.0/24")
)
