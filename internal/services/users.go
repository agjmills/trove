package services

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/auth"
	"github.com/agjmills/trove/internal/config"
	"github.com/agjmills/trove/internal/database/models"
	"github.com/agjmills/trove/internal/logger"
	"github.com/agjmills/trove/internal/oidc"
	"github.com/agjmills/trove/internal/storage"
)

// UserService manages accounts. It does not deal with login sessions, but
// changes to a user's credentials invalidate their existing ones.
type UserService struct {
	db  *gorm.DB
	cfg *config.Config
}

func NewUserService(db *gorm.DB, cfg *config.Config) *UserService {
	return &UserService{db: db, cfg: cfg}
}

const userNotFound = "User not found"

var (
	// ErrInvalidCredentials does not reveal whether the username exists.
	ErrInvalidCredentials = newError(KindUnauthorized, "Invalid credentials")

	// ErrOwnAccountToOIDC stops admins from locking themselves out.
	ErrOwnAccountToOIDC = newError(KindForbidden, "Cannot switch your own account to OIDC.")
)

// NewUser describes an account to create.
type NewUser struct {
	Username string
	Email    string
	Password string
	IsAdmin  bool
}

func (s *UserService) get(id uint) (*models.User, error) {
	var user models.User
	if err := first(s.db.Where("id = ?", id), &user, userNotFound); err != nil {
		return nil, err
	}
	return &user, nil
}

// prepare checks that a new account is not taken and hashes its password.
func (s *UserService) prepare(account NewUser) (*models.User, error) {
	err := s.db.Where("username = ? OR email = ?", account.Username, account.Email).First(&models.User{}).Error
	if err == nil {
		return nil, newError(KindConflict, "Username or email already exists")
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, err
	}
	hash, err := auth.HashPassword(account.Password, s.cfg.BcryptCost)
	if err != nil {
		return nil, &Error{KindInternal, "Failed to hash password", err}
	}
	return &models.User{
		Username:     account.Username,
		Email:        account.Email,
		PasswordHash: hash,
		StorageQuota: s.cfg.DefaultUserQuota,
		IsAdmin:      account.IsAdmin,
	}, nil
}

// Register creates an account for a visitor. The first user becomes an admin.
func (s *UserService) Register(account NewUser) (*models.User, error) {
	if account.Username == "" || account.Email == "" || account.Password == "" {
		return nil, newError(KindInvalid, "All fields are required")
	}
	user, err := s.prepare(account)
	if err != nil {
		return nil, err
	}

	// Serializable, so that concurrent registrations cannot all see zero users
	// and become admins.
	err = s.db.Transaction(func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&models.User{}).Count(&count).Error; err != nil {
			return err
		}
		user.IsAdmin = count == 0
		return tx.Create(user).Error
	}, &sql.TxOptions{Isolation: sql.LevelSerializable})
	return user, err
}

// Create adds an account on behalf of an admin.
func (s *UserService) Create(account NewUser) (*models.User, error) {
	if account.Username == "" || account.Email == "" || account.Password == "" {
		return nil, newError(KindInvalid, "Username, email, and password are required")
	}
	if err := checkPasswordLength(account.Password); err != nil {
		return nil, err
	}
	user, err := s.prepare(account)
	if err != nil {
		return nil, err
	}
	return user, s.db.Create(user).Error
}

func checkPasswordLength(password string) error {
	if len(password) < 8 {
		return newError(KindInvalid, "Password must be at least 8 characters")
	}
	return nil
}

// Authenticate returns the user with the given credentials, or
// ErrInvalidCredentials.
func (s *UserService) Authenticate(username, password string) (*models.User, error) {
	var user models.User
	err := s.db.Where("username = ?", username).First(&user).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrInvalidCredentials
	}
	if err != nil {
		return nil, err
	}
	if !auth.VerifyPassword(user.PasswordHash, password) {
		return nil, ErrInvalidCredentials
	}
	return &user, nil
}

// ChangePassword sets a new password for a user who knows the current one. It
// invalidates all their sessions, so the caller must start a new one with the
// returned user.
func (s *UserService) ChangePassword(user *models.User, current, password, confirmation string) (*models.User, error) {
	if user.IdentityProvider == "oidc" {
		return nil, newError(KindForbidden, "Password changes are not available for SSO accounts")
	}
	switch {
	case current == "" || password == "" || confirmation == "":
		return nil, newError(KindInvalid, "All fields are required")
	case password != confirmation:
		return nil, newError(KindInvalid, "New passwords do not match")
	case len(password) < 8:
		return nil, newError(KindInvalid, "New password must be at least 8 characters")
	case len(password) > 72: // bcrypt's limit
		return nil, newError(KindInvalid, "New password must be at most 72 characters")
	}

	stored, err := s.get(user.ID)
	if err != nil {
		return nil, err
	}
	if !auth.VerifyPassword(stored.PasswordHash, current) {
		return nil, newError(KindUnauthorized, "Current password is incorrect")
	}
	if err := s.setPassword(stored, password); err != nil {
		return nil, err
	}
	return s.get(user.ID)
}

// setPassword also signs the user out everywhere.
func (s *UserService) setPassword(user *models.User, password string) error {
	hash, err := auth.HashPassword(password, s.cfg.BcryptCost)
	if err != nil {
		return &Error{KindInternal, "Failed to hash password", err}
	}
	return s.db.Model(user).Updates(map[string]any{
		"password_hash":   hash,
		"session_version": gorm.Expr("session_version + 1"),
	}).Error
}

// ResetPassword sets a user's password on behalf of an admin.
func (s *UserService) ResetPassword(userID uint, password string) error {
	if err := checkPasswordLength(password); err != nil {
		return err
	}
	user, err := s.get(userID)
	if err != nil {
		return err
	}
	return s.setPassword(user, password)
}

// ToggleAdmin grants or removes admin rights. Admins cannot change their own.
func (s *UserService) ToggleAdmin(actorID, userID uint) error {
	if userID == actorID {
		return newError(KindInvalid, "Cannot modify your own admin status")
	}
	user, err := s.get(userID)
	if err != nil {
		return err
	}
	return s.db.Model(user).Update("is_admin", !user.IsAdmin).Error
}

// SetQuota changes how much a user can store. It may be below their usage, which
// only prevents further uploads.
func (s *UserService) SetQuota(userID uint, quota int64) error {
	if quota < 0 {
		return newError(KindInvalid, "Invalid quota value")
	}
	user, err := s.get(userID)
	if err != nil {
		return err
	}
	if quota < user.StorageUsed {
		logger.Warn("Setting quota below current storage usage",
			"user_id", userID, "new_quota", quota, "current_usage", user.StorageUsed)
	}
	return s.db.Model(user).Update("storage_quota", quota).Error
}

// SetIdentityProvider changes how a user logs in: "internal" or "oidc". The
// OIDC account is linked again on the next login, and a switch to "internal"
// requires an admin to set a password.
func (s *UserService) SetIdentityProvider(actorID, userID uint, provider string) error {
	if provider != "internal" && provider != "oidc" {
		return newError(KindInvalid, "Invalid identity provider")
	}
	user, err := s.get(userID)
	if err != nil {
		return err
	}
	if user.ID == actorID && provider == "oidc" && user.IdentityProvider == "internal" {
		return ErrOwnAccountToOIDC
	}

	updates := map[string]any{
		"identity_provider": provider,
		"oidc_subject":      "",
	}
	if user.IdentityProvider != provider {
		updates["session_version"] = gorm.Expr("session_version + 1") // sign out old sessions
	}
	if provider == "internal" {
		updates["password_hash"] = ""
	}
	return s.db.Model(user).Updates(updates).Error
}

// Delete removes a user and everything they own. Stored objects are deleted in
// the background, as this can take a while. Admins cannot delete themselves.
func (s *UserService) Delete(actorID, userID uint, backend storage.StorageBackend) error {
	if userID == actorID {
		return newError(KindInvalid, "Cannot delete your own account")
	}
	user, err := s.get(userID)
	if err != nil {
		return err
	}
	paths, err := purgeUser(s.db, user.ID)
	if err != nil {
		return err
	}
	if len(paths) > 0 {
		go deleteObjects(context.Background(), backend, paths)
	}
	return nil
}

// UserSummary is a user along with the number of files they have.
type UserSummary struct {
	models.User
	FileCount int64
}

// List returns all users, newest first.
func (s *UserService) List() ([]UserSummary, error) {
	var users []models.User
	if err := s.db.Order("created_at DESC").Find(&users).Error; err != nil {
		return nil, err
	}
	var counts []struct {
		UserID    uint
		FileCount int64
	}
	if err := s.db.Model(&models.File{}).Select("user_id, COUNT(*) AS file_count").
		Group("user_id").Scan(&counts).Error; err != nil {
		return nil, err
	}
	byUser := make(map[uint]int64, len(counts))
	for _, count := range counts {
		byUser[count.UserID] = count.FileCount
	}

	summaries := make([]UserSummary, 0, len(users))
	for _, user := range users {
		summaries = append(summaries, UserSummary{User: user, FileCount: byUser[user.ID]})
	}
	return summaries, nil
}

// Stats are totals across all users.
type Stats struct {
	TotalUsers       int64
	TotalFiles       int64
	TotalStorageUsed int64
}

func (s *UserService) Stats() (Stats, error) {
	var stats Stats
	err := errors.Join(
		s.db.Model(&models.User{}).Count(&stats.TotalUsers).Error,
		s.db.Model(&models.File{}).Count(&stats.TotalFiles).Error,
		s.db.Model(&models.User{}).Select("COALESCE(SUM(storage_used), 0)").Scan(&stats.TotalStorageUsed).Error,
	)
	return stats, err
}

// FindOrProvisionOIDC returns the user for a set of OIDC claims:
//
//  1. The user already linked to this OIDC subject, if any.
//  2. Otherwise a user with identity_provider="oidc" and the same email but no
//     subject yet, who is linked now (first login after an admin switched them).
//  3. Otherwise a new user with identity_provider="oidc".
//
// Admin status is synced from the OIDC claim on every login when OIDCAdminClaim
// is configured.
func (s *UserService) FindOrProvisionOIDC(claims oidc.Claims) (*models.User, error) {
	var user models.User
	err := s.db.Transaction(func(tx *gorm.DB) error {
		err := tx.Where("oidc_subject = ?", claims.Subject).First(&user).Error
		if err == nil {
			return s.syncOIDC(tx, &user, claims)
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		err = tx.Where("LOWER(email) = LOWER(?) AND identity_provider = 'oidc' AND oidc_subject = ''", claims.Email).
			First(&user).Error
		if err == nil {
			user.OIDCSubject = claims.Subject
			return s.syncOIDC(tx, &user, claims)
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		var count int64
		if err := tx.Model(&models.User{}).Count(&count).Error; err != nil {
			return err
		}
		username := claims.Username
		if username == "" {
			username, _, _ = strings.Cut(claims.Email, "@")
		}
		username, err = uniqueUsername(tx, username)
		if err != nil {
			return err
		}
		user = models.User{
			Username:         username,
			Email:            claims.Email,
			IdentityProvider: "oidc",
			OIDCSubject:      claims.Subject,
			StorageQuota:     s.cfg.DefaultUserQuota,
			IsAdmin:          count == 0 || claims.IsAdmin, // first user is always admin
		}
		return tx.Create(&user).Error
	})
	if err != nil {
		return nil, err
	}
	return &user, nil
}

func (s *UserService) syncOIDC(tx *gorm.DB, user *models.User, claims oidc.Claims) error {
	if s.cfg.OIDCAdminClaim != "" {
		user.IsAdmin = claims.IsAdmin
	}
	return tx.Model(user).Select("oidc_subject", "is_admin").Updates(user).Error
}

// uniqueUsername returns base if unused, otherwise base_2, base_3, …
func uniqueUsername(tx *gorm.DB, base string) (string, error) {
	candidate := base
	for i := 2; ; i++ {
		var count int64
		if err := tx.Model(&models.User{}).Where("username = ?", candidate).Count(&count).Error; err != nil {
			return "", err
		}
		if count == 0 {
			return candidate, nil
		}
		candidate = fmt.Sprintf("%s_%d", base, i)
	}
}
