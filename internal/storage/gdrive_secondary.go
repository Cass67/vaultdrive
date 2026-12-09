package storage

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

	"github.com/Cass67/vaultdrive/internal/config"
	"github.com/Cass67/vaultdrive/internal/crypt"
	"github.com/Cass67/vaultdrive/internal/drive"
	"golang.org/x/oauth2"
)

const (
	gdAPIBase    = "https://www.googleapis.com/drive/v3"
	gdUploadBase = "https://www.googleapis.com/upload/drive/v3/files"
)

var gdEndpoint = oauth2.Endpoint{
	AuthURL:  "https://accounts.google.com/o/oauth2/auth",
	TokenURL: "https://oauth2.googleapis.com/token",
}

// SecondaryGDriveProvider lets you connect additional Google Drive accounts or extra root vault folders in the mesh.
type SecondaryGDriveProvider struct {
	locBase
}

func NewSecondaryGDriveProvider(store *config.Store, locID string) *SecondaryGDriveProvider {
	return &SecondaryGDriveProvider{locBase: newLocBase(store, locID)}
}

func (g *SecondaryGDriveProvider) Kind() string { return "gdrive" }

func (g *SecondaryGDriveProvider) IsConnected() bool {
	cfg, ok := g.getCfg()
	return ok && cfg.OAuthToken != nil
}

func (g *SecondaryGDriveProvider) oauthCfg() (*oauth2.Config, error) {
	cfg, ok := g.getCfg()
	if !ok {
		return nil, ErrNotConnected
	}
	cid, csec := cfg.ClientID, cfg.ClientSecret
	if cid == "" || csec == "" {
		cid, csec = g.store.GoogleCredentials()
	}
	if cid == "" || csec == "" {
		return nil, errors.New("google OAuth credentials are not configured")
	}
	return &oauth2.Config{
		ClientID:     cid,
		ClientSecret: csec,
		RedirectURL:  g.fixedRedirectURI("gdrive"),
		Scopes:       []string{"https://www.googleapis.com/auth/drive"},
		Endpoint:     gdEndpoint,
	}, nil
}

func (g *SecondaryGDriveProvider) AuthURL(state string) (string, error) {
	oc, err := g.oauthCfg()
	if err != nil {
		return "", err
	}
	return oc.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.ApprovalForce), nil
}

func (g *SecondaryGDriveProvider) ExchangeCode(ctx context.Context, code string) error {
	oc, err := g.oauthCfg()
	if err != nil {
		return err
	}
	tok, err := oc.Exchange(ctx, code)
	if err != nil {
		return err
	}
	return g.updateCfg(func(l *config.LocationConfig) { l.OAuthToken = tok })
}

func (g *SecondaryGDriveProvider) Disconnect() error {
	g.clearCaches()
	return g.updateCfg(func(l *config.LocationConfig) {
		l.OAuthToken = nil
		l.RootFolderID = ""
	})
}

func (g *SecondaryGDriveProvider) httpClient(ctx context.Context) (*http.Client, error) {
	cfg, ok := g.getCfg()
	if !ok || cfg.OAuthToken == nil {
		return nil, ErrNotConnected
	}
	oc, err := g.oauthCfg()
	if err != nil {
		return nil, err
	}
	ts := &locTokenSource{base: oc.TokenSource(ctx, cfg.OAuthToken), lb: &g.locBase, last: cfg.OAuthToken.AccessToken}
	return oauth2.NewClient(ctx, ts), nil
}

func (g *SecondaryGDriveProvider) About(ctx context.Context) (*drive.DriveAbout, error) {
	hc, err := g.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gdAPIBase+"/about?fields=user(emailAddress,displayName),storageQuota(limit,usage)", nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkHTTP("gdrive", resp); err != nil {
		return nil, err
	}
	var raw struct {
		User struct {
			EmailAddress string `json:"emailAddress"`
			DisplayName  string `json:"displayName"`
		} `json:"user"`
		StorageQuota struct {
			Limit string `json:"limit"`
			Usage string `json:"usage"`
		} `json:"storageQuota"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	lim, _ := strconv.ParseInt(raw.StorageQuota.Limit, 10, 64)
	use, _ := strconv.ParseInt(raw.StorageQuota.Usage, 10, 64)
	return &drive.DriveAbout{Email: raw.User.EmailAddress, DisplayName: raw.User.DisplayName, StorageLimit: lim, StorageUsage: use}, nil
}

func (g *SecondaryGDriveProvider) EnsureRootFolder(ctx context.Context) (string, error) {
	cfg, ok := g.getCfg()
	if !ok {
		return "", ErrNotConnected
	}
	if cfg.RootFolderID != "" {
		if f, err := g.GetFile(ctx, cfg.RootFolderID); err == nil && !f.Trashed {
			return f.ID, nil
		}
	}
	name := strings.Trim(cfg.RootFolder, "/")
	if name == "" {
		if cfg.Plain {
			return "root", nil
		}
		name = "VaultDrive"
	}
	existing, err := g.FindChildByName(ctx, "root", name, true)
	if err != nil {
		return "", err
	}
	var id string
	if existing != nil {
		id = existing.ID
	} else {
		created, err := g.CreateFolder(ctx, "root", name)
		if err != nil {
			return "", err
		}
		id = created.ID
	}
	_ = g.updateCfg(func(l *config.LocationConfig) { l.RootFolderID = id })
	return id, nil
}

func (g *SecondaryGDriveProvider) GetFile(ctx context.Context, fileID string) (*drive.DriveFile, error) {
	hc, err := g.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	u := fmt.Sprintf("%s/files/%s?fields=id,name,mimeType,size,modifiedTime,parents,trashed", gdAPIBase, url.PathEscape(fileID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkHTTP("gdrive", resp); err != nil {
		return nil, err
	}
	var f drive.DriveFile
	if err := json.NewDecoder(resp.Body).Decode(&f); err != nil {
		return nil, err
	}
	return &f, nil
}

func (g *SecondaryGDriveProvider) ListChildren(ctx context.Context, parentID string) ([]drive.DriveFile, error) {
	if parentID == PlainRootID {
		parentID = "root"
	}
	hc, err := g.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	var all []drive.DriveFile
	pageToken := ""
	q := fmt.Sprintf("'%s' in parents and trashed = false", strings.ReplaceAll(parentID, `'`, `\'`))
	for {
		params := url.Values{}
		params.Set("q", q)
		params.Set("pageSize", "1000")
		params.Set("fields", "nextPageToken,files(id,name,mimeType,size,modifiedTime,parents)")
		if pageToken != "" {
			params.Set("pageToken", pageToken)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, gdAPIBase+"/files?"+params.Encode(), nil)
		if err != nil {
			return nil, err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		if err := checkHTTP("gdrive", resp); err != nil {
			_ = resp.Body.Close()
			return nil, err
		}
		var page struct {
			NextPageToken string            `json:"nextPageToken"`
			Files         []drive.DriveFile `json:"files"`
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

func (g *SecondaryGDriveProvider) FindChildByName(ctx context.Context, parentID, name string, isFolder bool) (*drive.DriveFile, error) {
	children, err := g.ListChildren(ctx, parentID)
	if err != nil {
		return nil, err
	}
	for _, ch := range children {
		if ch.Name == name && ch.IsFolder() == isFolder {
			cp := ch
			return &cp, nil
		}
	}
	return nil, nil
}

func (g *SecondaryGDriveProvider) CreateFolder(ctx context.Context, parentID, name string) (*drive.DriveFile, error) {
	hc, err := g.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	body, _ := json.Marshal(map[string]any{"name": name, "mimeType": drive.FolderMimeType, "parents": []string{parentID}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, gdAPIBase+"/files?fields=id,name,mimeType,size,modifiedTime,parents", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkHTTP("gdrive", resp); err != nil {
		return nil, err
	}
	var f drive.DriveFile
	if err := json.NewDecoder(resp.Body).Decode(&f); err != nil {
		return nil, err
	}
	g.InvalidateWalkCache()
	return &f, nil
}

func (g *SecondaryGDriveProvider) UploadFile(ctx context.Context, parentID, name string, content io.Reader, totalEncSize int64) (*drive.DriveFile, error) {
	hc, err := g.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	metaJSON, _ := json.Marshal(map[string]any{"name": name, "mimeType": "application/octet-stream", "parents": []string{parentID}})
	initReq, err := http.NewRequestWithContext(ctx, http.MethodPost, gdUploadBase+"?uploadType=resumable&fields=id,name,mimeType,size,modifiedTime,parents", bytes.NewReader(metaJSON))
	if err != nil {
		return nil, err
	}
	initReq.Header.Set("Content-Type", "application/json; charset=UTF-8")
	if totalEncSize >= 0 {
		initReq.Header.Set("X-Upload-Content-Length", strconv.FormatInt(totalEncSize, 10))
	}
	initResp, err := hc.Do(initReq)
	if err != nil {
		return nil, err
	}
	_ = initResp.Body.Close()
	if err := checkHTTP("gdrive", initResp); err != nil {
		return nil, err
	}
	sessionURI := initResp.Header.Get("Location")
	if sessionURI == "" {
		return nil, errors.New("gdrive resumable upload missing Location")
	}

	buf := make([]byte, 8*1024*1024)
	var offset int64
	for {
		n, rErr := io.ReadFull(content, buf)
		isEOF := rErr == io.EOF || rErr == io.ErrUnexpectedEOF
		if rErr != nil && !isEOF {
			return nil, rErr
		}
		if n == 0 {
			break
		}
		end := offset + int64(n) - 1
		cr := fmt.Sprintf("bytes %d-%d/*", offset, end)
		if isEOF {
			cr = fmt.Sprintf("bytes %d-%d/%d", offset, end, offset+int64(n))
		} else if totalEncSize > 0 {
			cr = fmt.Sprintf("bytes %d-%d/%d", offset, end, totalEncSize)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, sessionURI, bytes.NewReader(buf[:n]))
		if err != nil {
			return nil, err
		}
		req.ContentLength = int64(n)
		req.Header.Set("Content-Range", cr)
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
			var f drive.DriveFile
			err = json.NewDecoder(resp.Body).Decode(&f)
			_ = resp.Body.Close()
			if err != nil {
				return nil, err
			}
			g.InvalidateWalkCache()
			return &f, nil
		}
		if resp.StatusCode != 308 && resp.StatusCode != http.StatusPermanentRedirect {
			err := checkHTTP("gdrive", resp)
			_ = resp.Body.Close()
			return nil, err
		}
		_ = resp.Body.Close()
		offset += int64(n)
		if isEOF {
			break
		}
	}
	return nil, errors.New("gdrive upload ended without completion")
}

func (g *SecondaryGDriveProvider) UpdateFileContent(ctx context.Context, fileID string, content io.Reader) (*drive.DriveFile, error) {
	hc, err := g.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	u := fmt.Sprintf("%s/%s?uploadType=media&fields=id,name,mimeType,size,modifiedTime,parents", gdUploadBase, url.PathEscape(fileID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, u, content)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkHTTP("gdrive", resp); err != nil {
		return nil, err
	}
	var f drive.DriveFile
	if err := json.NewDecoder(resp.Body).Decode(&f); err != nil {
		return nil, err
	}
	g.clearCaches()
	return &f, nil
}

func (g *SecondaryGDriveProvider) DownloadRange(ctx context.Context, fileID string, start, end int64) (io.ReadCloser, error) {
	hc, err := g.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/files/%s?alt=media", gdAPIBase, url.PathEscape(fileID)), nil)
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
		err := checkHTTP("gdrive", resp)
		_ = resp.Body.Close()
		return nil, err
	}
	return resp.Body, nil
}

func (g *SecondaryGDriveProvider) GetFileNonce(ctx context.Context, fileID string) ([crypt.FileNonceSize]byte, error) {
	return g.getNonce(ctx, fileID, g.DownloadRange)
}

func (g *SecondaryGDriveProvider) Rename(ctx context.Context, fileID, newName string) error {
	hc, err := g.httpClient(ctx)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]string{"name": newName})
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, fmt.Sprintf("%s/files/%s", gdAPIBase, url.PathEscape(fileID)), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	g.InvalidateWalkCache()
	return checkHTTP("gdrive", resp)
}

func (g *SecondaryGDriveProvider) Move(ctx context.Context, fileID, newParentID string) error {
	hc, err := g.httpClient(ctx)
	if err != nil {
		return err
	}
	meta, err := g.GetFile(ctx, fileID)
	if err != nil {
		return err
	}
	params := url.Values{}
	params.Set("addParents", newParentID)
	if len(meta.Parents) > 0 {
		params.Set("removeParents", strings.Join(meta.Parents, ","))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, fmt.Sprintf("%s/files/%s?%s", gdAPIBase, url.PathEscape(fileID), params.Encode()), strings.NewReader("{}"))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	g.InvalidateWalkCache()
	return checkHTTP("gdrive", resp)
}

func (g *SecondaryGDriveProvider) Trash(ctx context.Context, fileID string) error {
	return g.setTrashed(ctx, fileID, true)
}

func (g *SecondaryGDriveProvider) Restore(ctx context.Context, fileID string) error {
	return g.setTrashed(ctx, fileID, false)
}

func (g *SecondaryGDriveProvider) setTrashed(ctx context.Context, fileID string, trashed bool) error {
	hc, err := g.httpClient(ctx)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]bool{"trashed": trashed})
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, fmt.Sprintf("%s/files/%s", gdAPIBase, url.PathEscape(fileID)), bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	g.clearCaches()
	return checkHTTP("gdrive", resp)
}

func (g *SecondaryGDriveProvider) DeletePermanent(ctx context.Context, fileID string) error {
	hc, err := g.httpClient(ctx)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, fmt.Sprintf("%s/files/%s", gdAPIBase, url.PathEscape(fileID)), nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	g.clearCaches()
	return checkHTTP("gdrive", resp)
}

func (g *SecondaryGDriveProvider) ListTrashed(_ context.Context) ([]drive.DriveFile, error) {
	return []drive.DriveFile{}, nil
}

func (g *SecondaryGDriveProvider) WalkVaultRecursive(ctx context.Context, rootID string, maxFiles int) ([]drive.VaultWalkEntry, int, error) {
	return g.walkParallel(ctx, rootID, maxFiles, g.ListChildren)
}
