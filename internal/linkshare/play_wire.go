package linkshare

import (
	"regexp"

	"github.com/google/uuid"
)

// Playing a title from a linked server, or an outpost's from its main server
// (docs/federation-design.md, section 5). Its bytes come over the link, and are played or
// converted as if they were here.

const (
	pathPlay   = "/link/v1/play"
	pathExtras = "/link/v1/extras"

	// headerViewer says for whom: somebody of an outpost's household, and otherwise an id
	// that means nothing outside the server that made it.
	headerViewer = "X-Onscreen-Viewer"
	// headerRefused is the reason of a refusal that isn't about the title
	// (mediastore.RefusedStreams and so on).
	headerRefused = "X-Onscreen-Refused"
)

// playReply is what belongs to a title besides its films: see keepReply.
type playReply struct {
	Files []playFile  `json:"files"`
	Seek  *keepThumbs `json:"seek,omitempty"`
}

type playFile struct {
	ID        uuid.UUID      `json:"id"`
	Subtitles []keepSubtitle `json:"subtitles,omitempty"`
	Offsets   []keepOffset   `json:"offsets,omitempty"`
}

// remoteKey is a file's path in the database while it is on a linked server. See
// UpsertLinkedFile.
var remoteKey = regexp.MustCompile(`^link://([0-9a-f-]{36})/([0-9a-f-]{36})$`)

// parseRemote takes a remote file's path apart.
func parseRemote(key string) (link, file uuid.UUID, ok bool) {
	m := remoteKey.FindStringSubmatch(key)
	if m == nil {
		return uuid.Nil, uuid.Nil, false
	}
	link, err1 := uuid.Parse(m[1])
	file, err2 := uuid.Parse(m[2])
	return link, file, err1 == nil && err2 == nil
}
