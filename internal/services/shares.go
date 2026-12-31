package services

import (
	"crypto/rand"
	"encoding/base64"
	"time"

	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/auth"
	"github.com/agjmills/trove/internal/database/models"
)

// ShareService manages public links to files and folders.
type ShareService struct {
	db      *gorm.DB
	folders *FolderService
}

func NewShareService(db *gorm.DB) *ShareService {
	return &ShareService{db: db, folders: NewFolderService(db)}
}

const linkNotFound = "404 page not found"

// ErrWrongPassword means that a visitor entered the wrong password for a link.
var ErrWrongPassword = newError(KindUnauthorized, "Incorrect password. Please try again.")

// LinkOptions restricts the use of a new share link.
type LinkOptions struct {
	ExpiresAt *time.Time // nil = never
	MaxUses   *int       // nil = unlimited
	Password  string     // empty = none
}

func (o LinkOptions) passwordHash() (*string, error) {
	if o.MaxUses != nil && *o.MaxUses < 1 {
		return nil, newError(KindInvalid, "max_uses must be a positive integer")
	}
	if o.Password == "" {
		return nil, nil
	}
	hash, err := auth.HashPassword(o.Password, 10)
	return &hash, err
}

// generateToken returns a 32-byte cryptographically random URL-safe base64 token.
func generateToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// ShareFile creates a link to one of the user's files.
func (s *ShareService) ShareFile(userID, fileID uint, options LinkOptions) (*models.ShareLink, error) {
	if err := first(s.db.Where("id = ? AND user_id = ? AND trashed_at IS NULL", fileID, userID), &models.File{}, linkNotFound); err != nil {
		return nil, err
	}
	hash, err := options.passwordHash()
	if err != nil {
		return nil, err
	}
	token, err := generateToken()
	if err != nil {
		return nil, err
	}
	link := &models.ShareLink{
		Token:        token,
		FileID:       fileID,
		UserID:       userID,
		ExpiresAt:    options.ExpiresAt,
		MaxUses:      options.MaxUses,
		PasswordHash: hash,
	}
	return link, s.db.Create(link).Error
}

// ShareFolder creates a link to one of the user's folders, including subfolders.
func (s *ShareService) ShareFolder(userID uint, folder string, options LinkOptions) (*models.FolderShareLink, error) {
	exists, err := s.folders.Exists(userID, folder)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, newError(KindNotFound, linkNotFound)
	}
	hash, err := options.passwordHash()
	if err != nil {
		return nil, err
	}
	token, err := generateToken()
	if err != nil {
		return nil, err
	}
	link := &models.FolderShareLink{
		Token:        token,
		FolderPath:   folder,
		UserID:       userID,
		ExpiresAt:    options.ExpiresAt,
		MaxUses:      options.MaxUses,
		PasswordHash: hash,
	}
	return link, s.db.Create(link).Error
}

// FileLinks returns the links to a file that have not expired.
func (s *ShareService) FileLinks(userID, fileID uint) ([]models.ShareLink, error) {
	var links []models.ShareLink
	err := s.db.Where("file_id = ? AND user_id = ? AND (expires_at IS NULL OR expires_at > ?)", fileID, userID, time.Now()).
		Find(&links).Error
	return links, err
}

// FolderLinks returns the links to a folder, newest first.
func (s *ShareService) FolderLinks(userID uint, folder string) ([]models.FolderShareLink, error) {
	var links []models.FolderShareLink
	err := s.db.Where("folder_path = ? AND user_id = ?", folder, userID).Order("created_at DESC").Find(&links).Error
	return links, err
}

// RevokeFileLink removes a link and returns it.
func (s *ShareService) RevokeFileLink(userID uint, token string) (*models.ShareLink, error) {
	var link models.ShareLink
	if err := first(s.db.Where("token = ? AND user_id = ?", token, userID), &link, linkNotFound); err != nil {
		return nil, err
	}
	return &link, s.db.Delete(&link).Error
}

// RevokeFolderLink removes a link and returns it.
func (s *ShareService) RevokeFolderLink(userID uint, token string) (*models.FolderShareLink, error) {
	var link models.FolderShareLink
	if err := first(s.db.Where("token = ? AND user_id = ?", token, userID), &link, linkNotFound); err != nil {
		return nil, err
	}
	return &link, s.db.Delete(&link).Error
}

// FileLink returns the link with the given token, including its file. All links
// that do not work give the same error, so visitors cannot tell why.
func (s *ShareService) FileLink(token string) (*models.ShareLink, error) {
	var link models.ShareLink
	if err := first(s.db.Preload("File").Where("token = ?", token), &link, linkNotFound); err != nil {
		return nil, err
	}
	if expired(link.ExpiresAt) || link.File.ID == 0 || link.File.SoftDeletedAt != nil || link.File.UploadStatus != "completed" {
		return nil, newError(KindNotFound, linkNotFound)
	}
	return &link, nil
}

// FolderLink returns the link with the given token, if it has not expired.
func (s *ShareService) FolderLink(token string) (*models.FolderShareLink, error) {
	var link models.FolderShareLink
	if err := first(s.db.Where("token = ?", token), &link, linkNotFound); err != nil {
		return nil, err
	}
	if expired(link.ExpiresAt) {
		return nil, newError(KindNotFound, linkNotFound)
	}
	return &link, nil
}

func expired(at *time.Time) bool {
	return at != nil && time.Now().After(*at)
}

// UseFileLink checks a visitor's password, if the link has one, and counts one
// use. It fails if the link has no uses left.
func (s *ShareService) UseFileLink(link *models.ShareLink, password string) error {
	return s.use(link, link.PasswordHash, link.MaxUses, password)
}

// UseFolderLink is like UseFileLink, for folders.
func (s *ShareService) UseFolderLink(link *models.FolderShareLink, password string) error {
	return s.use(link, link.PasswordHash, link.MaxUses, password)
}

func (s *ShareService) use(link any, passwordHash *string, maxUses *int, password string) error {
	if passwordHash != nil && !auth.VerifyPassword(*passwordHash, password) {
		return ErrWrongPassword
	}
	// Check and count in one statement, so concurrent visitors cannot exceed the limit
	query := s.db.Model(link)
	if maxUses != nil {
		query = query.Where("uses < ?", *maxUses)
	}
	result := query.Update("uses", gorm.Expr("uses + 1"))
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return newError(KindNotFound, linkNotFound)
	}
	return nil
}

func (s *ShareService) sharedFiles(link *models.FolderShareLink) *gorm.DB {
	cond, args := inFolder("logical_path", link.FolderPath)
	return s.db.
		Where("user_id = ? AND trashed_at IS NULL AND upload_status = 'completed'", link.UserID).
		Where(cond, args...)
}

// SharedFile is a file in a shared folder.
type SharedFile struct {
	models.File
	RelativePath string // subfolder within the shared folder (empty = directly in it)
}

// FilesInFolderLink returns all files in a shared folder and its subfolders.
func (s *ShareService) FilesInFolderLink(link *models.FolderShareLink) ([]SharedFile, error) {
	var files []models.File
	if err := s.sharedFiles(link).Find(&files).Error; err != nil {
		return nil, err
	}
	sortFilesByPathAndFilenameNaturally(files)

	shared := make([]SharedFile, 0, len(files))
	for _, file := range files {
		relative := ""
		if file.LogicalPath != link.FolderPath {
			relative = file.LogicalPath[len(subtreePrefix(link.FolderPath)):]
		}
		shared = append(shared, SharedFile{File: file, RelativePath: relative})
	}
	return shared, nil
}

// FileInFolderLink returns a file if it is in the shared folder.
func (s *ShareService) FileInFolderLink(link *models.FolderShareLink, fileID uint) (*models.File, error) {
	var file models.File
	if err := first(s.sharedFiles(link).Where("id = ?", fileID), &file, linkNotFound); err != nil {
		return nil, err
	}
	return &file, nil
}
