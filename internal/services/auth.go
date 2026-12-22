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
	return &AuthService{db: db, tokens: tokens, log: log.WithField("service", "auth")}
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
	if user.Disabled {
		return nil, ErrUnauthorized
	}

	return s.issue(&user)
}

func (s *AuthService) issue(user *models.User) (*TokenPair, error) {
	uid := strconv.FormatUint(uint64(user.ID), 10)

	access, err := s.tokens.GenerateToken(uid, user.Role, middleware.TokenTypeAccess)
	if err != nil {
		return nil, err
	}
	refresh, err := s.tokens.GenerateToken(uid, user.Role, middleware.TokenTypeRefresh)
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
