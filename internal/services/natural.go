package services

import (
	"sort"
	"strings"

	"github.com/maruel/natural"

	"github.com/agjmills/trove/internal/database/models"
)

func naturalLessInsensitive(a, b string) bool {
	aLower := strings.ToLower(a)
	bLower := strings.ToLower(b)

	if aLower == bLower {
		return a < b
	}
	return natural.Less(aLower, bLower)
}

func sortStringsNaturally(values []string) {
	sort.SliceStable(values, func(i, j int) bool {
		return naturalLessInsensitive(values[i], values[j])
	})
}

func sortFilesByFilenameNaturally(files []models.File) {
	sort.SliceStable(files, func(i, j int) bool {
		if files[i].Filename == files[j].Filename {
			return files[i].ID < files[j].ID
		}
		return naturalLessInsensitive(files[i].Filename, files[j].Filename)
	})
}

func sortFilesByPathAndFilenameNaturally(files []models.File) {
	sort.SliceStable(files, func(i, j int) bool {
		if files[i].LogicalPath != files[j].LogicalPath {
			return naturalLessInsensitive(files[i].LogicalPath, files[j].LogicalPath)
		}
		if files[i].Filename != files[j].Filename {
			return naturalLessInsensitive(files[i].Filename, files[j].Filename)
		}
		return files[i].ID < files[j].ID
	})
}

func sortFoldersByPathNaturally(folders []models.Folder) {
	sort.SliceStable(folders, func(i, j int) bool {
		if folders[i].FolderPath == folders[j].FolderPath {
			return folders[i].ID < folders[j].ID
		}
		return naturalLessInsensitive(folders[i].FolderPath, folders[j].FolderPath)
	})
}
