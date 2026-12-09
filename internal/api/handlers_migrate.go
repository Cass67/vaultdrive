package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/Cass67/vaultdrive/internal/mega"
)

func (s *Server) handleMegaLogin(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireReady(w, r); !ok {
		return
	}
	var body struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		MFACode  string `json:"mfaCode"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if err := s.megaClient.Login(r.Context(), body.Email, body.Password, body.MFACode); err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}
	files, folders, totalBytes := s.megaClient.SummaryStats("")
	writeJSON(w, http.StatusOK, map[string]any{
		"loggedIn":    true,
		"email":       s.megaClient.Email(),
		"rootId":      s.megaClient.RootID(),
		"fileCount":   files,
		"folderCount": folders,
		"totalBytes":  totalBytes,
	})
}

func (s *Server) handleMegaLogout(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireReady(w, r); !ok {
		return
	}
	s.megaClient.Logout()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleMegaTree(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireReady(w, r); !ok {
		return
	}
	if !s.megaClient.IsLoggedIn() {
		writeError(w, http.StatusUnauthorized, "not logged into MEGA")
		return
	}
	parentID := strings.TrimSpace(r.URL.Query().Get("parentId"))
	if parentID == "" {
		parentID = s.megaClient.RootID()
	}
	children := s.megaClient.ListChildren(parentID)
	sort.Slice(children, func(i, j int) bool {
		if (children[i].Type == mega.NodeFolder) != (children[j].Type == mega.NodeFolder) {
			return children[i].Type == mega.NodeFolder
		}
		return strings.ToLower(children[i].Name) < strings.ToLower(children[j].Name)
	})
	files, folders, totalBytes := s.megaClient.SummaryStats(parentID)
	writeJSON(w, http.StatusOK, map[string]any{
		"parentId":    parentID,
		"fileCount":   files,
		"folderCount": folders,
		"totalBytes":  totalBytes,
		"items":       children,
	})
}

func (s *Server) handleMigrateStart(w http.ResponseWriter, r *http.Request) {
	c, ok := s.requireReady(w, r)
	if !ok {
		return
	}
	var body struct {
		MegaFolderID      string   `json:"megaFolderId"`
		MegaNodeIDs       []string `json:"megaNodeIds"`
		DriveDestFolderID string   `json:"driveDestFolderId"`
	}
	_ = decodeJSON(r, &body)

	var err error
	if len(body.MegaNodeIDs) > 0 {
		err = s.migrator.StartItems(c, body.MegaNodeIDs, body.DriveDestFolderID, false)
	} else {
		err = s.migrator.Start(c, body.MegaFolderID, body.DriveDestFolderID)
	}
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusAccepted, s.migrator.Snapshot())
}

func (s *Server) handleMigrateCancel(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireReady(w, r); !ok {
		return
	}
	s.migrator.Cancel()
	writeJSON(w, http.StatusOK, s.migrator.Snapshot())
}

func (s *Server) handleMigrateStatus(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireReady(w, r); !ok {
		return
	}
	writeJSON(w, http.StatusOK, s.migrator.Snapshot())
}

// handleMigrateEvents streams live migration progress over Server-Sent Events (SSE).
func (s *Server) handleMigrateEvents(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireReady(w, r); !ok {
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch, unsub := s.migrator.Subscribe()
	defer unsub()

	// Keepalive every 25s so Cloudflare Tunnel never drops idle SSE streams
	ticker := time.NewTicker(25 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			_, _ = io.Copy(w, strings.NewReader(": keepalive\n\n"))
			flusher.Flush()
		case prog, open := <-ch:
			if !open {
				return
			}
			data, _ := json.Marshal(prog)
			msg := make([]byte, 0, len(data)+8)
			msg = append(msg, "data: "...)
			msg = append(msg, data...)
			msg = append(msg, '\n', '\n')
			_, _ = io.Copy(w, bytes.NewReader(msg))
			flusher.Flush()
		}
	}
}
