package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Cass67/vaultdrive/internal/crypt"
	"golang.org/x/oauth2"
)

// EnvConfig holds startup settings from environment variables.
type EnvConfig struct {
	Port               string
	DataDir            string
	BaseURL            string
	GoogleClientID     string
	GoogleClientSecret string
	DriveRootFolder    string
}

// LoadEnv reads runtime configuration from environment variables with sensible defaults.
func LoadEnv() EnvConfig {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	dataDir := os.Getenv("DATA_DIR")
	if dataDir == "" {
		dataDir = "./data"
	}
	baseURL := os.Getenv("BASE_URL")
	if baseURL == "" {
		baseURL = "http://localhost:" + port
	}
	rootFolder := os.Getenv("DRIVE_ROOT_FOLDER")
	if rootFolder == "" {
		rootFolder = "VaultDrive"
	}
	return EnvConfig{
		Port:               port,
		DataDir:            dataDir,
		BaseURL:            baseURL,
		GoogleClientID:     os.Getenv("GOOGLE_CLIENT_ID"),
		GoogleClientSecret: os.Getenv("GOOGLE_CLIENT_SECRET"),
		DriveRootFolder:    rootFolder,
	}
}

// LocationConfig describes a single cloud storage backend in the VaultDrive mesh.
type LocationConfig struct {
	ID           string        `json:"id"`
	Name         string        `json:"name"`
	Kind         string        `json:"kind"` // gdrive | onedrive | dropbox | s3 | webdav
	RootFolder   string        `json:"rootFolder,omitempty"`
	RootFolderID string        `json:"rootFolderId,omitempty"`
	ClientID     string        `json:"clientId,omitempty"`
	ClientSecret string        `json:"clientSecret,omitempty"`
	OAuthToken   *oauth2.Token `json:"oauthToken,omitempty"`
	// S3-compatible (Cloudflare R2, Backblaze B2, OCI Object Storage, MinIO, Wasabi)
	Endpoint  string `json:"endpoint,omitempty"`
	Region    string `json:"region,omitempty"`
	Bucket    string `json:"bucket,omitempty"`
	AccessKey string `json:"accessKey,omitempty"`
	SecretKey string `json:"secretKey,omitempty"`
	// WebDAV (Koofr, InfiniCLOUD, Nextcloud, pCloud, Box)
	Username string `json:"username,omitempty"`
	Password string `json:"password,omitempty"`
	// Optional hard storage cap in bytes (0 = use provider's own limit; prevents free-tier overages on R2/B2/S3)
	MaxBytes int64 `json:"maxBytes,omitempty"`
	// Plain enables unencrypted passthrough mode so existing cloud files can be browsed/streamed as-is.
	Plain bool `json:"plain,omitempty"`
}

// OAuthAppCreds stores reusable OAuth client credentials per provider kind (onedrive, dropbox, gdrive).
type OAuthAppCreds struct {
	ClientID     string `json:"clientId,omitempty"`
	ClientSecret string `json:"clientSecret,omitempty"`
}

// ReplicationRule flags a folder to be incrementally replicated to all other drives
// in the Storage Mesh that have available space (respecting hard storage caps).
type ReplicationRule struct {
	ID         string            `json:"id"`
	SrcLoc     string            `json:"srcLoc"`
	FolderID   string            `json:"folderId"`
	FolderName string            `json:"folderName"`
	Plain      bool              `json:"plain,omitempty"`
	LastRun    string            `json:"lastRun,omitempty"`
	Status     map[string]string `json:"status,omitempty"`
}

// PersistedState stores non-secret vault settings, locations, and provider tokens on disk.
// The vault master passphrase is NEVER stored on disk — only an encrypted check token.
type PersistedState struct {
	GoogleClientID      string                   `json:"googleClientId,omitempty"`
	GoogleClientSecret  string                   `json:"googleClientSecret,omitempty"`
	OAuthToken          *oauth2.Token            `json:"oauthToken,omitempty"`
	DriveRootFolderName string                   `json:"driveRootFolderName,omitempty"`
	DriveRootFolderID   string                   `json:"driveRootFolderId,omitempty"`
	NameEncryptionMode  crypt.NameEncryptionMode `json:"nameEncryptionMode,omitempty"`
	VaultCheckToken     string                   `json:"vaultCheckToken,omitempty"`
	FavoriteIDs         []string                 `json:"favoriteIds,omitempty"`
	AutoLockMinutes     int                      `json:"autoLockMinutes,omitempty"`
	Locations           []LocationConfig         `json:"locations,omitempty"`
	ProviderOAuth       map[string]OAuthAppCreds `json:"providerOAuth,omitempty"`
	Replications        []ReplicationRule        `json:"replications,omitempty"`
}

// Store manages thread-safe persistence of state.json in DataDir.
type Store struct {
	mu    sync.RWMutex
	path  string
	env   EnvConfig
	state PersistedState
}

// NewStore creates or loads the persisted state store.
func NewStore(env EnvConfig) (*Store, error) {
	if err := os.MkdirAll(env.DataDir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{
		path: filepath.Join(env.DataDir, "state.json"),
		env:  env,
	}
	data, err := os.ReadFile(s.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &s.state); err != nil {
			return nil, err
		}
	}
	if s.state.DriveRootFolderName == "" {
		s.state.DriveRootFolderName = env.DriveRootFolder
	}
	if s.state.NameEncryptionMode == "" {
		s.state.NameEncryptionMode = crypt.NameModeStandard
	}
	return s, nil
}

func (s *Store) Env() EnvConfig {
	return s.env
}

func (s *Store) Get() PersistedState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := s.state
	if s.state.OAuthToken != nil {
		tok := *s.state.OAuthToken
		cp.OAuthToken = &tok
	}
	if len(s.state.Locations) > 0 {
		cp.Locations = make([]LocationConfig, len(s.state.Locations))
		for i, loc := range s.state.Locations {
			if loc.OAuthToken != nil {
				t := *loc.OAuthToken
				loc.OAuthToken = &t
			}
			cp.Locations[i] = loc
		}
	}
	if len(s.state.ProviderOAuth) > 0 {
		cp.ProviderOAuth = make(map[string]OAuthAppCreds, len(s.state.ProviderOAuth))
		for k, v := range s.state.ProviderOAuth {
			cp.ProviderOAuth[k] = v
		}
	}
	return cp
}

// ProviderOAuthCredentials returns reusable OAuth Client ID & Secret for a provider kind
// (checking env vars first, then saved ProviderOAuth, then legacy Google creds).
func (s *Store) ProviderOAuthCredentials(kind string) (clientID, clientSecret string) {
	if kind == "gdrive" {
		return s.GoogleCredentials()
	}
	envPrefix := strings.ToUpper(kind)
	clientID = os.Getenv(envPrefix + "_CLIENT_ID")
	clientSecret = os.Getenv(envPrefix + "_CLIENT_SECRET")
	s.mu.RLock()
	defer s.mu.RUnlock()
	if creds, ok := s.state.ProviderOAuth[kind]; ok {
		if clientID == "" {
			clientID = creds.ClientID
		}
		if clientSecret == "" {
			clientSecret = creds.ClientSecret
		}
	}
	return clientID, clientSecret
}

// GoogleCredentials returns effective Google OAuth credentials (env overrides stored).
func (s *Store) GoogleCredentials() (clientID, clientSecret string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	clientID = s.env.GoogleClientID
	clientSecret = s.env.GoogleClientSecret
	if clientID == "" {
		clientID = s.state.GoogleClientID
	}
	if clientSecret == "" {
		clientSecret = s.state.GoogleClientSecret
	}
	return clientID, clientSecret
}

// Update mutates state atomically and persists to disk.
func (s *Store) Update(fn func(*PersistedState)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(&s.state)
	data, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
