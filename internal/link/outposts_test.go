package link

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
)

// setup makes a setup code for an outpost.
func (h *home) setup(t *testing.T) (string, error) {
	t.Helper()
	s, err := NewSecret()
	if err != nil {
		t.Fatal(err)
	}
	id, exp := uuid.New(), time.Now().Add(InviteTTL)
	h.store.mu.Lock()
	h.store.invites[id] = &memInvite{hash: s.Hash(), expires: exp, outpost: true}
	h.store.mu.Unlock()
	return h.SetupCode(context.Background(), id, s, exp)
}

func newOutpost(t *testing.T, name string) *home {
	t.Helper()
	h := newHome(t, name, false)
	h.cfg.Outpost = true
	return h
}

// The admin chose the household when making the code: the outpost is linked as
// soon as it has used it, and it is the one that connects.
func TestOutpost_SetUpWithACode(t *testing.T) {
	main, out := newHome(t, "Main", true).run(t), newOutpost(t, "Cabin").run(t)
	eventually(t, "listening", func() bool { return main.Status(t.Context()).Listening })
	code, err := main.setup(t)
	if err != nil {
		t.Fatal(err)
	}
	res, err := out.use(t, code)
	if err != nil || res.Peer.Name != "Main" || res.Peer.Kind != KindMain || res.ReplyCode != "" {
		t.Fatalf("%+v, %v", res, err)
	}
	if p := main.store.only(t); p.Status != StatusActive || p.Kind != KindOutpost || p.Name != "Cabin" {
		t.Fatalf("the main server recorded %+v", p)
	}
	eventually(t, "linked", func() bool { return main.up(out.Fingerprint()) && out.up(main.Fingerprint()) })
	eventually(t, "active on the outpost", func() bool { return out.store.only(t).Status == StatusActive })
	if st := out.Status(t.Context()); st.Listening || !st.Peers[0].Outbound {
		t.Errorf("the outpost: %+v; it should have connected, and listen for nobody", st)
	}

	// One main server at a time.
	other := newHome(t, "Another", true).run(t)
	eventually(t, "listening", func() bool { return other.Status(t.Context()).Listening })
	second, err := other.setup(t)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := out.use(t, second); !errors.Is(err, ErrHasMain) {
		t.Errorf("a second main server: %v, want ErrHasMain", err)
	}
	if len(other.store.peers) != 0 {
		t.Error("the other server was asked all the same")
	}
}

func TestOutpost_TheWrongCode(t *testing.T) {
	main, out, server := newHome(t, "Main", true).run(t), newOutpost(t, "Cabin").run(t), newHome(t, "Kim", false).run(t)
	eventually(t, "listening", func() bool { return main.Status(t.Context()).Listening })
	setup, err := main.setup(t)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.use(t, setup); !errors.Is(err, ErrCodeOutpost) {
		t.Errorf("a setup code on an ordinary server: %v, want ErrCodeOutpost", err)
	}
	if _, err := out.use(t, main.invite(t)); !errors.Is(err, ErrCodeServer) {
		t.Errorf("an invite on an outpost: %v, want ErrCodeServer", err)
	}
	// A server that doesn't stick to it: the main server decides, not the code.
	code, err := ParseCode(setup)
	if err != nil || !code.Outpost || code.Reply {
		t.Fatalf("%+v, %v", code, err)
	}
	code.Outpost = false
	if _, err := server.Accept(t.Context(), code, ""); !errors.Is(err, ErrInviteInvalid) {
		t.Errorf("a setup code's secret as an ordinary invite: %v, want ErrInviteInvalid", err)
	}
	invite, err := ParseCode(main.invite(t))
	if err != nil {
		t.Fatal(err)
	}
	invite.Outpost = true
	if _, err := out.Accept(t.Context(), invite, ""); !errors.Is(err, ErrInviteInvalid) {
		t.Errorf("an invite's secret as a setup code: %v, want ErrInviteInvalid", err)
	}
	if len(main.store.peers) != 0 {
		t.Errorf("the main server recorded %v", main.store.peers)
	}
}

// Nobody has to open anything in the outpost's home, so it never offers to be
// called instead.
func TestOutpost_MainServerUnreachable(t *testing.T) {
	main, out := newHome(t, "Main", true), newOutpost(t, "Cabin").run(t) // main isn't running
	code, err := main.setup(t)
	if err != nil {
		t.Fatal(err)
	}
	res, err := out.use(t, code)
	if !errors.Is(err, ErrMainUnreachable) || res.Problem == "" || res.ReplyCode != "" {
		t.Errorf("%+v, %v; want ErrMainUnreachable and the reason", res, err)
	}
	if len(out.store.peers) != 0 {
		t.Error("the outpost kept a server that it never reached")
	}
	if _, err := newHome(t, "Closed", false).setup(t); !errors.Is(err, ErrNoWayIn) {
		t.Errorf("a code from a server without an address: %v, want ErrNoWayIn", err)
	}
}

// An outpost that was off when it was removed is told when it calls. A server that
// only hangs up, as one does while it starts, isn't believed to have removed it.
func TestOutpost_RemovedWhileItWasOff(t *testing.T) {
	main, out := newHome(t, "Main", true).run(t), newOutpost(t, "Cabin").run(t)
	eventually(t, "listening", func() bool { return main.Status(t.Context()).Listening })
	code, err := main.setup(t)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := out.use(t, code); err != nil {
		t.Fatal(err)
	}
	eventually(t, "linked", func() bool { return main.up(out.Fingerprint()) && out.up(main.Fingerprint()) })
	out.stop()
	row := main.store.only(t)

	// Gone without a word, as after a restored backup: it stays linked, and tries on.
	main.store.mu.Lock()
	delete(main.store.peers, row.ID)
	main.store.mu.Unlock()
	main.Kick()
	eventually(t, "forgotten", func() bool { return len(main.Status(t.Context()).Peers) == 0 })
	back := homeWith(t, "Cabin", false, out.id, out.store)
	back.cfg.Outpost = true
	back.run(t)
	eventually(t, "refused", func() bool {
		p := back.Status(t.Context()).Peers
		return len(p) == 1 && p[0].Problem == ReasonRefused
	})
	if p := back.store.only(t); p.Status != StatusActive {
		t.Fatalf("after being hung up on: %s, want it to stay linked", p.Status)
	}

	// Removed by the admin.
	main.store.mu.Lock()
	main.store.peers[row.ID] = row
	main.store.mu.Unlock()
	main.store.remove(row.ID)
	main.Kick()
	eventually(t, "ended on the outpost", func() bool { return back.store.only(t).Status == StatusEnded })
	eventually(t, "no longer calling", func() bool { return len(back.Status(t.Context()).Peers) == 0 })
}
