package handlers

import (
	"strings"
	"unicode/utf8"

	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/database/models"
)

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
