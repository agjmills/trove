package routes

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/auth"
	"github.com/agjmills/trove/internal/config"
	"github.com/agjmills/trove/internal/database"
	"github.com/agjmills/trove/internal/database/models"
	"github.com/agjmills/trove/internal/handlers"
	"github.com/agjmills/trove/internal/middleware"
	"github.com/agjmills/trove/internal/services"
	"github.com/agjmills/trove/internal/storage"
)

// The TestRegression tests run the full application against a real database:
// a SQLite file by default, or PostgreSQL if TEST_POSTGRES_HOST is set.

type regressionApp struct {
	t       *testing.T
	db      *gorm.DB
	cfg     *config.Config
	router  chi.Router
	files   *handlers.FileHandler
	storage *storage.MemoryBackend
	user    models.User
	cookies []*http.Cookie
}

const regressionPassword = "correct horse"

func regressionConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg := &config.Config{
		DBType:                    "sqlite",
		DBPath:                    filepath.Join(t.TempDir(), "trove.db"),
		EnableRegistration:        true,
		EnableFileDeduplication:   true,
		BcryptCost:                4,
		DefaultUserQuota:          1 << 30,
		MaxUploadSize:             1 << 20,
		SessionSecret:             "0123456789abcdef0123456789abcdef",
		SessionDuration:           "1h",
		Env:                       "test",
		TempDir:                   t.TempDir(),
		UploadSessionTimeout:      time.Hour,
		DeletedCleanupIntervalMin: 60,
		DeletedRetentionDays:      30,
		TranscodeEnabled:          true,
	}

	host := os.Getenv("TEST_POSTGRES_HOST")
	if host == "" {
		return cfg
	}
	cfg.DBType = "postgres"
	cfg.DBHost = host
	cfg.DBPort = "5432"
	if port := os.Getenv("TEST_POSTGRES_PORT"); port != "" {
		cfg.DBPort = port
	}
	cfg.DBUser = "postgres"
	cfg.DBPassword = os.Getenv("TEST_POSTGRES_PASSWORD")
	cfg.DBName = "postgres"
	admin, err := database.Connect(cfg)
	if err != nil {
		t.Fatalf("connect to PostgreSQL: %v", err)
	}
	name := fmt.Sprintf("trove_test_%d", time.Now().UnixNano())
	if err := admin.Exec("CREATE DATABASE " + name).Error; err != nil {
		t.Fatalf("create test database: %v", err)
	}
	t.Cleanup(func() {
		admin.Exec("DROP DATABASE " + name + " WITH (FORCE)")
		closeDB(admin)
	})
	cfg.DBName = name
	return cfg
}

func closeDB(db *gorm.DB) {
	if sqlDB, err := db.DB(); err == nil {
		_ = sqlDB.Close()
	}
}

func newRegressionApp(t *testing.T) *regressionApp {
	t.Helper()
	cfg := regressionConfig(t)
	db, err := database.Connect(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeDB(db) })
	if err := database.Migrate(db); err != nil {
		t.Fatal(err)
	}
	sessions, err := auth.NewSessionManager(db, cfg)
	if err != nil {
		t.Fatal(err)
	}

	backend := storage.NewMemoryBackend()
	router := chi.NewRouter()
	router.Use(ClientIP([]string{"10.0.0.0/8"}))
	router.Use(middleware.LoggingMiddleware)
	router.Use(middleware.SecurityHeaders)
	files, deleted := Setup(router, db, cfg, backend, sessions, nil, "test")
	t.Cleanup(func() {
		files.Shutdown()
		deleted.Shutdown()
	})

	app := &regressionApp{t: t, db: db, cfg: cfg, router: router, files: files, storage: backend}
	hash, err := auth.HashPassword(regressionPassword, 4)
	if err != nil {
		t.Fatal(err)
	}
	app.user = models.User{Username: "alice", Email: "alice@example.com", PasswordHash: hash, StorageQuota: 1 << 30, IsAdmin: true}
	app.must(db.Create(&app.user).Error)
	app.cookies = app.login()
	return app
}

func (a *regressionApp) must(err error) {
	a.t.Helper()
	if err != nil {
		a.t.Fatal(err)
	}
}

func (a *regressionApp) do(req *http.Request, cookies []*http.Cookie) *httptest.ResponseRecorder {
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	w := httptest.NewRecorder()
	a.router.ServeHTTP(w, req)
	return w
}

func (a *regressionApp) get(path string, cookies []*http.Cookie) *httptest.ResponseRecorder {
	return a.do(httptest.NewRequest(http.MethodGet, path, nil), cookies)
}

func (a *regressionApp) postFrom(ip, path string, form url.Values, cookies []*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = ip
	return a.do(req, cookies)
}

// post submits a form as the logged-in user and expects the usual redirect.
func (a *regressionApp) post(path string, form url.Values) {
	a.t.Helper()
	if w := a.postFrom(uniqueTestIP(), path, form, a.cookies); w.Code != http.StatusSeeOther {
		a.t.Fatalf("POST %s: status %d: %s", path, w.Code, w.Body)
	}
}

func (a *regressionApp) login() []*http.Cookie {
	a.t.Helper()
	w := a.postFrom(uniqueTestIP(), "/login", url.Values{"username": {"alice"}, "password": {regressionPassword}}, nil)
	if w.Code != http.StatusSeeOther {
		a.t.Fatalf("login: status %d: %s", w.Code, w.Body)
	}
	return w.Result().Cookies()
}

func (a *regressionApp) folders(paths ...string) {
	a.t.Helper()
	for _, path := range paths {
		a.must(a.db.Create(&models.Folder{UserID: a.user.ID, FolderPath: path}).Error)
	}
}

// upload stores a small file through the regular form and returns its record.
func (a *regressionApp) upload(folder, name, contentType, body string) models.File {
	a.t.Helper()
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	a.must(form.WriteField("folder", folder))
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, name))
	header.Set("Content-Type", contentType)
	part, err := form.CreatePart(header)
	a.must(err)
	_, err = io.WriteString(part, body)
	a.must(err)
	a.must(form.Close())

	req := httptest.NewRequest(http.MethodPost, "/upload", &buf)
	req.Header.Set("Content-Type", form.FormDataContentType())
	if w := a.do(req, a.cookies); w.Code != http.StatusSeeOther {
		a.t.Fatalf("upload: status %d: %s", w.Code, w.Body)
	}
	a.files.WaitForPendingUploads()

	var file models.File
	a.must(a.db.Order("id DESC").First(&file).Error)
	if file.UploadStatus != "completed" {
		a.t.Fatalf("upload status = %q (%s)", file.UploadStatus, file.ErrorMessage)
	}
	return file
}

// uploadChunked uploads content in one chunk. It returns the first failing step
// and its response, or "" and the final response.
func (a *regressionApp) uploadChunked(name string, declared int, content []byte) (string, *httptest.ResponseRecorder) {
	body, err := json.Marshal(map[string]any{
		"filename": name, "total_size": declared, "chunk_size": max(declared, 1), "total_chunks": 1, "logical_path": "/",
	})
	if err != nil {
		return "marshal", nil
	}
	w := a.do(httptest.NewRequest(http.MethodPost, "/api/uploads/init", bytes.NewReader(body)), a.cookies)
	if w.Code != http.StatusOK {
		return "init", w
	}
	var session struct {
		UploadID string `json:"upload_id"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &session); err != nil {
		return "init", w
	}
	base := "/api/uploads/" + session.UploadID
	if w = a.do(httptest.NewRequest(http.MethodPost, base+"/chunk?chunk=0", bytes.NewReader(content)), a.cookies); w.Code != http.StatusOK {
		return "chunk", w
	}
	if w = a.do(httptest.NewRequest(http.MethodPost, base+"/complete", nil), a.cookies); w.Code != http.StatusOK {
		return "complete", w
	}
	return "", w
}

func (a *regressionApp) storageUsed() int64 {
	a.t.Helper()
	var user models.User
	a.must(a.db.First(&user, a.user.ID).Error)
	return user.StorageUsed
}

func (a *regressionApp) folderShare(form url.Values) string {
	a.t.Helper()
	a.post("/folders/share", form)
	var link models.FolderShareLink
	a.must(a.db.Order("id DESC").First(&link).Error)
	return "/f/" + link.Token
}

func (a *regressionApp) fileShare(file models.File, form url.Values) string {
	a.t.Helper()
	a.post(fmt.Sprintf("/files/%d/share", file.ID), form)
	var link models.ShareLink
	a.must(a.db.Order("id DESC").First(&link).Error)
	return "/s/" + link.Token
}

func fileURL(prefix string, file models.File) string {
	return prefix + strconv.FormatUint(uint64(file.ID), 10)
}

func TestRegressionFolderShareStaysInFolder(t *testing.T) {
	app := newRegressionApp(t)
	app.folders("/my_docs", "/my-docs", "/MY_DOCS")
	shared := app.upload("/my_docs/sub", "shared.txt", "text/plain", "shared")
	link := app.folderShare(url.Values{"folder_path": {"/my_docs"}})

	listing := app.get(link, nil).Body.String()
	if !strings.Contains(listing, "shared.txt") {
		t.Error("shared file is missing from the listing")
	}
	if w := app.get(fileURL(link+"/files/", shared), nil); w.Body.String() != "shared" {
		t.Errorf("shared file: status %d, body %q", w.Code, w.Body)
	}

	for _, folder := range []string{"/my-docs/private", "/MY_DOCS/private"} {
		secret := app.upload(folder, "secret.txt", "text/plain", "secret"+folder)
		if strings.Contains(app.get(link, nil).Body.String(), "secret.txt") {
			t.Errorf("listing includes a file from %s", folder)
		}
		if w := app.get(fileURL(link+"/files/", secret), nil); w.Code != http.StatusNotFound {
			t.Errorf("file from %s: status %d, want 404", folder, w.Code)
		}
	}
}

func TestRegressionFolderShareMaxUses(t *testing.T) {
	app := newRegressionApp(t)
	app.folders("/p")
	file := app.upload("/p", "a.txt", "text/plain", "hi")
	link := app.folderShare(url.Values{"folder_path": {"/p"}, "max_uses": {"1"}})
	download := fileURL(link+"/files/", file)

	if w := app.get(download, nil); w.Code != http.StatusSeeOther {
		t.Errorf("download without opening the link: status %d, want 303", w.Code)
	}
	first := app.get(link, nil)
	if first.Code != http.StatusOK {
		t.Fatalf("first visit: status %d", first.Code)
	}
	visitor := first.Result().Cookies()
	if w := app.get(link, visitor); w.Code != http.StatusOK {
		t.Errorf("same visitor again: status %d, want 200", w.Code)
	}
	if w := app.get(download, visitor); w.Body.String() != "hi" {
		t.Errorf("same visitor download: status %d", w.Code)
	}
	if w := app.get(link, nil); w.Code != http.StatusNotFound {
		t.Errorf("second visitor: status %d, want 404", w.Code)
	}
}

func TestRegressionShareFollowsRenamedFolder(t *testing.T) {
	app := newRegressionApp(t)
	app.folders("/p")
	app.upload("/p", "a.txt", "text/plain", "hi")
	link := app.folderShare(url.Values{"folder_path": {"/p"}})
	app.post("/folders/rename", url.Values{"current_folder": {"/"}, "old_name": {"p"}, "new_name": {"q"}})
	if !strings.Contains(app.get(link, nil).Body.String(), "a.txt") {
		t.Error("share is empty after renaming its folder")
	}
}

func TestRegressionMoveKeepsNestedPaths(t *testing.T) {
	app := newRegressionApp(t)
	app.folders("/a", "/a/x", "/a/x/a", "/a/x/a/é", "/dest", "/A", "/A/x")
	app.upload("/a/x/a/é", "f.txt", "text/plain", "hi")
	other := app.upload("/A/x", "other.txt", "text/plain", "other")

	check := func(want string) {
		t.Helper()
		var file models.File
		app.must(app.db.Where("filename = ?", "f.txt").First(&file).Error)
		if file.LogicalPath != want {
			t.Errorf("file path = %s, want %s", file.LogicalPath, want)
		}
		var count int64
		app.must(app.db.Model(&models.Folder{}).Where("folder_path = ?", want).Count(&count).Error)
		if count != 1 {
			t.Errorf("folder %s: found %d, want 1", want, count)
		}
	}
	app.post("/folders/rename", url.Values{"current_folder": {"/"}, "old_name": {"a"}, "new_name": {"b"}})
	check("/b/x/a/é")
	app.post("/folders/move", url.Values{"current_folder": {"/"}, "folder_name": {"b"}, "destination_folder": {"/dest"}})
	check("/dest/b/x/a/é")

	app.must(app.db.First(&other, other.ID).Error)
	if other.LogicalPath != "/A/x" {
		t.Errorf("unrelated file moved to %s", other.LogicalPath)
	}
}

func TestRegressionDeletedFoldersWithSamePath(t *testing.T) {
	app := newRegressionApp(t)
	create := url.Values{"current_folder": {"/"}, "folder_name": {"d"}}
	root := url.Values{"current_folder": {"/"}}

	app.post("/folders/create", create)
	first := app.upload("/d", "a.txt", "text/plain", "one")
	app.post("/folders/delete/d", root)
	app.post("/folders/create", create)
	second := app.upload("/d", "a.txt", "text/plain", "two")
	if second.Filename != "a.txt" {
		t.Errorf("filename = %q: a deleted file still reserves its name", second.Filename)
	}
	app.post("/folders/delete/d", root)

	var folders []models.Folder
	app.must(app.db.Order("id").Find(&folders).Error)
	if len(folders) != 2 {
		t.Fatalf("got %d folders, want 2", len(folders))
	}

	// Deleting one for good must not touch the contents of the other
	app.post(fmt.Sprintf("/deleted/folders/%d/delete", folders[0].ID), nil)
	if err := app.db.First(&models.File{}, first.ID).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Errorf("first file still exists (err = %v)", err)
	}
	app.post(fmt.Sprintf("/deleted/folders/%d/restore", folders[1].ID), nil)
	if w := app.get(fileURL("/download/", second), app.cookies); w.Body.String() != "two" {
		t.Errorf("restored file: status %d, body %q", w.Code, w.Body)
	}
	if !strings.Contains(app.get("/files?folder=/d", app.cookies).Body.String(), "a.txt") {
		t.Error("restored file is not listed")
	}
}

func TestRegressionSessions(t *testing.T) {
	app := newRegressionApp(t)
	app.must(database.Migrate(app.db))
	if w := app.get("/files", app.cookies); w.Code != http.StatusOK {
		t.Fatalf("after a restart: status %d, want 200", w.Code)
	}

	other := app.login()
	w := app.postFrom(uniqueTestIP(), "/settings/change-password", url.Values{
		"current_password": {regressionPassword}, "new_password": {"battery staple"}, "confirm_password": {"battery staple"},
	}, app.cookies)
	if w.Code != http.StatusOK {
		t.Fatalf("change password: status %d", w.Code)
	}
	if got := app.get("/files", w.Result().Cookies()).Code; got != http.StatusOK {
		t.Errorf("session that changed the password: status %d, want 200", got)
	}
	if got := app.get("/files", other).Code; got != http.StatusSeeOther {
		t.Errorf("other session: status %d, want 303", got)
	}
}

func TestRegressionOutdatedSessionsTable(t *testing.T) {
	app := newRegressionApp(t)
	app.must(app.db.Exec("DROP TABLE sessions").Error)
	app.must(app.db.Exec("CREATE TABLE sessions (id TEXT PRIMARY KEY, data TEXT)").Error)
	app.must(database.Migrate(app.db))
	app.login()
}

func TestRegressionRateLimits(t *testing.T) {
	app := newRegressionApp(t)
	file := app.upload("/", "a.txt", "text/plain", "hi")
	app.folders("/p")
	password := url.Values{"password": {"secret"}}
	paths := map[string]string{
		"login":        "/login",
		"file share":   app.fileShare(file, password),
		"folder share": app.folderShare(url.Values{"folder_path": {"/p"}, "password": {"secret"}}),
	}
	for name, path := range paths {
		t.Run(name, func(t *testing.T) {
			limited := func(remote, forwarded string) bool {
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("username=alice&password=wrong"))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.RemoteAddr = remote
				req.Header.Set("X-Forwarded-For", forwarded)
				req.Header.Set("X-Real-IP", forwarded)
				return app.do(req, nil).Code == http.StatusTooManyRequests
			}
			for i := range 8 {
				if got := limited("198.51.100.1:1000", fmt.Sprintf("203.0.113.%d", i)); got != (i >= 5) {
					t.Errorf("direct attempt %d: limited = %v", i+1, got)
				}
			}
			for i := range 8 {
				if got := limited("10.0.0.1:1000", fmt.Sprintf("1.1.1.%d, 198.51.100.2", i)); got != (i >= 5) {
					t.Errorf("proxied attempt %d: limited = %v", i+1, got)
				}
			}
			if limited("10.0.0.1:1000", "198.51.100.3") {
				t.Error("another client behind the proxy is limited too")
			}
		})
	}
}

func TestRegressionMetrics(t *testing.T) {
	app := newRegressionApp(t)
	file := app.upload("/", "a.txt", "text/plain", "hi")
	link := app.fileShare(file, nil)
	app.get(link, nil)
	app.get("/no-such-page-12345", nil)

	metrics := app.get("/metrics", nil).Body.String()
	for _, secret := range []string{strings.TrimPrefix(link, "/s/"), "no-such-page-12345"} {
		if strings.Contains(metrics, secret) {
			t.Errorf("metrics contain the request path %q", secret)
		}
	}
	for _, want := range []string{
		`path="/s/{token}"`,
		`trove_login_attempts_total{status="success"}`,
		fmt.Sprintf(`trove_storage_usage_bytes{user_id="%d"} 2`, app.user.ID),
		fmt.Sprintf(`trove_files_total{user_id="%d"}`, app.user.ID),
	} {
		if !strings.Contains(metrics, want) {
			t.Errorf("metrics do not contain %s", want)
		}
	}
}

func TestRegressionPreviewIsSandboxed(t *testing.T) {
	app := newRegressionApp(t)
	for contentType, sandboxed := range map[string]bool{
		"text/html":                      true,
		"image/svg+xml":                  true,
		"application/xhtml+xml":          true,
		"text/html; x=application/pdf":   true,
		"not a type":                     true,
		"application/pdf; charset=utf-8": false,
	} {
		file := app.upload("/", "f", contentType, contentType)
		w := app.get(fileURL("/preview/", file), app.cookies)
		if got := strings.HasPrefix(w.Header().Get("Content-Security-Policy"), "sandbox;"); w.Code != http.StatusOK || got != sandboxed {
			t.Errorf("%s: status %d, sandboxed = %v, want %v", contentType, w.Code, got, sandboxed)
		}
	}
}

func TestRegressionDeduplicationQuota(t *testing.T) {
	app := newRegressionApp(t)
	body := strings.Repeat("x", 1000)
	first := app.upload("/", "a.txt", "text/plain", body)
	second := app.upload("/", "b.txt", "text/plain", body)
	if step, w := app.uploadChunked("a.txt", len(body), []byte(body)); step != "" {
		t.Fatalf("%s: status %d: %s", step, w.Code, w.Body)
	}
	var third models.File
	app.must(app.db.Order("id DESC").First(&third).Error)
	if second.StoragePath != first.StoragePath || third.StoragePath != first.StoragePath {
		t.Error("identical files are not deduplicated")
	}
	if third.Filename != "a (1).txt" {
		t.Errorf("chunked upload is named %q, want a (1).txt", third.Filename)
	}
	if used := app.storageUsed(); used != 3000 {
		t.Errorf("used = %d, want 3000", used)
	}

	app.post(fileURL("/delete/", first), nil)
	app.post("/deleted/empty", nil)
	if w := app.get(fileURL("/download/", second), app.cookies); w.Body.String() != body {
		t.Errorf("remaining copy: status %d", w.Code)
	}
	app.post(fileURL("/delete/", second), nil)
	app.post(fileURL("/delete/", third), nil)
	app.post("/deleted/empty", nil)
	if used := app.storageUsed(); used != 0 {
		t.Errorf("used = %d after deleting everything, want 0", used)
	}
	if _, err := app.storage.Stat(t.Context(), first.StoragePath); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("stored object still exists (err = %v)", err)
	}
}

func TestRegressionDeduplicationCanBeDisabled(t *testing.T) {
	app := newRegressionApp(t)
	app.cfg.EnableFileDeduplication = false
	first := app.upload("/", "a.txt", "text/plain", "same")
	second := app.upload("/", "b.txt", "text/plain", "same")
	if first.StoragePath == second.StoragePath {
		t.Error("files share storage although deduplication is disabled")
	}
}

func TestRegressionRecalculateStorageUsage(t *testing.T) {
	app := newRegressionApp(t)
	for _, file := range []models.File{
		{StoragePath: "a", FileSize: 100, VideoVariantPath: "v", VideoVariantSize: 10},
		{StoragePath: "a", FileSize: 100, VideoVariantPath: "v", VideoVariantSize: 10},
		{StoragePath: "b", FileSize: 1000, VideoVariantPath: "b", VideoVariantSize: 1000},
	} {
		file.UserID, file.LogicalPath, file.Filename, file.OriginalFilename = app.user.ID, "/", "f", "f"
		app.must(app.db.Create(&file).Error)
	}
	app.must(app.db.Model(&app.user).Update("storage_used", 99999).Error)
	app.must(services.RecalculateStorageUsage(app.db))
	if used := app.storageUsed(); used != 1210 {
		t.Errorf("used = %d, want 1210", used)
	}
}

func TestRegressionChunkedUploadLimits(t *testing.T) {
	app := newRegressionApp(t)
	tooBig := int(app.cfg.MaxUploadSize) + 1
	if step, w := app.uploadChunked("big", tooBig, nil); step != "init" || w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("file over the limit: failed at %q with status %d", step, w.Code)
	}
	if step, w := app.uploadChunked("liar", 1, make([]byte, 5000)); step != "chunk" || w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("chunk over its declared size: failed at %q with status %d", step, w.Code)
	}
	if step, w := app.uploadChunked("short", 10, make([]byte, 5)); step != "chunk" || w.Code != http.StatusBadRequest {
		t.Errorf("incomplete chunk: failed at %q with status %d", step, w.Code)
	}
	app.must(app.db.Model(&app.user).Update("storage_quota", 10).Error)
	if step, _ := app.uploadChunked("ok", 10, []byte("0123456789")); step != "" {
		t.Errorf("file that exactly fits the quota: failed at %q", step)
	}
	if step, _ := app.uploadChunked("over", 1, []byte("0")); step != "init" {
		t.Errorf("file over the quota: failed at %q, want init", step)
	}
}

func TestRegressionConcurrentUploads(t *testing.T) {
	app := newRegressionApp(t)
	const workers, uploads = 8, 10
	// Room for all but 5 of the 5-byte files
	app.must(app.db.Model(&app.user).Update("storage_quota", (workers*uploads-5)*5).Error)

	var mu sync.Mutex
	results := map[string]int{}
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for range uploads {
				step, w := app.uploadChunked("same.bin", 5, []byte("hello"))
				mu.Lock()
				results[fmt.Sprintf("%s %d", step, w.Code)]++
				mu.Unlock()
			}
		})
	}
	wg.Wait()

	if results[" 200"] != workers*uploads-5 {
		t.Errorf("results = %v, want %d successes", results, workers*uploads-5)
	}
	for result := range results {
		if strings.HasSuffix(result, " 500") || strings.HasSuffix(result, " 303") {
			t.Errorf("database errors under concurrency: %v", results)
			break
		}
	}
	var names int64
	app.must(app.db.Model(&models.File{}).Distinct("filename").Count(&names).Error)
	if names != workers*uploads-5 {
		t.Errorf("%d distinct filenames, want %d", names, workers*uploads-5)
	}
	if used := app.storageUsed(); used != (workers*uploads-5)*5 {
		t.Errorf("used = %d", used)
	}
}

func TestRegressionResumableDownload(t *testing.T) {
	app := newRegressionApp(t)
	file := app.upload("/", "a.txt", "text/plain", "0123456789")
	path := fileURL("/download/", file)
	etag := app.get(path, app.cookies).Header().Get("ETag")

	for _, tc := range []struct {
		rangeHeader, ifRange string
		status               int
		body                 string
	}{
		{"", "", http.StatusOK, "0123456789"},
		{"bytes=4-", "", http.StatusPartialContent, "456789"},
		{"bytes=4-", etag, http.StatusPartialContent, "456789"},
		{"bytes=4-", `"other"`, http.StatusOK, "0123456789"},
		{"bytes=10-", "", http.StatusRequestedRangeNotSatisfiable, ""},
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Range", tc.rangeHeader)
		req.Header.Set("If-Range", tc.ifRange)
		w := app.do(req, app.cookies)
		if w.Code != tc.status || (tc.body != "" && w.Body.String() != tc.body) {
			t.Errorf("Range %q, If-Range %q: status %d, body %q", tc.rangeHeader, tc.ifRange, w.Code, w.Body)
		}
	}
}

func TestRegressionResumeInterruptedUploads(t *testing.T) {
	app := newRegressionApp(t)
	tempPath := filepath.Join(app.cfg.TempDir, "trove-upload-test")
	app.must(os.WriteFile(tempPath, []byte("hello"), 0o600))
	files := []models.File{
		{UploadStatus: "uploading", TempPath: tempPath, Filename: "kept"},
		{UploadStatus: "pending", TempPath: tempPath + "-gone", Filename: "lost"},
	}
	for i := range files {
		files[i].UserID, files[i].StoragePath, files[i].LogicalPath = app.user.ID, "pending-x", "/"
		files[i].OriginalFilename, files[i].FileSize, files[i].Hash = files[i].Filename, 5, "h"
		app.must(app.db.Create(&files[i]).Error)
	}

	app.must(app.files.ResumeInterruptedUploads())
	app.files.WaitForPendingUploads()

	if w := app.get(fileURL("/download/", files[0]), app.cookies); w.Body.String() != "hello" {
		t.Errorf("resumed upload: status %d, body %q", w.Code, w.Body)
	}
	var lost models.File
	app.must(app.db.First(&lost, files[1].ID).Error)
	if lost.UploadStatus != "failed" {
		t.Errorf("upload without its data: status %q, want failed", lost.UploadStatus)
	}
}

func TestRegressionDeletedUser(t *testing.T) {
	app := newRegressionApp(t)
	bob := url.Values{"username": {"bob"}, "email": {"bob@example.com"}, "password": {"password1"}}

	seed := func() (models.User, string) {
		t.Helper()
		app.post("/admin/users/create", bob)
		var user models.User
		app.must(app.db.Where("username = ?", "bob").First(&user).Error)
		saved, err := app.storage.Save(t.Context(), strings.NewReader("video"), storage.SaveOptions{OriginalFilename: "v.mp4"})
		app.must(err)
		file := models.File{UserID: user.ID, StoragePath: "original", LogicalPath: "/", Filename: "v", OriginalFilename: "v", VideoVariantPath: saved.Path}
		app.must(app.db.Create(&file).Error)
		app.must(app.db.Create(&models.ShareLink{Token: saved.Path, FileID: file.ID, UserID: user.ID}).Error)
		app.must(app.db.Create(&models.UploadSession{ID: saved.Path[:36], UserID: user.ID, Filename: "x", ChunksReceived: []byte("[]")}).Error)
		return user, saved.Path
	}
	gone := func(path string) bool {
		_, err := app.storage.Stat(t.Context(), path)
		return errors.Is(err, storage.ErrNotFound)
	}

	user, variant := seed()
	app.post(fmt.Sprintf("/admin/users/%d/delete", user.ID), nil)
	for i := 0; i < 100 && !gone(variant); i++ {
		time.Sleep(10 * time.Millisecond) // Storage is cleaned up in the background
	}
	if !gone(variant) {
		t.Error("video variant is left in storage")
	}

	// Recreating the user works. Now delete it the way earlier versions did.
	user, variant = seed()
	app.must(app.db.Where("user_id = ?", user.ID).Delete(&models.File{}).Error)
	app.must(app.db.Delete(&user).Error)
	app.must(services.PurgeDeletedUsers(t.Context(), app.db, app.storage))
	if !gone(variant) {
		t.Error("video variant of a previously deleted user is left in storage")
	}
	app.post("/admin/users/create", bob)

	var users int64
	app.must(app.db.Model(&models.User{}).Count(&users).Error)
	if users != 2 {
		t.Errorf("%d users, want 2", users)
	}
}
