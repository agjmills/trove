package database

import (
	"fmt"
	"strings"

	"gorm.io/driver/postgres"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
	_ "modernc.org/sqlite" // Pure Go SQLite driver

	"github.com/agjmills/trove/internal/config"
	"github.com/agjmills/trove/internal/database/models"
	"github.com/agjmills/trove/internal/logger"
)

func Connect(cfg *config.Config) (*gorm.DB, error) {
	var dialector gorm.Dialector

	switch cfg.DBType {
	case "postgres":
		dsn := fmt.Sprintf(
			"host=%s user=%s password=%s dbname=%s port=%s sslmode=disable",
			cfg.DBHost, cfg.DBUser, cfg.DBPassword, cfg.DBName, cfg.DBPort,
		)
		dialector = postgres.Open(dsn)
	case "sqlite":
		// Use the modernc pure-Go driver explicitly so sqlite works in
		// CGO_ENABLED=0 builds (e.g. the scratch-based Docker images).
		dialector = &sqlite.Dialector{DSN: sqliteDSN(cfg.DBPath), DriverName: "sqlite"}
	default:
		return nil, fmt.Errorf("unsupported database type: %s", cfg.DBType)
	}

	logLevel := gormlogger.Silent
	if cfg.Env == "development" {
		logLevel = gormlogger.Info
	}

	db, err := gorm.Open(dialector, &gorm.Config{
		Logger: gormlogger.Default.LogMode(logLevel),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to connect to database: %w", err)
	}

	logger.Info("database connected", "type", cfg.DBType)
	return db, nil
}

// sqliteDSN adds the connection settings needed when several goroutines, plus
// the separate transcoder process, use one SQLite file:
//   - WAL lets readers proceed while a write is in progress.
//   - busy_timeout waits for a competing writer instead of failing immediately.
//   - _txlock=immediate takes the write lock when a transaction starts. Without
//     it, two read-then-write transactions can deadlock, which SQLite reports
//     as SQLITE_BUSY regardless of the busy timeout.
func sqliteDSN(path string) string {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + "_pragma=busy_timeout(30000)&_pragma=journal_mode(WAL)&_txlock=immediate"
}

func Migrate(db *gorm.DB) error {
	logger.Info("running database migrations")

	// Handle storage_path column migration for existing data
	if err := migrateStoragePath(db); err != nil {
		return fmt.Errorf("failed to migrate storage_path: %w", err)
	}

	err := db.AutoMigrate(
		&models.User{},
		&models.Folder{},
		&models.File{},
		&models.UploadSession{},
		&models.TranscodeJob{},
		&models.ShareLink{},
		&models.FolderShareLink{},
	)
	if err != nil {
		return fmt.Errorf("migration failed: %w", err)
	}

	// Create sessions table for alexedwards/scs
	if err := createSessionsTable(db); err != nil {
		return fmt.Errorf("failed to create sessions table: %w", err)
	}

	logger.Info("database migrations completed successfully")
	return nil
}

func migrateStoragePath(db *gorm.DB) error {
	dbType := db.Dialector.Name() // nolint:staticcheck // QF1008: db.Name() is not available on gorm.DB

	// Check if files table exists
	var tableCount int64
	var err error
	switch dbType {
	case "postgres":
		err = db.Raw("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = CURRENT_SCHEMA() AND table_name = 'files'").Scan(&tableCount).Error
		if err != nil || tableCount == 0 {
			return nil
		}
	case "sqlite":
		err = db.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='files'").Scan(&tableCount).Error
		if err != nil || tableCount == 0 {
			return nil
		}
	default:
		return nil
	}

	// Check if old file_path column exists (indicates need for migration from old schema)
	var filePathExists int64
	switch dbType {
	case "postgres":
		err = db.Raw("SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = CURRENT_SCHEMA() AND table_name = 'files' AND column_name = 'file_path'").Scan(&filePathExists).Error
	case "sqlite":
		err = db.Raw("SELECT COUNT(*) FROM pragma_table_info('files') WHERE name='file_path'").Scan(&filePathExists).Error
	}

	if err == nil && filePathExists > 0 {
		logger.Info("migrating from old schema: file_path -> storage_path, folder_path -> logical_path")

		// SQLite doesn't support transactional DDL fully, so we note this limitation
		// but still wrap in a transaction for data consistency where possible
		if dbType == "sqlite" {
			logger.Warn("SQLite has limited transactional DDL support; migration may be partially applied on failure")
		}

		// Begin transaction for atomic migration
		tx := db.Begin()
		if tx.Error != nil {
			return fmt.Errorf("failed to begin migration transaction: %w", tx.Error)
		}

		// Defer rollback in case of panic
		defer func() {
			if r := recover(); r != nil {
				tx.Rollback()
				logger.Error("migration panicked, rolled back", "panic", r)
			}
		}()

		// Add new columns if they don't exist
		var storagePathExists int64
		switch dbType {
		case "postgres":
			if err := tx.Raw("SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = CURRENT_SCHEMA() AND table_name = 'files' AND column_name = 'storage_path'").Scan(&storagePathExists).Error; err != nil {
				tx.Rollback()
				return fmt.Errorf("failed to check storage_path column existence: %w", err)
			}
		case "sqlite":
			if err := tx.Raw("SELECT COUNT(*) FROM pragma_table_info('files') WHERE name='storage_path'").Scan(&storagePathExists).Error; err != nil {
				tx.Rollback()
				return fmt.Errorf("failed to check storage_path column existence: %w", err)
			}
		}
		if storagePathExists == 0 {
			if err := tx.Exec("ALTER TABLE files ADD COLUMN storage_path VARCHAR(1024)").Error; err != nil {
				tx.Rollback()
				return fmt.Errorf("failed to add storage_path column: %w", err)
			}
			logger.Info("added storage_path column")
		}

		var logicalPathExists int64
		switch dbType {
		case "postgres":
			if err := tx.Raw("SELECT COUNT(*) FROM information_schema.columns WHERE table_schema = CURRENT_SCHEMA() AND table_name = 'files' AND column_name = 'logical_path'").Scan(&logicalPathExists).Error; err != nil {
				tx.Rollback()
				return fmt.Errorf("failed to check logical_path column existence: %w", err)
			}
		case "sqlite":
			if err := tx.Raw("SELECT COUNT(*) FROM pragma_table_info('files') WHERE name='logical_path'").Scan(&logicalPathExists).Error; err != nil {
				tx.Rollback()
				return fmt.Errorf("failed to check logical_path column existence: %w", err)
			}
		}
		if logicalPathExists == 0 {
			if err := tx.Exec("ALTER TABLE files ADD COLUMN logical_path VARCHAR(1024)").Error; err != nil {
				tx.Rollback()
				return fmt.Errorf("failed to add logical_path column: %w", err)
			}
			logger.Info("added logical_path column")
		}

		// Copy data from old columns to new columns
		if err := tx.Exec("UPDATE files SET storage_path = file_path WHERE storage_path IS NULL").Error; err != nil {
			tx.Rollback()
			return fmt.Errorf("failed to migrate file_path to storage_path: %w", err)
		}
		logger.Info("migrated file_path data to storage_path")

		if err := tx.Exec("UPDATE files SET logical_path = COALESCE(folder_path, '/') WHERE logical_path IS NULL").Error; err != nil {
			tx.Rollback()
			return fmt.Errorf("failed to migrate folder_path to logical_path: %w", err)
		}
		logger.Info("migrated folder_path data to logical_path")

		// Make columns NOT NULL (PostgreSQL-specific syntax)
		if dbType == "postgres" {
			if err := tx.Exec("ALTER TABLE files ALTER COLUMN storage_path SET NOT NULL").Error; err != nil {
				tx.Rollback()
				return fmt.Errorf("failed to set storage_path NOT NULL: %w", err)
			}
			if err := tx.Exec("ALTER TABLE files ALTER COLUMN logical_path SET NOT NULL").Error; err != nil {
				tx.Rollback()
				return fmt.Errorf("failed to set logical_path NOT NULL: %w", err)
			}
			logger.Info("set NOT NULL constraints on new columns")
		}
		// Note: SQLite doesn't support ALTER COLUMN SET NOT NULL directly
		// The NOT NULL constraint will be applied through AutoMigrate

		// Drop old columns
		if err := tx.Exec("ALTER TABLE files DROP COLUMN file_path").Error; err != nil {
			tx.Rollback()
			return fmt.Errorf("failed to drop file_path column: %w", err)
		}
		logger.Info("dropped file_path column")

		if err := tx.Exec("ALTER TABLE files DROP COLUMN folder_path").Error; err != nil {
			tx.Rollback()
			return fmt.Errorf("failed to drop folder_path column: %w", err)
		}
		logger.Info("dropped folder_path column")

		// Commit the transaction
		if err := tx.Commit().Error; err != nil {
			tx.Rollback()
			return fmt.Errorf("failed to commit migration transaction: %w", err)
		}

		logger.Info("schema migration completed successfully")
	}

	return nil
}

// createSessionsTable creates the scs session store table. An existing table is
// kept, so sessions survive restarts, unless it has an incompatible schema.
func createSessionsTable(db *gorm.DB) error {
	if m := db.Migrator(); m.HasTable("sessions") {
		for _, column := range []string{"token", "data", "expiry"} {
			if m.HasColumn("sessions", column) {
				continue
			}
			logger.Warn("sessions table has an outdated schema, recreating it", "missing_column", column)
			if err := m.DropTable("sessions"); err != nil {
				return err
			}
			break
		}
	}

	// Get the database type
	dbType := db.Dialector.Name() // nolint:staticcheck // QF1008: db.Name() is not available on gorm.DB

	switch dbType {
	case "postgres":
		if err := db.Exec(`
			CREATE TABLE IF NOT EXISTS sessions (
				token TEXT PRIMARY KEY,
				data BYTEA NOT NULL,
				expiry TIMESTAMPTZ NOT NULL
			)
		`).Error; err != nil {
			return err
		}
		// Create index
		return db.Exec(`CREATE INDEX IF NOT EXISTS sessions_expiry_idx ON sessions (expiry)`).Error

	case "sqlite":
		if err := db.Exec(`
			CREATE TABLE IF NOT EXISTS sessions (
				token TEXT PRIMARY KEY,
				data BLOB NOT NULL,
				expiry REAL NOT NULL
			)
		`).Error; err != nil {
			return err
		}
		// Create index
		return db.Exec(`CREATE INDEX IF NOT EXISTS sessions_expiry_idx ON sessions(expiry)`).Error

	default:
		return fmt.Errorf("unsupported database type: %s", dbType)
	}
}
