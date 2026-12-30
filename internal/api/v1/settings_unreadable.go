package v1

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/onscreen/onscreen/internal/api/respond"
	"github.com/onscreen/onscreen/internal/i18n"
)

// A setting with a secret in it can be stored and still not be readable: when the
// server runs with another SECRET_KEY (settings.Service.Unreadable). On its page
// it looks empty. It can be read again with the old key, or after rotate-key, so
// no save may replace it by accident.

// sealedEntry is such a setting, as a request brings it.
type sealedEntry struct {
	name    string    // as in "unreadable"
	label   string    // for people
	core    []*string // address, account: with one of them, or a secret, it is another entry
	secrets []*string // what GET masks; nil or the mask: keep the stored one
	more    []*string // the rest of its text
	on      bool      // something in it is switched on
	leave   func()    // takes it out of the request
}

// errSettingsChanged refuses a save by a page that shows something else than what
// is stored now.
var errSettingsChanged = errors.New("the stored settings have changed since the page was opened")

// incompleteEntryError refuses a save with only a part of an entry that can't be
// read: there is nothing the part could be added to.
type incompleteEntryError struct{ label string }

func (e *incompleteEntryError) Error() string { return e.label + ": the stored entry can't be read" }

// keepUnreadable takes out of a request what the server can't read and nobody
// entered anew. A page sends back every field it shows, so that comes back empty.
// An error means that the save has to be refused; call it before anything is
// written.
//
// seen is what the sender takes for unreadable (nil: it doesn't say). If that is
// no longer so, SECRET_KEY has changed since the page was opened, or somebody else
// has entered or removed something. The page's empty fields, or its masks for
// secrets that it was shown, would then overwrite what is stored.
func keepUnreadable(unreadable []string, seen *[]string, entries []sealedEntry) error {
	for _, e := range entries {
		lost := slices.Contains(unreadable, e.name)
		if seen != nil && slices.Contains(*seen, e.name) != lost {
			return errSettingsChanged
		}
		if !lost {
			continue
		}
		entered := typed(e.core...) || typed(e.secrets...)
		if !entered && !e.on && !typed(e.more...) {
			e.leave()
			continue
		}
		if slices.ContainsFunc(e.secrets, func(f *string) bool { return f != nil && *f == maskedSecret }) {
			return errSettingsChanged // "keep the secret", which can't be read
		}
		// Whoever leaves a secret out means the same, unless they know that.
		if !entered || (seen == nil && slices.Contains(e.secrets, nil)) {
			return &incompleteEntryError{label: e.label}
		}
	}
	return nil
}

// refuseSave answers for an error of keepUnreadable.
func refuseSave(w http.ResponseWriter, r *http.Request, err error) {
	var incomplete *incompleteEntryError
	if errors.As(err, &incomplete) {
		respond.ValidationErrorT(w, r, "error.settings.unreadable", i18n.Params{"name": incomplete.label})
		return
	}
	respond.Fail(w, r, http.StatusConflict, "SETTINGS_CHANGED", "error.settings.changed", nil)
}

// typed reports whether an admin entered something in one of fields. Empty text
// and the mask are only what a page sends back.
func typed(fields ...*string) bool {
	return slices.ContainsFunc(fields, func(f *string) bool {
		return f != nil && strings.TrimSpace(*f) != "" && *f != maskedSecret
	})
}

// isOn reports whether one of flags is set.
func isOn(flags ...*bool) bool {
	return slices.ContainsFunc(flags, func(f *bool) bool { return f != nil && *f })
}
