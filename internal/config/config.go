package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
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

// PersistedState stores non-secret vault settings and Google OAuth tokens on disk.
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
	return cp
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
