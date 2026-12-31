package auth

import (
	"testing"

	"github.com/google/uuid"
)

// What nobody is shown right now goes with the request, not with the tokens made from it:
// they are still good when it can be shown again.
func TestClaims_Hidden(t *testing.T) {
	maker, err := NewTokenMaker(DeriveKey32("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	c := Claims{UserID: uuid.New(), BlockedLabels: []string{"private"}, AllowedLabels: []string{"family"}, Hidden: []string{"away"}}
	if f := c.LabelFilter(); len(f.Blocked) != 2 || f.Blocked[1] != "away" || len(f.Allowed) != 1 {
		t.Errorf("the filter: %+v", f)
	}
	if len(c.BlockedLabels) != 1 {
		t.Errorf("the account's own labels changed: %v", c.BlockedLabels)
	}
	token, err := maker.IssueAccessToken(c)
	if err != nil {
		t.Fatal(err)
	}
	got, err := maker.ValidateAccessToken(token)
	if err != nil || got.Hidden != nil || len(got.LabelFilter().Blocked) != 1 {
		t.Errorf("the token says %+v, %v", got, err)
	}
	if f := (&Claims{Hidden: []string{"away"}}).LabelFilter(); len(f.Blocked) != 1 {
		t.Errorf("without labels of their own: %+v", f)
	}
}
