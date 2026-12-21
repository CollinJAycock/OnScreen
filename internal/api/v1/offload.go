package v1

import (
	"context"
	"time"

	"github.com/onscreen/onscreen/internal/auth"
	"github.com/onscreen/onscreen/internal/mediastore"
)

// Object-storage offload policy for the media-byte routes (direct play,
// download, static-ABR segments).
//
// With object storage, mediastore.Serve can 302 a client to a presigned bucket
// URL instead of streaming the bytes. The bucket checks that URL, not this
// server: every later Range request goes straight to the bucket for as long as
// the URL is valid, and none of the gates these routes run on every request
// (the parental watch limit's allowed hours and daily budget, the stream
// limit's direct-play count, usage accrual, an admin stop, a session or epoch
// revocation) sees it. A URL valid for seconds is no answer: Chrome reuses the
// redirected URL for later Range reads, so it fails with a 403 mid-film rather
// than coming back here to be re-checked.
//
// So a viewer whose access is governed per request gets the bytes streamed
// through the server (offloadTTL returns 0), and every Range request re-runs
// the gates. Everyone else is redirected with a URL that lives about as long
// as the title.

// maxOffloadTTL caps a redirect's presigned URL: the stream token's lifetime,
// and the TTL used for a title with no known runtime.
const maxOffloadTTL = auth.StreamTokenTTL

// offloadSlack is added to a title's runtime for pauses, rewinds and a slow
// start, so an unrestricted viewer isn't cut off mid-title.
const offloadSlack = 2 * time.Hour

// offloadTTL returns how long a presigned URL handed to this viewer may live,
// or 0 when the bytes must stream through the server (see above). Restricted:
// a content-rating ceiling or label restriction, a parental watch-limit
// policy, or an admin-set concurrent-stream limit. A failed policy read counts
// as restricted: proxying only costs bandwidth, offloading loses the gate.
//
// It runs on every Range request, so when store won't presign for clients
// (local disk, which is most installs, or a CDN base without
// S3_CLIENT_PRESIGN; see mediastore.ClientPresigns) it answers 0 before any
// policy read: there is no URL whose lifetime the reads could decide.
func offloadTTL(ctx context.Context, store mediastore.Store, claims *auth.Claims, wl ItemWatchLimit, sl *StreamLimit, durationMS *int64) time.Duration {
	if claims == nil || !mediastore.ClientPresigns(store) {
		return 0
	}
	if claims.MaxContentRating != "" || claims.LabelFilter().Active() {
		return 0
	}
	if wl != nil {
		p, err := wl.GetPolicy(ctx, claims.UserID)
		if err != nil || p.Restricted() {
			return 0
		}
	}
	if sl.limited(ctx, claims.UserID) {
		return 0
	}
	return runtimeTTL(durationMS)
}

// runtimeTTL is a title's runtime plus offloadSlack, capped at maxOffloadTTL
// (also the answer when the runtime is unknown).
func runtimeTTL(durationMS *int64) time.Duration {
	if durationMS == nil || *durationMS <= 0 {
		return maxOffloadTTL
	}
	ttl := time.Duration(*durationMS)*time.Millisecond + offloadSlack
	if ttl > maxOffloadTTL {
		return maxOffloadTTL
	}
	return ttl
}
