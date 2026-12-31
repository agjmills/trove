package services

import (
	"bytes"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gorm.io/gorm"

	"github.com/agjmills/trove/internal/auth"
	"github.com/agjmills/trove/internal/config"
	"github.com/agjmills/trove/internal/database"
	"github.com/agjmills/trove/internal/database/models"
	"github.com/agjmills/trove/internal/storage"
	"github.com/agjmills/trove/internal/transcode"
)

type fixture struct {
	*testing.T
	db      *gorm.DB
	cfg     *config.Config
	storage *storage.MemoryBackend
	user    *models.User

	files   *FileService
	folders *FolderService
	uploads *UploadService
	chunked *ChunkedUploadService
	trash   *TrashService
	shares  *ShareService
	users   *UserService
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	cfg := &config.Config{
		DBType:                  "sqlite",
		DBPath:                  filepath.Join(t.TempDir(), "trove.db"),
		Env:                     "test",
		TempDir:                 t.TempDir(),
		BcryptCost:              4,
		MaxUploadSize:           1 << 20,
		DefaultUserQuota:        1 << 20,
		EnableFileDeduplication: true,
		TranscodeEnabled:        true,
		UploadSessionTimeout:    time.Hour,
		DeletedRetentionDays:    30,
	}
	db, err := database.Connect(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	if err := database.Migrate(db); err != nil {
		t.Fatal(err)
	}

	backend := storage.NewMemoryBackend()
	f := &fixture{
		T: t, db: db, cfg: cfg, storage: backend,
		files:   NewFileService(db),
		folders: NewFolderService(db),
		uploads: NewUploadService(db, cfg, backend),
		chunked: NewChunkedUploadService(db, cfg, backend),
		trash:   NewTrashService(db, cfg, backend),
		shares:  NewShareService(db),
		users:   NewUserService(db, cfg),
	}
	t.Cleanup(f.uploads.Shutdown)
	f.user, err = f.users.Register(NewUser{Username: "alice", Email: "alice@example.com", Password: "password1"})
	f.must(err)
	return f
}

func (f *fixture) must(err error) {
	f.Helper()
	if err != nil {
		f.Fatal(err)
	}
}

func (f *fixture) wantKind(err error, kind Kind) {
	f.Helper()
	var serviceErr *Error
	if !errors.As(err, &serviceErr) || serviceErr.Kind != kind {
		f.Errorf("error = %v, want kind %d", err, kind)
	}
}

func (f *fixture) reload() *models.User {
	f.Helper()
	user, err := f.users.get(f.user.ID)
	f.must(err)
	return user
}

// The two ways to upload a file, which must follow the same rules.
var uploadMethods = map[string]func(f *fixture, details NewFile, content string) (*models.File, error){
	"single": func(f *fixture, details NewFile, content string) (*models.File, error) {
		received, err := f.uploads.Receive(strings.NewReader(content))
		f.must(err)
		defer received.Discard()
		file, _, err := f.uploads.Upload(f.user.ID, received, details)
		if err != nil {
			return nil, err
		}
		f.uploads.Wait()
		return f.files.Get(f.user.ID, file.ID)
	},
	"chunked": func(f *fixture, details NewFile, content string) (*models.File, error) {
		// Without the early quota check, to reach the real one
		user := *f.user
		user.StorageQuota = 1 << 40
		session, err := f.chunked.Start(&user, NewChunkedUpload{
			NewFile: details, TotalSize: int64(len(content)), ChunkSize: 4, TotalChunks: (len(content) + 3) / 4,
		})
		f.must(err)
		for i := range session.TotalChunks {
			chunk := content[i*4 : min(i*4+4, len(content))]
			_, err := f.chunked.SaveChunk(user.ID, session.ID, i, strings.NewReader(chunk))
			f.must(err)
		}
		return f.chunked.Complete(f.Context(), user.ID, session.ID)
	},
}

func (f *fixture) upload(folder, name, content string) *models.File {
	f.Helper()
	file, err := uploadMethods["single"](f, NewFile{Folder: folder, Filename: name, MimeType: "text/plain"}, content)
	f.must(err)
	return file
}

func TestUploadMethodsFollowTheSameRules(t *testing.T) {
	for method, upload := range uploadMethods {
		t.Run(method, func(t *testing.T) {
			f := newFixture(t)
			f.must(f.db.Model(f.user).Update("storage_quota", 25).Error)
			details := NewFile{Folder: "/", Filename: "clip.mp4", MimeType: "video/mp4", Tags: []string{"holiday"}}

			first, err := upload(f, details, "0123456789")
			f.must(err)
			if first.UploadStatus != "completed" || first.FileSize != 10 || !slices.Equal(first.Tags.Data(), details.Tags) {
				t.Errorf("first upload = %+v", first)
			}
			if _, err := f.storage.Stat(t.Context(), first.StoragePath); err != nil {
				t.Errorf("content is not stored: %v", err)
			}
			var jobs int64
			f.must(f.db.Model(&models.TranscodeJob{}).Count(&jobs).Error)
			if jobs != 1 {
				t.Errorf("%d transcode jobs after a new video, want 1", jobs)
			}

			// A copy reuses the stored content and the finished variant
			f.must(f.db.Model(first).Updates(map[string]any{
				"video_variant_path": "variant", "transcode_status": transcode.StatusCompleted,
			}).Error)
			second, err := upload(f, details, "0123456789")
			f.must(err)
			if second.StoragePath != first.StoragePath || second.VideoVariantPath != "variant" {
				t.Errorf("copy has storage %q and variant %q", second.StoragePath, second.VideoVariantPath)
			}
			if second.Filename != "clip (1).mp4" {
				t.Errorf("copy is named %q", second.Filename)
			}
			f.must(f.db.Model(&models.TranscodeJob{}).Count(&jobs).Error)
			if jobs != 1 {
				t.Errorf("%d transcode jobs after a copy, want 1", jobs)
			}

			_, err = upload(f, details, "abcdefghij")
			f.wantKind(err, KindQuotaExceeded)
			if used := f.reload().StorageUsed; used != 20 {
				t.Errorf("used = %d, want 20", used)
			}
		})
	}
}

func TestUploadAfterShutdownIsMarkedFailed(t *testing.T) {
	f := newFixture(t)
	f.uploads.Shutdown()
	received, err := f.uploads.Receive(strings.NewReader("hi"))
	f.must(err)
	file, _, err := f.uploads.Upload(f.user.ID, received, NewFile{Folder: "/", Filename: "a.txt"})
	f.must(err)

	failed, err := f.files.FailedUploads(f.user.ID)
	f.must(err)
	if len(failed) != 1 || failed[0].ErrorMessage != UploadQueueFullMessage {
		t.Fatalf("failed uploads = %+v", failed)
	}
	f.must(f.files.DismissFailedUpload(f.user.ID, file.ID))
	f.wantKind(f.files.DismissFailedUpload(f.user.ID, file.ID), KindNotFound)
	if used := f.reload().StorageUsed; used != 0 {
		t.Errorf("used = %d after dismissing, want 0", used)
	}
}

func TestFileRenameAndMove(t *testing.T) {
	f := newFixture(t)
	id := f.user.ID
	_, err := f.folders.Create(id, "/", "docs")
	f.must(err)
	file := f.upload("/", "a.txt", "a")
	f.upload("/", "b.txt", "b")
	f.upload("/docs", "c.txt", "c")

	for _, name := range []string{"", "  ", "x/y", `x\y`, "..", strings.Repeat("x", 256)} {
		_, err := f.files.Rename(id, file.ID, name)
		f.wantKind(err, KindInvalid)
	}
	_, err = f.files.Rename(id, file.ID, "b.txt")
	f.wantKind(err, KindConflict)
	_, err = f.files.Rename(id+1, file.ID, "stolen.txt")
	f.wantKind(err, KindNotFound)
	if _, err = f.files.Rename(id, file.ID, "a.txt"); !errors.Is(err, ErrUnchanged) {
		t.Errorf("same name: %v", err)
	}
	_, err = f.files.Rename(id, file.ID, " c.txt ")
	f.must(err)

	_, err = f.files.Move(id, file.ID, "/docs")
	f.wantKind(err, KindConflict)
	_, err = f.files.Move(id, file.ID, "/missing")
	f.wantKind(err, KindNotFound)
	if _, err = f.files.Move(id, file.ID, "/"); !errors.Is(err, ErrUnchanged) {
		t.Errorf("same folder: %v", err)
	}
	_, err = f.files.Rename(id, file.ID, "d.txt")
	f.must(err)
	_, err = f.files.Move(id, file.ID, "/docs")
	f.must(err)

	stored, err := f.files.Get(id, file.ID)
	f.must(err)
	if stored.LogicalPath != "/docs" || stored.Filename != "d.txt" {
		t.Errorf("file is at %s/%s", stored.LogicalPath, stored.Filename)
	}
}

func TestFolders(t *testing.T) {
	f := newFixture(t)
	id := f.user.ID
	for _, folder := range [][2]string{{"/", "a10"}, {"/", "a2"}, {"/a2", "sub"}} {
		_, err := f.folders.Create(id, folder[0], folder[1])
		f.must(err)
	}
	f.upload("/implicit", "f.txt", "x")
	f.upload("/implicit/deep/er", "g.txt", "y")

	names, err := f.folders.Subfolders(id, "/")
	f.must(err)
	if want := []string{"a2", "a10", "implicit"}; !slices.Equal(names, want) {
		t.Errorf("subfolders = %v, want %v", names, want)
	}
	paths, err := f.folders.Paths(id)
	f.must(err)
	if want := []string{"/a10", "/a2", "/a2/sub", "/implicit", "/implicit/deep/er"}; !slices.Equal(paths, want) {
		t.Errorf("paths = %v, want %v", paths, want)
	}

	_, err = f.folders.Create(id, "/", "a2")
	f.wantKind(err, KindConflict)
	_, err = f.folders.Create(id, "/", "../x")
	f.wantKind(err, KindInvalid)
	f.wantKind(f.folders.Rename(id, "/", "a2", "implicit"), KindConflict)
	f.wantKind(f.folders.Rename(id, "/", "missing", "x"), KindNotFound)
	f.wantKind(f.folders.Move(id, "/", "a2", "/a2/sub"), KindInvalid)
	f.wantKind(f.folders.Move(id, "/", "a2", "/missing"), KindNotFound)
	if err := f.folders.Move(id, "/", "a2", "/"); !errors.Is(err, ErrUnchanged) {
		t.Errorf("same place: %v", err)
	}
	f.must(f.folders.Move(id, "/", "a2", "/a10"))
	if exists, err := f.folders.Exists(id, "/a10/a2/sub"); err != nil || !exists {
		t.Errorf("subfolder did not move along (err = %v)", err)
	}
	if exists, err := f.folders.Exists(id+1, "/a10"); err != nil || exists {
		t.Errorf("folder is visible to another user (err = %v)", err)
	}
}

func TestRemoveExpired(t *testing.T) {
	f := newFixture(t)
	id := f.user.ID
	expired, recent := f.upload("/", "old.txt", "old"), f.upload("/", "new.txt", "new")
	for _, file := range []*models.File{expired, recent} {
		_, err := f.files.Trash(id, file.ID)
		f.must(err)
	}
	age := func(days int) {
		f.must(f.db.Model(expired).Update("trashed_at", time.Now().AddDate(0, 0, -days)).Error)
	}
	left := func() int {
		files, _, err := f.trash.List(id)
		f.must(err)
		return len(files)
	}

	age(29)
	f.trash.RemoveExpired(t.Context())
	if left() != 2 {
		t.Error("removed a file before the retention period ended")
	}
	age(31)
	f.must(f.db.Model(f.user).Update("trash_retention_days", 0).Error)
	f.trash.RemoveExpired(t.Context())
	if left() != 2 {
		t.Error("removed a file of a user who keeps them forever")
	}
	f.must(f.db.Model(f.user).Update("trash_retention_days", nil).Error)
	f.trash.RemoveExpired(t.Context())
	if left() != 1 {
		t.Error("did not remove exactly the expired file")
	}
	if used := f.reload().StorageUsed; used != 3 {
		t.Errorf("used = %d, want 3", used)
	}
}

func TestShareLinkRestrictions(t *testing.T) {
	f := newFixture(t)
	id := f.user.ID
	file := f.upload("/", "a.txt", "a")
	zero, one := 0, 1

	_, err := f.shares.ShareFile(id, file.ID, LinkOptions{MaxUses: &zero})
	f.wantKind(err, KindInvalid)
	_, err = f.shares.ShareFile(id+1, file.ID, LinkOptions{})
	f.wantKind(err, KindNotFound)
	_, err = f.shares.ShareFolder(id, "/missing", LinkOptions{})
	f.wantKind(err, KindNotFound)

	link, err := f.shares.ShareFile(id, file.ID, LinkOptions{MaxUses: &one, Password: "secret"})
	f.must(err)
	if err := f.shares.UseFileLink(link, "wrong"); !errors.Is(err, ErrWrongPassword) {
		t.Errorf("wrong password: %v", err)
	}
	f.must(f.shares.UseFileLink(link, "secret")) // The failed attempt did not count
	f.wantKind(f.shares.UseFileLink(link, "secret"), KindNotFound)

	past := time.Now().Add(-time.Minute)
	link, err = f.shares.ShareFile(id, file.ID, LinkOptions{ExpiresAt: &past})
	f.must(err)
	_, err = f.shares.FileLink(link.Token)
	f.wantKind(err, KindNotFound)

	link, err = f.shares.ShareFile(id, file.ID, LinkOptions{})
	f.must(err)
	_, err = f.shares.FileLink(link.Token)
	f.must(err)
	_, err = f.files.Trash(id, file.ID)
	f.must(err)
	_, err = f.shares.FileLink(link.Token)
	f.wantKind(err, KindNotFound)
}

func TestUserAccounts(t *testing.T) {
	f := newFixture(t)
	if !f.user.IsAdmin {
		t.Error("the first user is not an admin")
	}
	bob, err := f.users.Register(NewUser{Username: "bob", Email: "bob@example.com", Password: "password1"})
	f.must(err)
	if bob.IsAdmin {
		t.Error("the second user is an admin")
	}
	_, err = f.users.Register(NewUser{Username: "bob", Email: "other@example.com", Password: "password1"})
	f.wantKind(err, KindConflict)

	for _, credentials := range [][2]string{{"bob", "wrong"}, {"nobody", "password1"}} {
		if _, err := f.users.Authenticate(credentials[0], credentials[1]); !errors.Is(err, ErrInvalidCredentials) {
			t.Errorf("login as %v: %v", credentials, err)
		}
	}

	_, err = f.users.ChangePassword(bob, "wrong", "password2", "password2")
	f.wantKind(err, KindUnauthorized)
	changed, err := f.users.ChangePassword(bob, "password1", "password2", "password2")
	f.must(err)
	if changed.SessionVersion != bob.SessionVersion+1 || !auth.VerifyPassword(changed.PasswordHash, "password2") {
		t.Error("the returned user does not have the new password and session version")
	}

	f.wantKind(f.users.ToggleAdmin(f.user.ID, f.user.ID), KindInvalid)
	f.wantKind(f.users.Delete(f.user.ID, f.user.ID, f.storage), KindInvalid)
	f.wantKind(f.users.SetQuota(bob.ID, -1), KindInvalid)
	f.wantKind(f.users.ResetPassword(9999, "password3"), KindNotFound)
	if err := f.users.SetIdentityProvider(f.user.ID, f.user.ID, "oidc"); !errors.Is(err, ErrOwnAccountToOIDC) {
		t.Errorf("own account to OIDC: %v", err)
	}
	f.must(f.users.Delete(f.user.ID, bob.ID, f.storage))
	f.wantKind(f.users.ToggleAdmin(f.user.ID, bob.ID), KindNotFound)
}

func TestUnexpectedErrorsAreInternal(t *testing.T) {
	f := newFixture(t)
	f.must(f.db.Exec("DROP TABLE files").Error)
	_, err := f.files.Get(f.user.ID, 1)
	if err == nil || KindOf(err) != KindInternal {
		t.Errorf("database failure: %v, want an internal error", err)
	}
	var serviceErr *Error
	if errors.As(err, &serviceErr) {
		t.Error("a database failure must not have a message for users")
	}
}

func TestChunkCanBeResent(t *testing.T) {
	f := newFixture(t)
	session, err := f.chunked.Start(f.user, NewChunkedUpload{
		NewFile: NewFile{Filename: "a.bin"}, TotalSize: 6, ChunkSize: 4, TotalChunks: 2,
	})
	f.must(err)
	_, err = f.chunked.SaveChunk(f.user.ID, session.ID, 1, strings.NewReader("45"))
	f.must(err)
	_, err = f.chunked.Complete(t.Context(), f.user.ID, session.ID)
	f.wantKind(err, KindInvalid)
	for range 2 {
		session, err = f.chunked.SaveChunk(f.user.ID, session.ID, 0, strings.NewReader("0123"))
		f.must(err)
	}
	if session.ReceivedChunks != 2 {
		t.Errorf("received %d chunks, want 2", session.ReceivedChunks)
	}
	file, err := f.chunked.Complete(t.Context(), f.user.ID, session.ID)
	f.must(err)
	reader, err := f.storage.Open(t.Context(), file.StoragePath)
	f.must(err)
	defer reader.Close() //nolint:errcheck
	var content bytes.Buffer
	_, err = content.ReadFrom(reader)
	f.must(err)
	if content.String() != "012345" {
		t.Errorf("content = %q", content.String())
	}
	_, err = f.chunked.Complete(t.Context(), f.user.ID, session.ID)
	f.wantKind(err, KindConflict)
}
