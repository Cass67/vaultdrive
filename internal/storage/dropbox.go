package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"strings"

	"github.com/Cass67/vaultdrive/internal/config"
	"github.com/Cass67/vaultdrive/internal/crypt"
	"github.com/Cass67/vaultdrive/internal/drive"
	"golang.org/x/oauth2"
)

const (
	dbxAPIBase     = "https://api.dropboxapi.com/2"
	dbxContentBase = "https://content.dropboxapi.com/2"
	dbxChunkSz     = 8 * 1024 * 1024
)

var dropboxEndpoint = oauth2.Endpoint{
	AuthURL:  "https://www.dropbox.com/oauth2/authorize",
	TokenURL: "https://api.dropboxapi.com/oauth2/token",
}

// DropboxProvider implements storage.Provider for Dropbox API v2.
// Note: Dropbox addresses items by path ("/VaultDrive/..."), which we use as DriveFile.ID.
type DropboxProvider struct {
	locBase
}

func NewDropboxProvider(store *config.Store, locID string) *DropboxProvider {
	return &DropboxProvider{locBase: newLocBase(store, locID)}
}

func (d *DropboxProvider) Kind() string { return "dropbox" }

func (d *DropboxProvider) IsConnected() bool {
	cfg, ok := d.getCfg()
	return ok && cfg.OAuthToken != nil
}

func (d *DropboxProvider) oauthCfg() (*oauth2.Config, error) {
	cfg, ok := d.getCfg()
	if !ok {
		return nil, ErrNotConnected
	}
	cid, csec := cfg.ClientID, cfg.ClientSecret
	if cid == "" || csec == "" {
		cid, csec = d.store.ProviderOAuthCredentials("dropbox")
	}
	if cid == "" || csec == "" {
		return nil, errors.New("dropbox app key and app secret are not configured")
	}
	return &oauth2.Config{
		ClientID:     cid,
		ClientSecret: csec,
		RedirectURL:  d.fixedRedirectURI("dropbox"),
		Scopes: []string{
			"account_info.read",
			"files.metadata.read",
			"files.metadata.write",
			"files.content.read",
			"files.content.write",
		},
		Endpoint: dropboxEndpoint,
	}, nil
}

func (d *DropboxProvider) AuthURL(state string) (string, error) {
	oc, err := d.oauthCfg()
	if err != nil {
		return "", err
	}
	return oc.AuthCodeURL(state, oauth2.SetAuthURLParam("token_access_type", "offline")), nil
}

func (d *DropboxProvider) ExchangeCode(ctx context.Context, code string) error {
	oc, err := d.oauthCfg()
	if err != nil {
		return err
	}
	tok, err := oc.Exchange(ctx, code)
	if err != nil {
		return err
	}
	return d.updateCfg(func(l *config.LocationConfig) { l.OAuthToken = tok })
}

func (d *DropboxProvider) Disconnect() error {
	d.clearCaches()
	return d.updateCfg(func(l *config.LocationConfig) {
		l.OAuthToken = nil
		l.RootFolderID = ""
	})
}

func (d *DropboxProvider) httpClient(ctx context.Context) (*http.Client, error) {
	cfg, ok := d.getCfg()
	if !ok || cfg.OAuthToken == nil {
		return nil, ErrNotConnected
	}
	oc, err := d.oauthCfg()
	if err != nil {
		return nil, err
	}
	ts := &locTokenSource{base: oc.TokenSource(ctx, cfg.OAuthToken), lb: &d.locBase, last: cfg.OAuthToken.AccessToken}
	return oauth2.NewClient(ctx, ts), nil
}

type dbxEntry struct {
	Tag            string `json:".tag"`
	Name           string `json:"name"`
	PathDisplay    string `json:"path_display"`
	Size           int64  `json:"size"`
	ServerModified string `json:"server_modified"`
}

func (e dbxEntry) toDriveFile() drive.DriveFile {
	mime := "application/octet-stream"
	if e.Tag == "folder" {
		mime = drive.FolderMimeType
	}
	return drive.DriveFile{
		ID:           e.PathDisplay,
		Name:         e.Name,
		MimeType:     mime,
		Size:         e.Size,
		ModifiedTime: e.ServerModified,
	}
}

func (d *DropboxProvider) apiPOST(ctx context.Context, endpoint string, payload any, out any) error {
	hc, err := d.httpClient(ctx)
	if err != nil {
		return err
	}
	var body io.Reader
	if payload != nil {
		b, _ := json.Marshal(payload)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, dbxAPIBase+endpoint, body)
	if err != nil {
		return err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkHTTP("dropbox", resp); err != nil {
		if strings.Contains(err.Error(), "missing_scope") {
			return fmt.Errorf("%w — open Dropbox App Console → Permissions tab, enable account_info.read, files.metadata.read/write, files.content.read/write, click Submit, then remove & re-add this Dropbox location", err)
		}
		return err
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func (d *DropboxProvider) About(ctx context.Context) (*drive.DriveAbout, error) {
	var acct struct {
		Email string `json:"email"`
		Name  struct {
			DisplayName string `json:"display_name"`
		} `json:"name"`
	}
	_ = d.apiPOST(ctx, "/users/get_current_account", nil, &acct)

	var space struct {
		Used       int64 `json:"used"`
		Allocation struct {
			Allocated int64 `json:"allocated"`
		} `json:"allocation"`
	}
	if err := d.apiPOST(ctx, "/users/get_space_usage", nil, &space); err != nil {
		return nil, err
	}
	return &drive.DriveAbout{
		Email:        acct.Email,
		DisplayName:  acct.Name.DisplayName,
		StorageLimit: space.Allocation.Allocated,
		StorageUsage: space.Used,
	}, nil
}

func (d *DropboxProvider) EnsureRootFolder(ctx context.Context) (string, error) {
	cfg, ok := d.getCfg()
	if !ok {
		return "", ErrNotConnected
	}
	trimmed := strings.Trim(cfg.RootFolder, "/")
	if trimmed == "" {
		if cfg.Plain {
			return "", nil
		}
		trimmed = "VaultDrive"
	}
	root := "/" + trimmed
	// Create if missing; ignore conflict error if it already exists
	_ = d.apiPOST(ctx, "/files/create_folder_v2", map[string]any{"path": root, "autorename": false}, nil)
	return root, nil
}

func (d *DropboxProvider) GetFile(ctx context.Context, fileID string) (*drive.DriveFile, error) {
	var e dbxEntry
	if err := d.apiPOST(ctx, "/files/get_metadata", map[string]any{"path": fileID}, &e); err != nil {
		return nil, err
	}
	df := e.toDriveFile()
	return &df, nil
}

func dbxJoin(parentID, name string) string {
	if parentID == "" || parentID == PlainRootID {
		return "/" + strings.TrimLeft(name, "/")
	}
	return path.Join(parentID, name)
}

func (d *DropboxProvider) ListChildren(ctx context.Context, parentID string) ([]drive.DriveFile, error) {
	switch parentID {
	case PlainRootID:
		parentID = ""
	case "", "root":
		var err error
		parentID, err = d.EnsureRootFolder(ctx)
		if err != nil {
			return nil, err
		}
	}
	var page struct {
		Entries []dbxEntry `json:"entries"`
		Cursor  string     `json:"cursor"`
		HasMore bool       `json:"has_more"`
	}
	if err := d.apiPOST(ctx, "/files/list_folder", map[string]any{"path": parentID}, &page); err != nil {
		return nil, err
	}
	var all []drive.DriveFile
	for _, e := range page.Entries {
		all = append(all, e.toDriveFile())
	}
	for page.HasMore {
		var next struct {
			Entries []dbxEntry `json:"entries"`
			Cursor  string     `json:"cursor"`
			HasMore bool       `json:"has_more"`
		}
		if err := d.apiPOST(ctx, "/files/list_folder/continue", map[string]any{"cursor": page.Cursor}, &next); err != nil {
			return all, err
		}
		for _, e := range next.Entries {
			all = append(all, e.toDriveFile())
		}
		page.Cursor = next.Cursor
		page.HasMore = next.HasMore
	}
	return all, nil
}

func (d *DropboxProvider) FindChildByName(ctx context.Context, parentID, name string, isFolder bool) (*drive.DriveFile, error) {
	full := dbxJoin(parentID, name)
	df, err := d.GetFile(ctx, full)
	if err != nil {
		return nil, nil
	}
	if df.IsFolder() != isFolder {
		return nil, nil
	}
	return df, nil
}

func (d *DropboxProvider) CreateFolder(ctx context.Context, parentID, name string) (*drive.DriveFile, error) {
	full := dbxJoin(parentID, name)
	var out struct {
		Metadata dbxEntry `json:"metadata"`
	}
	if err := d.apiPOST(ctx, "/files/create_folder_v2", map[string]any{"path": full, "autorename": false}, &out); err != nil {
		return nil, err
	}
	d.InvalidateWalkCache()
	out.Metadata.Tag = "folder"
	df := out.Metadata.toDriveFile()
	return &df, nil
}

func (d *DropboxProvider) UploadFile(ctx context.Context, parentID, name string, content io.Reader, _ int64) (*drive.DriveFile, error) {
	return d.uploadToPath(ctx, dbxJoin(parentID, name), content)
}

func (d *DropboxProvider) UpdateFileContent(ctx context.Context, fileID string, content io.Reader) (*drive.DriveFile, error) {
	d.clearCaches()
	return d.uploadToPath(ctx, fileID, content)
}

func (d *DropboxProvider) uploadToPath(ctx context.Context, fullPath string, content io.Reader) (*drive.DriveFile, error) {
	hc, err := d.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, dbxChunkSz)
	n, rErr := io.ReadFull(content, buf)
	isEOF := rErr == io.EOF || rErr == io.ErrUnexpectedEOF
	if rErr != nil && !isEOF {
		return nil, rErr
	}

	// Single-shot upload for files <= 8 MiB
	if isEOF {
		arg, _ := json.Marshal(map[string]any{"path": fullPath, "mode": "overwrite", "mute": true})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, dbxContentBase+"/files/upload", bytes.NewReader(buf[:n]))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("Dropbox-API-Arg", string(arg))
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		if err := checkHTTP("dropbox", resp); err != nil {
			return nil, err
		}
		var e dbxEntry
		if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
			return nil, err
		}
		d.InvalidateWalkCache()
		df := e.toDriveFile()
		return &df, nil
	}

	// Multi-chunk upload session for larger files
	startReq, err := http.NewRequestWithContext(ctx, http.MethodPost, dbxContentBase+"/files/upload_session/start", bytes.NewReader(buf[:n]))
	if err != nil {
		return nil, err
	}
	startReq.Header.Set("Content-Type", "application/octet-stream")
	startReq.Header.Set("Dropbox-API-Arg", `{"close":false}`)
	startResp, err := hc.Do(startReq)
	if err != nil {
		return nil, err
	}
	if err := checkHTTP("dropbox", startResp); err != nil {
		_ = startResp.Body.Close()
		return nil, err
	}
	var sess struct {
		SessionID string `json:"session_id"`
	}
	err = json.NewDecoder(startResp.Body).Decode(&sess)
	_ = startResp.Body.Close()
	if err != nil {
		return nil, err
	}

	offset := int64(n)
	for {
		n, rErr := io.ReadFull(content, buf)
		isEOF := rErr == io.EOF || rErr == io.ErrUnexpectedEOF
		if rErr != nil && !isEOF {
			return nil, rErr
		}
		if isEOF {
			arg, _ := json.Marshal(map[string]any{
				"cursor": map[string]any{"session_id": sess.SessionID, "offset": offset},
				"commit": map[string]any{"path": fullPath, "mode": "overwrite", "mute": true},
			})
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, dbxContentBase+"/files/upload_session/finish", bytes.NewReader(buf[:n]))
			if err != nil {
				return nil, err
			}
			req.Header.Set("Content-Type", "application/octet-stream")
			req.Header.Set("Dropbox-API-Arg", string(arg))
			resp, err := hc.Do(req)
			if err != nil {
				return nil, err
			}
			defer func() { _ = resp.Body.Close() }()
			if err := checkHTTP("dropbox", resp); err != nil {
				return nil, err
			}
			var e dbxEntry
			if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
				return nil, err
			}
			d.InvalidateWalkCache()
			df := e.toDriveFile()
			return &df, nil
		}
		arg, _ := json.Marshal(map[string]any{
			"cursor": map[string]any{"session_id": sess.SessionID, "offset": offset},
			"close":  false,
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, dbxContentBase+"/files/upload_session/append_v2", bytes.NewReader(buf[:n]))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("Dropbox-API-Arg", string(arg))
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		if err := checkHTTP("dropbox", resp); err != nil {
			_ = resp.Body.Close()
			return nil, err
		}
		_ = resp.Body.Close()
		offset += int64(n)
	}
}

func (d *DropboxProvider) DownloadRange(ctx context.Context, fileID string, start, end int64) (io.ReadCloser, error) {
	hc, err := d.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	arg, _ := json.Marshal(map[string]string{"path": fileID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, dbxContentBase+"/files/download", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Dropbox-API-Arg", string(arg))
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
		err := checkHTTP("dropbox", resp)
		_ = resp.Body.Close()
		return nil, err
	}
	return resp.Body, nil
}

func (d *DropboxProvider) GetFileNonce(ctx context.Context, fileID string) ([crypt.FileNonceSize]byte, error) {
	return d.getNonce(ctx, fileID, d.DownloadRange)
}

func (d *DropboxProvider) Rename(ctx context.Context, fileID, newName string) error {
	dst := path.Join(path.Dir(fileID), newName)
	d.InvalidateWalkCache()
	return d.apiPOST(ctx, "/files/move_v2", map[string]any{"from_path": fileID, "to_path": dst}, nil)
}

func (d *DropboxProvider) Move(ctx context.Context, fileID, newParentID string) error {
	dst := path.Join(newParentID, path.Base(fileID))
	d.InvalidateWalkCache()
	return d.apiPOST(ctx, "/files/move_v2", map[string]any{"from_path": fileID, "to_path": dst}, nil)
}

func (d *DropboxProvider) Trash(ctx context.Context, fileID string) error {
	return d.DeletePermanent(ctx, fileID)
}

func (d *DropboxProvider) Restore(_ context.Context, _ string) error { return ErrNotSupported }

func (d *DropboxProvider) DeletePermanent(ctx context.Context, fileID string) error {
	d.clearCaches()
	return d.apiPOST(ctx, "/files/delete_v2", map[string]any{"path": fileID}, nil)
}

func (d *DropboxProvider) ListTrashed(_ context.Context) ([]drive.DriveFile, error) {
	return []drive.DriveFile{}, nil
}

func (d *DropboxProvider) WalkVaultRecursive(ctx context.Context, rootID string, maxFiles int) ([]drive.VaultWalkEntry, int, error) {
	return d.walkParallel(ctx, rootID, maxFiles, d.ListChildren)
}
