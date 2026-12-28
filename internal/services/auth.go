package services

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"

	"github.com/dsyorkd/pi-controller/internal/api/middleware"
	"github.com/dsyorkd/pi-controller/internal/logger"
	"github.com/dsyorkd/pi-controller/internal/models"
	"github.com/dsyorkd/pi-controller/internal/storage"
)

// DefaultAdminUsername is the account created on first start.
const DefaultAdminUsername = "admin"

// lazyHash is the stand-in hash that is compared against when a username does
// not exist, so login timing does not reveal which usernames are valid. It is
// made on the first login of any kind (see Login), never on the first unknown
// name, so no attempt is slower than the rest, and commands that never log
// anyone in do not pay for hashing at start-up.
type lazyHash struct {
	once sync.Once
	hash []byte
	done atomic.Bool
}

// get makes the hash on first use and returns it.
func (l *lazyHash) get() []byte {
	l.once.Do(func() {
		l.hash = mustHash("pi-controller-dummy")
		l.done.Store(true)
	})
	return l.hash
}

// made reports whether the hash exists yet.
func (l *lazyHash) made() bool { return l.done.Load() }

// mustHash hashes a fixed, valid input; bcrypt only fails on over-long input or
// an invalid cost, so a failure here is a programming error.
func mustHash(password string) []byte {
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		panic(fmt.Sprintf("bcrypt hash of constant failed: %v", err))
	}
	return h
}

// accountMu serialises every account read-check-write in this process, so two
// admins cannot demote each other at once and leave no admin. It is shared by
// every AuthService because the REST server and the controller each make one.
var accountMu sync.Mutex

// AuthService handles user accounts and token issuing.
type AuthService struct {
	replication
	// OnRevoked, when set, is called with the account name after its sessions
	// are ended, so open connections can be closed.
	OnRevoked func(username string)
	db        *storage.Database
	tokens    *middleware.AuthManager
	log       logger.Interface
	dummy     lazyHash
}

// NewAuthService creates an AuthService.
func NewAuthService(db *storage.Database, tokens *middleware.AuthManager, log logger.Interface) *AuthService {
	s := &AuthService{db: db, tokens: tokens, log: log.WithField("service", "auth")}
	if tokens != nil {
		tokens.SetSessionCheck(s.sessionAlive)
	}
	return s
}

// sessionAlive is the check the auth middleware runs on every access token:
// the account must exist, be enabled, and still be on the token's version.
func (s *AuthService) sessionAlive(claims *middleware.JWTClaims) (string, bool) {
	user, err := s.accountFor(claims)
	if err != nil || user.Disabled || user.TokenVersion != claims.Version {
		return "", false
	}
	if claims.SessionID != "" && s.sessionsEnabled() && !s.sessionStands(claims.SessionID, user.Username) {
		return "", false
	}
	return user.Role, true
}

// accountFor finds the account a token was issued to. Tokens name the account
// because numeric IDs differ from node to node; older tokens fall back to the ID.
func (s *AuthService) accountFor(claims *middleware.JWTClaims) (*models.User, error) {
	var user models.User
	q := s.db.DB()
	if claims.Username != "" {
		return &user, q.Where("username = ?", claims.Username).First(&user).Error
	}
	if s.repl != nil {
		// Numeric IDs differ between nodes, so a token that names no account is not trusted in a fleet.
		return nil, ErrUnauthorized
	}
	id, err := strconv.ParseUint(claims.UserID, 10, 32)
	if err != nil {
		return nil, ErrUnauthorized
	}
	return &user, q.First(&user, uint(id)).Error
}

// TokenPair is the result of a successful login or refresh.
type TokenPair struct {
	AccessToken  string      `json:"access_token"`
	RefreshToken string      `json:"refresh_token,omitempty"`
	TokenType    string      `json:"token_type"`
	ExpiresIn    int         `json:"expires_in"`
	User         models.User `json:"user"`
}

// RefreshTTL is how long a refresh token, and so a sign-in, lasts at most.
func (s *AuthService) RefreshTTL() time.Duration { return s.tokens.RefreshTokenTTL() }

// Login verifies credentials and issues a token pair.
func (s *AuthService) Login(username, password string) (*TokenPair, error) {
	// Make the stand-in hash before looking anyone up, so the first login of any
	// kind pays for it and a request for an unknown name is never the slow one.
	dummy := s.dummy.get()
	var user models.User
	err := s.db.DB().Where("username = ?", strings.TrimSpace(username)).First(&user).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			_ = bcrypt.CompareHashAndPassword(dummy, []byte(password))
			return nil, ErrUnauthorized
		}
		return nil, err
	}

	if bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(password)) != nil || user.Disabled {
		return nil, ErrUnauthorized
	}

	now := time.Now().UTC()
	user.LastLoginAt = &now
	if err := storage.Relaxed(s.db.DB()).Model(&user).UpdateColumn("last_login_at", now).Error; err != nil {
		s.log.WithError(err).Warn("Failed to record last login time")
	}

	return s.issue(&user)
}

// Refresh exchanges a valid refresh token for a new token pair. The account
// must still exist and be enabled.
func (s *AuthService) Refresh(refreshToken string) (*TokenPair, error) {
	claims, err := s.tokens.ValidateToken(refreshToken)
	if err != nil || claims.TokenType != middleware.TokenTypeRefresh {
		return nil, ErrUnauthorized
	}

	user, err := s.accountFor(claims)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) || errors.Is(err, ErrUnauthorized) {
			return nil, ErrUnauthorized
		}
		return nil, err
	}
	if user.Disabled || user.TokenVersion != claims.Version {
		return nil, ErrUnauthorized
	}

	if claims.SessionID != "" && s.sessionsEnabled() {
		return s.rotate(user, claims)
	}
	return s.issue(user) // a token from before sessions, or a fleet: starts a session here when this node keeps them
}

func (s *AuthService) issue(user *models.User) (*TokenPair, error) {
	if s.sessionsEnabled() {
		sess, err := s.newSession(user)
		if err != nil {
			return nil, err
		}
		return s.tokensFor(user, sess)
	}
	uid := strconv.FormatUint(uint64(user.ID), 10)

	access, err := s.tokens.GenerateSessionToken(uid, user.Username, user.Role, middleware.TokenTypeAccess, user.TokenVersion)
	if err != nil {
		return nil, err
	}
	refresh, err := s.tokens.GenerateSessionToken(uid, user.Username, user.Role, middleware.TokenTypeRefresh, user.TokenVersion)
	if err != nil {
		return nil, err
	}

	return &TokenPair{
		AccessToken:  access,
		RefreshToken: refresh,
		TokenType:    "Bearer",
		ExpiresIn:    int(s.tokens.AccessTokenTTL().Seconds()),
		User:         *user,
	}, nil
}

// EnsureAdmin creates the initial admin account when no users exist. The
// password comes from initialPassword if set, otherwise a random one is
// generated. It returns the generated password (empty if none was generated or
// users already existed) so the caller can deliver it to the operator.
func (s *AuthService) EnsureAdmin(initialPassword string) (generated string, err error) {
	var count int64
	if err := s.db.DB().Model(&models.User{}).Count(&count).Error; err != nil {
		return "", err
	}
	if count > 0 {
		return "", nil
	}

	password := initialPassword
	if password == "" {
		buf := make([]byte, 12)
		if _, err := rand.Read(buf); err != nil {
			return "", fmt.Errorf("failed to generate admin password: %w", err)
		}
		password = hex.EncodeToString(buf)
		generated = password
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}

	admin := models.User{Username: DefaultAdminUsername, PasswordHash: string(hash), Role: middleware.RoleAdmin, TokenVersion: newTokenEpoch()}
	if s.repl != nil {
		err = s.repl.Replicate(replicated.Command{Type: replicated.CmdUserUpsert, User: &replicated.UserRecord{
			Username: admin.Username, PasswordHash: admin.PasswordHash, Role: admin.Role, TokenVersion: admin.TokenVersion,
		}})
	} else {
		err = s.db.DB().Create(&admin).Error
	}
	if err != nil {
		return "", err
	}

	s.log.WithField("username", DefaultAdminUsername).Info("Created initial admin account")
	return generated, nil
}

// MinPasswordLength and MaxPasswordLength bound new passwords. bcrypt ignores
// everything past 72 bytes, so longer ones are refused rather than truncated.
const (
	MinPasswordLength = 10
	MaxPasswordLength = 72
)

func checkPassword(pw string) error {
	if len(pw) < MinPasswordLength || len(pw) > MaxPasswordLength {
		return invalid("password must be %d to %d characters", MinPasswordLength, MaxPasswordLength)
	}
	return nil
}

func (s *AuthService) userByID(id uint) (*models.User, error) {
	var user models.User
	if err := s.db.DB().First(&user, id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &user, nil
}

// lastAdminError turns the replicated store's refusal into a conflict.
func lastAdminError(err error) error {
	if err != nil && strings.Contains(err.Error(), replicated.ErrLastAdmin.Error()) {
		return fmt.Errorf("%w: this is the last enabled admin", ErrConflict)
	}
	return err
}

// save writes an account through the replicator when there is one.
func (s *AuthService) save(user *models.User) error {
	if s.repl != nil {
		return lastAdminError(s.repl.Replicate(replicated.Command{Type: replicated.CmdUserUpsert, User: &replicated.UserRecord{
			Username: user.Username, PasswordHash: user.PasswordHash, Role: user.Role,
			Disabled: user.Disabled, TokenVersion: user.TokenVersion,
		}}))
	}
	return s.db.DB().Save(user).Error
}

// caller finds the signed-in account: by name when the token names one (IDs
// differ between nodes), otherwise by ID.
func (s *AuthService) caller(username string, id uint) (*models.User, error) {
	if username == "" {
		return s.userByID(id)
	}
	var user models.User
	if err := s.db.DB().Where("username = ?", username).First(&user).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &user, nil
}

// revise changes the fields in set on user and ends all its sessions. Locally
// it updates only those columns and bumps the version in the database, so a
// concurrent change to other columns is not written back over. With
// replication the whole record goes through the log, and an upsert never
// lowers the version.
func (s *AuthService) revise(user *models.User, set map[string]interface{}) error {
	var err error
	if s.repl != nil {
		user.TokenVersion++
		err = s.save(user)
	} else {
		set["token_version"] = gorm.Expr("token_version + 1")
		err = s.db.DB().Model(&models.User{}).Where("id = ?", user.ID).Updates(set).Error
	}
	if err == nil && s.OnRevoked != nil {
		s.OnRevoked(user.Username)
	}
	return err
}

// Logout ends every session of the user, on every device.
func (s *AuthService) Logout(username string, id uint) error {
	accountMu.Lock()
	defer accountMu.Unlock()
	user, err := s.caller(username, id)
	if err != nil {
		return err
	}
	err = s.revise(user, map[string]interface{}{})
	if err == nil {
		s.endAllSessions(user.Username)
	}
	return err
}

// ChangePassword checks the current password, sets a new one and ends every
// session, so a stolen token stops working. The caller gets a fresh pair.
func (s *AuthService) ChangePassword(username string, id uint, current, next string) (*TokenPair, error) {
	accountMu.Lock()
	defer accountMu.Unlock()
	user, err := s.caller(username, id)
	if err != nil {
		return nil, err
	}
	if bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(current)) != nil {
		return nil, ErrUnauthorized
	}
	if err := checkPassword(next); err != nil {
		return nil, err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(next), bcrypt.DefaultCost)
	if err != nil {
		return nil, err
	}
	user.PasswordHash = string(hash)
	if err := s.revise(user, map[string]interface{}{"password_hash": user.PasswordHash}); err != nil {
		return nil, err
	}
	fresh, err := s.byUsername(user.Username)
	if err != nil {
		return nil, err
	}
	return s.issue(fresh)
}

// ListUsers returns every account.
func (s *AuthService) ListUsers() ([]models.User, error) {
	var users []models.User
	return users, s.db.DB().Order("username").Find(&users).Error
}

func validRole(role string) bool {
	return role == middleware.RoleAdmin || role == middleware.RoleOperator || role == middleware.RoleViewer
}

// CreateUser adds an account.
func (s *AuthService) CreateUser(username, password, role string) (*models.User, error) {
	accountMu.Lock()
	defer accountMu.Unlock()
	username = strings.TrimSpace(username)
	if err := checkName("username", username); err != nil {
		return nil, err
	}
	if !validRole(role) {
		return nil, invalid("role must be admin, operator or viewer")
	}
	if err := checkPassword(password); err != nil {
		return nil, err
	}
	var count int64
	if err := s.db.DB().Model(&models.User{}).Where("username = ?", username).Count(&count).Error; err != nil {
		return nil, err
	}
	if count > 0 {
		return nil, ErrAlreadyExists
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return nil, err
	}
	// A new account starts at a random version, so tokens of a deleted account
	// of the same name do not work for it.
	user := &models.User{Username: username, PasswordHash: string(hash), Role: role, TokenVersion: newTokenEpoch()}
	if err := s.save(user); err != nil {
		return nil, err
	}
	return s.byUsername(username)
}

func (s *AuthService) byUsername(name string) (*models.User, error) {
	var user models.User
	if err := s.db.DB().Where("username = ?", name).First(&user).Error; err != nil {
		return nil, err
	}
	return &user, nil
}

// UserChanges are the fields an admin may change; nil leaves a field alone.
type UserChanges struct {
	Role     *string
	Disabled *bool
	Password *string
}

// UpdateUser changes an account. Any change ends that user's sessions. The last
// enabled admin cannot be demoted or disabled, so the controller cannot lock
// itself out.
func (s *AuthService) UpdateUser(id uint, ch UserChanges) (*models.User, error) {
	accountMu.Lock()
	defer accountMu.Unlock()
	user, err := s.userByID(id)
	if err != nil {
		return nil, err
	}
	wasAdmin := user.Role == middleware.RoleAdmin && !user.Disabled
	set := map[string]interface{}{}
	if ch.Role != nil {
		if !validRole(*ch.Role) {
			return nil, invalid("role must be admin, operator or viewer")
		}
		user.Role = *ch.Role
		set["role"] = user.Role
	}
	if ch.Disabled != nil {
		user.Disabled = *ch.Disabled
		set["disabled"] = user.Disabled
	}
	if ch.Password != nil {
		if err := checkPassword(*ch.Password); err != nil {
			return nil, err
		}
		hash, err := bcrypt.GenerateFromPassword([]byte(*ch.Password), bcrypt.DefaultCost)
		if err != nil {
			return nil, err
		}
		user.PasswordHash = string(hash)
		set["password_hash"] = user.PasswordHash
	}
	if wasAdmin && (user.Role != middleware.RoleAdmin || user.Disabled) && !s.otherAdminExists(user.ID) {
		return nil, fmt.Errorf("%w: this is the last enabled admin", ErrConflict)
	}
	if err := s.revise(user, set); err != nil {
		return nil, err
	}
	return s.byUsername(user.Username)
}

// DeleteUser removes an account, refusing to remove the last enabled admin.
func (s *AuthService) DeleteUser(id uint) error {
	accountMu.Lock()
	defer accountMu.Unlock()
	user, err := s.userByID(id)
	if err != nil {
		return err
	}
	if user.Role == middleware.RoleAdmin && !user.Disabled && !s.otherAdminExists(user.ID) {
		return fmt.Errorf("%w: this is the last enabled admin", ErrConflict)
	}
	if s.repl != nil {
		err = lastAdminError(s.repl.Replicate(replicated.Command{Type: replicated.CmdUserDelete, Key: user.Username}))
	} else {
		err = s.db.DB().Unscoped().Delete(user).Error
	}
	if err == nil {
		s.dropSessions(user.Username) // the account is gone, so its sessions are
		if s.OnRevoked != nil {
			s.OnRevoked(user.Username)
		}
	}
	return err
}

// otherAdminExists reports whether an enabled admin other than id remains.
func (s *AuthService) otherAdminExists(id uint) bool {
	var n int64
	s.db.DB().Model(&models.User{}).Where("id <> ? AND role = ? AND disabled = ?", id, middleware.RoleAdmin, false).Count(&n)
	return n > 0
}

// newTokenEpoch returns a random starting token version for a new account. It
// fits an int on 32-bit boards.
func newTokenEpoch() int {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return int(time.Now().UnixNano() & 0x7fffffff)
	}
	return int(binary.BigEndian.Uint32(b[:]) & 0x7fffffff)
}
