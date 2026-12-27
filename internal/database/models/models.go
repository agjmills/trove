package models

import (
	"time"

	"gorm.io/datatypes"
	"gorm.io/gorm"
)

type User struct {
	ID                   uint           `gorm:"primaryKey" json:"id"`
	Username             string         `gorm:"uniqueIndex;not null;size:50" json:"username"`
	Email                string         `gorm:"uniqueIndex;not null;size:255" json:"email"`
	PasswordHash         string         `gorm:"size:255" json:"-"` // nullable: empty for OIDC-only accounts
	StorageQuota         int64          `gorm:"not null;default:10737418240" json:"storage_quota"`
	StorageUsed          int64          `gorm:"not null;default:0" json:"storage_used"`
	IsAdmin              bool           `gorm:"not null;default:false" json:"is_admin"`
	DeletedRetentionDays *int           `gorm:"column:trash_retention_days;default:null" json:"deleted_retention_days,omitempty"` // Per-user deleted items retention (nil = use system default)
	IdentityProvider     string         `gorm:"not null;size:50;default:'internal'" json:"identity_provider"`                     // "internal" or "oidc"
	OIDCSubject          string         `gorm:"column:oidc_subject;size:255;index" json:"-"`                                      // OIDC "sub" claim; set on first OIDC login
	SessionVersion       int            `gorm:"not null;default:0" json:"-"`                                                      // Incremented to invalidate all existing sessions (e.g. on password change)
	CreatedAt            time.Time      `json:"created_at"`
	UpdatedAt            time.Time      `json:"updated_at"`
	DeletedAt            gorm.DeletedAt `gorm:"index" json:"-"`

	Files   []File   `gorm:"foreignKey:UserID;constraint:OnDelete:CASCADE" json:"-"`
	Folders []Folder `gorm:"foreignKey:UserID;constraint:OnDelete:CASCADE" json:"-"`
}

type Folder struct {
	ID                 uint           `gorm:"primaryKey" json:"id"`
	UserID             uint           `gorm:"not null;index:idx_user_folder_path" json:"user_id"`
	FolderPath         string         `gorm:"not null;size:1024;index:idx_user_folder_path" json:"folder_path"`
	SoftDeletedAt      *time.Time     `gorm:"column:trashed_at;index" json:"soft_deleted_at,omitempty"` // When folder was soft-deleted (nil = not deleted)
	OriginalFolderPath string         `gorm:"size:1024" json:"original_folder_path,omitempty"`          // Original path before deletion (for restore)
	CreatedAt          time.Time      `json:"created_at"`
	UpdatedAt          time.Time      `json:"updated_at"`
	DeletedAt          gorm.DeletedAt `gorm:"index" json:"-"`

	User User `gorm:"foreignKey:UserID" json:"-"`
}

type File struct {
	ID                  uint                                  `gorm:"primaryKey" json:"id"`
	UserID              uint                                  `gorm:"not null;index" json:"user_id"`
	StoragePath         string                                `gorm:"not null;size:1024;index" json:"storage_path"`             // UUID-based path for storage operations (not unique - deduplication)
	LogicalPath         string                                `gorm:"not null;size:1024;default:'/';index" json:"logical_path"` // Logical folder path for UI navigation
	Filename            string                                `gorm:"not null;size:255" json:"filename"`                        // Display name (editable)
	OriginalFilename    string                                `gorm:"not null;size:255" json:"original_filename"`               // Original name (immutable)
	FileSize            int64                                 `gorm:"not null" json:"file_size"`
	MimeType            string                                `gorm:"size:100" json:"mime_type"`
	Hash                string                                `gorm:"index;size:64" json:"hash"`
	UploadStatus        string                                `gorm:"size:20;default:'completed';index" json:"upload_status"`   // Upload status: pending, uploading, completed, failed
	ErrorMessage        string                                `gorm:"size:500" json:"error_message,omitempty"`                  // Error message for failed uploads
	TempPath            string                                `gorm:"size:1024" json:"-"`                                       // Temporary local path (used during async upload, not shown to user)
	Metadata            datatypes.JSONType[map[string]string] `json:"metadata"`                                                 // Arbitrary key-value metadata
	Tags                datatypes.JSONType[[]string]          `json:"tags"`                                                     // Simple string tags for filtering
	VideoVariantPath    string                                `gorm:"size:1024;index" json:"video_variant_path,omitempty"`      // Storage path of the web-optimized MP4 variant (empty = none)
	VideoVariantSize    int64                                 `gorm:"default:0" json:"video_variant_size,omitempty"`            // Size of the transcoded variant in bytes
	VideoVariantMime    string                                `gorm:"size:100" json:"video_variant_mime,omitempty"`             // MIME type of the transcoded variant (e.g. video/mp4)
	TranscodeStatus     string                                `gorm:"size:20;default:'none';index" json:"transcode_status"`     // Transcode status: none, pending, processing, completed, failed
	TranscodeError      string                                `gorm:"size:500" json:"transcode_error,omitempty"`                // Error message for failed transcodes
	SoftDeletedAt       *time.Time                            `gorm:"column:trashed_at;index" json:"soft_deleted_at,omitempty"` // When file was soft-deleted (nil = not deleted)
	OriginalLogicalPath string                                `gorm:"size:1024" json:"original_logical_path,omitempty"`         // Original path before deletion (for restore)
	CreatedAt           time.Time                             `json:"created_at"`
	UpdatedAt           time.Time                             `json:"updated_at"`
	DeletedAt           gorm.DeletedAt                        `gorm:"index" json:"-"`

	User User `gorm:"foreignKey:UserID" json:"-"`
}

// ShareLink represents a public download link for a file
type ShareLink struct {
	ID           uint           `gorm:"primaryKey" json:"id"`
	Token        string         `gorm:"uniqueIndex;not null;size:64" json:"token"`
	FileID       uint           `gorm:"not null;index" json:"file_id"`
	UserID       uint           `gorm:"not null;index" json:"user_id"`
	PasswordHash *string        `gorm:"size:255" json:"-"`                 // nil = no password
	ExpiresAt    *time.Time     `gorm:"index" json:"expires_at,omitempty"` // nil = never expires
	MaxUses      *int           `json:"max_uses,omitempty"`                // nil = unlimited
	Uses         int            `gorm:"not null;default:0" json:"uses"`
	CreatedAt    time.Time      `json:"created_at"`
	DeletedAt    gorm.DeletedAt `gorm:"index" json:"-"`

	File File `gorm:"foreignKey:FileID;constraint:OnDelete:CASCADE" json:"-"`
	User User `gorm:"foreignKey:UserID;constraint:OnDelete:CASCADE" json:"-"`
}

// FolderShareLink represents a public share link for a folder (all files within it, recursively)
type FolderShareLink struct {
	ID           uint           `gorm:"primaryKey" json:"id"`
	Token        string         `gorm:"uniqueIndex;not null;size:64" json:"token"`
	FolderPath   string         `gorm:"not null;size:1024" json:"folder_path"`
	UserID       uint           `gorm:"not null;index" json:"user_id"`
	PasswordHash *string        `gorm:"size:255" json:"-"`
	ExpiresAt    *time.Time     `gorm:"index" json:"expires_at,omitempty"`
	MaxUses      *int           `json:"max_uses,omitempty"`
	Uses         int            `gorm:"not null;default:0" json:"uses"`
	CreatedAt    time.Time      `json:"created_at"`
	DeletedAt    gorm.DeletedAt `gorm:"index" json:"-"`

	User User `gorm:"foreignKey:UserID;constraint:OnDelete:CASCADE" json:"-"`
}

// UploadSession tracks state for resumable chunked uploads
type UploadSession struct {
	ID             string                       `gorm:"primaryKey;size:36" json:"id"` // UUID
	UserID         uint                         `gorm:"not null;index" json:"user_id"`
	Filename       string                       `gorm:"not null;size:255" json:"filename"`
	LogicalPath    string                       `gorm:"not null;size:1024;default:'/'" json:"logical_path"`
	TotalSize      int64                        `gorm:"not null" json:"total_size"`
	TotalChunks    int                          `gorm:"not null" json:"total_chunks"`
	ChunkSize      int64                        `gorm:"not null" json:"chunk_size"`
	ReceivedChunks int                          `gorm:"not null;default:0" json:"received_chunks"`
	ChunksReceived datatypes.JSON               `gorm:"type:json" json:"chunks_received"`             // Array of chunk numbers received
	Status         string                       `gorm:"size:20;default:'active';index" json:"status"` // active, completing, completed, canceled, expired
	Hash           string                       `gorm:"size:64" json:"hash,omitempty"`                // Expected hash for verification (optional)
	MimeType       string                       `gorm:"size:100" json:"mime_type"`
	Tags           datatypes.JSONType[[]string] `json:"tags"`                      // Tags to apply to the completed file
	TempDir        string                       `gorm:"size:1024" json:"temp_dir"` // Temporary directory for chunks
	CreatedAt      time.Time                    `json:"created_at"`
	UpdatedAt      time.Time                    `json:"updated_at"`
	ExpiresAt      time.Time                    `gorm:"index" json:"expires_at"` // When this session should be cleaned up
	DeletedAt      gorm.DeletedAt               `gorm:"index" json:"-"`

	User User `gorm:"foreignKey:UserID" json:"-"`
}

// TranscodeJob represents a queued video transcoding job.
// Jobs are claimed by the transcoder worker (one at a time) and removed once
// the transcoded variant has been stored and the file record updated.
type TranscodeJob struct {
	ID            uint       `gorm:"primaryKey" json:"id"`
	FileID        uint       `gorm:"not null;uniqueIndex" json:"file_id"` // One job per file
	UserID        uint       `gorm:"not null;index" json:"user_id"`
	Status        string     `gorm:"size:20;not null;default:'pending';index" json:"status"` // pending, processing, failed
	Error         string     `gorm:"size:500" json:"error,omitempty"`
	Attempts      int        `gorm:"not null;default:0" json:"attempts"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"` // Backoff deadline before the next retry (nil = claim immediately)
	StartedAt     *time.Time `json:"started_at,omitempty"`
	FinishedAt    *time.Time `json:"finished_at,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	UpdatedAt     time.Time  `json:"updated_at"`
}
