package services

import (
	"sort"
	"testing"
	"time"

	"github.com/agjmills/trove/internal/database/models"
)

func TestNaturalSortOrder(t *testing.T) {
	// Test that the natural sorting works correctly for files
	filenames := []string{
		"file10.txt",
		"file2.txt",
		"file1.txt",
		"File20.txt",
		"file3.txt",
	}

	sortStringsNaturally(filenames)

	expected := []string{
		"file1.txt",
		"file2.txt",
		"file3.txt",
		"file10.txt",
		"File20.txt",
	}

	for i, name := range filenames {
		if name != expected[i] {
			t.Errorf("Position %d: expected %s, got %s", i, expected[i], name)
		}
	}
}

func TestNaturalSortFolders(t *testing.T) {
	// Test folder natural sorting (case-insensitive, matching page_handler.go)
	folders := []string{
		"Chapter10",
		"Chapter2",
		"Chapter1",
		"chapter3",
	}

	sortStringsNaturally(folders)

	// Natural sort with case-insensitive: 1, 2, 3, 10 (numerically)
	expected := []string{
		"Chapter1",
		"Chapter2",
		"chapter3",
		"Chapter10",
	}

	for i, name := range folders {
		if name != expected[i] {
			t.Errorf("Position %d: expected %s, got %s", i, expected[i], name)
		}
	}
}

func TestSortFilesByFilenameNaturallyUsesCurrentFilename(t *testing.T) {
	files := []models.File{
		{ID: 1, Filename: "bear.txt", OriginalFilename: "bear.txt"},
		{ID: 2, Filename: "ant.txt", OriginalFilename: "cat.txt"},
		{ID: 3, Filename: "aardvark.txt", OriginalFilename: "aardvark.txt"},
	}

	sortFilesByFilenameNaturally(files)

	expected := []string{"aardvark.txt", "ant.txt", "bear.txt"}
	for i, file := range files {
		if file.Filename != expected[i] {
			t.Errorf("Position %d: expected %s, got %s", i, expected[i], file.Filename)
		}
	}
}

func TestSortFilesByPathAndFilenameNaturally(t *testing.T) {
	files := []models.File{
		{ID: 1, LogicalPath: "/season10", Filename: "episode10.mkv"},
		{ID: 2, LogicalPath: "/season2", Filename: "episode2.mkv"},
		{ID: 3, LogicalPath: "/season2", Filename: "episode10.mkv"},
		{ID: 4, LogicalPath: "/season2", Filename: "episode1.mkv"},
	}

	sortFilesByPathAndFilenameNaturally(files)

	expected := []struct {
		path string
		name string
	}{
		{"/season2", "episode1.mkv"},
		{"/season2", "episode2.mkv"},
		{"/season2", "episode10.mkv"},
		{"/season10", "episode10.mkv"},
	}

	for i, file := range files {
		if file.LogicalPath != expected[i].path || file.Filename != expected[i].name {
			t.Errorf("Position %d: expected %s/%s, got %s/%s", i, expected[i].path, expected[i].name, file.LogicalPath, file.Filename)
		}
	}
}

func parseTime(s string) time.Time {
	t, _ := time.Parse("2006-01-02", s)
	return t
}

func TestFileSorting(t *testing.T) {
	tests := []struct {
		name      string
		files     []models.File
		sortField string
		sortOrder string
		expected  []string
	}{
		{
			name: "natural sort by name ASC",
			files: []models.File{
				{Filename: "file10.txt"},
				{Filename: "file2.txt"},
				{Filename: "File20.txt"},
				{Filename: "file1.txt"},
				{Filename: "file3.txt"},
				{Filename: "image2.png"},
				{Filename: "image10.png"},
			},
			sortField: "filename",
			sortOrder: "asc",
			expected:  []string{"file1.txt", "file2.txt", "file3.txt", "file10.txt", "File20.txt", "image2.png", "image10.png"},
		},
		{
			name: "natural sort by name DESC",
			files: []models.File{
				{Filename: "file10.txt"},
				{Filename: "file2.txt"},
				{Filename: "File20.txt"},
				{Filename: "file1.txt"},
				{Filename: "file3.txt"},
			},
			sortField: "filename",
			sortOrder: "desc",
			expected:  []string{"File20.txt", "file10.txt", "file3.txt", "file2.txt", "file1.txt"},
		},
		{
			name: "sort by size ASC",
			files: []models.File{
				{Filename: "small.txt", FileSize: 100},
				{Filename: "large.txt", FileSize: 5000},
				{Filename: "medium.txt", FileSize: 500},
			},
			sortField: "file_size",
			sortOrder: "asc",
			expected:  []string{"small.txt", "medium.txt", "large.txt"},
		},
		{
			name: "sort by size DESC",
			files: []models.File{
				{Filename: "small.txt", FileSize: 100},
				{Filename: "large.txt", FileSize: 5000},
				{Filename: "medium.txt", FileSize: 500},
			},
			sortField: "file_size",
			sortOrder: "desc",
			expected:  []string{"large.txt", "medium.txt", "small.txt"},
		},
		{
			name: "sort by date ASC",
			files: []models.File{
				{Filename: "newest.txt", CreatedAt: parseTime("2026-04-08")},
				{Filename: "oldest.txt", CreatedAt: parseTime("2025-01-01")},
				{Filename: "middle.txt", CreatedAt: parseTime("2025-12-01")},
			},
			sortField: "created_at",
			sortOrder: "asc",
			expected:  []string{"oldest.txt", "middle.txt", "newest.txt"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := make([]models.File, len(tt.files))
			copy(files, tt.files)

			switch tt.sortField {
			case "filename":
				if tt.sortOrder == "desc" {
					sort.SliceStable(files, func(i, j int) bool {
						return naturalLessInsensitive(files[j].Filename, files[i].Filename)
					})
				} else {
					sortFilesByFilenameNaturally(files)
				}
			case "file_size":
				sort.SliceStable(files, func(i, j int) bool {
					if tt.sortOrder == "desc" {
						return files[i].FileSize > files[j].FileSize
					}
					return files[i].FileSize < files[j].FileSize
				})
			case "created_at":
				sort.SliceStable(files, func(i, j int) bool {
					if tt.sortOrder == "desc" {
						return files[i].CreatedAt.After(files[j].CreatedAt)
					}
					return files[i].CreatedAt.Before(files[j].CreatedAt)
				})
			}

			got := make([]string, len(files))
			for i, f := range files {
				got[i] = f.Filename
			}

			if len(got) != len(tt.expected) {
				t.Fatalf("length mismatch: got %d, want %d", len(got), len(tt.expected))
			}

			for i := range got {
				if got[i] != tt.expected[i] {
					t.Errorf("position %d: got %s, want %s", i, got[i], tt.expected[i])
				}
			}
		})
	}
}
