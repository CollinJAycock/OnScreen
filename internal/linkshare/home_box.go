package linkshare

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/netip"
	"os"
	"regexp"
	"time"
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

// Prove answers an app that wants to know whether this is the outpost of its household: with
// something that only that one can work out from what the app made up. false: it asks for
// something else.
func (k *Keeper) Prove(nonce string) (string, bool) {
	k.mu.Lock()
	key := k.box.HomeKey
	k.mu.Unlock()
	b, err := hex.DecodeString(key)
	if err != nil || key == "" || !homeNonce.MatchString(nonce) {
		return "", false
	}
	h := hmac.New(sha256.New, b)
	h.Write([]byte(homeProof + nonce))
	return hex.EncodeToString(h.Sum(nil)), true
}

// SawAt notes an address at which somebody of the household has reached this outpost.
func (k *Keeper) SawAt(ctx context.Context, address string) {
	address, ok := HomeAddress(address)
	if !ok {
		return
	}
	k.mu.Lock()
	last, known := k.at[address]
	if known && time.Since(last) < time.Hour {
		k.mu.Unlock()
		return
	}
	if len(k.at) > 100 {
		clear(k.at)
	}
	k.at[address] = time.Now()
	k.mu.Unlock()
	if err := k.s.q.SawOutpostAddress(ctx, address); err != nil {
		k.warn(ctx, "note an address", err)
		return
	}
	if !known {
		k.mu.Lock()
		k.homeTold = time.Time{} // the main server should know at once
		k.mu.Unlock()
	}
}

// HomeInfo is where this outpost is in the home, and who couldn't reach it there.
type HomeInfo struct {
	Addresses []string
	Misses    []Miss
}

func (k *Keeper) homeAddresses(ctx context.Context) ([]string, error) {
	rows, err := k.s.q.ListOutpostAddresses(ctx)
	if err != nil {
		return nil, err
	}
	var all []string
	for _, r := range rows {
		all = append(all, r.Address)
	}
	if k.cfg.Addresses != nil {
		all = append(all, k.cfg.Addresses()...)
	}
	return cleanHomes(all), nil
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
	out := HomeInfo{Addresses: addresses}
	devices, err := k.s.q.ListOutpostDevices(ctx)
	if err != nil {
		return out, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, m := range k.misses {
		// It has been here since.
		here := false
		for _, d := range devices {
			here = here || d.Name == m.Device && d.SeenAt.Time.After(m.At)
		}
		if !here {
			out.Misses = append(out.Misses, m)
		}
	}
	return out, nil
}

// tellHome tells the main server where this outpost is.
func (k *Keeper) tellHome(ctx context.Context) {
	addresses, err := k.homeAddresses(ctx)
	if err != nil {
		k.warn(ctx, "list where it is", err)
		return
	}
	k.mu.Lock()
	key := k.box.HomeKey
	k.homeTold = time.Now()
	k.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, pairTime)
	defer cancel()
	var in homeReply
	if err := k.s.askMain(ctx, pathHome, homeRequest{Key: key, Addresses: addresses}, &in, 64<<10); err != nil {
		if !errors.Is(err, ErrOffline) {
			k.warn(ctx, "say where it is", err)
		}
		return
	}
	misses := make([]Miss, 0, len(in.Misses))
	for _, m := range first(in.Misses, 50) {
		misses = append(misses, Miss{line(m.Device, 80), line(m.Address, 80), m.At})
	}
	k.mu.Lock()
	k.misses = misses
	k.mu.Unlock()
}

// LocalAddress is where this server is on the network that leads to the internet, with a
// port. Nothing for a container with a network of its own: that address leads nowhere outside.
func LocalAddress(port string) []string {
	c, err := net.Dial("udp4", "192.0.2.1:9") //nolint:noctx // it sends nothing
	if err != nil {
		return nil
	}
	defer c.Close()
	a, err := netip.ParseAddrPort(c.LocalAddr().String())
	if err != nil {
		return nil
	}
	if _, err := os.Stat("/.dockerenv"); err == nil && (dockerNet.Contains(a.Addr()) || dockerDesktop.Contains(a.Addr())) {
		return nil
	}
	return []string{"http://" + net.JoinHostPort(a.Addr().String(), port)}
}

var (
	dockerNet     = netip.MustParsePrefix("172.16.0.0/12")
	dockerDesktop = netip.MustParsePrefix("192.168.65.0/24")
)
