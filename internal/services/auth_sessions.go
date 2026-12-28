package services

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// Sessions make a sign-in something the controller can end by itself.
//
//   - A refresh token changes every time it is used. The old one is accepted again for SessionOverlap, so two tabs
//     that refresh at the same moment both end up with a working token. Presenting an old token after that means it
//     was copied: the whole session ends, for the thief and the owner alike, and the owner signs in again.
//   - Signing out ends only the session it was called from. Ending every session is a separate call.
//   - Sessions are kept on the node that issued them. In a fleet with replication on, a token could arrive at a node
//     that never saw its session, so there the old behaviour stays (stateless tokens, ended only by the account's
//     token version) until sessions are replicated too.
//
// SessionOverlap is how long the token before the current one is still accepted. It is a variable so tests can shorten it.
// Thirty seconds also covers a refresh whose answer was lost on the way: the client asks again with the old token.
var SessionOverlap = 30 * time.Second

const (
	maxSessionsPerUser  = 50
	keepEndedSessionFor = 24 * time.Hour
)

// sessionMu serialises refreshes in this process, so two requests with the same token cannot both rotate it.
var sessionMu sync.Mutex

// sessionsEnabled reports whether this node keeps sessions (it does not in a replicated fleet, see above).
func (s *AuthService) sessionsEnabled() bool { return s.repl == nil }

// newSession records a sign-in and drops sessions that ended long ago or that the account has too many of.
func (s *AuthService) newSession(user *models.User) (*models.Session, error) {
	id, err := randomHex(16)
	if err != nil {
		return nil, err
	}
	jti, err := randomHex(16)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	sess := &models.Session{
		ID: id, Username: user.Username, CurrentJTI: jti,
		CreatedAt: now, LastUsedAt: now, ExpiresAt: now.Add(s.tokens.RefreshTokenTTL()),
	}
	// A sign-in lost to a power cut only means signing in again, so it skips the
	// disk sync that would make every sign-in wait for a slow disk.
	db := storage.Relaxed(s.db.DB())
	if err := db.Create(sess).Error; err != nil {
		return nil, err
	}
	s.pruneSessions(user.Username, now)
	return sess, nil
}

// pruneSessions keeps the table small: ended or expired sessions go after a day, and an account keeps its newest
// maxSessionsPerUser. Failing to prune is logged, never a reason to refuse a sign-in.
func (s *AuthService) pruneSessions(username string, now time.Time) {
	db := storage.Relaxed(s.db.DB())
	cut := now.Add(-keepEndedSessionFor)
	if err := db.Where("username = ? AND (expires_at < ? OR revoked_at < ?)", username, cut, cut).Delete(&models.Session{}).Error; err != nil {
		s.log.WithError(err).Warn("Failed to prune old sessions")
	}
	if err := db.Exec(`DELETE FROM sessions WHERE username = ? AND id NOT IN
		(SELECT id FROM sessions WHERE username = ? ORDER BY created_at DESC LIMIT ?)`, username, username, maxSessionsPerUser).Error; err != nil {
		s.log.WithError(err).Warn("Failed to cap sessions")
	}
}

// tokensFor makes the pair that belongs to a session. Its refresh token carries the session's current identifier.
func (s *AuthService) tokensFor(user *models.User, sess *models.Session) (*TokenPair, error) {
	uid := fmt.Sprint(user.ID)
	access, err := s.tokens.GenerateSessionTokenFor(uid, user.Username, user.Role, middleware.TokenTypeAccess, user.TokenVersion, sess.ID, "")
	if err != nil {
		return nil, err
	}
	refresh, err := s.tokens.GenerateSessionTokenFor(uid, user.Username, user.Role, middleware.TokenTypeRefresh, user.TokenVersion, sess.ID, sess.CurrentJTI)
	if err != nil {
		return nil, err
	}
	return &TokenPair{
		AccessToken: access, RefreshToken: refresh, TokenType: "Bearer",
		ExpiresIn: int(s.tokens.AccessTokenTTL().Seconds()), User: *user,
	}, nil
}

// rotate answers a refresh made with a token that names a session.
func (s *AuthService) rotate(user *models.User, claims *middleware.JWTClaims) (*TokenPair, error) {
	sessionMu.Lock()
	defer sessionMu.Unlock()

	var sess models.Session
	db := s.db.DB()
	if err := db.First(&sess, "id = ?", claims.SessionID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrUnauthorized
		}
		return nil, err
	}
	now := time.Now().UTC()
	if sess.Username != user.Username || sess.RevokedAt != nil || !now.Before(sess.ExpiresAt) {
		return nil, ErrUnauthorized
	}

	switch {
	case claims.ID != "" && claims.ID == sess.CurrentJTI:
		next, err := randomHex(16)
		if err != nil {
			return nil, err
		}
		until := now.Add(SessionOverlap)
		// Conditional on the identifier we just read: if another request rotated in between, it won and this one did not.
		res := db.Model(&models.Session{}).Where("id = ? AND current_jti = ?", sess.ID, sess.CurrentJTI).Updates(map[string]interface{}{
			"prev_jti": sess.CurrentJTI, "prev_until": until, "current_jti": next, "last_used_at": now,
		})
		if res.Error != nil {
			return nil, res.Error
		}
		if res.RowsAffected != 1 {
			return nil, ErrUnauthorized
		}
		sess.PrevJTI, sess.PrevUntil, sess.CurrentJTI = sess.CurrentJTI, &until, next
	case claims.ID != "" && claims.ID == sess.PrevJTI && sess.PrevUntil != nil && now.Before(*sess.PrevUntil):
		// The other tab got there first a moment ago: hand this one the same current token.
	default:
		// An old token again, after the overlap: it was copied, or kept by something that should not have it.
		if err := db.Model(&models.Session{}).Where("id = ?", sess.ID).Update("revoked_at", now).Error; err != nil {
			return nil, err
		}
		s.log.WithField("username", user.Username).Warn("A refresh token was used twice, so its session was ended")
		return nil, ErrUnauthorized
	}
	return s.tokensFor(user, &sess)
}

// sessionStands is the per-request check that a token's session has not ended.
func (s *AuthService) sessionStands(sessionID, username string) bool {
	var sess models.Session
	if err := s.db.DB().Select("username", "expires_at", "revoked_at").First(&sess, "id = ?", sessionID).Error; err != nil {
		return false
	}
	return sess.Username == username && sess.RevokedAt == nil && time.Now().UTC().Before(sess.ExpiresAt)
}

// EndSession signs out one session and leaves the account's others alone. A token from before sessions existed
// names none, so it signs out everywhere, as it always did.
func (s *AuthService) EndSession(username, sessionID string, id uint) error {
	if sessionID == "" || !s.sessionsEnabled() {
		return s.Logout(username, id)
	}
	now := time.Now().UTC()
	return s.db.DB().Model(&models.Session{}).Where("id = ? AND username = ? AND revoked_at IS NULL", sessionID, username).
		Update("revoked_at", now).Error
}

// EndSessionOfRefreshToken ends the session a refresh token belongs to, whether or not it is the newest one (ending
// a session is always the safe direction). A token that is not valid, or is not a refresh token, is ErrUnauthorized.
func (s *AuthService) EndSessionOfRefreshToken(token string) error {
	claims, err := s.tokens.ValidateToken(token)
	if err != nil || claims.TokenType != middleware.TokenTypeRefresh {
		return ErrUnauthorized
	}
	user, err := s.accountFor(claims)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, ErrUnauthorized) {
			return ErrUnauthorized
		}
		return err
	}
	return s.EndSession(user.Username, claims.SessionID, user.ID)
}

// endAllSessions marks every session of an account ended (the token version bump already refuses their tokens).
func (s *AuthService) endAllSessions(username string) {
	if !s.sessionsEnabled() {
		return
	}
	if err := s.db.DB().Model(&models.Session{}).Where("username = ? AND revoked_at IS NULL", username).
		Update("revoked_at", time.Now().UTC()).Error; err != nil {
		s.log.WithError(err).Warn("Failed to mark sessions ended")
	}
}

// dropSessions deletes every session of an account that no longer exists.
func (s *AuthService) dropSessions(username string) {
	if !s.sessionsEnabled() {
		return
	}
	if err := s.db.DB().Where("username = ?", username).Delete(&models.Session{}).Error; err != nil {
		s.log.WithError(err).Warn("Failed to delete a removed account's sessions")
	}
}
