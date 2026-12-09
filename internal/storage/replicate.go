package storage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/Cass67/vaultdrive/internal/config"
	"github.com/Cass67/vaultdrive/internal/crypt"
	"github.com/Cass67/vaultdrive/internal/drive"
)

// AddReplication flags a folder for automatic multi-cloud mesh replication.
// If the exact (srcLoc, folderId) is already flagged, returns the existing rule.
func (m *Mesh) AddReplication(srcLoc, folderID, folderName string, plain bool) (config.ReplicationRule, bool, error) {
	if srcLoc == "" {
		srcLoc = PrimaryLocationID
	}
	folderID = strings.TrimSpace(folderID)
	folderName = strings.TrimSpace(folderName)
	if folderID == "" || folderName == "" {
		return config.ReplicationRule{}, false, fmt.Errorf("folderId and folderName are required")
	}
	for _, r := range m.store.Get().Replications {
		if r.SrcLoc == srcLoc && r.FolderID == folderID {
			return r, false, nil
		}
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	rule := config.ReplicationRule{
		ID:         "rep-" + hex.EncodeToString(b),
		SrcLoc:     srcLoc,
		FolderID:   folderID,
		FolderName: folderName,
		Plain:      plain,
		Status:     map[string]string{},
	}
	if err := m.store.Update(func(st *config.PersistedState) {
		st.Replications = append(st.Replications, rule)
	}); err != nil {
		return rule, false, err
	}
	return rule, true, nil
}

// RemoveReplication stops replicating a folder (never deletes already-replicated remote files).
func (m *Mesh) RemoveReplication(id string) error {
	return m.store.Update(func(st *config.PersistedState) {
		next := make([]config.ReplicationRule, 0, len(st.Replications))
		for _, r := range st.Replications {
			if r.ID != id {
				next = append(next, r)
			}
		}
		st.Replications = next
	})
}

// ReplicateRule incrementally mirrors a flagged folder to every other connected drive
// in the Storage Mesh, skipping unchanged files and gracefully skipping any drive
// whose hard storage cap or free quota would be exceeded.
func (m *Mesh) ReplicateRule(ctx context.Context, c *crypt.Cipher, rule config.ReplicationRule) map[string]string {
	status := make(map[string]string)
	src, ok := m.Get(rule.SrcLoc)
	if !ok || !src.IsConnected() {
		status["source"] = "source drive not connected"
		return status
	}

	encReplicasDir := "_Replicas"
	encFolderName := rule.FolderName
	if c != nil {
		encReplicasDir = c.EncryptSegment("_Replicas")
		encFolderName = c.EncryptSegment(rule.FolderName)
	}

	for _, dst := range m.Connected() {
		if dst.ID() == rule.SrcLoc {
			continue
		}
		dstLabel := dst.Name()
		rootID, err := dst.EnsureRootFolder(ctx)
		if err != nil {
			status[dstLabel] = "error: " + err.Error()
			continue
		}
		repParent, err := ensureSubfolder(ctx, dst, rootID, encReplicasDir)
		if err != nil {
			status[dstLabel] = "error: " + err.Error()
			continue
		}
		dstFolder, err := ensureSubfolder(ctx, dst, repParent, encFolderName)
		if err != nil {
			status[dstLabel] = "error: " + err.Error()
			continue
		}

		copied, upToDate, skippedCap, failed := m.syncFolder(ctx, c, src, dst, rule.FolderID, dstFolder, rule.Plain)
		var parts []string
		if copied > 0 {
			parts = append(parts, fmt.Sprintf("%d copied", copied))
		}
		if upToDate > 0 {
			parts = append(parts, fmt.Sprintf("%d up-to-date", upToDate))
		}
		if skippedCap > 0 {
			parts = append(parts, fmt.Sprintf("%d skipped (storage cap)", skippedCap))
		}
		if failed > 0 {
			parts = append(parts, fmt.Sprintf("%d failed", failed))
		}
		if len(parts) == 0 {
			status[dstLabel] = "empty folder synced"
		} else {
			status[dstLabel] = strings.Join(parts, ", ")
		}
	}

	now := time.Now().UTC().Format(time.RFC3339)
	_ = m.store.Update(func(st *config.PersistedState) {
		for i := range st.Replications {
			if st.Replications[i].ID == rule.ID {
				st.Replications[i].LastRun = now
				st.Replications[i].Status = status
				break
			}
		}
	})
	return status
}

// ReplicateAll runs all saved replication rules sequentially.
func (m *Mesh) ReplicateAll(ctx context.Context, c *crypt.Cipher) {
	rules := append([]config.ReplicationRule(nil), m.store.Get().Replications...)
	for _, r := range rules {
		if ctx.Err() != nil {
			return
		}
		m.ReplicateRule(ctx, c, r)
	}
}

func ensureSubfolder(ctx context.Context, prov Provider, parentID, name string) (string, error) {
	existing, err := prov.FindChildByName(ctx, parentID, name, true)
	if err != nil {
		return "", err
	}
	if existing != nil {
		return existing.ID, nil
	}
	created, err := prov.CreateFolder(ctx, parentID, name)
	if err != nil {
		return "", err
	}
	return created.ID, nil
}

func (m *Mesh) syncFolder(
	ctx context.Context,
	c *crypt.Cipher,
	src, dst Provider,
	srcFolderID, dstFolderID string,
	srcPlain bool,
) (copied, upToDate, skippedCap, failed int) {
	srcChildren, err := src.ListChildren(ctx, srcFolderID)
	if err != nil {
		return 0, 0, 0, 1
	}
	dstChildren, _ := dst.ListChildren(ctx, dstFolderID)
	dstByName := make(map[string]drive.DriveFile, len(dstChildren))
	for _, f := range dstChildren {
		dstByName[f.Name] = f
	}

	for _, ch := range srcChildren {
		if ctx.Err() != nil {
			return
		}
		targetName := ch.Name
		if srcPlain && c != nil {
			targetName = c.EncryptSegment(ch.Name)
		}
		if ch.IsFolder() {
			var subDstID string
			if existing, ok := dstByName[targetName]; ok && existing.IsFolder() {
				subDstID = existing.ID
			} else {
				created, err := dst.CreateFolder(ctx, dstFolderID, targetName)
				if err != nil {
					failed++
					continue
				}
				subDstID = created.ID
			}
			c1, u1, s1, f1 := m.syncFolder(ctx, c, src, dst, ch.ID, subDstID, srcPlain)
			copied += c1
			upToDate += u1
			skippedCap += s1
			failed += f1
			continue
		}

		expectedSize := ch.Size
		if srcPlain {
			expectedSize = crypt.EncryptedSize(ch.Size)
		}
		if existing, ok := dstByName[targetName]; ok && !existing.IsFolder() && existing.Size == expectedSize {
			upToDate++
			continue
		}

		// Respect destination hard storage cap & free quota before writing a single byte
		if err := m.CheckQuota(ctx, dst.ID(), expectedSize); err != nil {
			skippedCap++
			continue
		}

		if err := m.CopyBetween(ctx, c, src.ID(), ch.ID, dst.ID(), dstFolderID, false, srcPlain, false); err != nil {
			if strings.Contains(err.Error(), "storage cap reached") {
				skippedCap++
			} else {
				failed++
			}
			continue
		}
		copied++
	}
	return
}
