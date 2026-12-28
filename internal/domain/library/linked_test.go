package library

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A request from the Fire TV app sees nothing of linked servers' libraries,
// not even an admin's.
func TestLinkedHidden(t *testing.T) {
	svc, q, _ := newService(t)
	own, linked, user := uuid.New(), uuid.New(), uuid.New()
	q.libs[own] = Library{ID: own, Name: "Films"}
	q.libs[linked] = Library{ID: linked, Name: "Kim's films", LinkID: uuid.New()}
	q.access[user] = []uuid.UUID{own, linked}

	open, hidden := context.Background(), WithLinkedHidden(context.Background())
	for _, admin := range []bool{true, false} {
		for _, c := range []struct {
			ctx  context.Context
			sees bool
		}{{open, true}, {hidden, false}} {
			libs, err := svc.ListForUser(c.ctx, user, admin)
			if want := 1 + btoi(c.sees); err != nil || len(libs) != want {
				t.Errorf("admin=%v hidden=%v: %d libraries (%v), want %d", admin, !c.sees, len(libs), err, want)
			}
			set, err := svc.AllowedLibraryIDs(c.ctx, user, admin)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := set[linked]; (ok || set == nil) != c.sees {
				t.Errorf("admin=%v hidden=%v: allowed libraries = %v", admin, !c.sees, set)
			}
			if _, ok := set[own]; !ok && set != nil {
				t.Errorf("admin=%v hidden=%v: this server's own library is gone", admin, !c.sees)
			}
			for id, want := range map[uuid.UUID]bool{own: true, linked: c.sees} {
				if ok, err := svc.CanAccessLibrary(c.ctx, user, id, admin); err != nil || ok != want {
					t.Errorf("admin=%v hidden=%v library %s: access = %v (%v), want %v", admin, !c.sees, q.libs[id].Name, ok, err, want)
				}
			}
		}
	}
	// Without linked libraries an admin still means "everything".
	delete(q.libs, linked)
	if set, err := svc.AllowedLibraryIDs(hidden, user, true); err != nil || set != nil {
		t.Errorf("no linked libraries: %v (%v), want nil", set, err)
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// Only the name of a linked library is this server's to change: folders would
// have it scanned, and "not private" would show it to everyone.
func TestUpdate_LinkedLibraryOnlyChangesTheName(t *testing.T) {
	svc, q, _ := newService(t)
	id, every := uuid.New(), 24*time.Hour
	q.libs[id] = Library{ID: id, Name: "Old", LinkID: uuid.New(), Lang: "en", ScanInterval: &every}
	private, yes := false, true
	_, err := svc.Update(context.Background(), UpdateLibraryParams{ID: id, Name: "New", Paths: []string{"/etc"}, Lang: "de",
		ScanInterval: time.Minute, IsPrivate: &private, AutoGrantNewUsers: &yes})
	if err != nil {
		t.Fatal(err)
	}
	p := q.updated
	if p.Name != "New" || len(p.Paths) != 0 || p.Lang != "en" || p.ScanInterval != every || p.IsPrivate != nil || p.AutoGrantNewUsers != nil {
		t.Errorf("wrote %+v", p)
	}
}
