// Package audit provides a lightweight audit logger that writes security-
// relevant events to the audit_log table. Logging is fire-and-forget: failures
// are logged but never propagated to callers.
package audit

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/onscreen/onscreen/internal/db/gen"
)

// Predefined audit actions.
const (
	ActionUserCreate     = "user.create"
	ActionUserDelete     = "user.delete"
	ActionUserRoleChange = "user.role_change"
	// ActionUserRatingChange records a change to a user's or managed
	// profile's parental content-rating ceiling. Distinct from
	// role_change so an operator can audit parental-control edits —
	// loosening a child's ceiling is exactly the action worth reviewing.
	ActionUserRatingChange = "user.rating_change"
	// ActionUserLabelRestrictionChange records a change to a user's (and its
	// managed profiles') blocked / allowed labels — a parental-control edit
	// like the rating ceiling, audited separately so it can be reviewed.
	ActionUserLabelRestrictionChange = "user.label_restriction_change"
	// ActionItemLabelsChange records admin label edits on items (one item or
	// a bulk apply). Labels drive per-user restrictions, so adding or
	// removing one changes who can see the item.
	ActionItemLabelsChange = "item.labels_change"
	ActionPasswordReset    = "user.password_reset"
	// ActionPasswordChange: a user changed their own password (PUT
	// /users/me/password); their other sign-ins were ended.
	ActionPasswordChange = "user.password_change"
	ActionLibraryCreate  = "library.create"
	ActionLibraryDelete  = "library.delete"
	ActionLibraryScan    = "library.scan"
	// ActionLibraryTrickplay: admin queued seek-bar thumbnail generation
	// for a whole library ("Generate now").
	ActionLibraryTrickplay = "library.trickplay_generate"
	ActionSettingsUpdate   = "settings.update"
	ActionInviteCreate     = "invite.create"
	// ActionLink*: linked servers (/admin/links). target is the invite or
	// link id; detail has the other server's name and key fingerprint.
	ActionLinkInvite         = "link.invite"
	ActionLinkInviteWithdraw = "link.invite_withdraw"
	ActionLinkAccept         = "link.accept"
	ActionLinkApprove        = "link.approve"
	ActionLinkUpdate         = "link.update"
	ActionLinkRemove         = "link.remove"
	ActionLinkShare          = "link.share"
	ActionLinkLibraryAdd     = "link.library_add"

	// ActionOutpost*: outposts (/admin/outposts). target is the setup code or
	// the outpost.
	ActionOutpostInvite = "outpost.invite"
	ActionOutpostUpdate = "outpost.update"
	ActionOutpostRemove = "outpost.remove"
	ActionLoginSuccess  = "auth.login_success"
	ActionLoginFailed   = "auth.login_failed"
	// ActionLoginThrottled: a password sign-in (local or LDAP) refused by the
	// brute-force throttle before the password was checked. target is the
	// attempted name; detail.scope is "source" (this name from this /24 or
	// /64) or "account" (this name from everywhere), detail.method "ldap"
	// for LDAP.
	ActionLoginThrottled = "auth.login_throttled"
	// ActionLoginTOTPPending: a correct password for a 2FA account; the
	// session waits on /auth/totp/verify. user_id/target are the account.
	ActionLoginTOTPPending = "auth.login_totp_pending"
	// ActionTOTPFailed: a wrong (or capped) second factor at sign-in for a
	// valid challenge. detail.locked is true when a guess cap refused it;
	// detail.secret_unreadable when it was an authenticator code and the
	// account's stored secret doesn't open with this server's SECRET_KEY.
	ActionTOTPFailed     = "auth.totp_failed"
	ActionItemEnrich     = "item.enrich"
	ActionItemMatchApply = "item.match_apply"
	// ActionItemDelete is the soft-delete-subtree admin action on
	// /items/{id}. Earlier code labelled this as item.match_apply, which
	// is the wrong action — match_apply is the metadata re-match action
	// and an admin reviewing the audit log can't distinguish a delete
	// from a re-match. Distinct action so retention/alerting on
	// destructive ops actually works.
	ActionItemDelete = "item.delete"
	// ActionItemEpisodeOrder is an admin setting (or clearing) a show's
	// episode order — aired / DVD / absolute — on /items/{id}/episode-order.
	ActionItemEpisodeOrder = "item.episode_order"
	// ActionItemBulkEdit is one admin bulk metadata edit (PATCH
	// /items/bulk): a single event carrying the item count and the fields
	// set, merged, locked and unlocked.
	ActionItemBulkEdit = "item.bulk_edit"
	// ActionSubtitleOffset is an admin setting the server-wide timing offset
	// of an external subtitle or an embedded subtitle stream.
	ActionSubtitleOffset = "subtitle.offset"

	// Webhook CRUD audit actions. Webhooks carry an encrypted secret
	// and an outbound URL — both privileged config — so create/update/
	// delete are recorded the same way library and arr-service CRUD are.
	ActionWebhookCreate  = "webhook.create"
	ActionWebhookUpdate  = "webhook.update"
	ActionWebhookDelete  = "webhook.delete"
	ActionTranscodeStart = "transcode.start"
	ActionTranscodeStop  = "transcode.stop"
	ActionBackupDownload = "backup.download"
	ActionBackupRestore  = "backup.restore"

	// arr-service admin CRUD — captures who configured an outbound arr
	// instance, since the api_key in the row is a privileged credential.
	ActionArrServiceCreate     = "arr_service.create"
	ActionArrServiceUpdate     = "arr_service.update"
	ActionArrServiceDelete     = "arr_service.delete"
	ActionArrServiceSetDefault = "arr_service.set_default"

	// Media-request admin actions — record who approved/declined what.
	ActionRequestApprove = "request.approve"
	ActionRequestDecline = "request.decline"
	ActionRequestDelete  = "request.delete"
	// A change to a user's media-request auto-approval toggles — granting one
	// lets that user's requests reach Radarr/Sonarr with no admin review.
	ActionUserRequestPermsChange = "user.request_permissions_change"

	// Media-issue ("Report a problem") admin actions. issue.update records a
	// report being resolved or dismissed; item.regrab records an admin asking
	// Radarr/Sonarr to search again (optionally blocklisting the last grab).
	ActionIssueUpdate = "issue.update"
	ActionItemRegrab  = "item.regrab"

	// Outbound notification agents (Discord / Telegram / ntfy / Gotify /
	// email). Each carries an encrypted credential and an outbound
	// destination, so CRUD and test sends are recorded like webhooks.
	ActionNotificationAgentCreate = "notification_agent.create"
	ActionNotificationAgentUpdate = "notification_agent.update"
	ActionNotificationAgentDelete = "notification_agent.delete"
	ActionNotificationAgentTest   = "notification_agent.test"

	// Podcast feed subscriptions. Each makes the server fetch an outbound
	// URL on a schedule and write files into a library, so subscribing,
	// changing and unsubscribing are recorded.
	ActionPodcastSubscribe   = "podcast.subscribe"
	ActionPodcastUpdate      = "podcast.update"
	ActionPodcastUnsubscribe = "podcast.unsubscribe"

	// Imports from a Plex / Jellyfin / Emby server. A run writes other
	// users' watch state, ratings and playlists, so starting and cancelling
	// one are recorded.
	ActionImportStart  = "import.start"
	ActionImportCancel = "import.cancel"

	// Admin impersonation. ViewAs lets an admin browse the home/library/etc.
	// surfaces as another user; without an audit trail the request log
	// attributes the GETs to the *target* user (since the synthetic claims
	// carry their identity), giving an admin a privacy-violating read
	// without any forensic record. Logged once per (admin, target, request)
	// tuple by the ViewAs middleware.
	ActionImpersonateBegin = "admin.impersonate"

	// ActionSessionsRevoked records the server itself wiping a user's whole
	// session family — every refresh session deleted and the session epoch
	// bumped, i.e. signed out on every device — with detail.reason saying why
	// (refresh_token_reuse, idp_admin_sync) and detail.sessions_deleted /
	// detail.epoch_bumped whether each half actually landed (false = a failed
	// revocation, also logged by the server). Both wipes used to leave only a
	// server-log line, so an operator asked "why was I logged out everywhere?"
	// found nothing on the audit page to answer with. user_id and target are
	// the affected user, not an actor: no admin did this.
	//
	// The same action also records the two REQUESTED bulk sign-outs, where
	// someone did act: reason user_signed_out_others ("sign out everywhere
	// else" from the signed-in devices list) and admin_signed_out_all (an
	// admin signing a user out on every device). For those, user_id is the
	// actor and target the affected user, as for every other admin action.
	ActionSessionsRevoked = "auth.sessions_revoked"

	// ActionRefreshReuseTolerated records a spent refresh token coming back
	// within the grace window after the rotation that retired it — almost
	// always one of the user's own clients racing itself or re-sending a
	// refresh whose response it lost. The token was refused (no new tokens),
	// but unlike the reuse in auth.sessions_revoked nothing was revoked: the
	// user stays signed in on their other devices. user_id and target are the
	// affected user. detail carries trigger, session_id,
	// seconds_since_last_seen (time since that rotation), user_agent and, when
	// the session has them, client_name / platform — never the token.
	ActionRefreshReuseTolerated = "auth.refresh_reuse_tolerated"

	// ActionSessionRevoked records one sign-in (refresh session) being
	// revoked from a signed-in devices list — by its owner or by an admin.
	// user_id is the actor, target the session owner; detail carries the
	// session_id, its device label, whether an admin did it (by_admin) and
	// whether it was the actor's own current session (current, i.e. a
	// sign-out).
	ActionSessionRevoked = "auth.session_revoked"

	// ActionUserStreamLimitsChange records an admin changing a user's
	// streaming caps (concurrent streams, bitrate, internet bitrate).
	ActionUserStreamLimitsChange = "user.streaming_limits_change"

	// ActionAPIKeyCreate / ActionAPIKeyDelete record a personal API key being
	// made or revoked. user_id is the actor, target the key's owner (the same
	// user, except when an admin revokes someone else's key); detail carries
	// key_id, name, the display prefix and scope — never the key itself.
	ActionAPIKeyCreate = "api_key.create"
	ActionAPIKeyDelete = "api_key.delete"

	// Two-factor (TOTP) changes. ActionTOTPEnable / ActionTOTPDisable record a
	// user turning their own 2FA on (activate) or off (with a code);
	// ActionTOTPSetupDenied a 2FA enrolment refused because the current
	// password was wrong (what a hijacked session trying to lock the owner out
	// looks like). user_id and target are the user. ActionTOTPReset records an
	// admin's "reset two-factor" on another account: user_id is the admin,
	// target the account; detail says whether 2FA was on and how many sign-ins
	// were ended. ActionTOTPResetDenied is that reset refused at the admin's
	// own password step-up.
	ActionTOTPEnable      = "auth.totp_enable"
	ActionTOTPDisable     = "auth.totp_disable"
	ActionTOTPSetupDenied = "auth.totp_setup_denied"
	ActionTOTPReset       = "auth.totp_reset"
	ActionTOTPResetDenied = "auth.totp_reset_denied"

	// ActionUserDataExport records a "Download my data" archive being made.
	// user_id is the actor, target the account exported (the same user, or
	// another one when an admin answers a data request — detail.by_admin).
	ActionUserDataExport = "user.data_export"
	// ActionOptimizeRequest / ActionOptimizeDelete record an admin queueing
	// optimized versions (Optimize… on items, a library or a collection —
	// each one an encode that takes server time and disk) and deleting one.
	// detail carries the profile and the selection's counts, or the deleted
	// version's id, profile and state.
	ActionOptimizeRequest = "optimize.request"
	ActionOptimizeDelete  = "optimize.delete"
	// ActionPhotoFaceDataDelete records an admin deleting all face data
	// (faces, people, detection records) of one photo library, or of every
	// library. Target is the library ID or "all"; detail carries the counts.
	ActionPhotoFaceDataDelete = "photo.face_data_delete"
)

// AuditDB is the minimal database interface for writing audit log entries.
type AuditDB interface {
	InsertAuditLog(ctx context.Context, arg gen.InsertAuditLogParams) error
}

// Logger writes audit events to the database.
type Logger struct {
	q  AuditDB
	lg *slog.Logger
}

// New creates a new audit Logger.
func New(q AuditDB, lg *slog.Logger) *Logger {
	return &Logger{q: q, lg: lg}
}

// Log records an audit event. It serialises detail to JSON, then fires a
// goroutine so the caller is never blocked by the DB write. Errors are logged
// but never returned.
func (l *Logger) Log(ctx context.Context, userID *uuid.UUID, action string, target string, detail map[string]any, ipAddr string) {
	var detailBytes []byte
	if detail != nil {
		var err error
		detailBytes, err = json.Marshal(detail)
		if err != nil {
			l.lg.Warn("audit: marshal detail", "err", err, "action", action)
			detailBytes = nil
		}
	}

	var targetPtr *string
	if target != "" {
		targetPtr = &target
	}

	var ipPtr *netip.Addr
	if ipAddr != "" {
		if a, err := netip.ParseAddr(ipAddr); err == nil {
			ipPtr = &a
		}
	}

	var pgUID pgtype.UUID
	if userID != nil {
		pgUID = pgtype.UUID{Bytes: *userID, Valid: true}
	}

	params := gen.InsertAuditLogParams{
		UserID: pgUID,
		Action: action,
		Target: targetPtr,
		Detail: detailBytes,
		IpAddr: ipPtr,
	}

	// Fire-and-forget — use a background context so the write completes even
	// if the HTTP request context is cancelled, but cap at 5 s so we don't
	// block shutdown indefinitely.
	go func() {
		bgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := l.q.InsertAuditLog(bgCtx, params); err != nil {
			l.lg.Error("audit: insert failed", "err", err, "action", action)
		}
	}()
}

// ClientIP extracts the client IP address for the audit log.
//
// It returns r.RemoteAddr with any port stripped, and does NOT read
// X-Forwarded-For itself. Two bugs are fixed here:
//
//  1. It used to return the raw X-Forwarded-For header whenever present, with
//     no trusted-peer gate — so any client could forge its own audit-log IP,
//     including on failed-login records. Its comment claimed the header was
//     "already validated by chi's RealIP middleware", but this codebase
//     deliberately removed chi's RealIP (which honours the header
//     unconditionally) in favour of middleware.TrustedRealIP. That middleware
//     has already rewritten RemoteAddr from X-Forwarded-For when — and only
//     when — the peer is a trusted proxy, so reading the header again here
//     both duplicated and undermined the check.
//
//  2. It returned "host:port", which netip.ParseAddr rejects, so Logger.Log
//     silently stored NULL for ip_addr on every non-proxied deployment. The
//     audit log's IP column was effectively always empty.
func ClientIP(r *http.Request) string {
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		return host
	}
	return r.RemoteAddr
}
