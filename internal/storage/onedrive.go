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
	"strings"

	"github.com/Cass67/vaultdrive/internal/config"
	"github.com/Cass67/vaultdrive/internal/crypt"
	"github.com/Cass67/vaultdrive/internal/drive"
	"golang.org/x/oauth2"
)

const (
	graphBase       = "https://graph.microsoft.com/v1.0"
	odUploadChunkSz = 8 * 1024 * 1024 // multiple of 320 KiB as required by Graph
)

var microsoftEndpoint = oauth2.Endpoint{
	AuthURL:  "https://login.microsoftonline.com/common/oauth2/v2.0/authorize",
	TokenURL: "https://login.microsoftonline.com/common/oauth2/v2.0/token",
}

// OneDriveProvider implements storage.Provider for Microsoft OneDrive via Microsoft Graph API.
type OneDriveProvider struct {
	locBase
}

func NewOneDriveProvider(store *config.Store, locID string) *OneDriveProvider {
	return &OneDriveProvider{locBase: newLocBase(store, locID)}
}

func (o *OneDriveProvider) Kind() string { return "onedrive" }

func (o *OneDriveProvider) IsConnected() bool {
	cfg, ok := o.getCfg()
	return ok && cfg.OAuthToken != nil
}

func (o *OneDriveProvider) oauthCfg() (*oauth2.Config, error) {
	cfg, ok := o.getCfg()
	if !ok {
		return nil, ErrNotConnected
	}
	cid, csec := cfg.ClientID, cfg.ClientSecret
	if cid == "" || csec == "" {
		cid, csec = o.store.ProviderOAuthCredentials("onedrive")
	}
	if cid == "" || csec == "" {
		return nil, errors.New("onedrive client ID and client secret are not configured")
	}
	return &oauth2.Config{
		ClientID:     cid,
		ClientSecret: csec,
		RedirectURL:  o.fixedRedirectURI("onedrive"),
		Scopes:       []string{"Files.ReadWrite", "offline_access", "User.Read"},
		Endpoint:     microsoftEndpoint,
	}, nil
}

func (o *OneDriveProvider) AuthURL(state string) (string, error) {
	oc, err := o.oauthCfg()
	if err != nil {
		return "", err
	}
	return oc.AuthCodeURL(state, oauth2.AccessTypeOffline), nil
}

func (o *OneDriveProvider) ExchangeCode(ctx context.Context, code string) error {
	oc, err := o.oauthCfg()
	if err != nil {
		return err
	}
	tok, err := oc.Exchange(ctx, code)
	if err != nil {
		return err
	}
	return o.updateCfg(func(l *config.LocationConfig) { l.OAuthToken = tok })
}

func (o *OneDriveProvider) Disconnect() error {
	o.clearCaches()
	return o.updateCfg(func(l *config.LocationConfig) {
		l.OAuthToken = nil
		l.RootFolderID = ""
	})
}

func (o *OneDriveProvider) httpClient(ctx context.Context) (*http.Client, error) {
	cfg, ok := o.getCfg()
	if !ok || cfg.OAuthToken == nil {
		return nil, ErrNotConnected
	}
	oc, err := o.oauthCfg()
	if err != nil {
		return nil, err
	}
	ts := &locTokenSource{base: oc.TokenSource(ctx, cfg.OAuthToken), lb: &o.locBase, last: cfg.OAuthToken.AccessToken}
	return oauth2.NewClient(ctx, ts), nil
}

type odItem struct {
	ID                   string `json:"id"`
	Name                 string `json:"name"`
	Size                 int64  `json:"size"`
	LastModifiedDateTime string `json:"lastModifiedDateTime"`
	Folder               *struct {
		ChildCount int `json:"childCount"`
	} `json:"folder,omitempty"`
	File *struct {
		MimeType string `json:"mimeType"`
	} `json:"file,omitempty"`
}

func (it odItem) toDriveFile() drive.DriveFile {
	mime := "application/octet-stream"
	if it.Folder != nil {
		mime = drive.FolderMimeType
	} else if it.File != nil && it.File.MimeType != "" {
		mime = it.File.MimeType
	}
	return drive.DriveFile{
		ID:           it.ID,
		Name:         it.Name,
		MimeType:     mime,
		Size:         it.Size,
		ModifiedTime: it.LastModifiedDateTime,
	}
}

func (o *OneDriveProvider) About(ctx context.Context) (*drive.DriveAbout, error) {
	hc, err := o.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, graphBase+"/me/drive", nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkHTTP("onedrive", resp); err != nil {
		return nil, err
	}
	var raw struct {
		Owner struct {
			User struct {
				DisplayName string `json:"displayName"`
				Email       string `json:"email"`
			} `json:"user"`
		} `json:"owner"`
		Quota struct {
			Total int64 `json:"total"`
			Used  int64 `json:"used"`
		} `json:"quota"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	return &drive.DriveAbout{
		Email:        raw.Owner.User.Email,
		DisplayName:  raw.Owner.User.DisplayName,
		StorageLimit: raw.Quota.Total,
		StorageUsage: raw.Quota.Used,
	}, nil
}

func (o *OneDriveProvider) EnsureRootFolder(ctx context.Context) (string, error) {
	cfg, ok := o.getCfg()
	if !ok {
		return "", ErrNotConnected
	}
	if cfg.RootFolderID != "" {
		if _, err := o.GetFile(ctx, cfg.RootFolderID); err == nil {
			return cfg.RootFolderID, nil
		}
	}
	name := strings.Trim(cfg.RootFolder, "/")
	if name == "" {
		if cfg.Plain {
			return "root", nil
		}
		name = "VaultDrive"
	}
	existing, err := o.FindChildByName(ctx, "root", name, true)
	if err != nil {
		return "", err
	}
	var id string
	if existing != nil {
		id = existing.ID
	} else {
		created, err := o.CreateFolder(ctx, "root", name)
		if err != nil {
			return "", err
		}
		id = created.ID
	}
	_ = o.updateCfg(func(l *config.LocationConfig) { l.RootFolderID = id })
	return id, nil
}

func (o *OneDriveProvider) GetFile(ctx context.Context, fileID string) (*drive.DriveFile, error) {
	hc, err := o.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	u := graphBase + "/me/drive/items/" + url.PathEscape(fileID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkHTTP("onedrive", resp); err != nil {
		return nil, err
	}
	var it odItem
	if err := json.NewDecoder(resp.Body).Decode(&it); err != nil {
		return nil, err
	}
	df := it.toDriveFile()
	return &df, nil
}

func (o *OneDriveProvider) ListChildren(ctx context.Context, parentID string) ([]drive.DriveFile, error) {
	hc, err := o.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	nextURL := graphBase + "/me/drive/root/children?$top=200"
	if parentID != "" && parentID != "root" && parentID != PlainRootID {
		nextURL = graphBase + "/me/drive/items/" + url.PathEscape(parentID) + "/children?$top=200"
	}
	var all []drive.DriveFile
	for nextURL != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, nextURL, nil)
		if err != nil {
			return nil, err
		}
		resp, err := hc.Do(req)
		if err != nil {
			return nil, err
		}
		if err := checkHTTP("onedrive", resp); err != nil {
			_ = resp.Body.Close()
			return nil, err
		}
		var page struct {
			Value    []odItem `json:"value"`
			NextLink string   `json:"@odata.nextLink"`
		}
		err = json.NewDecoder(resp.Body).Decode(&page)
		_ = resp.Body.Close()
		if err != nil {
			return nil, err
		}
		for _, it := range page.Value {
			all = append(all, it.toDriveFile())
		}
		nextURL = page.NextLink
	}
	return all, nil
}

func (o *OneDriveProvider) FindChildByName(ctx context.Context, parentID, name string, isFolder bool) (*drive.DriveFile, error) {
	children, err := o.ListChildren(ctx, parentID)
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

func (o *OneDriveProvider) CreateFolder(ctx context.Context, parentID, name string) (*drive.DriveFile, error) {
	hc, err := o.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	u := graphBase + "/me/drive/root/children"
	if parentID != "" && parentID != "root" {
		u = graphBase + "/me/drive/items/" + url.PathEscape(parentID) + "/children"
	}
	body, _ := json.Marshal(map[string]any{
		"name":                              name,
		"folder":                            map[string]any{},
		"@microsoft.graph.conflictBehavior": "fail",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkHTTP("onedrive", resp); err != nil {
		return nil, err
	}
	var it odItem
	if err := json.NewDecoder(resp.Body).Decode(&it); err != nil {
		return nil, err
	}
	o.InvalidateWalkCache()
	df := it.toDriveFile()
	return &df, nil
}

func (o *OneDriveProvider) UploadFile(ctx context.Context, parentID, name string, content io.Reader, totalEncSize int64) (*drive.DriveFile, error) {
	hc, err := o.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	// If size unknown or small (<4 MiB), buffer and use simple PUT; otherwise Graph upload session
	if totalEncSize < 0 || totalEncSize < 4*1024*1024 {
		data, err := io.ReadAll(content)
		if err != nil {
			return nil, err
		}
		if int64(len(data)) < 4*1024*1024 {
			u := fmt.Sprintf("%s/me/drive/items/%s:/%s:/content", graphBase, url.PathEscape(parentID), url.PathEscape(name))
			if parentID == "" || parentID == "root" {
				u = fmt.Sprintf("%s/me/drive/root:/%s:/content", graphBase, url.PathEscape(name))
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(data))
			if err != nil {
				return nil, err
			}
			req.Header.Set("Content-Type", "application/octet-stream")
			resp, err := hc.Do(req)
			if err != nil {
				return nil, err
			}
			defer func() { _ = resp.Body.Close() }()
			if err := checkHTTP("onedrive", resp); err != nil {
				return nil, err
			}
			var it odItem
			if err := json.NewDecoder(resp.Body).Decode(&it); err != nil {
				return nil, err
			}
			o.InvalidateWalkCache()
			df := it.toDriveFile()
			return &df, nil
		}
		content = bytes.NewReader(data)
		totalEncSize = int64(len(data))
	}

	// Resumable upload session
	sessURL := fmt.Sprintf("%s/me/drive/items/%s:/%s:/createUploadSession", graphBase, url.PathEscape(parentID), url.PathEscape(name))
	if parentID == "" || parentID == "root" {
		sessURL = fmt.Sprintf("%s/me/drive/root:/%s:/createUploadSession", graphBase, url.PathEscape(name))
	}
	initReq, err := http.NewRequestWithContext(ctx, http.MethodPost, sessURL, strings.NewReader(`{"item":{"@microsoft.graph.conflictBehavior":"replace"}}`))
	if err != nil {
		return nil, err
	}
	initReq.Header.Set("Content-Type", "application/json")
	initResp, err := hc.Do(initReq)
	if err != nil {
		return nil, err
	}
	var sess struct {
		UploadURL string `json:"uploadUrl"`
	}
	if err := checkHTTP("onedrive", initResp); err != nil {
		_ = initResp.Body.Close()
		return nil, err
	}
	err = json.NewDecoder(initResp.Body).Decode(&sess)
	_ = initResp.Body.Close()
	if err != nil || sess.UploadURL == "" {
		return nil, errors.New("onedrive missing uploadUrl")
	}

	plainClient := &http.Client{}
	buf := make([]byte, odUploadChunkSz)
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
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, sess.UploadURL, bytes.NewReader(buf[:n]))
		if err != nil {
			return nil, err
		}
		req.ContentLength = int64(n)
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, offset+int64(n)-1, totalEncSize))
		resp, err := plainClient.Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusCreated {
			var it odItem
			err = json.NewDecoder(resp.Body).Decode(&it)
			_ = resp.Body.Close()
			if err != nil {
				return nil, err
			}
			o.InvalidateWalkCache()
			df := it.toDriveFile()
			return &df, nil
		}
		if err := checkHTTP("onedrive", resp); err != nil {
			_ = resp.Body.Close()
			return nil, err
		}
		_ = resp.Body.Close()
		offset += int64(n)
		if isEOF {
			break
		}
	}
	return nil, errors.New("onedrive upload ended without final item")
}

func (o *OneDriveProvider) UpdateFileContent(ctx context.Context, fileID string, content io.Reader) (*drive.DriveFile, error) {
	hc, err := o.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	u := graphBase + "/me/drive/items/" + url.PathEscape(fileID) + "/content"
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, content)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkHTTP("onedrive", resp); err != nil {
		return nil, err
	}
	var it odItem
	if err := json.NewDecoder(resp.Body).Decode(&it); err != nil {
		return nil, err
	}
	o.clearCaches()
	df := it.toDriveFile()
	return &df, nil
}

func (o *OneDriveProvider) DownloadRange(ctx context.Context, fileID string, start, end int64) (io.ReadCloser, error) {
	hc, err := o.httpClient(ctx)
	if err != nil {
		return nil, err
	}
	u := graphBase + "/me/drive/items/" + url.PathEscape(fileID) + "/content"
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
		err := checkHTTP("onedrive", resp)
		_ = resp.Body.Close()
		return nil, err
	}
	return resp.Body, nil
}

func (o *OneDriveProvider) GetFileNonce(ctx context.Context, fileID string) ([crypt.FileNonceSize]byte, error) {
	return o.getNonce(ctx, fileID, o.DownloadRange)
}

func (o *OneDriveProvider) Rename(ctx context.Context, fileID, newName string) error {
	return o.patchItem(ctx, fileID, map[string]any{"name": newName})
}

func (o *OneDriveProvider) Move(ctx context.Context, fileID, newParentID string) error {
	return o.patchItem(ctx, fileID, map[string]any{"parentReference": map[string]string{"id": newParentID}})
}

func (o *OneDriveProvider) patchItem(ctx context.Context, fileID string, payload map[string]any) error {
	hc, err := o.httpClient(ctx)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(payload)
	u := graphBase + "/me/drive/items/" + url.PathEscape(fileID)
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
	o.InvalidateWalkCache()
	return checkHTTP("onedrive", resp)
}

func (o *OneDriveProvider) Trash(ctx context.Context, fileID string) error {
	return o.DeletePermanent(ctx, fileID)
}

func (o *OneDriveProvider) Restore(_ context.Context, _ string) error { return ErrNotSupported }

func (o *OneDriveProvider) DeletePermanent(ctx context.Context, fileID string) error {
	hc, err := o.httpClient(ctx)
	if err != nil {
		return err
	}
	u := graphBase + "/me/drive/items/" + url.PathEscape(fileID)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, u, nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	o.clearCaches()
	return checkHTTP("onedrive", resp)
}

func (o *OneDriveProvider) ListTrashed(_ context.Context) ([]drive.DriveFile, error) {
	return []drive.DriveFile{}, nil
}

func (o *OneDriveProvider) WalkVaultRecursive(ctx context.Context, rootID string, maxFiles int) ([]drive.VaultWalkEntry, int, error) {
	return o.walkParallel(ctx, rootID, maxFiles, o.ListChildren)
}
