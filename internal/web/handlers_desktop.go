package web

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ddletotam/ddmailserver/internal/db"
	"github.com/ddletotam/ddmailserver/internal/feedtrim"
	"github.com/ddletotam/ddmailserver/internal/logmask"
	"github.com/ddletotam/ddmailserver/internal/models"
	"github.com/ddletotam/ddmailserver/internal/notify"
	"github.com/ddletotam/ddmailserver/internal/outbox"
	"github.com/ddletotam/ddmailserver/internal/parser"
	msgsvc "github.com/ddletotam/ddmailserver/internal/service/messages"
	spamsvc "github.com/ddletotam/ddmailserver/internal/service/spam"
	"github.com/ddletotam/ddmailserver/internal/timeutil"
	"github.com/gorilla/mux"
)

// ── Auth ──

// HandleDesktopLogin authenticates via username+password and returns a JWT.
func (s *Server) HandleDesktopLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	ip := s.clientIP.FromRequest(r)
	if !s.authLimiter.Allow(ip, req.Username) {
		log.Printf("Desktop login throttled for user: %s from %s", req.Username, ip)
		respondError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}

	user, err := s.database.UserByLogin(strings.TrimSpace(req.Username))
	if err != nil {
		s.authLimiter.Failure(ip, req.Username, req.Password)
		respondError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	if user.FromDirectory() && user.DirBlocked {
		s.authLimiter.Failure(ip, req.Username, req.Password)
		respondError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	if err := s.database.CheckUserPassword(user, req.Password); err != nil {
		if errors.Is(err, db.ErrDirectoryUnavailable) {
			respondError(w, http.StatusServiceUnavailable, directoryUnavailableMsg)
			return
		}
		s.authLimiter.Failure(ip, req.Username, req.Password)
		respondError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	// Administrator accounts have no mail (migration 061): same answer as a
	// wrong password, the client cannot do anything with one.
	if user.Blocked() || user.IsAdmin() || user.IsMailbox() {
		respondError(w, http.StatusUnauthorized, "invalid credentials")
		return
	}
	s.authLimiter.Success(ip, user.Username)

	token, err := GenerateToken(user.ID, user.Username, s.jwtSecret)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "failed to generate token")
		return
	}

	respondJSON(w, http.StatusOK, map[string]interface{}{
		"token":    token,
		"user_id":  user.ID,
		"username": user.Username,
	})
}

// HandleDesktopRefresh issues a new JWT in exchange for any signature-valid
// token (even if expired). The user must still exist and not be banned.
func (s *Server) HandleDesktopRefresh(w http.ResponseWriter, r *http.Request) {
	authHeader := r.Header.Get("Authorization")
	if authHeader == "" {
		respondError(w, http.StatusUnauthorized, "missing authorization header")
		return
	}
	parts := strings.SplitN(authHeader, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		respondError(w, http.StatusUnauthorized, "invalid authorization header")
		return
	}

	claims, err := ValidateTokenAllowExpired(parts[1], s.jwtSecret)
	if err != nil {
		respondError(w, http.StatusUnauthorized, "invalid token")
		return
	}

	// Hard ceiling on how old a refreshable token can be. Without this any
	// signature-valid token, including one stolen from a decommissioned
	// laptop years ago, could be exchanged for a fresh one indefinitely.
	// 30 days keeps the "no forced re-login during normal use" property
	// while putting a floor under stale-credential exposure.
	const maxRefreshAge = 30 * 24 * time.Hour
	if claims.IssuedAt != nil && time.Since(claims.IssuedAt.Time) > maxRefreshAge {
		respondError(w, http.StatusUnauthorized, "token too old to refresh, please log in again")
		return
	}

	user, err := s.database.GetUserByID(claims.UserID)
	if err != nil || user.Blocked() {
		respondError(w, http.StatusUnauthorized, "user not found or banned")
		return
	}

	token, err := GenerateToken(user.ID, user.Username, s.jwtSecret)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "failed to generate token")
		return
	}

	respondJSON(w, http.StatusOK, map[string]interface{}{
		"token":    token,
		"user_id":  user.ID,
		"username": user.Username,
	})
}

// ── Desktop auth middleware (Bearer token → full User in context) ──

// DesktopAuthMiddleware validates a Bearer JWT and loads the full User object.
func (s *Server) DesktopAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		if authHeader == "" {
			respondError(w, http.StatusUnauthorized, "missing authorization header")
			return
		}
		parts := strings.SplitN(authHeader, " ", 2)
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
			respondError(w, http.StatusUnauthorized, "invalid authorization header")
			return
		}

		claims, err := ValidateToken(parts[1], s.jwtSecret)
		if err != nil {
			respondError(w, http.StatusUnauthorized, "invalid token")
			return
		}

		user, err := s.database.GetUserByID(claims.UserID)
		if err != nil || user.Blocked() || user.IsAdmin() || user.IsMailbox() {
			respondError(w, http.StatusUnauthorized, "user not found or banned")
			return
		}

		s.database.TouchActive(user.ID)
		ctx := r.Context()
		ctx = setUserContext(ctx, user)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// ── Folders ──

// DesktopFolder is the JSON shape the desktop client expects.
type DesktopFolder struct {
	Name       string `json:"name"`
	Delimiter  string `json:"delimiter"`
	Unread     uint32 `json:"unread"`
	Total      uint32 `json:"total"`
	SpecialUse string `json:"special_use"`
}

func folderSpecialUse(folderType string) string {
	switch folderType {
	case "inbox":
		return "\\Inbox"
	case "sent":
		return "\\Sent"
	case "drafts":
		return "\\Drafts"
	case "trash":
		return "\\Trash"
	case "junk":
		return "\\Junk"
	case "archive":
		return "\\Archive"
	default:
		return ""
	}
}

// HandleDesktopFolders returns folders with unread/total counts.
func (s *Server) HandleDesktopFolders(w http.ResponseWriter, r *http.Request) {
	user := s.GetUserFromContext(r.Context())
	if user == nil {
		respondError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	folders, err := s.database.GetFoldersByUser(user.ID)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "failed to get folders")
		return
	}

	result := []DesktopFolder{}
	for _, f := range folders {
		total, unread, _ := s.database.GetFolderMessageCounts(f.ID)
		result = append(result, DesktopFolder{
			Name:       f.Name,
			Delimiter:  "/",
			Unread:     uint32(unread),
			Total:      uint32(total),
			SpecialUse: folderSpecialUse(f.Type),
		})
	}

	respondJSON(w, http.StatusOK, result)
}

// ── Search ──

// HandleDesktopSearch runs full-text search via Meilisearch.
func (s *Server) HandleDesktopSearch(w http.ResponseWriter, r *http.Request) {
	user := s.GetUserFromContext(r.Context())
	if user == nil {
		respondError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	query := r.URL.Query().Get("q")
	if query == "" {
		respondJSON(w, http.StatusOK, []interface{}{})
		return
	}

	limitStr := r.URL.Query().Get("limit")
	limit := 30
	if n, err := strconv.Atoi(limitStr); err == nil && n > 0 && n <= 200 {
		limit = n
	}

	if s.searchIndexer == nil {
		respondError(w, http.StatusServiceUnavailable, "search not available")
		return
	}

	results, err := s.searchIndexer.Search(user.ID, query, limit, 0)
	if err != nil {
		log.Printf("Desktop search error: %v", err)
		respondError(w, http.StatusInternalServerError, "search failed")
		return
	}

	respondJSON(w, http.StatusOK, results.Hits)
}

// ── Messages ──

// HandleDesktopMessageSource returns the raw RFC-822 source of a message.
func (s *Server) HandleDesktopMessageSource(w http.ResponseWriter, r *http.Request) {
	user := s.GetUserFromContext(r.Context())
	if user == nil {
		respondError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	id, err := strconv.ParseInt(mux.Vars(r)["id"], 10, 64)
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid message id")
		return
	}

	msg, err := s.database.GetMessageByID(id)
	if err != nil || msg.UserID != user.ID {
		respondError(w, http.StatusNotFound, "message not found")
		return
	}

	w.Header().Set("Content-Type", "message/rfc822")

	// Prefer the original RFC-822 bytes (stored on receive in MX and on Sent
	// copy by outbox.Service.SaveSentCopy). Fall back to a stitched
	// reconstruction for legacy rows pre-dating that migration — at least
	// the user sees the headers and plain body instead of an empty modal.
	if raw, err := s.database.GetMessageRawEmail(msg.ID); err == nil && len(raw) > 0 {
		w.Write(raw)
		return
	}

	fmt.Fprintf(w, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: %s\r\n\r\n%s",
		msg.From, msg.To, msg.Subject, timeutil.FromMs(msg.Date).Format("Mon, 02 Jan 2006 15:04:05 -0700"),
		msg.MessageID, msg.Body)
}

// HandleDesktopMessagePart returns the binary content of an inline message part by Content-ID.
func (s *Server) HandleDesktopMessagePart(w http.ResponseWriter, r *http.Request) {
	user := s.GetUserFromContext(r.Context())
	if user == nil {
		respondError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	id, err := strconv.ParseInt(mux.Vars(r)["id"], 10, 64)
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid message id")
		return
	}

	msg, err := s.database.GetMessageByID(id)
	if err != nil || msg.UserID != user.ID {
		respondError(w, http.StatusNotFound, "message not found")
		return
	}

	cid := mux.Vars(r)["cid"]
	att, err := s.database.GetAttachmentByContentID(msg.ID, cid)
	if err != nil || att == nil || len(att.Data) == 0 {
		respondError(w, http.StatusNotFound, "part not found")
		return
	}

	w.Header().Set("Content-Type", att.ContentType)
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("Content-Length", strconv.Itoa(len(att.Data)))
	w.Write(att.Data)
}

// HandleDesktopAttachment streams the binary content of a non-inline
// attachment by its index — the same index the client received from
// HandleDesktopConversationMessages, which is the position in the
// `attachments` rows ordered by id. The endpoint sets a Content-
// Disposition so HTTP clients that follow the header get a sensible
// default filename (Rust side overrides this anyway).
func (s *Server) HandleDesktopAttachment(w http.ResponseWriter, r *http.Request) {
	user := s.GetUserFromContext(r.Context())
	if user == nil {
		respondError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	msgID, err := strconv.ParseInt(mux.Vars(r)["id"], 10, 64)
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid message id")
		return
	}
	index, err := strconv.Atoi(mux.Vars(r)["index"])
	if err != nil || index < 0 {
		respondError(w, http.StatusBadRequest, "invalid index")
		return
	}

	msg, err := s.database.GetMessageByID(msgID)
	if err != nil || msg.UserID != user.ID {
		respondError(w, http.StatusNotFound, "message not found")
		return
	}

	atts, err := s.database.GetAttachmentsByMessageID(msgID)
	if err != nil || index >= len(atts) {
		respondError(w, http.StatusNotFound, "attachment not found")
		return
	}
	meta := atts[index]
	full, err := s.database.GetAttachmentByID(meta.ID)
	if err != nil || full == nil || len(full.Data) == 0 {
		respondError(w, http.StatusNotFound, "attachment data missing")
		return
	}

	w.Header().Set("Content-Type", full.ContentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(full.Data)))
	// RFC 5987 encoding for non-ASCII filenames (e.g. Cyrillic). Mail
	// attachments routinely have Russian names — encoding via the
	// `filename*` param keeps them intact through any HTTP middleware.
	displayName := parser.DecodeMIMEHeader(full.Filename)
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename*=UTF-8''%s`, url.PathEscape(displayName)))
	w.Write(full.Data)
}

// HandleDesktopSetFlags updates flags on messages.
// Accepts client format: {"messages":[{"folder":"X","uid":123},...], "flags":"\\Seen", "add":true}
// where "uid" is actually messages.id (DB primary key) in native mode.
func (s *Server) HandleDesktopSetFlags(w http.ResponseWriter, r *http.Request) {
	user := s.GetUserFromContext(r.Context())
	if user == nil {
		respondError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	var req struct {
		Messages []struct {
			Folder    string `json:"folder"`
			UID       int64  `json:"uid"` // messages.id — legacy/volatile
			MessageID string `json:"message_id"`
		} `json:"messages"`
		Flags string `json:"flags"`
		Add   bool   `json:"add"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// Unknown flag names (keywords) were always a silent no-op here.
	update, known := msgsvc.FlagUpdateFor(req.Flags, req.Add)

	anyVisibleChange := false
	changedFolder := ""
	failed := 0
	for _, ref := range req.Messages {
		if !known {
			break
		}
		msg := s.resolveMsgRef(user.ID, ref.MessageID, ref.UID)
		if msg == nil {
			continue
		}

		// Same path as IMAP STORE: the service writes the flag and queues
		// the full post-update state for an external account's source
		// server, atomically; a no-op re-assert writes and queues nothing.
		res, err := s.messageService().SetFlags(r.Context(), user.ID, msg.ID, update)
		if err != nil {
			if errors.Is(err, msgsvc.ErrNotFound) {
				continue
			}
			log.Printf("desktop set-flags: msg %d: %v", msg.ID, err)
			failed++
			continue
		}

		// Only seen/flagged/answered are user-visible unread-state changes
		// worth a push; \Deleted and \Draft ride their own flows.
		if res.VisibleChanged() {
			anyVisibleChange = true
			if changedFolder == "" {
				changedFolder = ref.Folder
			}
		}
	}

	// Push so OTHER connected desktops of this user converge immediately
	// (multi-device). The originator gets an echo too — it reacts with one
	// cheap delta fetch, which is harmless.
	if anyVisibleChange && s.notifyHub != nil {
		s.notifyHub.Publish(notify.Event{
			UserID:  user.ID,
			Type:    notify.EventFlagsChanged,
			Mailbox: changedFolder,
		})
	}

	// A failed write used to be swallowed and reported as "ok": the client
	// showed the new state, the server never stored it. Every message is
	// still attempted (the update is idempotent, a retry is safe).
	if failed > 0 {
		respondError(w, http.StatusInternalServerError, "set flags failed")
		return
	}
	respondJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// messageService returns the shared message service; a Server built without
// New (tests) gets one over its own database handle.
func (s *Server) messageService() *msgsvc.Service {
	if s.messages != nil {
		return s.messages
	}
	return msgsvc.NewWithDB(s.database)
}

// HandleDesktopMarkSpamByDomain implements the sidebar's "Spam by domain"
// action: insert a domain-level spam rule, then flag every supplied message
// (an entire conversation, in practice) as spam. The rule covers future
// deliveries; the explicit message flagging covers the past so the conv
// disappears from the desktop immediately.
func (s *Server) HandleDesktopMarkSpamByDomain(w http.ResponseWriter, r *http.Request) {
	user := s.GetUserFromContext(r.Context())
	if user == nil {
		respondError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	var req struct {
		Domain   string `json:"domain"`
		Messages []struct {
			Folder    string `json:"folder"`
			UID       int64  `json:"uid"`
			MessageID string `json:"message_id"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	domain := strings.ToLower(strings.TrimSpace(req.Domain))
	if domain == "" || !strings.Contains(domain, ".") {
		respondError(w, http.StatusBadRequest, "invalid domain")
		return
	}

	rule := &db.SpamRule{
		UserID:    user.ID,
		RuleType:  "domain",
		RuleValue: domain,
		Action:    "spam",
	}
	if err := s.database.CreateSpamRule(rule); err != nil {
		log.Printf("desktop spam-by-domain: create rule for %s: %v", domain, err)
		respondError(w, http.StatusInternalServerError, "create rule failed")
		return
	}

	marked := 0
	for _, m := range req.Messages {
		msg := s.resolveMsgRef(user.ID, m.MessageID, m.UID)
		if msg == nil {
			continue
		}
		if err := s.database.MarkMessageAsSpam(msg.ID, &rule.ID); err != nil {
			log.Printf("desktop spam-by-domain: mark %d: %v", msg.ID, err)
			continue
		}
		marked++
	}

	log.Printf("desktop spam-by-domain: domain=%s rule_id=%d marked=%d/%d", domain, rule.ID, marked, len(req.Messages))
	respondJSON(w, http.StatusOK, map[string]int{"rule_id": int(rule.ID), "marked": marked})
}

// HandleDesktopBlacklistAndPurge implements the chat-header "Spam"
// quick-action: blacklist the sender (domain or address) AND
// hard-DELETE every message from that sender for this user. Hard-
// delete, not soft — user intent is "this is unwanted and I don't
// want it anywhere, including the spam vault." "Anywhere" includes the
// source server of an external account: the purge queues the upstream
// delete (messages.Service.Purge). Future arrivals from the same sender
// still get caught by the new spam rule and land is_spam=true at import
// time.
//
// Per-user: the spam rule is scoped to user_id, so no cross-account
// pollution. Existing rules for the same (rule_type, rule_value)
// upsert via the unique constraint, so this is idempotent on the
// rule side too.
func (s *Server) HandleDesktopBlacklistAndPurge(w http.ResponseWriter, r *http.Request) {
	user := s.GetUserFromContext(r.Context())
	if user == nil {
		respondError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	var req struct {
		// Domain/Address are the client's best guess — used ONLY as a
		// fallback when MessageIDs resolve no sender (e.g. IMAP provider).
		Domain  string `json:"domain"`
		Address string `json:"address"`
		// Scope: "address" blocks the exact sender, "domain" blocks the
		// whole domain (needed for spammers rotating random local-parts).
		Scope string `json:"scope"`
		// MessageIDs identifies the conversation rows the user is looking
		// at. The REAL sender is resolved from these rows server-side —
		// the client's counterpart guess is unreliable for BCC-blasts,
		// where From and To both land in the participant set (the old
		// code blacklisted counterparts.first(), often the To address).
		// Also hard-deleted directly so outgoing-from-us threads vanish.
		MessageIDs []int64 `json:"message_ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	// Rules from the REAL senders of the rows, rule creation and the purge
	// (one transaction, literal sender match, delete-sync for external
	// accounts) live in the spam service.
	res, err := spamsvc.NewBlocker(s.database, s.messageService()).BlockAndPurge(r.Context(), user.ID, spamsvc.BlockRequest{
		MessageIDs:      req.MessageIDs,
		FallbackAddress: req.Address,
		FallbackDomain:  req.Domain,
		Scope:           req.Scope,
	})
	if errors.Is(err, spamsvc.ErrNoSender) {
		respondError(w, http.StatusBadRequest, "no sender to block")
		return
	}
	if err != nil {
		log.Printf("blacklist-and-purge: user=%d: %v", user.ID, err)
		respondError(w, http.StatusInternalServerError, "purge failed")
		return
	}

	primary := res.Rules[0]
	log.Printf("blacklist-and-purge: user=%d rules=%d primary=%s=%s deleted=%d queued_remote=%d",
		user.ID, len(res.Rules), primary.Type, primary.Value, res.Deleted, res.QueuedRemote)
	respondJSON(w, http.StatusOK, map[string]any{
		"deleted":    res.Deleted,
		"rule_type":  primary.Type,
		"rule_value": primary.Value,
		"rule_count": len(res.Rules),
	})
}

// HandleDesktopDeleteMessages soft-deletes a batch of messages by ID. Used by
// the "Delete conversation" action in the desktop sidebar — soft delete keeps
// the rows around (and out of the conversation list, since GetMessagesByUser
// filters them) so the user can recover from vault if needed.
func (s *Server) HandleDesktopDeleteMessages(w http.ResponseWriter, r *http.Request) {
	user := s.GetUserFromContext(r.Context())
	if user == nil {
		respondError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	var req struct {
		Messages []struct {
			Folder    string `json:"folder"`
			UID       int64  `json:"uid"`
			MessageID string `json:"message_id"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	deleted := 0
	queued := 0
	for _, ref := range req.Messages {
		msg := s.resolveMsgRef(user.ID, ref.MessageID, ref.UID)
		if msg == nil {
			continue
		}
		// Soft delete (vault) + for an external account the delete queued
		// for the source server, in one transaction — see messages.Delete.
		res, err := s.messageService().Delete(r.Context(), user.ID, msg.ID)
		if err != nil {
			if !errors.Is(err, msgsvc.ErrNotFound) {
				log.Printf("desktop delete: msg %d: %v", msg.ID, err)
			}
			continue
		}
		deleted++
		if res.Queued {
			queued++
		}
	}

	log.Printf("desktop delete: soft-deleted %d/%d messages, queued %d for remote sync", deleted, len(req.Messages), queued)

	// Notify the user's OTHER connected clients so they drop the deleted
	// conversations instead of leaving dangling titles whose bodies 404.
	// The originating client already updated optimistically; a redundant
	// resync there is harmless.
	if deleted > 0 && s.notifyHub != nil {
		s.notifyHub.Publish(notify.Event{
			UserID:   user.ID,
			Type:     notify.EventExpunge,
			Username: user.Username,
			Mailbox:  "INBOX",
		})
	}

	respondJSON(w, http.StatusOK, map[string]int{"deleted": deleted, "queued_remote": queued})
}

// ── Change journal ──

// DesktopChangesResponse is the /changes payload: the journal tail since the
// client's cursor, plus the head and reset signal. See migration 043.
type DesktopChangesResponse struct {
	Entries      []db.MessageChange `json:"entries"`
	LatestSeq    int64              `json:"latest_seq"`
	LowWatermark int64              `json:"low_watermark"`
	// Reset tells the client its cursor is unusable (new client, or fell behind
	// retention) — it should full-resync via /conversations and adopt LatestSeq
	// instead of replaying Entries (which are empty in that case).
	Reset bool `json:"reset"`
}

// HandleDesktopChanges serves the change journal tail. The client tracks the
// global `seq` cursor and reads incremental changes — crucially including
// DELETE tombstones, which the conversation delta never reported. This is what
// replaces the periodic full resync.
func (s *Server) HandleDesktopChanges(w http.ResponseWriter, r *http.Request) {
	user := s.GetUserFromContext(r.Context())
	if user == nil {
		respondError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)

	entries, latest, low, err := s.database.GetMessageChanges(user.ID, since, 5000)
	if err != nil {
		log.Printf("desktop changes: %v", err)
		respondError(w, http.StatusInternalServerError, "journal read failed")
		return
	}

	respondJSON(w, http.StatusOK, DesktopChangesResponse{
		Entries:      entries,
		LatestSeq:    latest,
		LowWatermark: low,
		Reset:        since <= 0 || since < low,
	})
}

// ── Identities ──

// HandleDesktopIdentities returns the user's email identities.
func (s *Server) HandleDesktopIdentities(w http.ResponseWriter, r *http.Request) {
	user := s.GetUserFromContext(r.Context())
	if user == nil {
		respondError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	type Identity struct {
		Email     string `json:"email"`
		Name      string `json:"name"`
		Signature string `json:"signature"`
		IsDefault bool   `json:"is_default"`
		// Per-identity capabilities: whether the client may offer creating a
		// new event / contact "under" this address. Derived from the writable
		// sources associated with the identity (see docs/unified-identity-
		// aggregation.md). Per-event editability is reported separately on
		// each event.
		CanCreateEvents   bool `json:"can_create_events"`
		CanCreateContacts bool `json:"can_create_contacts"`
		// Credentials of this identity's account or sources that the
		// provider rejects, with the login pause (contract §5д-тер).
		// Absent when everything logs in fine.
		AuthFailures []models.AuthFailureView `json:"auth_failures,omitempty"`
	}

	// Writable-identity sets (best-effort: on error, capabilities stay false).
	calWritable, _ := s.database.WritableCalendarIdentities(user.ID)
	contactWritable, _ := s.database.WritableContactIdentities(user.ID)
	authFailures := s.identityAuthFailures(user.ID)
	mkIdentity := func(email, name string, isDefault bool) Identity {
		return Identity{
			Email:             email,
			Name:              name,
			IsDefault:         isDefault,
			CanCreateEvents:   calWritable[email],
			CanCreateContacts: contactWritable[email],
			AuthFailures:      authFailures[strings.ToLower(email)],
		}
	}

	identities := []Identity{}

	// Local mailboxes
	mailboxes, err := s.database.GetMailboxesWithDomainByUserID(user.ID)
	if err == nil {
		for i, mb := range mailboxes {
			if !mb.Enabled {
				continue
			}
			email := fmt.Sprintf("%s@%s", mb.LocalPart, mb.DomainName)
			identities = append(identities, mkIdentity(email, user.Username, i == 0))
		}
	}

	// External accounts + aliases
	accounts, err := s.database.GetAccountsByUserID(user.ID)
	if err == nil {
		for _, acc := range accounts {
			if acc.Email == "" || !acc.Enabled {
				continue
			}
			identities = append(identities, mkIdentity(acc.Email, acc.Name, len(identities) == 0))
			for _, alias := range acc.GetAliases() {
				identities = append(identities, mkIdentity(alias, acc.Name, false))
			}
		}
	}

	if len(identities) == 0 {
		identities = append(identities, mkIdentity(user.Username, user.Username, true))
	}

	respondJSON(w, http.StatusOK, identities)
}

// identityAuthFailures groups the user's rejected credentials by identity
// address (lowercased): an account's IMAP/SMTP under its address and every
// alias (they send through the same SMTP login), a calendar or contact source
// under its identity_email. Best-effort: on error nothing is reported.
func (s *Server) identityAuthFailures(userID int64) map[string][]models.AuthFailureView {
	out := make(map[string][]models.AuthFailureView)
	states, err := s.database.GetAuthBackoffsByUser(userID)
	if err != nil {
		log.Printf("desktop identities: auth failures: %v", err)
		return out
	}
	if len(states) == 0 {
		return out
	}
	add := func(email string, st *models.AuthBackoff) {
		if email = strings.ToLower(strings.TrimSpace(email)); email != "" {
			out[email] = append(out[email], st.View())
		}
	}
	for _, st := range states {
		switch st.SubjectKind {
		case models.AuthSubjectIMAP, models.AuthSubjectSMTP:
			acc, err := s.database.GetAccountByID(st.SubjectID)
			if err != nil || acc.UserID != userID {
				continue
			}
			add(acc.Email, st)
			for _, alias := range acc.GetAliases() {
				add(alias, st)
			}
		case models.AuthSubjectCalDAV:
			src, err := s.database.GetCalendarSourceByID(st.SubjectID)
			if err != nil || src == nil || src.UserID != userID {
				continue
			}
			add(src.IdentityEmail, st)
		case models.AuthSubjectCardDAV:
			src, err := s.database.GetContactSourceByID(st.SubjectID)
			if err != nil || src == nil || src.UserID != userID {
				continue
			}
			add(src.IdentityEmail, st)
		}
	}
	return out
}

// ── Send ──

// HandleDesktopSend queues a message for sending.
func (s *Server) HandleDesktopSend(w http.ResponseWriter, r *http.Request) {
	user := s.GetUserFromContext(r.Context())
	if user == nil {
		respondError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	var req struct {
		From        string   `json:"from"`
		To          []string `json:"to"`
		Cc          []string `json:"cc"`
		Subject     string   `json:"subject"`
		HTML        string   `json:"html"`
		Text        string   `json:"text"`
		InReplyTo   string   `json:"in_reply_to"`
		References  string   `json:"references"`
		Attachments []struct {
			Filename  string  `json:"filename"`
			MimeType  string  `json:"mime_type"`
			Content   []byte  `json:"content"`
			ContentID *string `json:"content_id"`
		} `json:"attachments"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		// A silent 400 here was invisible: the client looked like it sent.
		// Log the reason, and translate the body-limit case (attachments too
		// big) into a clear 413 the client can show verbatim.
		if strings.Contains(err.Error(), "request body too large") {
			log.Printf("Desktop send from user %d rejected: body exceeds %d MB (attachments too large)",
				user.ID, MaxMailBodySize>>20)
			respondError(w, http.StatusRequestEntityTooLarge,
				fmt.Sprintf("attachments too large (limit %d MB)", MaxMailBodySize>>20))
			return
		}
		log.Printf("Desktop send from user %d: bad request body: %v", user.ID, err)
		respondError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	// Every field below ends up in a header. A line break in an address or
	// threading field would let the caller inject headers — a second From
	// among them — so those are refused; a stray one in the subject is
	// just flattened.
	req.Subject = strings.NewReplacer("\r", " ", "\n", " ").Replace(req.Subject)
	for _, v := range append(append([]string{req.From, req.InReplyTo, req.References}, req.To...), req.Cc...) {
		if strings.ContainsAny(v, "\r\n") {
			respondError(w, http.StatusBadRequest, "header fields must not contain line breaks")
			return
		}
	}

	// The sender must be one of the user's own addresses, and it decides
	// how the message leaves: relay through the external account, or direct
	// delivery (DKIM-signed by us) for a local mailbox. Same rule as SMTP
	// submission — see db.SenderIdentities.
	fromEmail, err := db.ParseSingleSender(req.From)
	if err != nil {
		log.Printf("Desktop send from user %d: %v", user.ID, err)
		respondError(w, http.StatusBadRequest, "invalid from address")
		return
	}
	owned, err := db.SenderIdentities(s.senderIdentityStore(), user.ID)
	if err != nil {
		log.Printf("Desktop send from user %d: resolving identities: %v", user.ID, err)
		respondError(w, http.StatusInternalServerError, "failed to resolve sender")
		return
	}
	accountID, ok := owned[fromEmail]
	if !ok {
		log.Printf("Desktop send from user %d rejected: sender %s not owned", user.ID, logmask.Addr(fromEmail))
		respondError(w, http.StatusForbidden, "sender address not owned by user")
		return
	}

	// Staff send under the name from their card unless they set their own
	// (docs/corporate-plan.md, stage 2).
	req.From = s.withStaffName(user.ID, req.From)

	outboxMsg := &models.OutboxMessage{
		UserID:    user.ID,
		AccountID: accountID,
		From:      req.From,
		To:        strings.Join(req.To, ", "),
		Cc:        strings.Join(req.Cc, ", "),
		Subject:   req.Subject,
		Body:      req.Text,
		BodyHTML:  req.HTML,
		Status:    "pending",
	}

	var rawAtts []emailAttachment
	for _, a := range req.Attachments {
		cid := ""
		if a.ContentID != nil {
			cid = *a.ContentID
		}
		rawAtts = append(rawAtts, emailAttachment{
			Filename:  a.Filename,
			MimeType:  a.MimeType,
			Data:      a.Content,
			ContentID: cid,
		})
	}

	// The wire form is built here, always: it carries the Message-ID that
	// the copy in Sent, every send attempt and the provider's own Sent copy
	// (for a relay) share — that id is what makes them one message.
	outboxMsg.RawEmail = buildRawEmail(
		req.From, outboxMsg.To, outboxMsg.Cc, req.Subject, req.Text, req.HTML,
		req.InReplyTo, req.References, rawAtts,
	)

	if err := s.database.CreateOutboxMessage(outboxMsg); err != nil {
		if errors.Is(err, db.ErrSendLimit) {
			respondError(w, http.StatusTooManyRequests, "sending limit reached, try again later")
			return
		}
		respondError(w, http.StatusInternalServerError, "failed to queue message")
		return
	}

	// The copy in Sent goes in now, with delivery status «pending»: the
	// conversation — a new one, for a new correspondent — exists from this
	// moment, and message_sent tells the clients to fetch it. Delivery is
	// reported on that copy later (delivery_status). The attachments travel
	// inside RawEmail; outbox_attachments is only for rows without it.
	s.acceptOutbox(outboxMsg)

	// Send it now rather than on the next scheduler tick.
	s.kickOutbox()

	respondJSON(w, http.StatusOK, map[string]interface{}{
		"status":     "queued",
		"message_id": outboxMsg.ID,
		// The copy's identity (Message-ID, as in conversation refs) and its
		// delivery status, for matching the optimistic bubble.
		"rfc_message_id":  outboxMsg.MessageID,
		"delivery_status": outbox.StatusPending,
	})
}

// ── Conversations ──

// collectIdentities returns lowercase email set for the user (local mailboxes + accounts + aliases).
func (s *Server) collectIdentities(userID int64) map[string]bool {
	ids := make(map[string]bool)

	mailboxes, err := s.database.GetMailboxesWithDomainByUserID(userID)
	if err == nil {
		for _, mb := range mailboxes {
			if mb.Enabled {
				ids[strings.ToLower(fmt.Sprintf("%s@%s", mb.LocalPart, mb.DomainName))] = true
			}
		}
	}

	accounts, err := s.database.GetAccountsByUserID(userID)
	if err == nil {
		for _, acc := range accounts {
			if acc.Email != "" && acc.Enabled {
				ids[strings.ToLower(acc.Email)] = true
				for _, alias := range acc.GetAliases() {
					ids[strings.ToLower(alias)] = true
				}
			}
		}
	}

	return ids
}

func gravatarHash(email string) string {
	h := md5.Sum([]byte(strings.TrimSpace(strings.ToLower(email))))
	return hex.EncodeToString(h[:])
}

// DesktopContactInfo matches the client's ContactInfo type.
type DesktopContactInfo struct {
	Name string `json:"name"`
	Addr string `json:"addr"`
}

// DesktopMessageRef matches the client's MessageRef type.
type DesktopMessageRef struct {
	Folder string `json:"folder"`
	UID    int64  `json:"uid"` // messages.id — legacy/volatile, kept for IMAP-fallback clients
	// MessageID is the STABLE identity: the global key is (user_id, Message-ID).
	// Native clients echo it back and we resolve by it, so a row deleted+
	// reinserted by upstream mirroring still maps to the right message (the
	// volatile uid above could dangle). Empty only for messages that genuinely
	// lack a Message-ID (legacy local rows).
	MessageID string `json:"message_id"`
	// Seen lets the client scroll to the first unread message and decide
	// what to mark read on open — kept fresh by the ?since= delta (flag
	// changes bump updated_at).
	Seen bool `json:"seen"`
	// DeliveryStatus of an outgoing message: "pending", "delivered",
	// "failed"; absent = unknown (older messages, incoming) — treat as
	// delivered. Status changes bump updated_at, so the delta carries them.
	DeliveryStatus string `json:"delivery_status,omitempty"`
}

// resolveMsgRef maps a desktop message reference to its DB row, preferring the
// stable (user_id, Message-ID) key over the volatile serial uid. Falls back to
// the uid (= messages.id) only when message_id is absent (older clients) or its
// lookup misses. Returns nil when nothing belongs to the user.
func (s *Server) resolveMsgRef(userID int64, messageID string, uid int64) *models.Message {
	if messageID != "" {
		if msg, err := s.database.GetMessageByMessageID(userID, messageID); err == nil && msg != nil && msg.UserID == userID {
			return msg
		}
	}
	if uid > 0 {
		if msg, err := s.database.GetMessageByID(uid); err == nil && msg != nil && msg.UserID == userID {
			return msg
		}
	}
	return nil
}

// DesktopConversation matches the client's Conversation type.
type DesktopConversation struct {
	ID           string               `json:"id"`
	Label        string               `json:"label"`
	AvatarHash   string               `json:"avatar_hash"`
	ReceivedBy   string               `json:"received_by"`
	Counterparts []DesktopContactInfo `json:"counterparts"`
	IsGroup      bool                 `json:"is_group"`
	LastDate     string               `json:"last_date"`
	LastDateTS   int64                `json:"last_date_ts"`
	LastSubject  string               `json:"last_subject"`
	UnreadCount  int                  `json:"unread_count"`
	TotalCount   int                  `json:"total_count"`
	Messages     []DesktopMessageRef  `json:"messages"`
	Draft        *DesktopMessageRef   `json:"draft"`
	// Max updated_at (ms, server clock) across the conversation's messages —
	// drives the ?since= delta below: flag changes bump it too.
	UpdatedAt int64 `json:"updated_at"`
	// Беседа из спама (?spam=1). Её место — только системная папка «Спам»
	// клиента; id таких бесед начинается с "spam:" и с обычными не пересекается.
	Spam bool `json:"spam,omitempty"`
	// LastDeliveryStatus — статус доставки последнего письма беседы, если оно
	// наше исходящее со статусом (см. DesktopMessageRef.DeliveryStatus):
	// строке списка хватает его, чтобы показать «не доставлено».
	LastDeliveryStatus string `json:"last_delivery_status,omitempty"`
}

type msgEntry struct {
	msg        *models.Message
	folderName string
}

// HandleDesktopConversations groups messages into conversations.
func (s *Server) HandleDesktopConversations(w http.ResponseWriter, r *http.Request) {
	user := s.GetUserFromContext(r.Context())
	if user == nil {
		respondError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	// Per-folder cap. Used as the LIMIT in GetMessagesByFolder before we
	// group messages into conversations — so if the cap is too low we
	// silently lose entire conversations whose latest message is older
	// than the top-N. With users hitting ~2-3k messages in INBOX after
	// pulling all non-Trash folders, the old default of 200 dropped
	// most of February-April off the chat list. Bumped to 5000 with a
	// 20000 ceiling; query overhead at this size is ms-not-seconds and
	// the grouping step deduplicates so the wire payload stays bounded
	// by unique conversations, not raw message count.
	limit := 5000
	if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && n > 0 && n <= 20000 {
		limit = n
	}

	// Delta mode: ?since=<ms, server clock> returns only conversations whose
	// max message updated_at is newer, wrapped with server_now_ms so the
	// client stores a server-clock watermark (no client-clock skew issues).
	// since=0 is a valid "full sync via the delta envelope". Without the
	// param the legacy bare-array response is served unchanged.
	sinceMs := int64(-1)
	if v := r.URL.Query().Get("since"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			sinceMs = n
		}
	}

	identities := s.collectIdentities(user.ID)
	// Per-folder fetch mirroring the IMAP fallback path: pull recent rows from
	// INBOX/Sent/Drafts the user is subscribed to. Trash/Spam/Archive stay
	// invisible in the chat list, and an unsubscribed-from inbox of a second
	// account doesn't leak in either. Per-folder limits keep this O(limit)
	// regardless of total mailbox size, which matters once user inboxes grow
	// into the tens of thousands.
	folders, _ := s.database.GetFoldersByUser(user.ID)
	subscribed, _ := s.database.GetSubscribedFolderIDs(user.ID)
	folderNames := make(map[int64]string)
	folderAccount := make(map[int64]int64)
	sentFolderIDs := make(map[int64]bool)
	for _, f := range folders {
		folderNames[f.ID] = f.Name
		folderAccount[f.ID] = f.AccountID
		if f.Type == "sent" {
			sentFolderIDs[f.ID] = true
		}
	}

	// account_id → primary email, plus a sorted identity list. Both used by
	// the "which identity received this message" fallback below: To/Cc parsing
	// is the primary signal but breaks for BCC-only deliveries, stripped
	// headers, and (most visibly) for messages restored from spam where the
	// original recipient header may not match any identity. We fall through
	// to the message's account email, then the folder's, then a stable sort
	// — never a random map iteration.
	accountEmail := make(map[int64]string)
	if accounts, err := s.database.GetAccountsByUserID(user.ID); err == nil {
		for _, acc := range accounts {
			if acc.Email != "" {
				accountEmail[acc.ID] = strings.ToLower(acc.Email)
			}
		}
	}
	sortedIdentities := make([]string, 0, len(identities))
	for id := range identities {
		sortedIdentities = append(sortedIdentities, id)
	}
	sort.Strings(sortedIdentities)
	cc := convContext{
		identities:       identities,
		sortedIdentities: sortedIdentities,
		accountEmail:     accountEmail,
		folderNames:      folderNames,
		folderAccount:    folderAccount,
		sentFolderIDs:    sentFolderIDs,
	}

	// ?spam=1 — беседы из писем, которые сервер счёл спамом (папка «Спам»
	// клиентов). Всегда полный список, без дельты: журнал изменений считает
	// спам удалением (043), и дельта сама убрала бы эти беседы из кэша.
	if r.URL.Query().Get("spam") == "1" {
		s.respondSpamConversations(w, user.ID, limit, cc)
		return
	}

	type folderQuota struct {
		id    int64
		quota int
	}
	quotas := []folderQuota{}
	for _, f := range folders {
		switch f.Type {
		case "inbox":
			// Inbox subscription is the user-visible toggle: a second
			// account's inbox the user hasn't opted into stays out of
			// the chat list.
			if !subscribed[f.ID] {
				continue
			}
			quotas = append(quotas, folderQuota{f.ID, limit})
		case "sent", "drafts":
			// Sent/Drafts are the user's own outgoing. Without these
			// the conversation view shows incoming replies but no
			// matching outgoing bubble — the user's own message is
			// only visible as the quoted-history block inside the
			// reply's HTML. Subscription doesn't apply.
			quota := limit / 2
			if f.Type == "drafts" {
				quota = limit / 4
			}
			quotas = append(quotas, folderQuota{f.ID, quota})
		}
	}

	messages := []*models.Message{}
	for _, q := range quotas {
		if q.quota <= 0 {
			continue
		}
		// Самые свежие письма папки, а не самые старые: иначе папка больше
		// квоты перестаёт приносить новые беседы (GetRecentMessagesByFolder).
		batch, err := s.database.GetRecentMessagesByFolder(q.id, q.quota)
		if err != nil {
			log.Printf("HandleDesktopConversations: GetMessagesByFolder %d: %v", q.id, err)
			continue
		}
		// GetMessagesByFolder doesn't filter by user — guard at the call site.
		for _, m := range batch {
			if m.UserID == user.ID {
				messages = append(messages, m)
			}
		}
	}

	convs := groupConversations(messages, cc)

	// Sort by last_date_ts DESC and limit. The limit is applied BEFORE the
	// since-filter on purpose: the client's world is "top-N by date", so a
	// conversation that changed but sits below the cap is irrelevant to it.
	sortConversationsByDate(convs)
	if len(convs) > limit {
		convs = convs[:limit]
	}

	if sinceMs >= 0 {
		changed := make([]DesktopConversation, 0, len(convs))
		for _, c := range convs {
			if c.UpdatedAt > sinceMs {
				changed = append(changed, c)
			}
		}
		respondJSON(w, http.StatusOK, map[string]interface{}{
			"server_now_ms": timeutil.Now(),
			"conversations": changed,
		})
		return
	}

	respondJSON(w, http.StatusOK, convs)
}

// parseRecipientAddrs extracts lowercased email addresses from To and Cc fields.
func parseRecipientAddrs(to, cc string) []string {
	var result []string
	for _, field := range []string{to, cc} {
		for _, part := range strings.Split(field, ",") {
			addr := strings.ToLower(extractEmail(strings.TrimSpace(part)))
			if addr != "" && strings.Contains(addr, "@") {
				result = append(result, addr)
			}
		}
	}
	return result
}

// nameForAddr looks across thread messages for a display name attached to a
// specific address (in From or in any To/Cc entry). Returns the first match
// that isn't itself an email-looking string; empty string if none found.
func nameForAddr(entries []msgEntry, addr string) string {
	addrLc := strings.ToLower(addr)
	for _, e := range entries {
		// Check From
		if strings.ToLower(extractEmail(e.msg.From)) == addrLc {
			if n := extractName(e.msg.From); n != "" && !strings.Contains(n, "@") {
				return n
			}
		}
		// Check each "Name <email>" in To and Cc
		for _, field := range []string{e.msg.To, e.msg.Cc} {
			for _, part := range strings.Split(field, ",") {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				if strings.ToLower(extractEmail(part)) == addrLc {
					if n := extractName(part); n != "" && !strings.Contains(n, "@") {
						return n
					}
				}
			}
		}
	}
	return ""
}

// extractName extracts display name from "Name <email>" format.
func extractName(addr string) string {
	addr = strings.TrimSpace(addr)
	if idx := strings.Index(addr, "<"); idx > 0 {
		name := strings.TrimSpace(addr[:idx])
		name = strings.Trim(name, "\"'")
		return name
	}
	return ""
}

func sortEntriesByDate(entries []msgEntry) {
	for i := 1; i < len(entries); i++ {
		for j := i; j > 0 && entries[j].msg.Date < entries[j-1].msg.Date; j-- {
			entries[j], entries[j-1] = entries[j-1], entries[j]
		}
	}
}

func dedupEntries(entries []msgEntry, sentFolderIDs map[int64]bool) []msgEntry {
	seen := make(map[string]int)
	keep := make([]bool, len(entries))
	for i := range keep {
		keep[i] = true
	}

	for i, e := range entries {
		mid := e.msg.MessageID
		if mid == "" {
			continue
		}
		if j, exists := seen[mid]; exists {
			isSent := sentFolderIDs[e.msg.FolderID]
			jIsSent := sentFolderIDs[entries[j].msg.FolderID]
			if isSent && !jIsSent {
				keep[j] = false
				seen[mid] = i
			} else {
				keep[i] = false
			}
		} else {
			seen[mid] = i
		}
	}

	var result []msgEntry
	for i, e := range entries {
		if keep[i] {
			result = append(result, e)
		}
	}
	return result
}

func sortConversationsByDate(convs []DesktopConversation) {
	for i := 1; i < len(convs); i++ {
		for j := i; j > 0 && convs[j].LastDateTS > convs[j-1].LastDateTS; j-- {
			convs[j], convs[j-1] = convs[j-1], convs[j]
		}
	}
}

// ── Conversation messages ──

// DesktopMessageBody matches the client's MessageBody type.
type DesktopMessageBody struct {
	UID         int64               `json:"uid"` // messages.id
	Folder      string              `json:"folder"`
	Subject     string              `json:"subject"`
	From        string              `json:"from"`
	FromAddr    string              `json:"from_addr"`
	To          []string            `json:"to"`
	Cc          []string            `json:"cc"`
	Date        string              `json:"date"`
	DateTS      int64               `json:"date_ts"`
	HTML        *string             `json:"html"`
	Text        *string             `json:"text"`
	Attachments []DesktopAttachment `json:"attachments"`
	IsOutgoing  bool                `json:"is_outgoing"`
	MessageID   string              `json:"message_id"`
	InReplyTo   string              `json:"in_reply_to"`
	References  []string            `json:"references"`
	// Trimmed — что сервер срезал из HTML/Text (internal/feedtrim):
	// "history" — процитированная переписка, "signature" — подпись. Пусто —
	// тело как в письме. Оригинал — /messages/{id}/source.
	Trimmed []string `json:"trimmed,omitempty"`
	// Доставка исходящего (outbox): DeliveryStatus — "pending" (в очереди /
	// отправляется), "delivered", "failed"; пусто — неизвестно, считать
	// доставленным. DeliveryReason — код причины (у failed; у pending — почему
	// последняя попытка не удалась), DeliveryError — она же словами на языке
	// пользователя, DeliveryFailed — адреса, которым не доставлено.
	DeliveryStatus string   `json:"delivery_status"`
	DeliveryReason string   `json:"delivery_reason,omitempty"`
	DeliveryError  string   `json:"delivery_error,omitempty"`
	DeliveryFailed []string `json:"delivery_failed,omitempty"`
}

type DesktopAttachment struct {
	Filename string `json:"filename"`
	MimeType string `json:"mime_type"`
	Size     int    `json:"size"`
	Index    int    `json:"index"`
}

// HandleDesktopConversationMessages returns full message bodies for given refs.
func (s *Server) HandleDesktopConversationMessages(w http.ResponseWriter, r *http.Request) {
	user := s.GetUserFromContext(r.Context())
	if user == nil {
		respondError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	var refs []DesktopMessageRef
	if err := json.NewDecoder(r.Body).Decode(&refs); err != nil {
		respondError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	identities := s.collectIdentities(user.ID)

	// Build folder ID→name map
	folders, _ := s.database.GetFoldersByUser(user.ID)
	folderNames := make(map[int64]string)
	for _, f := range folders {
		folderNames[f.ID] = f.Name
	}

	bodies := []DesktopMessageBody{}
	for _, ref := range refs {
		msg := s.resolveMsgRef(user.ID, ref.MessageID, ref.UID)
		if msg == nil {
			continue
		}

		fromAddr := strings.ToLower(extractEmail(msg.From))
		isOutgoing := identities[fromAddr]

		// Parse To/Cc into string slices
		toList := splitAndTrim(msg.To)
		ccList := splitAndTrim(msg.Cc)

		// Get attachments
		atts := []DesktopAttachment{}
		dbAtts, err := s.database.GetAttachmentsByMessageID(msg.ID)
		if err == nil {
			for i, a := range dbAtts {
				if hideInlineAttachment(a, msg.BodyHTML) {
					continue
				}
				atts = append(atts, DesktopAttachment{
					Filename: parser.DecodeMIMEHeader(a.Filename),
					MimeType: a.ContentType,
					Size:     a.Size,
					Index:    i,
				})
			}
		}

		// Parse references
		msgRefs := []string{}
		if msg.MessageReferences != "" {
			msgRefs = parseMessageIDs(msg.MessageReferences)
		}

		var html, text *string
		if msg.BodyHTML != "" {
			html = &msg.BodyHTML
		}
		if msg.Body != "" {
			text = &msg.Body
		}

		bodies = append(bodies, DesktopMessageBody{
			UID:         msg.ID,
			Folder:      folderNames[msg.FolderID],
			Subject:     msg.Subject,
			From:        msg.From,
			FromAddr:    fromAddr,
			To:          toList,
			Cc:          ccList,
			Date:        timeutil.FromMs(msg.Date).Format(time.RFC1123Z),
			DateTS:      msg.Date / 1000,
			HTML:        html,
			Text:        text,
			Attachments: atts,
			IsOutgoing:  isOutgoing,
			MessageID:   msg.MessageID,
			InReplyTo:   msg.InReplyTo,
			References:  msgRefs,

			DeliveryStatus: msg.DeliveryStatus,
			DeliveryReason: msg.DeliveryReason,
			DeliveryError:  s.deliveryErrorText(user, msg.DeliveryReason),
			DeliveryFailed: outbox.SplitFailed(msg.DeliveryFailed),
		})
	}

	// Sort by date ascending (oldest first, like chat view)
	for i := 1; i < len(bodies); i++ {
		for j := i; j > 0 && bodies[j].DateTS < bodies[j-1].DateTS; j-- {
			bodies[j], bodies[j-1] = bodies[j-1], bodies[j]
		}
	}

	s.attachFeed(bodies)
	respondJSON(w, http.StatusOK, bodies)
}

// attachFeed replaces the bodies with their feed versions: without the quoted
// correspondence and the signature (docs/feed-trim.md). Clients draw what they
// get and trim nothing themselves. A failure only costs the trimming: the
// bodies stay original.
func (s *Server) attachFeed(bodies []DesktopMessageBody) {
	ids := make([]int64, len(bodies))
	for i, b := range bodies {
		ids[i] = b.UID
	}
	if err := feedtrim.NewWorker(s.database).Ensure(ids); err != nil {
		log.Printf("conversation messages: compute feed versions: %v", err)
	}
	feeds, err := s.database.MessageFeeds(ids)
	if err != nil {
		log.Printf("conversation messages: feed versions: %v", err)
		return
	}
	for i := range bodies {
		f := feeds[bodies[i].UID]
		if f == nil {
			continue
		}
		if f.FeedHTML != nil && bodies[i].HTML != nil {
			bodies[i].HTML = f.FeedHTML
		}
		if f.FeedText != nil && bodies[i].Text != nil {
			bodies[i].Text = f.FeedText
		}
		if f.HistoryCut {
			bodies[i].Trimmed = append(bodies[i].Trimmed, "history")
		}
		if f.SignatureCut {
			bodies[i].Trimmed = append(bodies[i].Trimmed, "signature")
		}
	}
}

// hideInlineAttachment reports whether an "inline" attachment row should stay
// hidden in the desktop chat view. The ingress parser marks EVERY part with a
// Content-ID as inline (parser.go), but only genuine body resources — images
// the HTML references via cid: — belong hidden. Directum RX and friends ship
// real documents (.docx) as Content-Disposition: inline + Content-ID; dropping
// those loses the attachment entirely (the web view shows all rows, so the
// same message looked intact there). Synthetic text/calendar parts stay hidden
// too — the iTIP pipeline consumes them, they are not user files.
func hideInlineAttachment(a *models.Attachment, bodyHTML string) bool {
	if !a.IsInline {
		return false
	}
	if strings.HasPrefix(a.ContentType, "text/calendar") ||
		strings.HasPrefix(a.ContentType, "application/ics") {
		return true
	}
	return a.ContentID != "" && strings.Contains(bodyHTML, a.ContentID)
}

// spamRule is a resolved blacklist entry: rule type ("address"|"domain") + value.
func splitAndTrim(s string) []string {
	if s == "" {
		return []string{}
	}
	parts := strings.Split(s, ",")
	result := []string{}
	for _, p := range parts {
		trimmed := strings.TrimSpace(p)
		if trimmed != "" {
			result = append(result, trimmed)
		}
	}
	return result
}

// parseMessageIDs extracts Message-IDs from a References header value.
func parseMessageIDs(refs string) []string {
	var result []string
	var current strings.Builder
	depth := 0
	for _, ch := range refs {
		switch ch {
		case '<':
			depth++
			current.Reset()
		case '>':
			if depth > 0 {
				depth--
				id := strings.TrimSpace(current.String())
				if id != "" {
					result = append(result, id)
				}
				current.Reset()
			}
		default:
			if depth > 0 {
				current.WriteRune(ch)
			}
		}
	}
	return result
}

// extractEmail extracts email from "Name <email>" format.
func extractEmail(addr string) string {
	addr = strings.TrimSpace(addr)
	if start := strings.Index(addr, "<"); start >= 0 {
		if end := strings.Index(addr[start:], ">"); end > 0 {
			return strings.TrimSpace(addr[start+1 : start+end])
		}
	}
	return addr
}

// setUserContext puts user into context using the shared key.
func setUserContext(ctx context.Context, user *models.User) context.Context {
	return context.WithValue(ctx, userContextKey, user)
}

// emailAttachment is a raw attachment for MIME building.
type emailAttachment struct {
	Filename  string
	MimeType  string
	Data      []byte
	ContentID string // empty = file attachment, non-empty = inline image
}

// buildRawEmail produces a full RFC 5322 message with optional threading
// headers and attachments (both inline and file). MIME structure:
//   - body_alt = multipart/alternative { text/plain, text/html }
//   - if inline images → wrap body_alt in multipart/related, add inline parts
//   - if file attachments → wrap everything in multipart/mixed, add file parts
func buildRawEmail(from, to, cc, subject, text, html, inReplyTo, references string, atts []emailAttachment) []byte {
	domain := "localhost"
	if at := strings.LastIndex(from, "@"); at >= 0 {
		d := from[at+1:]
		d = strings.TrimRight(d, ">")
		d = strings.TrimSpace(d)
		if d != "" {
			domain = d
		}
	}
	idBytes := make([]byte, 8)
	_, _ = rand.Read(idBytes)
	messageID := fmt.Sprintf("<%d.%s@%s>", time.Now().UnixNano(), hex.EncodeToString(idBytes), domain)

	// Ids the server derived for upstream mail that had none mean nothing to
	// the recipient — replying to such a message just starts a new thread.
	inReplyTo = parser.StripSyntheticMessageIDs(inReplyTo)
	references = parser.StripSyntheticMessageIDs(references)

	var b strings.Builder

	// Headers. Subject + address display-names are RFC 2047-encoded to keep
	// the header section 7-bit ASCII (a raw Cyrillic Subject otherwise forces
	// SMTPUTF8, which legacy receivers reject — see parser.EncodeHeaderWord).
	fmt.Fprintf(&b, "Message-ID: %s\r\n", messageID)
	fmt.Fprintf(&b, "Date: %s\r\n", time.Now().Format("Mon, 02 Jan 2006 15:04:05 -0700"))
	fmt.Fprintf(&b, "From: %s\r\n", parser.EncodeAddressHeader(from))
	fmt.Fprintf(&b, "To: %s\r\n", parser.EncodeAddressHeader(to))
	if cc != "" {
		fmt.Fprintf(&b, "Cc: %s\r\n", parser.EncodeAddressHeader(cc))
	}
	if subject != "" {
		fmt.Fprintf(&b, "Subject: %s\r\n", parser.EncodeHeaderWord(subject))
	}
	if inReplyTo != "" {
		fmt.Fprintf(&b, "In-Reply-To: %s\r\n", inReplyTo)
	}
	if references != "" {
		fmt.Fprintf(&b, "References: %s\r\n", references)
	}
	b.WriteString("MIME-Version: 1.0\r\n")

	// Separate inline images from file attachments
	var inlineAtts, fileAtts []emailAttachment
	for _, a := range atts {
		if a.ContentID != "" {
			inlineAtts = append(inlineAtts, a)
		} else {
			fileAtts = append(fileAtts, a)
		}
	}

	// Build body_alt (text/html alternative)
	altBoundary := fmt.Sprintf("----=_Alt_%s", hex.EncodeToString(idBytes))
	hasText, hasHTML := text != "", html != ""

	writeBodyAlt := func(w *strings.Builder) {
		switch {
		case hasText && hasHTML:
			fmt.Fprintf(w, "Content-Type: multipart/alternative; boundary=\"%s\"\r\n\r\n", altBoundary)
			fmt.Fprintf(w, "--%s\r\n", altBoundary)
			outbox.WriteTextPart(w, "text/plain", text)
			fmt.Fprintf(w, "--%s\r\n", altBoundary)
			outbox.WriteTextPart(w, "text/html", html)
			fmt.Fprintf(w, "--%s--\r\n", altBoundary)
		case hasHTML:
			outbox.WriteTextPart(w, "text/html", html)
		default:
			outbox.WriteTextPart(w, "text/plain", text)
		}
	}

	writeBase64Part := func(w *strings.Builder, boundary string, a emailAttachment) {
		fmt.Fprintf(w, "--%s\r\n", boundary)
		fmt.Fprintf(w, "Content-Type: %s; name=\"%s\"\r\n", a.MimeType, a.Filename)
		w.WriteString("Content-Transfer-Encoding: base64\r\n")
		if a.ContentID != "" {
			fmt.Fprintf(w, "Content-ID: <%s>\r\n", a.ContentID)
			fmt.Fprintf(w, "Content-Disposition: inline; filename=\"%s\"\r\n\r\n", a.Filename)
		} else {
			fmt.Fprintf(w, "Content-Disposition: attachment; filename=\"%s\"\r\n\r\n", a.Filename)
		}
		encoded := base64.StdEncoding.EncodeToString(a.Data)
		for i := 0; i < len(encoded); i += 76 {
			end := i + 76
			if end > len(encoded) {
				end = len(encoded)
			}
			w.WriteString(encoded[i:end])
			w.WriteString("\r\n")
		}
	}

	// No attachments at all — simple body
	if len(inlineAtts) == 0 && len(fileAtts) == 0 {
		writeBodyAlt(&b)
		return []byte(b.String())
	}

	// Has inline images → wrap body in multipart/related
	relBoundary := fmt.Sprintf("----=_Rel_%s", hex.EncodeToString(idBytes))
	mixBoundary := fmt.Sprintf("----=_Mix_%s", hex.EncodeToString(idBytes))

	if len(fileAtts) > 0 {
		// Outermost: multipart/mixed
		fmt.Fprintf(&b, "Content-Type: multipart/mixed; boundary=\"%s\"\r\n\r\n", mixBoundary)

		if len(inlineAtts) > 0 {
			// Body + inlines wrapped in multipart/related
			fmt.Fprintf(&b, "--%s\r\n", mixBoundary)
			fmt.Fprintf(&b, "Content-Type: multipart/related; boundary=\"%s\"\r\n\r\n", relBoundary)
			fmt.Fprintf(&b, "--%s\r\n", relBoundary)
			writeBodyAlt(&b)
			for _, a := range inlineAtts {
				writeBase64Part(&b, relBoundary, a)
			}
			fmt.Fprintf(&b, "--%s--\r\n", relBoundary)
		} else {
			// No inlines — body directly inside mixed
			fmt.Fprintf(&b, "--%s\r\n", mixBoundary)
			writeBodyAlt(&b)
		}

		// File attachments
		for _, a := range fileAtts {
			writeBase64Part(&b, mixBoundary, a)
		}
		fmt.Fprintf(&b, "--%s--\r\n", mixBoundary)
	} else {
		// Only inline images, no file attachments → multipart/related at top
		fmt.Fprintf(&b, "Content-Type: multipart/related; boundary=\"%s\"\r\n\r\n", relBoundary)
		fmt.Fprintf(&b, "--%s\r\n", relBoundary)
		writeBodyAlt(&b)
		for _, a := range inlineAtts {
			writeBase64Part(&b, relBoundary, a)
		}
		fmt.Fprintf(&b, "--%s--\r\n", relBoundary)
	}

	return []byte(b.String())
}

// buildRawEmailWithThreading is a backward-compatible wrapper (no attachments).
func buildRawEmailWithThreading(from, to, cc, subject, text, html, inReplyTo, references string) []byte {
	return buildRawEmail(from, to, cc, subject, text, html, inReplyTo, references, nil)
}

// convContext — всё, что группировке бесед нужно знать о пользователе: его
// адреса и откуда у письма «наш» адрес, если в заголовках его нет. Общая для
// обычного списка и спама, чтобы спам-беседы складывались по тем же правилам.
type convContext struct {
	identities       map[string]bool
	sortedIdentities []string
	accountEmail     map[int64]string
	folderNames      map[int64]string
	folderAccount    map[int64]int64
	sentFolderIDs    map[int64]bool
}

// groupConversations складывает письма в беседы. Порядок результата не
// определён — сортирует вызывающий.
func groupConversations(messages []*models.Message, cc convContext) []DesktopConversation {
	identities := cc.identities
	sortedIdentities := cc.sortedIdentities
	accountEmail := cc.accountEmail
	folderNames := cc.folderNames
	folderAccount := cc.folderAccount
	sentFolderIDs := cc.sentFolderIDs
	isOurs := func(addr string) bool { return identities[strings.ToLower(addr)] }

	// Диалог опознаётся набором участвующих адресов, и только им. Кто из них
	// отправитель, кто в «Кому», кто в копии — для ключа не важно: набор тот же,
	// значит это тот же диалог. Меняется набор — меняется диалог.
	//
	// Bcc в набор не входит: он виден только на своей копии в «Отправленных»,
	// ответ собеседника его не принесёт, и письмо повисло бы в наборе, куда
	// никто не может ответить. `parseRecipientAddrs` и так читает только To/Cc.
	//
	// Ключ обязан совпадать с десктопным (`desktop/core/src/imap.rs`): один и
	// тот же почтовый ящик может приехать и отсюда, и по IMAP напрямую.
	type convMeta struct {
		entries      []msgEntry
		participants []string // canonical sorted unique visible addresses
	}
	convMap := make(map[string]*convMeta)

	for _, msg := range messages {
		fromLc := strings.ToLower(extractEmail(msg.From))
		fname := folderNames[msg.FolderID]

		seen := map[string]bool{}
		participants := []string{}
		add := func(a string) {
			a = strings.ToLower(strings.TrimSpace(a))
			if a == "" || seen[a] {
				return
			}
			seen[a] = true
			participants = append(participants, a)
		}
		add(fromLc)
		for _, r := range parseRecipientAddrs(msg.To, msg.Cc) {
			add(r)
		}
		if len(participants) == 0 {
			continue
		}
		// Нашего адреса в видимых участниках может не быть вовсе: доставка по
		// bcc, срезанные заголовки, письмо, восстановленное из спама. Но
		// участником переписки мы при этом остаёмся — это просто не написано
		// в заголовках. Адрес, которым письмо принято, добавляем сами, иначе
		// набор входящего ({bob}) не совпадает с набором нашего ответа
		// ({me, bob}), и одна переписка разъезжается на два диалога: в одном
		// входящие, в другом — своё же отправленное, и рядом с письмом его не
		// видно. На живом кэше так разъехались 73 диалога из 397.
		//
		// Источник адреса — аккаунт письма, затем аккаунт его папки; та же
		// цепочка, которой ниже разрешается айдентика для ответа (`myID`), и
		// только адрес, который действительно наш.
		ourHere := false
		for _, a := range participants {
			if isOurs(a) {
				ourHere = true
				break
			}
		}
		if !ourHere {
			own := ""
			if e, ok := accountEmail[msg.AccountID]; ok && identities[e] {
				own = e
			}
			if own == "" {
				if accID, ok := folderAccount[msg.FolderID]; ok {
					if e, ok := accountEmail[accID]; ok && identities[e] {
						own = e
					}
				}
			}
			if own != "" {
				add(own)
			}
		}
		sort.Strings(participants)

		key := strings.Join(participants, ",")
		meta, ok := convMap[key]
		if !ok {
			meta = &convMeta{participants: participants}
			convMap[key] = meta
		}
		meta.entries = append(meta.entries, msgEntry{msg: msg, folderName: fname})
	}

	// Build conversation objects
	convs := []DesktopConversation{}

	for _, meta := range convMap {
		entries := meta.entries
		// Sort by date ascending
		sortEntriesByDate(entries)

		// Dedup by message_id (prefer Sent copy)
		entries = dedupEntries(entries, sentFolderIDs)

		// Separate drafts
		regular := []msgEntry{}
		var lastDraft *msgEntry
		for i := range entries {
			if entries[i].msg.Draft {
				lastDraft = &entries[i]
			} else {
				regular = append(regular, entries[i])
			}
		}

		// Drafts never start a conversation on their own. They're useful only
		// to resume composition for a thread that already exists (regular
		// messages present). A draft-only conv would render with empty
		// messages[] and pollute the sidebar with what's effectively a
		// scratch buffer.
		if len(regular) == 0 {
			continue
		}

		// Stats from regular messages
		unread := 0
		var maxUpdated int64
		var firstMsg, lastMsg *msgEntry
		for i := range regular {
			if !regular[i].msg.Seen {
				unread++
			}
			if regular[i].msg.UpdatedAt > maxUpdated {
				maxUpdated = regular[i].msg.UpdatedAt
			}
			if firstMsg == nil {
				firstMsg = &regular[i]
			}
			lastMsg = &regular[i]
		}
		if lastDraft != nil && lastDraft.msg.UpdatedAt > maxUpdated {
			maxUpdated = lastDraft.msg.UpdatedAt
		}
		if lastMsg == nil && lastDraft != nil {
			lastMsg = lastDraft
		}
		if firstMsg == nil {
			firstMsg = lastMsg
		}

		// Роли внутри диалога. Ключ ролей не знает — он множество адресов; но
		// показать надо одного собеседника, а отвечать с одной айдентики.
		mine := []string{}
		others := []string{}
		for _, a := range meta.participants {
			if isOurs(a) {
				mine = append(mine, a)
			} else {
				others = append(others, a)
			}
		}

		var cpAddrs []string
		var myID string
		if len(others) > 0 {
			cpAddrs = others
			// Айдентика — та, что участвовала в первом письме: с неё писали или
			// ей адресовали. Первое, а не последнее: диалог принадлежит адресу,
			// на котором начался.
			firstFrom := strings.ToLower(extractEmail(firstMsg.msg.From))
			if isOurs(firstFrom) {
				myID = firstFrom
			} else {
				for _, r := range parseRecipientAddrs(firstMsg.msg.To, firstMsg.msg.Cc) {
					if isOurs(r) {
						myID = r
						break
					}
				}
			}
			if myID == "" && len(mine) > 0 {
				myID = mine[0]
			}
			if myID == "" {
				// Меня в видимых адресах нет: доставка по bcc, срезанные
				// заголовки, письмо восстановленное из спама. Цепочка, которая
				// никогда не возвращает случайную айдентику.
				if e, ok := accountEmail[firstMsg.msg.AccountID]; ok && identities[e] {
					myID = e
				}
			}
			if myID == "" {
				if accID, ok := folderAccount[firstMsg.msg.FolderID]; ok {
					if e, ok := accountEmail[accID]; ok && identities[e] {
						myID = e
					}
				}
			}
			if myID == "" && len(sortedIdentities) > 0 {
				myID = sortedIdentities[0]
			}
		} else {
			// Все адреса набора — мои (письмо с одной своей айдентики на
			// другую). Логика тупая и на том держится: собеседник тот, чьё
			// письмо первое, оставшийся адрес — айдентика. Письмо самому себе
			// на тот же адрес даёт один адрес в обеих ролях.
			cp := strings.ToLower(extractEmail(firstMsg.msg.From))
			found := false
			for _, a := range meta.participants {
				if a == cp {
					found = true
					break
				}
			}
			if !found {
				cp = meta.participants[0]
			}
			cpAddrs = []string{cp}
			myID = cp
			for _, a := range meta.participants {
				if a != cp {
					myID = a
					break
				}
			}
		}

		// Resolve display names for each counterpart from any message in the
		// thread that referenced them (From for incoming, To/Cc names for
		// outgoing). First match wins. Anything that looks like a raw address
		// is dropped — those are useless as labels.
		cpInfos := make([]DesktopContactInfo, 0, len(cpAddrs))
		for _, addr := range cpAddrs {
			cpInfos = append(cpInfos, DesktopContactInfo{Addr: addr, Name: nameForAddr(entries, addr)})
		}

		isGroup := len(others) > 1

		// id — функция набора и только набора: один и тот же набор адресов всегда
		// даёт один и тот же id, кто бы кому ни писал. Формат для «одна моя
		// айдентика» совпадает со старым байт в байт, поэтому закрепления и
		// склейки переживают смену схемы; новые формы появляются только там, где
		// диалога раньше не было вовсе. Должен совпадать с `imap.rs`.
		//
		//   одна моя + один чужой   →  "me@a|bob"
		//   одна моя + несколько    →  "me@a|group:bob,carol"
		//   две моих + чужие        →  "me@a+me@b|bob"
		//   только мои              →  "me@a+me@b|self"
		//   меня в наборе нет (bcc) →  "me@own|bob" — см. ниже
		mineKey := strings.Join(mine, "+")
		if mineKey == "" && myID != "" {
			// Нашего адреса в видимых участниках нет: доставка по bcc,
			// срезанные заголовки, письмо из спама. Ключ всё равно обязан
			// принадлежать айдентике, которая эту переписку приняла: в своём
			// же отправленном ответе наш адрес стоит во `From`, попадает в
			// `mine` — и без этой подстановки ответ собирался в ОТДЕЛЬНЫЙ
			// диалог с тем же собеседником, рядом с входящими его не было
			// видно. На живом кэше так разъехались 73 диалога из 397.
			mineKey = myID
		}
		var label string
		var id string
		switch {
		case len(others) == 0:
			label = cpInfos[0].Name
			if label == "" {
				label = cpInfos[0].Addr
			}
			id = fmt.Sprintf("%s|self", mineKey)
		case isGroup:
			subject := strings.TrimSpace(firstMsg.msg.Subject)
			if subject == "" {
				subject = "(без темы)"
			}
			label = fmt.Sprintf("%s (%d чел)", subject, len(meta.participants))
			id = fmt.Sprintf("%s|group:%s", mineKey, strings.Join(others, ","))
		default:
			label = cpInfos[0].Name
			if label == "" {
				label = cpInfos[0].Addr
			}
			id = fmt.Sprintf("%s|%s", mineKey, strings.Join(others, ","))
		}

		// Build message refs
		msgRefs := make([]DesktopMessageRef, 0, len(regular))
		for _, e := range regular {
			msgRefs = append(msgRefs, DesktopMessageRef{
				Folder:         e.folderName,
				UID:            e.msg.ID,
				MessageID:      e.msg.MessageID,
				Seen:           e.msg.Seen,
				DeliveryStatus: e.msg.DeliveryStatus,
			})
		}

		var draftRef *DesktopMessageRef
		if lastDraft != nil {
			draftRef = &DesktopMessageRef{
				Folder:    lastDraft.folderName,
				UID:       lastDraft.msg.ID,
				MessageID: lastDraft.msg.MessageID,
				Seen:      true,
			}
		}

		// Avatar: use the first counterpart for both 1:1 and groups (groups
		// would ideally show a stack but that's UI-side).
		avatarSeed := cpInfos[0].Addr

		conv := DesktopConversation{
			ID:           id,
			Label:        label,
			AvatarHash:   gravatarHash(avatarSeed),
			ReceivedBy:   myID,
			Counterparts: cpInfos,
			IsGroup:      isGroup,
			LastDate:     timeutil.FromMs(lastMsg.msg.Date).Format(time.RFC1123Z),
			LastDateTS:   lastMsg.msg.Date / 1000,
			LastSubject:  lastMsg.msg.Subject,
			UnreadCount:  unread,
			TotalCount:   len(regular),
			Messages:     msgRefs,
			Draft:        draftRef,
			UpdatedAt:    maxUpdated,

			LastDeliveryStatus: regular[len(regular)-1].msg.DeliveryStatus,
		}
		convs = append(convs, conv)
	}

	return convs
}
