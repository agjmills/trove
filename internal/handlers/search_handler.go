package handlers

import (
	"net/http"
	"strings"

	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/config"
	"github.com/agjmills/trove/internal/database/models"
	"github.com/agjmills/trove/internal/services"
)

type SearchHandler struct {
	files *services.FileService
}

func NewSearchHandler(db *gorm.DB, _ *config.Config) *SearchHandler {
	return &SearchHandler{files: services.NewFileService(db)}
}

// Search handles GET /search?q= — substring search over file names, folder paths and tags for the authenticated user.
func (h *SearchHandler) Search(w http.ResponseWriter, r *http.Request) {
	user := requireUser(w, r)
	if user == nil {
		return
	}

	q := strings.TrimSpace(r.URL.Query().Get("q"))
	var results []models.File
	if q != "" {
		var err error
		if results, err = h.files.Search(user.ID, q); err != nil {
			writeError(w, err, "Internal server error")
			return
		}
	}

	if err := render(w, "search.html", map[string]any{
		"Title":   "Search",
		"User":    user,
		"Query":   q,
		"Results": results,
	}); err != nil {
		http.Error(w, "Internal server error", http.StatusInternalServerError)
	}
}
