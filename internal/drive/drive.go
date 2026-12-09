package drive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Cass67/vaultdrive/internal/config"
	"github.com/Cass67/vaultdrive/internal/crypt"
	"golang.org/x/oauth2"
)

var googleOAuthEndpoint = oauth2.Endpoint{
	AuthURL:  "https://accounts.google.com/o/oauth2/auth",
	TokenURL: "https://oauth2.googleapis.com/token",
}

const (
	FolderMimeType = "application/vnd.google-apps.folder"
	driveAPIBase   = "https://www.googleapis.com/drive/v3"
	driveUploadAPI = "https://www.googleapis.com/upload/drive/v3/files"
	// 8 MiB resumable upload chunk size (must be a multiple of 256 KiB)
	uploadChunkSize = 8 * 1024 * 1024
)

var ErrNotAuthenticated = errors.New("google drive not authenticated")

// DriveFile represents raw metadata returned by Google Drive v3.
type DriveFile struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	MimeType     string   `json:"mimeType"`
	Size         int64    `json:"size,string"`
	ModifiedTime string   `json:"modifiedTime"`
	Parents      []string `json:"parents,omitempty"`
	Trashed      bool     `json:"trashed,omitempty"`
}

func (f DriveFile) IsFolder() bool {
	return f.MimeType == FolderMimeType
}

// DriveAbout holds Google Drive user and quota info.
type DriveAbout struct {
	Email        string `json:"email"`
	DisplayName  string `json:"displayName"`
	PhotoLink    string `json:"photoLink,omitempty"`
	StorageLimit int64  `json:"storageLimit"`
	StorageUsage int64  `json:"storageUsage"`
}

type cachedMeta struct {
	file    DriveFile
	expires time.Time
}

type cachedWalk struct {
	entries     []VaultWalkEntry
	folderCount int
	expires     time.Time
}

// Client wraps Google Drive v3 REST API with OAuth2 token persistence, metadata cache, walk cache, and header caching.
type Client struct {
	store       *config.Store
	mu          sync.RWMutex
	headerCache map[string][crypt.FileNonceSize]byte
	metaCache   map[string]cachedMeta
	walkCache   map[string]cachedWalk
}

func NewClient(store *config.Store) *Client {
	return &Client{
		store:       store,
		headerCache: make(map[string][crypt.FileNonceSize]byte),
		metaCache:   make(map[string]cachedMeta),
		walkCache:   make(map[string]cachedWalk),
	}
}

func (c *Client) invalidateMeta(fileID string) {
	c.mu.Lock()
	delete(c.metaCache, fileID)
	c.walkCache = make(map[string]cachedWalk)
	c.mu.Unlock()
}

// InvalidateWalkCache clears the cached recursive vault listing.
func (c *Client) InvalidateWalkCache() {
	c.mu.Lock()
	c.walkCache = make(map[string]cachedWalk)
	c.mu.Unlock()
}

func (c *Client) oauthConfig() (*oauth2.Config, error) {
	clientID, clientSecret := c.store.GoogleCredentials()
	if clientID == "" || clientSecret == "" {
		return nil, errors.New("google OAuth client ID and client secret are not configured")
	}
	baseURL := strings.TrimRight(c.store.Env().BaseURL, "/")
	return &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		RedirectURL:  baseURL + "/api/auth/google/callback",
		Scopes: []string{
			"https://www.googleapis.com/auth/drive",
		},
		Endpoint: googleOAuthEndpoint,
	}, nil
}

// AuthURL builds the Google OAuth2 consent URL.
func (c *Client) AuthURL(state string) (string, error) {
	cfg, err := c.oauthConfig()
	if err != nil {
		return "", err
	}
	return cfg.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.ApprovalForce), nil
}

// ExchangeCode exchanges an OAuth authorization code for tokens and persists them.
func (c *Client) ExchangeCode(ctx context.Context, code string) error {
	cfg, err := c.oauthConfig()
	if err != nil {
		return err
	}
	tok, err := cfg.Exchange(ctx, code)
	if err != nil {
		return fmt.Errorf("oauth exchange: %w", err)
	}
	return c.store.Update(func(st *config.PersistedState) {
		st.OAuthToken = tok
	})
}

// Disconnect clears the stored Google OAuth token.
func (c *Client) Disconnect() error {
	c.mu.Lock()
	c.headerCache = make(map[string][crypt.FileNonceSize]byte)
	c.metaCache = make(map[string]cachedMeta)
	c.walkCache = make(map[string]cachedWalk)
	c.mu.Unlock()
	return c.store.Update(func(st *config.PersistedState) {
		st.OAuthToken = nil
		st.DriveRootFolderID = ""
	})
}

// IsConnected reports whether a Google OAuth token is saved.
func (c *Client) IsConnected() bool {
	return c.store.Get().OAuthToken != nil
}

func (c *Client) httpClient(ctx context.Context) (*http.Client, error) {
	st := c.store.Get()
	if st.OAuthToken == nil {
		return nil, ErrNotAuthenticated
	}
	cfg, err := c.oauthConfig()
	if err != nil {
		return nil, err
	}
	ts := &persistingTokenSource{
		base:  cfg.TokenSource(ctx, st.OAuthToken),
		store: c.store,
		last:  st.OAuthToken.AccessToken,
	}
	return oauth2.NewClient(ctx, ts), nil
}

type persistingTokenSource struct {
	mu    sync.Mutex
	base  oauth2.TokenSource
	store *config.Store
	last  string
}

func (p *persistingTokenSource) Token() (*oauth2.Token, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	tok, err := p.base.Token()
	if err != nil {
		return nil, err
	}
	if tok.AccessToken != p.last {
		p.last = tok.AccessToken
		_ = p.store.Update(func(st *config.PersistedState) {
			st.OAuthToken = tok
		})
	}
	return tok, nil
}

func checkResponse(resp *http.Response) error {
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return fmt.Errorf("google drive API %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
}

// About returns Google Drive account info and storage quota.
func (c *Client) About(ctx context.Context) (*DriveAbout, error) {
	hc, err := c.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, driveAPIBase+"/about?fields=user(emailAddress,displayName,photoLink),storageQuota(limit,usage)", nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkResponse(resp); err != nil {
		return nil, err
	}
	var raw struct {
		User struct {
			EmailAddress string `json:"emailAddress"`
			DisplayName  string `json:"displayName"`
			PhotoLink    string `json:"photoLink"`
		} `json:"user"`
		StorageQuota struct {
			Limit string `json:"limit"`
			Usage string `json:"usage"`
		} `json:"storageQuota"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	limit, _ := strconv.ParseInt(raw.StorageQuota.Limit, 10, 64)
	usage, _ := strconv.ParseInt(raw.StorageQuota.Usage, 10, 64)
	return &DriveAbout{
		Email:        raw.User.EmailAddress,
		DisplayName:  raw.User.DisplayName,
		PhotoLink:    raw.User.PhotoLink,
		StorageLimit: limit,
		StorageUsage: usage,
	}, nil
}

// EnsureRootFolder finds or creates the VaultDrive root folder in My Drive.
func (c *Client) EnsureRootFolder(ctx context.Context) (string, error) {
	st := c.store.Get()
	if st.DriveRootFolderID != "" {
		// Verify it still exists and isn't trashed
		f, err := c.GetFile(ctx, st.DriveRootFolderID)
		if err == nil && !f.Trashed {
			return f.ID, nil
		}
	}
	name := st.DriveRootFolderName
	if name == "" {
		name = "VaultDrive"
	}
	existing, err := c.FindChildByName(ctx, "root", name, true)
	if err != nil {
		return "", err
	}
	var id string
	if existing != nil {
		id = existing.ID
	} else {
		created, err := c.CreateFolder(ctx, "root", name)
		if err != nil {
			return "", err
		}
		id = created.ID
	}
	_ = c.store.Update(func(s *config.PersistedState) {
		s.DriveRootFolderID = id
	})
	return id, nil
}

// GetFile fetches metadata for a single Google Drive file or folder (cached for 5 minutes for fast seeking).
func (c *Client) GetFile(ctx context.Context, fileID string) (*DriveFile, error) {
	c.mu.RLock()
	if cm, ok := c.metaCache[fileID]; ok && time.Now().Before(cm.expires) {
		f := cm.file
		c.mu.RUnlock()
		return &f, nil
	}
	c.mu.RUnlock()

	hc, err := c.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	u := fmt.Sprintf("%s/files/%s?fields=id,name,mimeType,size,modifiedTime,parents,trashed", driveAPIBase, url.PathEscape(fileID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkResponse(resp); err != nil {
		return nil, err
	}
	var f DriveFile
	if err := json.NewDecoder(resp.Body).Decode(&f); err != nil {
		return nil, err
	}

	c.mu.Lock()
	if len(c.metaCache) > 4000 {
		c.metaCache = make(map[string]cachedMeta)
	}
	c.metaCache[fileID] = cachedMeta{file: f, expires: time.Now().Add(5 * time.Minute)}
	c.mu.Unlock()
	return &f, nil
}

// ListChildren returns all non-trashed children of parentID.
func (c *Client) ListChildren(ctx context.Context, parentID string) ([]DriveFile, error) {
	hc, err := c.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	var all []DriveFile
	pageToken := ""
	q := fmt.Sprintf("'%s' in parents and trashed = false", escapeQuery(parentID))

	for {
		params := url.Values{}
		params.Set("q", q)
		params.Set("pageSize", "1000")
		params.Set("fields", "nextPageToken,files(id,name,mimeType,size,modifiedTime,parents)")
		if pageToken != "" {
			params.Set("pageToken", pageToken)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, driveAPIBase+"/files?"+params.Encode(), nil)
		if err != nil {
			return nil, err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		if err := checkResponse(resp); err != nil {
			_ = resp.Body.Close()
			return nil, err
		}
		var page struct {
			NextPageToken string      `json:"nextPageToken"`
			Files         []DriveFile `json:"files"`
		}
		err = json.NewDecoder(resp.Body).Decode(&page)
		_ = resp.Body.Close()
		if err != nil {
			return nil, err
		}
		all = append(all, page.Files...)
		if page.NextPageToken == "" {
			break
		}
		pageToken = page.NextPageToken
	}
	return all, nil
}

// FindChildByName looks up an exact child by name (and folder vs file type) inside parentID.
func (c *Client) FindChildByName(ctx context.Context, parentID, name string, isFolder bool) (*DriveFile, error) {
	hc, err := c.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	op := "!="
	if isFolder {
		op = "="
	}
	q := fmt.Sprintf("'%s' in parents and name = '%s' and mimeType %s '%s' and trashed = false",
		escapeQuery(parentID), escapeQuery(name), op, FolderMimeType)

	params := url.Values{}
	params.Set("q", q)
	params.Set("pageSize", "1")
	params.Set("fields", "files(id,name,mimeType,size,modifiedTime,parents)")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, driveAPIBase+"/files?"+params.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkResponse(resp); err != nil {
		return nil, err
	}
	var out struct {
		Files []DriveFile `json:"files"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	if len(out.Files) == 0 {
		return nil, nil
	}
	return &out.Files[0], nil
}

// CreateFolder creates a new folder under parentID.
func (c *Client) CreateFolder(ctx context.Context, parentID, name string) (*DriveFile, error) {
	hc, err := c.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	meta := map[string]any{
		"name":     name,
		"mimeType": FolderMimeType,
		"parents":  []string{parentID},
	}
	body, _ := json.Marshal(meta)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, driveAPIBase+"/files?fields=id,name,mimeType,size,modifiedTime,parents", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkResponse(resp); err != nil {
		return nil, err
	}
	var f DriveFile
	if err := json.NewDecoder(resp.Body).Decode(&f); err != nil {
		return nil, err
	}
	c.InvalidateWalkCache()
	return &f, nil
}

// UploadFile streams an encrypted file into Google Drive using a resumable upload session.
// If totalEncSize > 0, it sends exact Content-Range headers; otherwise it streams chunks until EOF.
func (c *Client) UploadFile(ctx context.Context, parentID, name string, content io.Reader, totalEncSize int64) (*DriveFile, error) {
	hc, err := c.httpClient(ctx)
	if err != nil {
		return nil, err
	}

	// Step 1: Initiate resumable upload session
	meta := map[string]any{
		"name":     name,
		"mimeType": "application/octet-stream",
		"parents":  []string{parentID},
	}
	metaJSON, _ := json.Marshal(meta)
	initReq, err := http.NewRequestWithContext(ctx, http.MethodPost,
		driveUploadAPI+"?uploadType=resumable&fields=id,name,mimeType,size,modifiedTime,parents",
		bytes.NewReader(metaJSON))
	if err != nil {
		return nil, err
	}
	initReq.Header.Set("Content-Type", "application/json; charset=UTF-8")
	initReq.Header.Set("X-Upload-Content-Type", "application/octet-stream")
	if totalEncSize >= 0 {
		initReq.Header.Set("X-Upload-Content-Length", strconv.FormatInt(totalEncSize, 10))
	}

	initResp, err := hc.Do(initReq)
	if err != nil {
		return nil, err
	}
	_ = initResp.Body.Close()
	if err := checkResponse(initResp); err != nil {
		return nil, err
	}
	sessionURI := initResp.Header.Get("Location")
	if sessionURI == "" {
		return nil, errors.New("google drive resumable upload missing Location header")
	}

	// Step 2: Stream in 8 MiB chunks
	buf := make([]byte, uploadChunkSize)
	var offset int64
	for {
		n, readErr := io.ReadFull(content, buf)
		isEOF := readErr == io.EOF || readErr == io.ErrUnexpectedEOF
		if readErr != nil && !isEOF {
			return nil, fmt.Errorf("read upload stream: %w", readErr)
		}

		// Handle zero-byte file (though rclone crypt always has at least 32-byte header)
		if n == 0 && offset == 0 {
			req, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURI, nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("Content-Length", "0")
			req.Header.Set("Content-Range", "bytes */0")
			resp, err := hc.Do(req)
			if err != nil {
				return nil, err
			}
			defer func() { _ = resp.Body.Close() }()
			if err := checkResponse(resp); err != nil {
				return nil, err
			}
			var f DriveFile
			if err := json.NewDecoder(resp.Body).Decode(&f); err != nil {
				return nil, err
			}
			return &f, nil
		}
		if n == 0 {
			break
		}

		chunk := buf[:n]
		end := offset + int64(n) - 1
		var contentRange string
		if isEOF {
			finalTotal := offset + int64(n)
			contentRange = fmt.Sprintf("bytes %d-%d/%d", offset, end, finalTotal)
		} else if totalEncSize > 0 {
			contentRange = fmt.Sprintf("bytes %d-%d/%d", offset, end, totalEncSize)
		} else {
			contentRange = fmt.Sprintf("bytes %d-%d/*", offset, end)
		}

		var uploaded *DriveFile
		var chunkErr error
		for attempt := 0; attempt < 3; attempt++ {
			req, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURI, bytes.NewReader(chunk))
			if err != nil {
				return nil, err
			}
			req.ContentLength = int64(n)
			req.Header.Set("Content-Type", "application/octet-stream")
			req.Header.Set("Content-Range", contentRange)

			resp, err := hc.Do(req)
			if err != nil {
				chunkErr = err
				time.Sleep(time.Duration(attempt+1) * time.Second)
				continue
			}
			if resp.StatusCode == http.StatusPermanentRedirect || resp.StatusCode == 308 {
				_ = resp.Body.Close()
				chunkErr = nil
				break
			}
			if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
				var f DriveFile
				decErr := json.NewDecoder(resp.Body).Decode(&f)
				_ = resp.Body.Close()
				if decErr != nil {
					return nil, decErr
				}
				uploaded = &f
				chunkErr = nil
				break
			}
			chunkErr = checkResponse(resp)
			_ = resp.Body.Close()
			if resp.StatusCode >= 500 || resp.StatusCode == 429 {
				time.Sleep(time.Duration(attempt+1) * 2 * time.Second)
				continue
			}
			return nil, chunkErr
		}
		if chunkErr != nil {
			return nil, chunkErr
		}
		if uploaded != nil {
			c.InvalidateWalkCache()
			return uploaded, nil
		}
		offset += int64(n)
		if isEOF {
			break
		}
	}

	return nil, errors.New("resumable upload ended without completion response")
}

// DownloadRange fetches a byte range [start, end] (inclusive) from a Google Drive file.
// If end < 0, downloads from start to EOF.
func (c *Client) DownloadRange(ctx context.Context, fileID string, start, end int64) (io.ReadCloser, error) {
	hc, err := c.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	u := fmt.Sprintf("%s/files/%s?alt=media", driveAPIBase, url.PathEscape(fileID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if start >= 0 {
		if end >= start {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
		} else {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", start))
		}
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		err := checkResponse(resp)
		_ = resp.Body.Close()
		return nil, err
	}
	return resp.Body, nil
}

// GetFileNonce fetches and caches the 24-byte rclone crypt initial nonce from the file's 32-byte header.
func (c *Client) GetFileNonce(ctx context.Context, fileID string) ([crypt.FileNonceSize]byte, error) {
	c.mu.RLock()
	if nonce, ok := c.headerCache[fileID]; ok {
		c.mu.RUnlock()
		return nonce, nil
	}
	c.mu.RUnlock()

	rc, err := c.DownloadRange(ctx, fileID, 0, crypt.FileHeaderSize-1)
	if err != nil {
		return [crypt.FileNonceSize]byte{}, err
	}
	defer func() { _ = rc.Close() }()

	hdr := make([]byte, crypt.FileHeaderSize)
	if _, err := io.ReadFull(rc, hdr); err != nil {
		return [crypt.FileNonceSize]byte{}, fmt.Errorf("read header: %w", err)
	}
	nonce, err := crypt.ParseHeader(hdr)
	if err != nil {
		return [crypt.FileNonceSize]byte{}, err
	}

	c.mu.Lock()
	if len(c.headerCache) > 2000 {
		c.headerCache = make(map[string][crypt.FileNonceSize]byte)
	}
	c.headerCache[fileID] = nonce
	c.mu.Unlock()
	return nonce, nil
}

// UpdateFileContent replaces the encrypted binary contents of an existing Google Drive file in-place.
func (c *Client) UpdateFileContent(ctx context.Context, fileID string, content io.Reader) (*DriveFile, error) {
	hc, err := c.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	u := fmt.Sprintf("%s/%s?uploadType=media&fields=id,name,mimeType,size,modifiedTime,parents", driveUploadAPI, url.PathEscape(fileID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, u, content)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkResponse(resp); err != nil {
		return nil, err
	}
	var f DriveFile
	if err := json.NewDecoder(resp.Body).Decode(&f); err != nil {
		return nil, err
	}
	c.mu.Lock()
	delete(c.headerCache, fileID)
	delete(c.metaCache, fileID)
	c.walkCache = make(map[string]cachedWalk)
	c.mu.Unlock()
	return &f, nil
}

// Rename updates a file or folder's name on Google Drive.
func (c *Client) Rename(ctx context.Context, fileID, newName string) error {
	hc, err := c.httpClient(ctx)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]string{"name": newName})
	u := fmt.Sprintf("%s/files/%s", driveAPIBase, url.PathEscape(fileID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	c.invalidateMeta(fileID)
	return checkResponse(resp)
}

// Move relocates a file or folder to a new parent folder on Google Drive.
func (c *Client) Move(ctx context.Context, fileID, newParentID string) error {
	hc, err := c.httpClient(ctx)
	if err != nil {
		return err
	}
	meta, err := c.GetFile(ctx, fileID)
	if err != nil {
		return err
	}
	params := url.Values{}
	params.Set("addParents", newParentID)
	if len(meta.Parents) > 0 {
		params.Set("removeParents", strings.Join(meta.Parents, ","))
	}
	u := fmt.Sprintf("%s/files/%s?%s", driveAPIBase, url.PathEscape(fileID), params.Encode())
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, u, bytes.NewReader([]byte("{}")))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	c.invalidateMeta(fileID)
	return checkResponse(resp)
}

// Trash moves a file or folder to Google Drive Trash.
func (c *Client) Trash(ctx context.Context, fileID string) error {
	return c.setTrashed(ctx, fileID, true)
}

// Restore removes a file or folder from Google Drive Trash.
func (c *Client) Restore(ctx context.Context, fileID string) error {
	return c.setTrashed(ctx, fileID, false)
}

func (c *Client) setTrashed(ctx context.Context, fileID string, trashed bool) error {
	hc, err := c.httpClient(ctx)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]bool{"trashed": trashed})
	u := fmt.Sprintf("%s/files/%s", driveAPIBase, url.PathEscape(fileID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, u, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	c.mu.Lock()
	delete(c.headerCache, fileID)
	delete(c.metaCache, fileID)
	c.walkCache = make(map[string]cachedWalk)
	c.mu.Unlock()
	return checkResponse(resp)
}

// DeletePermanent permanently removes a file or folder from Google Drive.
func (c *Client) DeletePermanent(ctx context.Context, fileID string) error {
	hc, err := c.httpClient(ctx)
	if err != nil {
		return err
	}
	u := fmt.Sprintf("%s/files/%s", driveAPIBase, url.PathEscape(fileID))
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	c.mu.Lock()
	delete(c.headerCache, fileID)
	delete(c.metaCache, fileID)
	c.walkCache = make(map[string]cachedWalk)
	c.mu.Unlock()
	return checkResponse(resp)
}

// ListTrashed returns trashed files/folders in Google Drive (most recently modified first).
func (c *Client) ListTrashed(ctx context.Context) ([]DriveFile, error) {
	hc, err := c.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	params := url.Values{}
	params.Set("q", "trashed = true")
	params.Set("pageSize", "200")
	params.Set("orderBy", "modifiedTime desc")
	params.Set("fields", "files(id,name,mimeType,size,modifiedTime,parents,trashed)")

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, driveAPIBase+"/files?"+params.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkResponse(resp); err != nil {
		return nil, err
	}
	var out struct {
		Files []DriveFile `json:"files"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out.Files, nil
}

// VaultWalkEntry holds a DriveFile plus its encrypted ancestor folder names for path display.
type VaultWalkEntry struct {
	File           DriveFile
	EncParentNames []string
}

// WalkVaultRecursive traverses folders under rootID concurrently (8 workers) and caches results for 3 minutes.
func (c *Client) WalkVaultRecursive(ctx context.Context, rootID string, maxFiles int) ([]VaultWalkEntry, int, error) {
	if maxFiles <= 0 {
		maxFiles = 5000
	}

	c.mu.RLock()
	if cw, ok := c.walkCache[rootID]; ok && time.Now().Before(cw.expires) {
		entries := cw.entries
		if len(entries) > maxFiles {
			entries = entries[:maxFiles]
		}
		fc := cw.folderCount
		c.mu.RUnlock()
		return entries, fc, nil
	}
	c.mu.RUnlock()

	type folderTask struct {
		id   string
		path []string
	}

	var (
		mu          sync.Mutex
		result      []VaultWalkEntry
		folderCount int
		visited     = map[string]bool{rootID: true}
		firstErr    error
	)

	// Breadth-first level-by-level parallel traversal (up to 8 concurrent Google Drive API requests)
	currentLevel := []folderTask{{id: rootID, path: nil}}
	sem := make(chan struct{}, 8)

	for len(currentLevel) > 0 {
		var nextLevel []folderTask
		var wg sync.WaitGroup

		for _, task := range currentLevel {
			mu.Lock()
			overLimit := len(result) >= maxFiles
			mu.Unlock()
			if overLimit || ctx.Err() != nil {
				break
			}

			wg.Add(1)
			sem <- struct{}{}
			go func(t folderTask) {
				defer wg.Done()
				defer func() { <-sem }()

				children, err := c.ListChildren(ctx, t.id)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					if firstErr == nil {
						firstErr = err
					}
					return
				}
				for _, ch := range children {
					if ch.IsFolder() {
						if !visited[ch.ID] {
							visited[ch.ID] = true
							folderCount++
							nextPath := make([]string, len(t.path)+1)
							copy(nextPath, t.path)
							nextPath[len(t.path)] = ch.Name
							nextLevel = append(nextLevel, folderTask{id: ch.ID, path: nextPath})
						}
					} else if len(result) < maxFiles {
						result = append(result, VaultWalkEntry{
							File:           ch,
							EncParentNames: t.path,
						})
					}
				}
			}(task)
		}
		wg.Wait()
		if firstErr != nil {
			return result, folderCount, firstErr
		}
		currentLevel = nextLevel
	}

	c.mu.Lock()
	c.walkCache[rootID] = cachedWalk{
		entries:     result,
		folderCount: folderCount,
		expires:     time.Now().Add(3 * time.Minute),
	}
	c.mu.Unlock()
	return result, folderCount, nil
}

// ListVaultFilesRecursive walks folders under rootID (up to maxFiles) for Recent / Media views.
func (c *Client) ListVaultFilesRecursive(ctx context.Context, rootID string, maxFiles int) ([]DriveFile, error) {
	entries, _, err := c.WalkVaultRecursive(ctx, rootID, maxFiles)
	out := make([]DriveFile, len(entries))
	for i, e := range entries {
		out[i] = e.File
	}
	return out, err
}

func escapeQuery(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `'`, `\'`)
	return s
}
