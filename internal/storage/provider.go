package storage

import (
	"context"
	"errors"
	"io"

	"github.com/Cass67/vaultdrive/internal/crypt"
	"github.com/Cass67/vaultdrive/internal/drive"
)

var (
	ErrNotSupported = errors.New("operation not supported by this storage provider")
	ErrNotConnected = errors.New("storage location is not connected")
)

// Provider is the unified interface implemented by every cloud storage backend
// (Google Drive, OneDrive, Dropbox, S3/R2/B2, WebDAV).
type Provider interface {
	ID() string
	Name() string
	Kind() string
	IsConnected() bool

	// Optional OAuth2 helpers (non-OAuth providers return ErrNotSupported)
	AuthURL(state string) (string, error)
	ExchangeCode(ctx context.Context, code string) error
	Disconnect() error

	// Account & Quota
	About(ctx context.Context) (*drive.DriveAbout, error)
	EnsureRootFolder(ctx context.Context) (string, error)

	// Filesystem operations (using encrypted filenames & encrypted byte streams)
	GetFile(ctx context.Context, fileID string) (*drive.DriveFile, error)
	ListChildren(ctx context.Context, parentID string) ([]drive.DriveFile, error)
	FindChildByName(ctx context.Context, parentID, name string, isFolder bool) (*drive.DriveFile, error)
	CreateFolder(ctx context.Context, parentID, name string) (*drive.DriveFile, error)
	UploadFile(ctx context.Context, parentID, name string, content io.Reader, totalEncSize int64) (*drive.DriveFile, error)
	UpdateFileContent(ctx context.Context, fileID string, content io.Reader) (*drive.DriveFile, error)
	DownloadRange(ctx context.Context, fileID string, start, end int64) (io.ReadCloser, error)
	GetFileNonce(ctx context.Context, fileID string) ([crypt.FileNonceSize]byte, error)
	Rename(ctx context.Context, fileID, newName string) error
	Move(ctx context.Context, fileID, newParentID string) error
	Trash(ctx context.Context, fileID string) error
	Restore(ctx context.Context, fileID string) error
	DeletePermanent(ctx context.Context, fileID string) error
	ListTrashed(ctx context.Context) ([]drive.DriveFile, error)
	WalkVaultRecursive(ctx context.Context, rootID string, maxFiles int) ([]drive.VaultWalkEntry, int, error)
	InvalidateWalkCache()
}
