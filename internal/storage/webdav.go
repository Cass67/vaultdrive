package storage

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/Cass67/vaultdrive/internal/config"
	"github.com/Cass67/vaultdrive/internal/crypt"
	"github.com/Cass67/vaultdrive/internal/drive"
)

// WebDAVProvider implements storage.Provider for any WebDAV cloud
// (Koofr 10 GB free, InfiniCLOUD 20 GB free, Nextcloud, OwnCloud, pCloud, Box).
type WebDAVProvider struct {
	locBase
	hc *http.Client
}

func NewWebDAVProvider(store *config.Store, locID string) *WebDAVProvider {
	return &WebDAVProvider{
		locBase: newLocBase(store, locID),
		hc:      &http.Client{},
	}
}

func (w *WebDAVProvider) Kind() string { return "webdav" }

func (w *WebDAVProvider) IsConnected() bool {
	cfg, ok := w.getCfg()
	return ok && cfg.Endpoint != "" && cfg.Username != ""
}

func (w *WebDAVProvider) AuthURL(_ string) (string, error)               { return "", ErrNotSupported }
func (w *WebDAVProvider) ExchangeCode(_ context.Context, _ string) error { return ErrNotSupported }
func (w *WebDAVProvider) Disconnect() error {
	w.clearCaches()
	return w.updateCfg(func(l *config.LocationConfig) {
		l.Username = ""
		l.Password = ""
	})
}

func (w *WebDAVProvider) buildURL(relPath string) (string, config.LocationConfig, error) {
	cfg, ok := w.getCfg()
	if !ok || !w.IsConnected() {
		return "", cfg, ErrNotConnected
	}
	base := strings.TrimRight(cfg.Endpoint, "/")
	clean := strings.TrimLeft(relPath, "/")
	if clean == "" {
		return base + "/", cfg, nil
	}
	segs := strings.Split(clean, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return base + "/" + strings.Join(segs, "/"), cfg, nil
}

func (w *WebDAVProvider) do(ctx context.Context, method, relPath string, body io.Reader, headers map[string]string) (*http.Response, error) {
	u, cfg, err := w.buildURL(relPath)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth(cfg.Username, cfg.Password)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return w.hc.Do(req)
}

func (w *WebDAVProvider) About(_ context.Context) (*drive.DriveAbout, error) {
	cfg, _ := w.getCfg()
	return &drive.DriveAbout{
		Email:       cfg.Username,
		DisplayName: cfg.Name,
	}, nil
}

func (w *WebDAVProvider) EnsureRootFolder(ctx context.Context) (string, error) {
	cfg, ok := w.getCfg()
	if !ok {
		return "", ErrNotConnected
	}
	root := strings.Trim(cfg.RootFolder, "/")
	if root == "" {
		if cfg.Plain {
			return "", nil
		}
		root = "VaultDrive"
	}
	resp, err := w.do(ctx, "MKCOL", root+"/", nil, nil)
	if err == nil {
		_ = resp.Body.Close()
	}
	return root, nil
}

func (w *WebDAVProvider) GetFile(ctx context.Context, fileID string) (*drive.DriveFile, error) {
	resp, err := w.do(ctx, http.MethodHead, fileID, nil, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkHTTP("webdav", resp); err != nil {
		return nil, err
	}
	sz, _ := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	mime := "application/octet-stream"
	if strings.HasSuffix(fileID, "/") {
		mime = drive.FolderMimeType
	}
	return &drive.DriveFile{
		ID:           strings.TrimSuffix(fileID, "/"),
		Name:         path.Base(strings.TrimSuffix(fileID, "/")),
		MimeType:     mime,
		Size:         sz,
		ModifiedTime: resp.Header.Get("Last-Modified"),
	}, nil
}

func (w *WebDAVProvider) ListChildren(ctx context.Context, parentID string) ([]drive.DriveFile, error) {
	switch parentID {
	case PlainRootID:
		parentID = ""
	case "", "root":
		var err error
		parentID, err = w.EnsureRootFolder(ctx)
		if err != nil {
			return nil, err
		}
	}
	parentClean := strings.Trim(parentID, "/")
	resp, err := w.do(ctx, "PROPFIND", parentClean+"/", nil, map[string]string{
		"Depth": "1",
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusMultiStatus && resp.StatusCode != http.StatusOK {
		return nil, checkHTTP("webdav", resp)
	}

	var ms struct {
		Responses []struct {
			Href     string `xml:"href"`
			Propstat []struct {
				Prop struct {
					ContentLength string `xml:"getcontentlength"`
					LastModified  string `xml:"getlastmodified"`
					ResourceType  struct {
						Collection *struct{} `xml:"collection"`
					} `xml:"resourcetype"`
				} `xml:"prop"`
			} `xml:"propstat"`
		} `xml:"response"`
	}
	if err := xml.NewDecoder(resp.Body).Decode(&ms); err != nil {
		return nil, err
	}

	cfg, _ := w.getCfg()
	baseURL, _ := url.Parse(strings.TrimRight(cfg.Endpoint, "/"))
	basePath := strings.TrimRight(baseURL.Path, "/")

	var out []drive.DriveFile
	for _, r := range ms.Responses {
		u, err := url.Parse(r.Href)
		if err != nil {
			continue
		}
		p, _ := url.PathUnescape(u.Path)
		rel := strings.Trim(strings.TrimPrefix(p, basePath), "/")
		if rel == "" || rel == parentClean {
			continue
		}
		isFolder := strings.HasSuffix(r.Href, "/")
		var sz int64
		var mod string
		if len(r.Propstat) > 0 {
			pr := r.Propstat[0].Prop
			if pr.ResourceType.Collection != nil {
				isFolder = true
			}
			sz, _ = strconv.ParseInt(strings.TrimSpace(pr.ContentLength), 10, 64)
			mod = pr.LastModified
		}
		mime := "application/octet-stream"
		if isFolder {
			mime = drive.FolderMimeType
		}
		out = append(out, drive.DriveFile{
			ID:           rel,
			Name:         path.Base(rel),
			MimeType:     mime,
			Size:         sz,
			ModifiedTime: mod,
		})
	}
	return out, nil
}

func (w *WebDAVProvider) FindChildByName(ctx context.Context, parentID, name string, isFolder bool) (*drive.DriveFile, error) {
	children, err := w.ListChildren(ctx, parentID)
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

func (w *WebDAVProvider) CreateFolder(ctx context.Context, parentID, name string) (*drive.DriveFile, error) {
	if parentID == "" || parentID == "root" {
		var err error
		parentID, err = w.EnsureRootFolder(ctx)
		if err != nil {
			return nil, err
		}
	}
	rel := path.Join(parentID, name)
	resp, err := w.do(ctx, "MKCOL", rel+"/", nil, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkHTTP("webdav", resp); err != nil {
		return nil, err
	}
	w.InvalidateWalkCache()
	return &drive.DriveFile{ID: rel, Name: name, MimeType: drive.FolderMimeType}, nil
}

func (w *WebDAVProvider) UploadFile(ctx context.Context, parentID, name string, content io.Reader, _ int64) (*drive.DriveFile, error) {
	if parentID == "" || parentID == "root" {
		var err error
		parentID, err = w.EnsureRootFolder(ctx)
		if err != nil {
			return nil, err
		}
	}
	return w.putFile(ctx, path.Join(parentID, name), content)
}

func (w *WebDAVProvider) UpdateFileContent(ctx context.Context, fileID string, content io.Reader) (*drive.DriveFile, error) {
	w.clearCaches()
	return w.putFile(ctx, fileID, content)
}

func (w *WebDAVProvider) putFile(ctx context.Context, relPath string, content io.Reader) (*drive.DriveFile, error) {
	resp, err := w.do(ctx, http.MethodPut, relPath, content, map[string]string{
		"Content-Type": "application/octet-stream",
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkHTTP("webdav", resp); err != nil {
		return nil, err
	}
	w.InvalidateWalkCache()
	return w.GetFile(ctx, relPath)
}

func (w *WebDAVProvider) DownloadRange(ctx context.Context, fileID string, start, end int64) (io.ReadCloser, error) {
	hdrs := map[string]string{}
	if start >= 0 {
		if end >= start {
			hdrs["Range"] = fmt.Sprintf("bytes=%d-%d", start, end)
		} else {
			hdrs["Range"] = fmt.Sprintf("bytes=%d-", start)
		}
	}
	resp, err := w.do(ctx, http.MethodGet, fileID, nil, hdrs)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		err := checkHTTP("webdav", resp)
		_ = resp.Body.Close()
		return nil, err
	}
	return resp.Body, nil
}

func (w *WebDAVProvider) GetFileNonce(ctx context.Context, fileID string) ([crypt.FileNonceSize]byte, error) {
	return w.getNonce(ctx, fileID, w.DownloadRange)
}

func (w *WebDAVProvider) Rename(ctx context.Context, fileID, newName string) error {
	return w.movePath(ctx, fileID, path.Join(path.Dir(fileID), newName))
}

func (w *WebDAVProvider) Move(ctx context.Context, fileID, newParentID string) error {
	return w.movePath(ctx, fileID, path.Join(newParentID, path.Base(fileID)))
}

func (w *WebDAVProvider) movePath(ctx context.Context, srcRel, dstRel string) error {
	dstURL, _, err := w.buildURL(dstRel)
	if err != nil {
		return err
	}
	resp, err := w.do(ctx, "MOVE", srcRel, nil, map[string]string{
		"Destination": dstURL,
		"Overwrite":   "T",
	})
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	w.InvalidateWalkCache()
	return checkHTTP("webdav", resp)
}

func (w *WebDAVProvider) Trash(ctx context.Context, fileID string) error {
	return w.DeletePermanent(ctx, fileID)
}

func (w *WebDAVProvider) Restore(_ context.Context, _ string) error { return ErrNotSupported }

func (w *WebDAVProvider) DeletePermanent(ctx context.Context, fileID string) error {
	resp, err := w.do(ctx, http.MethodDelete, fileID, nil, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	w.clearCaches()
	return checkHTTP("webdav", resp)
}

func (w *WebDAVProvider) ListTrashed(_ context.Context) ([]drive.DriveFile, error) {
	return []drive.DriveFile{}, nil
}

func (w *WebDAVProvider) WalkVaultRecursive(ctx context.Context, rootID string, maxFiles int) ([]drive.VaultWalkEntry, int, error) {
	return w.walkParallel(ctx, rootID, maxFiles, w.ListChildren)
}
