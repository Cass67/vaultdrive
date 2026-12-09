package storage

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Cass67/vaultdrive/internal/config"
	"github.com/Cass67/vaultdrive/internal/crypt"
	"github.com/Cass67/vaultdrive/internal/drive"
)

// S3Provider implements storage.Provider for any S3-compatible object store
// (Cloudflare R2 10 GB free, Backblaze B2 10 GB free, Oracle Cloud Object Storage 20 GB free, MinIO, Wasabi).
// Object keys (relative to bucket) serve as DriveFile.ID; folder markers end with "/".
type S3Provider struct {
	locBase
	hc          *http.Client
	usageMu     sync.Mutex
	cachedUsage int64
	usageAt     time.Time
}

func (s *S3Provider) invalidateUsage() {
	s.usageMu.Lock()
	s.usageAt = time.Time{}
	s.usageMu.Unlock()
}

func NewS3Provider(store *config.Store, locID string) *S3Provider {
	return &S3Provider{
		locBase: newLocBase(store, locID),
		hc:      &http.Client{},
	}
}

func (s *S3Provider) Kind() string { return "s3" }

func (s *S3Provider) IsConnected() bool {
	cfg, ok := s.getCfg()
	return ok && cfg.Endpoint != "" && cfg.Bucket != "" && cfg.AccessKey != "" && cfg.SecretKey != ""
}

func (s *S3Provider) AuthURL(_ string) (string, error)               { return "", ErrNotSupported }
func (s *S3Provider) ExchangeCode(_ context.Context, _ string) error { return ErrNotSupported }
func (s *S3Provider) Disconnect() error {
	s.clearCaches()
	return s.updateCfg(func(l *config.LocationConfig) {
		l.AccessKey = ""
		l.SecretKey = ""
	})
}

func (s *S3Provider) basePrefix(cfg config.LocationConfig) string {
	p := strings.Trim(cfg.RootFolder, "/")
	if p == "" {
		return ""
	}
	return p + "/"
}

func (s *S3Provider) signAndDo(ctx context.Context, method, key string, query url.Values, body []byte, extraHeaders map[string]string) (*http.Response, error) {
	cfg, ok := s.getCfg()
	if !ok || !s.IsConnected() {
		return nil, ErrNotConnected
	}
	endpoint := strings.TrimRight(cfg.Endpoint, "/")
	if !strings.HasPrefix(endpoint, "http://") && !strings.HasPrefix(endpoint, "https://") {
		endpoint = "https://" + endpoint
	}
	region := cfg.Region
	if region == "" {
		region = "auto"
	}

	// Path-style S3 URL: {endpoint}/{bucket}/{key}
	escapedPath := "/" + url.PathEscape(cfg.Bucket)
	if key != "" {
		segs := strings.Split(strings.TrimPrefix(key, "/"), "/")
		for i, seg := range segs {
			segs[i] = url.PathEscape(seg)
		}
		escapedPath += "/" + strings.Join(segs, "/")
	}
	fullURL := endpoint + escapedPath
	if len(query) > 0 {
		fullURL += "?" + query.Encode()
	}

	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, bodyReader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.ContentLength = int64(len(body))
	}

	payloadHash := sha256Hex(body)
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")

	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}

	// Build canonical headers
	hdrKeys := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	hdrVals := map[string]string{
		"host":                 req.URL.Host,
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           amzDate,
	}
	for k, v := range extraHeaders {
		lk := strings.ToLower(k)
		if lk == "range" {
			continue
		}
		if _, exists := hdrVals[lk]; !exists {
			hdrKeys = append(hdrKeys, lk)
		}
		hdrVals[lk] = strings.TrimSpace(v)
	}
	sort.Strings(hdrKeys)
	var canonHdrs strings.Builder
	for _, k := range hdrKeys {
		canonHdrs.WriteString(k + ":" + hdrVals[k] + "\n")
	}
	signedHdrs := strings.Join(hdrKeys, ";")

	// Canonical query string (sorted)
	qKeys := make([]string, 0, len(query))
	for k := range query {
		qKeys = append(qKeys, k)
	}
	sort.Strings(qKeys)
	var canonQuery []string
	for _, k := range qKeys {
		for _, v := range query[k] {
			canonQuery = append(canonQuery, s3Encode(k)+"="+s3Encode(v))
		}
	}

	canonReq := strings.Join([]string{
		method,
		escapedPath,
		strings.Join(canonQuery, "&"),
		canonHdrs.String(),
		signedHdrs,
		payloadHash,
	}, "\n")

	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, region)
	strToSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + sha256Hex([]byte(canonReq))

	kDate := hmacSHA256([]byte("AWS4"+cfg.SecretKey), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(kSigning, strToSign))

	auth := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		cfg.AccessKey, scope, signedHdrs, sig)
	req.Header.Set("Authorization", auth)

	return s.hc.Do(req)
}

func (s *S3Provider) About(ctx context.Context) (*drive.DriveAbout, error) {
	cfg, _ := s.getCfg()
	s.usageMu.Lock()
	if !s.usageAt.IsZero() && time.Since(s.usageAt) < 60*time.Second {
		u := s.cachedUsage
		s.usageMu.Unlock()
		return &drive.DriveAbout{
			DisplayName:  cfg.Bucket,
			Email:        cfg.Endpoint,
			StorageUsage: u,
			StorageLimit: cfg.MaxBytes,
		}, nil
	}
	s.usageMu.Unlock()

	var total int64
	contToken := ""
	for {
		q := url.Values{}
		q.Set("list-type", "2")
		if contToken != "" {
			q.Set("continuation-token", contToken)
		}
		resp, err := s.signAndDo(ctx, http.MethodGet, "", q, nil, nil)
		if err != nil {
			return &drive.DriveAbout{
				DisplayName:  cfg.Bucket,
				Email:        cfg.Endpoint,
				StorageLimit: cfg.MaxBytes,
			}, nil
		}
		if err := checkHTTP("s3", resp); err != nil {
			_ = resp.Body.Close()
			return &drive.DriveAbout{
				DisplayName:  cfg.Bucket,
				Email:        cfg.Endpoint,
				StorageLimit: cfg.MaxBytes,
			}, nil
		}
		var out struct {
			Contents []struct {
				Size int64 `xml:"Size"`
			} `xml:"Contents"`
			IsTruncated           bool   `xml:"IsTruncated"`
			NextContinuationToken string `xml:"NextContinuationToken"`
		}
		err = xml.NewDecoder(resp.Body).Decode(&out)
		_ = resp.Body.Close()
		if err != nil {
			break
		}
		for _, c := range out.Contents {
			total += c.Size
		}
		if !out.IsTruncated || out.NextContinuationToken == "" {
			break
		}
		contToken = out.NextContinuationToken
	}

	s.usageMu.Lock()
	s.cachedUsage = total
	s.usageAt = time.Now()
	s.usageMu.Unlock()

	return &drive.DriveAbout{
		DisplayName:  cfg.Bucket,
		Email:        cfg.Endpoint,
		StorageUsage: total,
		StorageLimit: cfg.MaxBytes,
	}, nil
}

func (s *S3Provider) EnsureRootFolder(_ context.Context) (string, error) {
	cfg, ok := s.getCfg()
	if !ok {
		return "", ErrNotConnected
	}
	return s.basePrefix(cfg), nil
}

func (s *S3Provider) GetFile(ctx context.Context, fileID string) (*drive.DriveFile, error) {
	if strings.HasSuffix(fileID, "/") {
		return &drive.DriveFile{
			ID:       fileID,
			Name:     path.Base(strings.TrimSuffix(fileID, "/")),
			MimeType: drive.FolderMimeType,
		}, nil
	}
	resp, err := s.signAndDo(ctx, http.MethodHead, fileID, nil, nil, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkHTTP("s3", resp); err != nil {
		return nil, err
	}
	sz, _ := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	return &drive.DriveFile{
		ID:           fileID,
		Name:         path.Base(fileID),
		MimeType:     "application/octet-stream",
		Size:         sz,
		ModifiedTime: resp.Header.Get("Last-Modified"),
	}, nil
}

func (s *S3Provider) ListChildren(ctx context.Context, parentID string) ([]drive.DriveFile, error) {
	prefix := parentID
	switch prefix {
	case PlainRootID:
		prefix = ""
	case "root":
		var err error
		prefix, err = s.EnsureRootFolder(ctx)
		if err != nil {
			return nil, err
		}
	}
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}

	var all []drive.DriveFile
	seenDirs := map[string]bool{}
	contToken := ""
	for {
		q := url.Values{}
		q.Set("list-type", "2")
		q.Set("delimiter", "/")
		if prefix != "" {
			q.Set("prefix", prefix)
		}
		if contToken != "" {
			q.Set("continuation-token", contToken)
		}
		resp, err := s.signAndDo(ctx, http.MethodGet, "", q, nil, nil)
		if err != nil {
			return nil, err
		}
		if err := checkHTTP("s3", resp); err != nil {
			_ = resp.Body.Close()
			return nil, err
		}
		var out struct {
			Contents []struct {
				Key          string `xml:"Key"`
				Size         int64  `xml:"Size"`
				LastModified string `xml:"LastModified"`
			} `xml:"Contents"`
			CommonPrefixes []struct {
				Prefix string `xml:"Prefix"`
			} `xml:"CommonPrefixes"`
			IsTruncated           bool   `xml:"IsTruncated"`
			NextContinuationToken string `xml:"NextContinuationToken"`
		}
		err = xml.NewDecoder(resp.Body).Decode(&out)
		_ = resp.Body.Close()
		if err != nil {
			return nil, err
		}
		for _, cp := range out.CommonPrefixes {
			if cp.Prefix == prefix || seenDirs[cp.Prefix] {
				continue
			}
			seenDirs[cp.Prefix] = true
			name := strings.TrimSuffix(strings.TrimPrefix(cp.Prefix, prefix), "/")
			all = append(all, drive.DriveFile{
				ID:       cp.Prefix,
				Name:     name,
				MimeType: drive.FolderMimeType,
			})
		}
		for _, obj := range out.Contents {
			if obj.Key == prefix || strings.HasSuffix(obj.Key, "/") {
				continue
			}
			name := strings.TrimPrefix(obj.Key, prefix)
			all = append(all, drive.DriveFile{
				ID:           obj.Key,
				Name:         name,
				MimeType:     "application/octet-stream",
				Size:         obj.Size,
				ModifiedTime: obj.LastModified,
			})
		}
		if !out.IsTruncated || out.NextContinuationToken == "" {
			break
		}
		contToken = out.NextContinuationToken
	}
	return all, nil
}

func (s *S3Provider) FindChildByName(ctx context.Context, parentID, name string, isFolder bool) (*drive.DriveFile, error) {
	prefix := parentID
	if prefix == PlainRootID {
		prefix = ""
	}
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	key := prefix + name
	if isFolder {
		key += "/"
		return &drive.DriveFile{ID: key, Name: name, MimeType: drive.FolderMimeType}, nil
	}
	df, err := s.GetFile(ctx, key)
	if err != nil {
		return nil, nil
	}
	return df, nil
}

func (s *S3Provider) CreateFolder(ctx context.Context, parentID, name string) (*drive.DriveFile, error) {
	prefix := parentID
	switch prefix {
	case PlainRootID:
		prefix = ""
	case "root":
		var err error
		prefix, err = s.EnsureRootFolder(ctx)
		if err != nil {
			return nil, err
		}
	}
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	key := prefix + strings.Trim(name, "/") + "/"
	resp, err := s.signAndDo(ctx, http.MethodPut, key, nil, []byte{}, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkHTTP("s3", resp); err != nil {
		return nil, err
	}
	s.InvalidateWalkCache()
	s.invalidateUsage()
	return &drive.DriveFile{ID: key, Name: name, MimeType: drive.FolderMimeType}, nil
}

func (s *S3Provider) UploadFile(ctx context.Context, parentID, name string, content io.Reader, _ int64) (*drive.DriveFile, error) {
	prefix := parentID
	switch prefix {
	case PlainRootID:
		prefix = ""
	case "root":
		var err error
		prefix, err = s.EnsureRootFolder(ctx)
		if err != nil {
			return nil, err
		}
	}
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return s.putKey(ctx, prefix+name, content)
}

func (s *S3Provider) UpdateFileContent(ctx context.Context, fileID string, content io.Reader) (*drive.DriveFile, error) {
	s.clearCaches()
	return s.putKey(ctx, fileID, content)
}

func (s *S3Provider) putKey(ctx context.Context, key string, content io.Reader) (*drive.DriveFile, error) {
	data, err := io.ReadAll(content)
	if err != nil {
		return nil, err
	}
	resp, err := s.signAndDo(ctx, http.MethodPut, key, nil, data, map[string]string{
		"Content-Type": "application/octet-stream",
	})
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkHTTP("s3", resp); err != nil {
		return nil, err
	}
	s.InvalidateWalkCache()
	s.invalidateUsage()
	return &drive.DriveFile{
		ID:           key,
		Name:         path.Base(key),
		MimeType:     "application/octet-stream",
		Size:         int64(len(data)),
		ModifiedTime: time.Now().UTC().Format(time.RFC3339),
	}, nil
}

func (s *S3Provider) DownloadRange(ctx context.Context, fileID string, start, end int64) (io.ReadCloser, error) {
	hdrs := map[string]string{}
	if start >= 0 {
		if end >= start {
			hdrs["Range"] = fmt.Sprintf("bytes=%d-%d", start, end)
		} else {
			hdrs["Range"] = fmt.Sprintf("bytes=%d-", start)
		}
	}
	resp, err := s.signAndDo(ctx, http.MethodGet, fileID, nil, nil, hdrs)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		err := checkHTTP("s3", resp)
		_ = resp.Body.Close()
		return nil, err
	}
	return resp.Body, nil
}

func (s *S3Provider) GetFileNonce(ctx context.Context, fileID string) ([crypt.FileNonceSize]byte, error) {
	return s.getNonce(ctx, fileID, s.DownloadRange)
}

func (s *S3Provider) Rename(ctx context.Context, fileID, newName string) error {
	if strings.HasSuffix(fileID, "/") {
		return errors.New("renaming S3 virtual folders is not supported")
	}
	dir := path.Dir(fileID)
	dst := newName
	if dir != "." && dir != "/" {
		dst = dir + "/" + newName
	}
	return s.copyAndDelete(ctx, fileID, dst)
}

func (s *S3Provider) Move(ctx context.Context, fileID, newParentID string) error {
	if strings.HasSuffix(fileID, "/") {
		return errors.New("moving S3 virtual folders is not supported")
	}
	prefix := newParentID
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return s.copyAndDelete(ctx, fileID, prefix+path.Base(fileID))
}

func (s *S3Provider) copyAndDelete(ctx context.Context, srcKey, dstKey string) error {
	cfg, _ := s.getCfg()
	copySrc := "/" + url.PathEscape(cfg.Bucket) + "/" + strings.ReplaceAll(url.PathEscape(srcKey), "%2F", "/")
	resp, err := s.signAndDo(ctx, http.MethodPut, dstKey, nil, []byte{}, map[string]string{
		"x-amz-copy-source": copySrc,
	})
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if err := checkHTTP("s3", resp); err != nil {
		return err
	}
	return s.DeletePermanent(ctx, srcKey)
}

func (s *S3Provider) Trash(ctx context.Context, fileID string) error {
	return s.DeletePermanent(ctx, fileID)
}

func (s *S3Provider) Restore(_ context.Context, _ string) error { return ErrNotSupported }

func (s *S3Provider) DeletePermanent(ctx context.Context, fileID string) error {
	resp, err := s.signAndDo(ctx, http.MethodDelete, fileID, nil, nil, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	s.clearCaches()
	s.invalidateUsage()
	return checkHTTP("s3", resp)
}

func (s *S3Provider) ListTrashed(_ context.Context) ([]drive.DriveFile, error) {
	return []drive.DriveFile{}, nil
}

func (s *S3Provider) WalkVaultRecursive(ctx context.Context, rootID string, maxFiles int) ([]drive.VaultWalkEntry, int, error) {
	return s.walkParallel(ctx, rootID, maxFiles, s.ListChildren)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

func s3Encode(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}
