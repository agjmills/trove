package services

import (
	"path"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/database/models"
)

// SanitizeFolderPath cleans and validates a folder path
func SanitizeFolderPath(folder string) string {
	if folder == "" {
		return "/"
	}

	// Clean the folder (removes .., ., trailing slashes)
	folder = filepath.Clean("/" + folder)

	// Ensure it starts with /
	if !strings.HasPrefix(folder, "/") {
		folder = "/" + folder
	}

	// Don't allow going above root
	if folder == "." || folder == ".." {
		return "/"
	}

	return folder
}

// normalizeLogicalPath validates and normalizes a logical path to prevent
// directory traversal attacks. It returns an empty string if the path is invalid.
// Uses path.Clean (not filepath.Clean) for consistent cross-platform behavior
// since these are web paths using forward slashes, not OS filesystem paths.
func normalizeLogicalPath(p string) string {
	// Default to root if empty
	if p == "" {
		return "/"
	}

	// Replace backslashes with forward slashes for consistency
	p = strings.ReplaceAll(p, "\\", "/")

	// Use path.Clean (not filepath.Clean) to normalize the path.
	// path.Clean always uses forward slashes and provides consistent behavior
	// across platforms, which is appropriate for web/logical paths.
	cleanPath := path.Clean(p)

	// Reject paths that try to escape root (start with .. or resolve to ..)
	if cleanPath == ".." || strings.HasPrefix(cleanPath, "../") {
		return ""
	}

	// Ensure path starts with /
	if !strings.HasPrefix(cleanPath, "/") {
		cleanPath = "/" + cleanPath
	}

	// Reject paths containing null bytes
	if strings.ContainsRune(cleanPath, 0) {
		return ""
	}

	return cleanPath
}

// escapeSQLLike escapes special characters in a string for use in SQL LIKE patterns.
// It escapes the backslash itself, percent signs, and underscores to prevent
// them from being interpreted as SQL wildcards.
func escapeSQLLike(s string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return replacer.Replace(s)
}

// JoinFolder returns the path of the folder called name inside parent.
func JoinFolder(parent, name string) string {
	return subtreePrefix(parent) + name
}

// subtreePrefix returns the prefix shared by every path below folder.
func subtreePrefix(folder string) string {
	if strings.HasSuffix(folder, "/") {
		return folder
	}
	return folder + "/"
}

// underFolder returns a SQL condition matching paths strictly below folder.
//
// It compares prefixes literally. LIKE is unsuitable for paths: "_" and "%" in
// folder names act as wildcards, and SQLite's LIKE ignores case, so it can match
// files in unrelated folders.
//
// column is interpolated into the query and must be a trusted constant.
func underFolder(column, folder string) (string, []any) {
	prefix := subtreePrefix(folder)
	return "SUBSTR(" + column + ", 1, ?) = ?", []any{utf8.RuneCountInString(prefix), prefix}
}

// inFolder is like underFolder but also matches the folder itself.
func inFolder(column, folder string) (string, []any) {
	cond, args := underFolder(column, folder)
	return "(" + column + " = ? OR " + cond + ")", append([]any{folder}, args...)
}

// moveFolderTree changes a folder's path from src to dst, along with everything
// that refers to it: subfolders, files, share links and unfinished uploads.
//
// Items deleted individually from the folder follow it, so they can still be
// restored to where they came from. They stay put if a deleted folder with the
// same path exists, because they may belong to that one instead.
func moveFolderTree(tx *gorm.DB, userID uint, src, dst string) error {
	var trashedTwins int64
	if err := tx.Model(&models.Folder{}).
		Where("user_id = ? AND folder_path = ? AND trashed_at IS NOT NULL", userID, src).
		Count(&trashedTwins).Error; err != nil {
		return err
	}

	targets := []struct {
		model    any
		column   string
		canTrash bool
	}{
		{&models.Folder{}, "folder_path", true},
		{&models.File{}, "logical_path", true},
		{&models.FolderShareLink{}, "folder_path", false},
		{&models.UploadSession{}, "logical_path", false},
	}
	if trashedTwins == 0 {
		targets = append(targets, []struct {
			model    any
			column   string
			canTrash bool
		}{
			{&models.Folder{}, "original_folder_path", true},
			{&models.File{}, "original_logical_path", true},
		}...)
	}

	for _, target := range targets {
		scope := func() *gorm.DB {
			q := tx.Model(target.model).Where("user_id = ?", userID)
			if target.canTrash && trashedTwins > 0 {
				q = q.Where("trashed_at IS NULL")
			}
			return q
		}
		if err := scope().Where(target.column+" = ?", src).
			Update(target.column, dst).Error; err != nil {
			return err
		}
		cond, args := underFolder(target.column, src)
		if err := scope().Where(cond, args...).
			Update(target.column, gorm.Expr("CAST(? AS TEXT) || SUBSTR("+target.column+", ?)",
				dst, utf8.RuneCountInString(src)+1)).Error; err != nil {
			return err
		}
	}
	return nil
}
