package services

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/dsyorkd/pi-controller/internal/fleet/replicated"
	"strconv"
	"strings"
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

// dummyHash is compared against when a username does not exist, so login
// timing does not reveal which usernames are valid.
var dummyHash = mustHash("pi-controller-dummy")

// mustHash hashes a fixed, valid input; bcrypt only fails on over-long input or
// an invalid cost, so a failure here is a programming error.
func mustHash(password string) []byte {
	h, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		panic(fmt.Sprintf("bcrypt hash of constant failed: %v", err))
	}
	return h
}

// AuthService handles user accounts and token issuing.
type AuthService struct {
	replication
	db     *storage.Database
	tokens *middleware.AuthManager
	log    logger.Interface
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
func (s *AuthService) sessionAlive(userID string, version int) (string, bool) {
	id, err := strconv.ParseUint(userID, 10, 32)
	if err != nil {
		return "", false
	}
	var user models.User
	if err := s.db.DB().Select("id", "role", "disabled", "token_version").First(&user, uint(id)).Error; err != nil {
		return "", false
	}
	if user.Disabled || user.TokenVersion != version {
		return "", false
	}
	return user.Role, true
}

// TokenPair is the result of a successful login or refresh.
type TokenPair struct {
	AccessToken  string      `json:"access_token"`
	RefreshToken string      `json:"refresh_token"`
	TokenType    string      `json:"token_type"`
	ExpiresIn    int         `json:"expires_in"`
	User         models.User `json:"user"`
}

// Login verifies credentials and issues a token pair.
func (s *AuthService) Login(username, password string) (*TokenPair, error) {
	var user models.User
	err := s.db.DB().Where("username = ?", strings.TrimSpace(username)).First(&user).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			_ = bcrypt.CompareHashAndPassword(dummyHash, []byte(password))
			return nil, ErrUnauthorized
		}
		return nil, err
	}

	if bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(password)) != nil || user.Disabled {
		return nil, ErrUnauthorized
	}

	now := time.Now().UTC()
	user.LastLoginAt = &now
	if err := s.db.DB().Model(&user).UpdateColumn("last_login_at", now).Error; err != nil {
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

	id, err := strconv.ParseUint(claims.UserID, 10, 32)
	if err != nil {
		return nil, ErrUnauthorized
	}

	var user models.User
	if err := s.db.DB().First(&user, uint(id)).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrUnauthorized
		}
		return nil, err
	}
	if user.Disabled || user.TokenVersion != claims.Version {
		return nil, ErrUnauthorized
	}

	return s.issue(&user)
}

func (s *AuthService) issue(user *models.User) (*TokenPair, error) {
	uid := strconv.FormatUint(uint64(user.ID), 10)

	access, err := s.tokens.GenerateSessionToken(uid, user.Role, middleware.TokenTypeAccess, user.TokenVersion)
	if err != nil {
		return nil, err
	}
	refresh, err := s.tokens.GenerateSessionToken(uid, user.Role, middleware.TokenTypeRefresh, user.TokenVersion)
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

	admin := models.User{Username: DefaultAdminUsername, PasswordHash: string(hash), Role: middleware.RoleAdmin}
	if s.repl != nil {
		err = s.repl.Replicate(replicated.Command{Type: replicated.CmdUserUpsert, User: &replicated.UserRecord{
			Username: admin.Username, PasswordHash: admin.PasswordHash, Role: admin.Role,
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

// save writes an account through the replicator when there is one.
func (s *AuthService) save(user *models.User) error {
	if s.repl != nil {
		return s.repl.Replicate(replicated.Command{Type: replicated.CmdUserUpsert, User: &replicated.UserRecord{
			Username: user.Username, PasswordHash: user.PasswordHash, Role: user.Role,
			Disabled: user.Disabled, TokenVersion: user.TokenVersion,
		}})
	}
	return s.db.DB().Save(user).Error
}

// Logout ends every session of the user, on every device.
func (s *AuthService) Logout(userID uint) error {
	user, err := s.userByID(userID)
	if err != nil {
		return err
	}
	user.TokenVersion++
	return s.save(user)
}

// ChangePassword checks the current password, sets a new one and ends every
// session, so a stolen token stops working. The caller gets a fresh pair.
func (s *AuthService) ChangePassword(userID uint, current, next string) (*TokenPair, error) {
	user, err := s.userByID(userID)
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
	user.TokenVersion++
	if err := s.save(user); err != nil {
		return nil, err
	}
	return s.issue(user)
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
	user := &models.User{Username: username, PasswordHash: string(hash), Role: role}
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
	user, err := s.userByID(id)
	if err != nil {
		return nil, err
	}
	wasAdmin := user.Role == middleware.RoleAdmin && !user.Disabled
	if ch.Role != nil {
		if !validRole(*ch.Role) {
			return nil, invalid("role must be admin, operator or viewer")
		}
		user.Role = *ch.Role
	}
	if ch.Disabled != nil {
		user.Disabled = *ch.Disabled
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
	}
	if wasAdmin && (user.Role != middleware.RoleAdmin || user.Disabled) && !s.otherAdminExists(user.ID) {
		return nil, fmt.Errorf("%w: this is the last enabled admin", ErrConflict)
	}
	user.TokenVersion++
	if err := s.save(user); err != nil {
		return nil, err
	}
	return user, nil
}

// DeleteUser removes an account, refusing to remove the last enabled admin.
func (s *AuthService) DeleteUser(id uint) error {
	user, err := s.userByID(id)
	if err != nil {
		return err
	}
	if user.Role == middleware.RoleAdmin && !user.Disabled && !s.otherAdminExists(user.ID) {
		return fmt.Errorf("%w: this is the last enabled admin", ErrConflict)
	}
	if s.repl != nil {
		return s.repl.Replicate(replicated.Command{Type: replicated.CmdUserDelete, Key: user.Username})
	}
	return s.db.DB().Delete(user).Error
}

// otherAdminExists reports whether an enabled admin other than id remains.
func (s *AuthService) otherAdminExists(id uint) bool {
	var n int64
	s.db.DB().Model(&models.User{}).Where("id <> ? AND role = ? AND disabled = ?", id, middleware.RoleAdmin, false).Count(&n)
	return n > 0
}
