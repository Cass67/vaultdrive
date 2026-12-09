package api

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Cass67/vaultdrive/internal/config"
	"github.com/Cass67/vaultdrive/internal/crypt"
	"github.com/Cass67/vaultdrive/internal/drive"
	"github.com/Cass67/vaultdrive/internal/storage"
)

// uploadSession streams chunked browser uploads (e.g. 32 MiB chunks through Cloudflare Tunnel)
// directly into rclone crypt -> Google Drive with zero temp disk usage.
type uploadSession struct {
	mu       sync.Mutex
	pw       *io.PipeWriter
	doneCh   chan struct{}
	result   *VaultItem
	err      error
	filename string
}

// VaultItem is the decrypted representation of a file or folder returned to the web/mobile client.
type VaultItem struct {
	ID            string `json:"id"`
	LocationID    string `json:"locationId,omitempty"`
	LocationName  string `json:"locationName,omitempty"`
	Name          string `json:"name"`
	Path          string `json:"path,omitempty"`
	IsFolder      bool   `json:"isFolder"`
	Size          int64  `json:"size"`
	EncryptedSize int64  `json:"encryptedSize"`
	MimeType      string `json:"mimeType"`
	Category      string `json:"category"` // folder, video, audio, image, pdf, text, archive, other
	ModifiedTime  string `json:"modifiedTime"`
	Encrypted     bool   `json:"encrypted"`
}

func (s *Server) requireReady(w http.ResponseWriter, r *http.Request) (*crypt.Cipher, bool) {
	if len(s.mesh.Connected()) == 0 {
		writeError(w, http.StatusUnauthorized, "no storage provider is connected")
		return nil, false
	}
	c := s.getCipher()
	if c == nil || !s.sec.hasValidSession(r) {
		writeError(w, http.StatusLocked, "vault is locked")
		return nil, false
	}
	return c, true
}

func (s *Server) requireProvider(w http.ResponseWriter, r *http.Request) (*crypt.Cipher, storage.Provider, bool) {
	c, ok := s.requireReady(w, r)
	if !ok {
		return nil, nil, false
	}
	prov, _, found := s.providerFor(r)
	if !found || !prov.IsConnected() {
		writeError(w, http.StatusBadRequest, "requested storage location is not connected")
		return nil, nil, false
	}
	return c, prov, true
}

func (s *Server) isPlainReq(r *http.Request, locID string) bool {
	return s.mesh.IsPlain(locID) || r.URL.Query().Get("plain") == "1"
}

func (s *Server) resolveRootParent(ctx context.Context, prov storage.Provider, parentID string, plain bool) (string, error) {
	if parentID != "" && parentID != "root" {
		return parentID, nil
	}
	if plain {
		return storage.PlainRootID, nil
	}
	return prov.EnsureRootFolder(ctx)
}

func (s *Server) handleListFiles(w http.ResponseWriter, r *http.Request) {
	c, ok := s.requireReady(w, r)
	if !ok {
		return
	}

	parentID := strings.TrimSpace(r.URL.Query().Get("parentId"))
	searchQ := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	view := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("view")))
	globalSearch := r.URL.Query().Get("global") == "1"
	if r.URL.Query().Get("refresh") == "1" {
		for _, p := range s.mesh.Connected() {
			p.InvalidateWalkCache()
		}
	}

	if (view != "" && view != "drive") || (globalSearch && searchQ != "") {
		filterView := view
		if filterView == "drive" {
			filterView = ""
		}
		var allItems []VaultItem
		for _, prov := range s.mesh.Connected() {
			plain := s.isPlainReq(r, prov.ID())
			rootID, err := s.resolveRootParent(r.Context(), prov, "root", plain)
			if err != nil {
				continue
			}
			entries, _, err := prov.WalkVaultRecursive(r.Context(), rootID, 2000)
			if err != nil {
				continue
			}
			items := s.decryptWalkEntries(c, entries, searchQ, filterView, plain)
			for i := range items {
				items[i].LocationID = prov.ID()
				items[i].LocationName = prov.Name()
			}
			allItems = append(allItems, items...)
		}
		sort.Slice(allItems, func(i, j int) bool {
			return allItems[i].ModifiedTime > allItems[j].ModifiedTime
		})
		if view == "recent" && len(allItems) > 100 {
			allItems = allItems[:100]
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"parentId": "root",
			"view":     view,
			"global":   globalSearch,
			"items":    allItems,
		})
		return
	}

	prov, locID, found := s.providerFor(r)
	if !found || !prov.IsConnected() {
		writeError(w, http.StatusBadRequest, "requested storage location is not connected")
		return
	}

	plain := s.isPlainReq(r, locID)
	var err error
	parentID, err = s.resolveRootParent(r.Context(), prov, parentID, plain)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	rawFiles, err := prov.ListChildren(r.Context(), parentID)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	items := s.decryptDriveItems(c, rawFiles, searchQ, "", plain)
	for i := range items {
		items[i].LocationID = locID
		items[i].LocationName = prov.Name()
	}

	sort.Slice(items, func(i, j int) bool {
		if items[i].IsFolder != items[j].IsFolder {
			return items[i].IsFolder
		}
		return strings.ToLower(items[i].Name) < strings.ToLower(items[j].Name)
	})

	writeJSON(w, http.StatusOK, map[string]any{
		"parentId":   parentID,
		"locationId": locID,
		"items":      items,
	})
}

func (s *Server) decryptDriveItems(c *crypt.Cipher, rawFiles []drive.DriveFile, searchQ, viewFilter string, plain bool) []VaultItem {
	items := make([]VaultItem, 0, len(rawFiles))
	for _, rf := range rawFiles {
		name := rf.Name
		encrypted := !plain
		if !plain && c.NameMode() == crypt.NameModeStandard {
			if dec, err := c.DecryptSegment(rf.Name); err == nil {
				name = dec
			} else {
				encrypted = false
			}
		}

		if searchQ != "" && !strings.Contains(strings.ToLower(name), searchQ) {
			continue
		}

		item := VaultItem{
			ID:            rf.ID,
			Name:          name,
			IsFolder:      rf.IsFolder(),
			EncryptedSize: rf.Size,
			ModifiedTime:  rf.ModifiedTime,
			Encrypted:     encrypted,
		}

		if rf.IsFolder() {
			item.Category = "folder"
			item.MimeType = drive.FolderMimeType
		} else {
			if plain {
				item.Size = rf.Size
			} else if plainSz, err := crypt.DecryptedSize(rf.Size); err == nil {
				item.Size = plainSz
			} else {
				item.Size = rf.Size
				item.Encrypted = false
			}
			item.MimeType, item.Category = detectMimeAndCategory(name)
		}

		switch viewFilter {
		case "videos":
			if item.Category != "video" {
				continue
			}
		case "photos":
			if item.Category != "image" {
				continue
			}
		case "audio":
			if item.Category != "audio" {
				continue
			}
		}

		items = append(items, item)
	}
	return items
}

func (s *Server) decryptWalkEntries(c *crypt.Cipher, entries []drive.VaultWalkEntry, searchQ, viewFilter string, plain bool) []VaultItem {
	raw := make([]drive.DriveFile, len(entries))
	paths := make(map[string]string, len(entries))
	for i, e := range entries {
		raw[i] = e.File
		if len(e.EncParentNames) > 0 {
			parts := make([]string, len(e.EncParentNames))
			for j, seg := range e.EncParentNames {
				if !plain && c.NameMode() == crypt.NameModeStandard {
					if dec, err := c.DecryptSegment(seg); err == nil {
						parts[j] = dec
					} else {
						parts[j] = seg
					}
				} else {
					parts[j] = seg
				}
			}
			paths[e.File.ID] = strings.Join(parts, "/")
		}
	}
	items := s.decryptDriveItems(c, raw, searchQ, viewFilter, plain)
	for i := range items {
		items[i].Path = paths[items[i].ID]
	}
	return items
}

func (s *Server) handleCreateFolder(w http.ResponseWriter, r *http.Request) {
	c, prov, ok := s.requireProvider(w, r)
	if !ok {
		return
	}
	var body struct {
		ParentID string `json:"parentId"`
		Name     string `json:"name"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	body.Name = strings.TrimSpace(body.Name)
	if body.Name == "" {
		writeError(w, http.StatusBadRequest, "folder name is required")
		return
	}
	plain := s.isPlainReq(r, prov.ID())
	var err error
	body.ParentID, err = s.resolveRootParent(r.Context(), prov, body.ParentID, plain)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	targetName := body.Name
	if !plain {
		targetName = c.EncryptSegment(body.Name)
	}
	created, err := prov.CreateFolder(r.Context(), body.ParentID, targetName)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, VaultItem{
		ID:           created.ID,
		Name:         body.Name,
		IsFolder:     true,
		Category:     "folder",
		MimeType:     drive.FolderMimeType,
		ModifiedTime: created.ModifiedTime,
		Encrypted:    true,
	})
}

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	c, prov, ok := s.requireProvider(w, r)
	if !ok {
		return
	}

	plain := s.isPlainReq(r, prov.ID())
	parentID := strings.TrimSpace(r.URL.Query().Get("parentId"))
	if r.ContentLength > 0 {
		needBytes := r.ContentLength
		if !plain {
			needBytes = crypt.EncryptedSize(r.ContentLength)
		}
		if err := s.mesh.CheckQuota(r.Context(), prov.ID(), needBytes); err != nil {
			writeError(w, http.StatusRequestEntityTooLarge, err.Error())
			return
		}
	}
	var err error
	parentID, err = s.resolveRootParent(r.Context(), prov, parentID, plain)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "expected multipart/form-data upload")
		return
	}

	var uploaded []VaultItem
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("read multipart: %v", err))
			return
		}
		filename := part.FileName()
		if filename == "" {
			_ = part.Close()
			continue
		}

		var uploadReader io.Reader = part
		targetName := filename
		if !plain {
			encReader, err := c.EncryptReader(part)
			if err != nil {
				_ = part.Close()
				writeError(w, http.StatusInternalServerError, err.Error())
				return
			}
			uploadReader = encReader
			targetName = c.EncryptSegment(filename)
		}

		df, err := prov.UploadFile(r.Context(), parentID, targetName, uploadReader, -1)
		_ = part.Close()
		if err != nil {
			writeError(w, http.StatusBadGateway, fmt.Sprintf("upload %s: %v", filename, err))
			return
		}

		plainSize := df.Size
		if !plain {
			plainSize, _ = crypt.DecryptedSize(df.Size)
		}
		mimeType, cat := detectMimeAndCategory(filename)
		uploaded = append(uploaded, VaultItem{
			ID:            df.ID,
			Name:          filename,
			IsFolder:      false,
			Size:          plainSize,
			EncryptedSize: df.Size,
			MimeType:      mimeType,
			Category:      cat,
			ModifiedTime:  df.ModifiedTime,
			Encrypted:     !plain,
		})
	}

	writeJSON(w, http.StatusCreated, map[string]any{"uploaded": uploaded})
}

func (s *Server) handleUploadSessionStart(w http.ResponseWriter, r *http.Request) {
	c, prov, ok := s.requireProvider(w, r)
	if !ok {
		return
	}
	var body struct {
		ParentID string `json:"parentId"`
		Filename string `json:"filename"`
		Size     int64  `json:"size"`
	}
	if err := decodeJSON(r, &body); err != nil || strings.TrimSpace(body.Filename) == "" {
		writeError(w, http.StatusBadRequest, "filename is required")
		return
	}
	plain := s.isPlainReq(r, prov.ID())
	if body.Size > 0 {
		needBytes := body.Size
		if !plain {
			needBytes = crypt.EncryptedSize(body.Size)
		}
		if err := s.mesh.CheckQuota(r.Context(), prov.ID(), needBytes); err != nil {
			writeError(w, http.StatusRequestEntityTooLarge, err.Error())
			return
		}
	}
	parentID, err := s.resolveRootParent(r.Context(), prov, strings.TrimSpace(body.ParentID), plain)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	pr, pw := io.Pipe()
	var uploadReader io.Reader = pr
	if !plain {
		encReader, err := c.EncryptReader(pr)
		if err != nil {
			_ = pr.Close()
			_ = pw.Close()
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		uploadReader = encReader
	}

	b := make([]byte, 16)
	_, _ = rand.Read(b)
	uploadID := hex.EncodeToString(b)

	sess := &uploadSession{
		pw:       pw,
		doneCh:   make(chan struct{}),
		filename: body.Filename,
	}

	s.mu.Lock()
	s.uploads[uploadID] = sess
	s.mu.Unlock()

	targetName := body.Filename
	expectedSize := body.Size
	if !plain {
		targetName = c.EncryptSegment(body.Filename)
		if body.Size >= 0 {
			expectedSize = crypt.EncryptedSize(body.Size)
		} else {
			expectedSize = -1
		}
	}

	go func() {
		defer close(sess.doneCh)
		df, err := prov.UploadFile(context.Background(), parentID, targetName, uploadReader, expectedSize)
		if err != nil {
			sess.err = err
			_ = pr.CloseWithError(err)
			return
		}
		plainSize := df.Size
		if !plain {
			plainSize, _ = crypt.DecryptedSize(df.Size)
		}
		mimeType, cat := detectMimeAndCategory(body.Filename)
		sess.result = &VaultItem{
			ID:            df.ID,
			Name:          body.Filename,
			IsFolder:      false,
			Size:          plainSize,
			EncryptedSize: df.Size,
			MimeType:      mimeType,
			Category:      cat,
			ModifiedTime:  df.ModifiedTime,
			Encrypted:     !plain,
		}
	}()

	writeJSON(w, http.StatusCreated, map[string]string{"uploadId": uploadID})
}

func (s *Server) handleUploadSessionChunk(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireReady(w, r); !ok {
		return
	}
	id := r.PathValue("id")
	s.mu.RLock()
	sess := s.uploads[id]
	s.mu.RUnlock()
	if sess == nil {
		writeError(w, http.StatusNotFound, "upload session not found")
		return
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()
	if _, err := io.Copy(sess.pw, r.Body); err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("write chunk: %v", err))
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleUploadSessionFinish(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireReady(w, r); !ok {
		return
	}
	id := r.PathValue("id")
	s.mu.Lock()
	sess := s.uploads[id]
	delete(s.uploads, id)
	s.mu.Unlock()
	if sess == nil {
		writeError(w, http.StatusNotFound, "upload session not found")
		return
	}

	sess.mu.Lock()
	_ = sess.pw.Close()
	sess.mu.Unlock()

	<-sess.doneCh
	if sess.err != nil {
		writeError(w, http.StatusBadGateway, sess.err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, sess.result)
}

// handleStreamFile serves decrypted files with full HTTP 206 Partial Content seeking!
func (s *Server) handleStreamFile(w http.ResponseWriter, r *http.Request) {
	c, prov, ok := s.requireProvider(w, r)
	if !ok {
		return
	}
	fileID := r.PathValue("id")
	if fileID == "" {
		writeError(w, http.StatusBadRequest, "missing file id")
		return
	}

	meta, err := prov.GetFile(r.Context(), fileID)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if meta.IsFolder() {
		writeError(w, http.StatusBadRequest, "cannot stream a folder")
		return
	}

	plain := s.isPlainReq(r, prov.ID())
	plainName := meta.Name
	if !plain && c.NameMode() == crypt.NameModeStandard {
		if dec, err := c.DecryptSegment(meta.Name); err == nil {
			plainName = dec
		}
	}

	plainSize := meta.Size
	if !plain {
		var decErr error
		plainSize, decErr = crypt.DecryptedSize(meta.Size)
		if decErr != nil {
			writeError(w, http.StatusUnprocessableEntity, "file is not a valid rclone-encrypted file")
			return
		}
	}

	mimeType, _ := detectMimeAndCategory(plainName)
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("Accept-Ranges", "bytes")
	if r.URL.Query().Get("download") == "1" {
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": plainName}))
	} else {
		w.Header().Set("Content-Disposition", mime.FormatMediaType("inline", map[string]string{"filename": plainName}))
	}

	if plainSize == 0 {
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusOK)
		return
	}

	// Parse optional Range header
	start, end := int64(0), plainSize-1
	isRange := false
	if rangeHdr := r.Header.Get("Range"); rangeHdr != "" {
		sVal, eVal, ok := parseSingleRange(rangeHdr, plainSize)
		if !ok {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", plainSize))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		start, end = sVal, eVal
		isRange = true
	}

	if plain {
		rawStream, err := prov.DownloadRange(r.Context(), fileID, start, end)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		defer func() { _ = rawStream.Close() }()
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		if isRange {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, plainSize))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.WriteHeader(http.StatusOK)
		}
		_, _ = io.Copy(w, rawStream)
		return
	}

	nonce, err := prov.GetFileNonce(r.Context(), fileID)
	if err != nil {
		writeError(w, http.StatusBadGateway, fmt.Sprintf("read encryption header: %v", err))
		return
	}

	plan, err := crypt.PlanRange(start, end, meta.Size)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	encStream, err := prov.DownloadRange(r.Context(), fileID, plan.EncStart, plan.EncEnd)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	defer func() { _ = encStream.Close() }()

	w.Header().Set("Content-Length", strconv.FormatInt(plan.PlainLength, 10))
	if isRange {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, plainSize))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}

	decReader := c.DecryptRangeReader(nonce, plan, encStream)
	_, _ = io.Copy(w, decReader)
}

func (s *Server) handleRenameFile(w http.ResponseWriter, r *http.Request) {
	c, prov, ok := s.requireProvider(w, r)
	if !ok {
		return
	}
	fileID := r.PathValue("id")
	var body struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &body); err != nil || strings.TrimSpace(body.Name) == "" {
		writeError(w, http.StatusBadRequest, "new name is required")
		return
	}
	targetName := strings.TrimSpace(body.Name)
	if !s.isPlainReq(r, prov.ID()) {
		targetName = c.EncryptSegment(targetName)
	}
	if err := prov.Rename(r.Context(), fileID, targetName); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleDeleteFile(w http.ResponseWriter, r *http.Request) {
	_, prov, ok := s.requireProvider(w, r)
	if !ok {
		return
	}
	fileID := r.PathValue("id")
	if err := prov.Trash(r.Context(), fileID); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleMoveFile(w http.ResponseWriter, r *http.Request) {
	_, prov, ok := s.requireProvider(w, r)
	if !ok {
		return
	}
	fileID := r.PathValue("id")
	var body struct {
		NewParentID string `json:"newParentId"`
	}
	if err := decodeJSON(r, &body); err != nil || strings.TrimSpace(body.NewParentID) == "" {
		writeError(w, http.StatusBadRequest, "newParentId is required")
		return
	}
	dest := strings.TrimSpace(body.NewParentID)
	if dest == "root" {
		rootID, err := prov.EnsureRootFolder(r.Context())
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		dest = rootID
	}
	if fileID == dest {
		writeError(w, http.StatusBadRequest, "cannot move a folder into itself")
		return
	}
	if err := prov.Move(r.Context(), fileID, dest); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleListTrash(w http.ResponseWriter, r *http.Request) {
	c, prov, ok := s.requireProvider(w, r)
	if !ok {
		return
	}
	rawFiles, err := prov.ListTrashed(r.Context())
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	// Only show items that decrypt cleanly as vault items (when standard name encryption is on)
	all := s.decryptDriveItems(c, rawFiles, "", "", s.mesh.IsPlain(prov.ID()))
	items := make([]VaultItem, 0, len(all))
	for _, it := range all {
		if c.NameMode() == crypt.NameModeStandard && !it.Encrypted {
			continue
		}
		items = append(items, it)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleRestoreTrash(w http.ResponseWriter, r *http.Request) {
	_, prov, ok := s.requireProvider(w, r)
	if !ok {
		return
	}
	fileID := r.PathValue("id")
	if err := prov.Restore(r.Context(), fileID); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleDeleteTrashPermanent(w http.ResponseWriter, r *http.Request) {
	_, prov, ok := s.requireProvider(w, r)
	if !ok {
		return
	}
	fileID := r.PathValue("id")
	if err := prov.DeletePermanent(r.Context(), fileID); err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

var srtTimeRe = regexp.MustCompile(`(\d{2}:\d{2}:\d{2}),(\d{3})`)

// handleSubtitles decrypts an .srt or .vtt file and serves it as WebVTT for HTML5 <video>.
func (s *Server) handleSubtitles(w http.ResponseWriter, r *http.Request) {
	c, prov, ok := s.requireProvider(w, r)
	if !ok {
		return
	}
	fileID := r.PathValue("id")
	encStream, err := prov.DownloadRange(r.Context(), fileID, 0, -1)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	defer func() { _ = encStream.Close() }()

	plainBytes, err := io.ReadAll(io.LimitReader(c.DecryptReader(encStream), 4<<20))
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, "failed to decrypt subtitle file")
		return
	}
	text := strings.TrimPrefix(string(plainBytes), "\xef\xbb\xbf")
	text = strings.ReplaceAll(text, "\r\n", "\n")
	if !strings.HasPrefix(strings.TrimSpace(text), "WEBVTT") {
		text = "WEBVTT\n\n" + srtTimeRe.ReplaceAllString(text, "$1.$2")
	}
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, strings.NewReader(text))
}

// handleEnsureFolderPath creates nested encrypted subfolders under parentId (for folder uploads).
func (s *Server) handleEnsureFolderPath(w http.ResponseWriter, r *http.Request) {
	c, prov, ok := s.requireProvider(w, r)
	if !ok {
		return
	}
	var body struct {
		ParentID string `json:"parentId"`
		Path     string `json:"path"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	curID := strings.TrimSpace(body.ParentID)
	plain := s.isPlainReq(r, prov.ID())
	var err error
	curID, err = s.resolveRootParent(r.Context(), prov, curID, plain)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	for _, seg := range strings.Split(body.Path, "/") {
		seg = strings.TrimSpace(seg)
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		targetName := seg
		if !plain {
			targetName = c.EncryptSegment(seg)
		}
		existing, err := prov.FindChildByName(r.Context(), curID, targetName, true)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		if existing != nil {
			curID = existing.ID
		} else {
			created, err := prov.CreateFolder(r.Context(), curID, targetName)
			if err != nil {
				writeError(w, http.StatusBadGateway, err.Error())
				return
			}
			curID = created.ID
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"folderId": curID})
}

// handleDownloadZip streams multiple decrypted files/folders directly into a .zip response (zero temp disk).
func (s *Server) handleDownloadZip(w http.ResponseWriter, r *http.Request) {
	c, prov, ok := s.requireProvider(w, r)
	if !ok {
		return
	}
	var body struct {
		IDs []string `json:"ids"`
	}
	if err := decodeJSON(r, &body); err != nil || len(body.IDs) == 0 {
		writeError(w, http.StatusBadRequest, "ids array is required")
		return
	}

	filename := fmt.Sprintf("vaultdrive-%s.zip", time.Now().Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	zw := zip.NewWriter(w)
	defer func() { _ = zw.Close() }()

	usedNames := map[string]int{}
	uniqueZipPath := func(p string) string {
		if n := usedNames[p]; n == 0 {
			usedNames[p] = 1
			return p
		}
		usedNames[p]++
		ext := filepath.Ext(p)
		base := strings.TrimSuffix(p, ext)
		return fmt.Sprintf("%s (%d)%s", base, usedNames[p], ext)
	}

	plain := s.isPlainReq(r, prov.ID())
	decryptName := func(raw string) string {
		if !plain && c.NameMode() == crypt.NameModeStandard {
			if dec, err := c.DecryptSegment(raw); err == nil {
				return dec
			}
		}
		return raw
	}

	var addItem func(fileID, prefix string)
	addItem = func(fileID, prefix string) {
		meta, err := prov.GetFile(r.Context(), fileID)
		if err != nil {
			return
		}
		name := decryptName(meta.Name)
		zipPath := name
		if prefix != "" {
			zipPath = prefix + "/" + name
		}
		if meta.IsFolder() {
			children, err := prov.ListChildren(r.Context(), meta.ID)
			if err != nil {
				return
			}
			for _, ch := range children {
				addItem(ch.ID, zipPath)
			}
			return
		}
		stream, err := prov.DownloadRange(r.Context(), meta.ID, 0, -1)
		if err != nil {
			return
		}
		defer func() { _ = stream.Close() }()

		hdr := &zip.FileHeader{
			Name:   uniqueZipPath(zipPath),
			Method: zip.Store, // fast zero-CPU streaming for media/already-compressed files
		}
		hdr.Modified = time.Now()
		entryWriter, err := zw.CreateHeader(hdr)
		if err != nil {
			return
		}
		if plain {
			_, _ = io.Copy(entryWriter, stream)
		} else {
			_, _ = io.Copy(entryWriter, c.DecryptReader(stream))
		}
	}

	for _, id := range body.IDs {
		addItem(id, "")
	}
}

// handleInsights returns storage breakdown by category, largest files, and potential duplicates.
func (s *Server) handleInsights(w http.ResponseWriter, r *http.Request) {
	c, ok := s.requireReady(w, r)
	if !ok {
		return
	}
	if r.URL.Query().Get("refresh") == "1" {
		for _, p := range s.mesh.Connected() {
			p.InvalidateWalkCache()
		}
	}
	var items []VaultItem
	folderCount := 0
	for _, prov := range s.mesh.Connected() {
		rootID, err := prov.EnsureRootFolder(r.Context())
		if err != nil {
			continue
		}
		entries, fc, err := prov.WalkVaultRecursive(r.Context(), rootID, 5000)
		if err != nil {
			continue
		}
		folderCount += fc
		dec := s.decryptWalkEntries(c, entries, "", "", s.mesh.IsPlain(prov.ID()))
		for i := range dec {
			dec[i].LocationID = prov.ID()
			dec[i].LocationName = prov.Name()
		}
		items = append(items, dec...)
	}

	type catStat struct {
		Category string `json:"category"`
		Count    int    `json:"count"`
		Bytes    int64  `json:"bytes"`
	}
	catMap := map[string]*catStat{}
	var totalBytes int64
	dupGroups := map[string][]VaultItem{}

	for _, it := range items {
		totalBytes += it.Size
		cs, ok := catMap[it.Category]
		if !ok {
			cs = &catStat{Category: it.Category}
			catMap[it.Category] = cs
		}
		cs.Count++
		cs.Bytes += it.Size

		if it.Size > 0 {
			key := fmt.Sprintf("%s|%d", strings.ToLower(it.Name), it.Size)
			dupGroups[key] = append(dupGroups[key], it)
		}
	}

	categories := make([]catStat, 0, len(catMap))
	for _, cs := range catMap {
		categories = append(categories, *cs)
	}
	sort.Slice(categories, func(i, j int) bool { return categories[i].Bytes > categories[j].Bytes })

	largest := make([]VaultItem, len(items))
	copy(largest, items)
	sort.Slice(largest, func(i, j int) bool { return largest[i].Size > largest[j].Size })
	if len(largest) > 15 {
		largest = largest[:15]
	}

	type dupGroup struct {
		Name        string      `json:"name"`
		Size        int64       `json:"size"`
		WastedBytes int64       `json:"wastedBytes"`
		Items       []VaultItem `json:"items"`
	}
	var duplicates []dupGroup
	var totalWasted int64
	for _, grp := range dupGroups {
		if len(grp) > 1 {
			wasted := grp[0].Size * int64(len(grp)-1)
			totalWasted += wasted
			duplicates = append(duplicates, dupGroup{
				Name:        grp[0].Name,
				Size:        grp[0].Size,
				WastedBytes: wasted,
				Items:       grp,
			})
		}
	}
	sort.Slice(duplicates, func(i, j int) bool { return duplicates[i].WastedBytes > duplicates[j].WastedBytes })
	if len(duplicates) > 50 {
		duplicates = duplicates[:50]
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"totalFiles":   len(items),
		"totalFolders": folderCount,
		"totalBytes":   totalBytes,
		"totalWasted":  totalWasted,
		"categories":   categories,
		"largest":      largest,
		"duplicates":   duplicates,
	})
}

// handleUpdateFileContent encrypts edited text and overwrites an existing Drive file in-place.
func (s *Server) handleUpdateFileContent(w http.ResponseWriter, r *http.Request) {
	c, prov, ok := s.requireProvider(w, r)
	if !ok {
		return
	}
	fileID := r.PathValue("id")
	var body struct {
		Content string `json:"content"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	plain := s.isPlainReq(r, prov.ID())
	needBytes := int64(len(body.Content))
	if !plain {
		needBytes = crypt.EncryptedSize(needBytes)
	}
	if err := s.mesh.CheckQuota(r.Context(), prov.ID(), needBytes); err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, err.Error())
		return
	}
	var contentReader io.Reader = strings.NewReader(body.Content)
	if !plain {
		encReader, err := c.EncryptReader(contentReader)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		contentReader = encReader
	}
	df, err := prov.UpdateFileContent(r.Context(), fileID, contentReader)
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	plainSize := df.Size
	if !plain {
		plainSize, _ = crypt.DecryptedSize(df.Size)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":           df.ID,
		"size":         plainSize,
		"modifiedTime": df.ModifiedTime,
	})
}

func (s *Server) handleListFavorites(w http.ResponseWriter, r *http.Request) {
	c, ok := s.requireReady(w, r)
	if !ok {
		return
	}
	favIDs := s.store.Get().FavoriteIDs
	raw := make([]drive.DriveFile, 0, len(favIDs))
	for _, id := range favIDs {
		f, err := s.driveClient.GetFile(r.Context(), id)
		if err == nil && !f.Trashed {
			raw = append(raw, *f)
		}
	}
	items := s.decryptDriveItems(c, raw, "", "", false)
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) handleAddFavorite(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireReady(w, r); !ok {
		return
	}
	id := r.PathValue("id")
	_ = s.store.Update(func(st *config.PersistedState) {
		for _, cur := range st.FavoriteIDs {
			if cur == id {
				return
			}
		}
		st.FavoriteIDs = append(st.FavoriteIDs, id)
	})
	writeJSON(w, http.StatusOK, map[string]any{"favoriteIds": s.store.Get().FavoriteIDs})
}

func (s *Server) handleRemoveFavorite(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireReady(w, r); !ok {
		return
	}
	id := r.PathValue("id")
	_ = s.store.Update(func(st *config.PersistedState) {
		next := make([]string, 0, len(st.FavoriteIDs))
		for _, cur := range st.FavoriteIDs {
			if cur != id {
				next = append(next, cur)
			}
		}
		st.FavoriteIDs = next
	})
	writeJSON(w, http.StatusOK, map[string]any{"favoriteIds": s.store.Get().FavoriteIDs})
}

func parseSingleRange(hdr string, size int64) (int64, int64, bool) {
	if !strings.HasPrefix(hdr, "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimSpace(strings.TrimPrefix(hdr, "bytes="))
	if comma := strings.IndexByte(spec, ','); comma >= 0 {
		spec = strings.TrimSpace(spec[:comma])
	}
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	if parts[0] == "" {
		// Suffix range: bytes=-500
		n, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		if n > size {
			n = size
		}
		return size - n, size - 1, true
	}
	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || start < 0 || start >= size {
		return 0, 0, false
	}
	if parts[1] == "" {
		return start, size - 1, true
	}
	end, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || end < start {
		return 0, 0, false
	}
	if end >= size {
		end = size - 1
	}
	return start, end, true
}

// handleHLSPlaylist emits a single-entry VOD HLS playlist pointing to the decrypted .ts stream
// so iOS/macOS Safari can play MPEG-TS (.ts) files natively.
func (s *Server) handleHLSPlaylist(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireReady(w, r); !ok {
		return
	}
	fileID := r.PathValue("id")
	loc := r.URL.Query().Get("loc")
	streamPath := "/api/stream/" + fileID
	if loc != "" {
		streamPath += "?loc=" + loc
	}
	playlist := fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:14400\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:14400.0,\n%s\n#EXT-X-ENDLIST\n", streamPath)
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, strings.NewReader(playlist))
}

func detectMimeAndCategory(filename string) (string, string) {
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".mp4", ".m4v":
		return "video/mp4", "video"
	case ".webm":
		return "video/webm", "video"
	case ".mov":
		return "video/quicktime", "video"
	case ".mkv":
		return "video/x-matroska", "video"
	case ".ts", ".m2ts", ".mts":
		return "video/mp2t", "video"
	case ".avi":
		return "video/x-msvideo", "video"
	case ".mp3":
		return "audio/mpeg", "audio"
	case ".m4a", ".aac":
		return "audio/mp4", "audio"
	case ".flac":
		return "audio/flac", "audio"
	case ".wav":
		return "audio/wav", "audio"
	case ".ogg", ".opus":
		return "audio/ogg", "audio"
	case ".jpg", ".jpeg":
		return "image/jpeg", "image"
	case ".png":
		return "image/png", "image"
	case ".gif":
		return "image/gif", "image"
	case ".webp":
		return "image/webp", "image"
	case ".svg":
		return "image/svg+xml", "image"
	case ".pdf":
		return "application/pdf", "pdf"
	case ".txt", ".md", ".json", ".csv", ".log", ".yaml", ".yml", ".xml", ".py", ".sh", ".go", ".js", ".css", ".html", ".conf", ".ini", ".cfg", ".env", ".toml":
		return "text/plain; charset=utf-8", "text"
	case ".zip", ".tar", ".gz", ".7z", ".rar":
		return "application/octet-stream", "archive"
	default:
		if mt := mime.TypeByExtension(ext); mt != "" {
			if strings.HasPrefix(mt, "video/") {
				return mt, "video"
			}
			if strings.HasPrefix(mt, "audio/") {
				return mt, "audio"
			}
			if strings.HasPrefix(mt, "image/") {
				return mt, "image"
			}
			if strings.HasPrefix(mt, "text/") {
				return mt, "text"
			}
			return mt, "other"
		}
		return "application/octet-stream", "other"
	}
}
