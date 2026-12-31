package auth

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestClock(t *testing.T) {
	wall, run := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC), time.Duration(0)
	c := newClock(func() time.Time { return wall }, func() time.Duration { return run })
	pass := func(d time.Duration) { wall, run = wall.Add(d), run+d }

	m, err := NewTokenMaker(DeriveKey32("test-secret-key-that-is-32-bytes!"))
	if err != nil {
		t.Fatal(err)
	}
	m.WithClock(c.Now)
	tok, err := m.IssueAccessToken(Claims{UserID: uuid.New(), Username: "anna"})
	if err != nil {
		t.Fatal(err)
	}
	valid := func() bool { _, err := m.ValidateAccessToken(tok); return err == nil }

	pass(10 * time.Minute)
	if by, _ := c.Jump(); by != 0 || !valid() {
		t.Errorf("time passing: jump %v, token valid %v", by, valid())
	}
	// It gets internet: 40 days forward.
	before := wall
	wall = wall.Add(40 * 24 * time.Hour)
	if by, at := c.Jump(); by != 40*24*time.Hour || !at.Equal(before) || !valid() {
		t.Errorf("forward: jump %v at %v, token valid %v", by, at, valid())
	}
	c.Settled(40 * 24 * time.Hour)
	if by, _ := c.Jump(); by != 0 {
		t.Errorf("settled, and still a jump of %v", by)
	}
	// And back.
	wall = wall.Add(-3 * time.Hour)
	if by, _ := c.Jump(); by != -3*time.Hour || !valid() {
		t.Errorf("back: jump %v, token valid %v", by, valid())
	}
	wall = wall.Add(-time.Second)
	c.Settled(-3 * time.Hour)
	if by, _ := c.Jump(); by != 0 {
		t.Errorf("a second counts as a jump of %v", by)
	}
	pass(AccessTokenTTL)
	if valid() {
		t.Error("the token outlives its hour")
	}
}
