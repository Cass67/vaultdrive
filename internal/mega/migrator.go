package mega

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/Cass67/vaultdrive/internal/crypt"
	"github.com/Cass67/vaultdrive/internal/drive"
)

// JobState describes the lifecycle state of a migration job.
type JobState string

const (
	JobIdle      JobState = "idle"
	JobRunning   JobState = "running"
	JobCompleted JobState = "completed"
	JobCancelled JobState = "cancelled"
	JobFailed    JobState = "failed"
)

// LogEntry records a timestamped migration event.
type LogEntry struct {
	Time    string `json:"time"`
	Level   string `json:"level"` // info, skip, error, done
	Message string `json:"message"`
}

// Progress holds live telemetry for the active or last migration job.
type Progress struct {
	State            JobState   `json:"state"`
	StartedAt        string     `json:"startedAt,omitempty"`
	FinishedAt       string     `json:"finishedAt,omitempty"`
	TotalFiles       int        `json:"totalFiles"`
	CompletedFiles   int        `json:"completedFiles"`
	SkippedFiles     int        `json:"skippedFiles"`
	FailedFiles      int        `json:"failedFiles"`
	TotalBytes       int64      `json:"totalBytes"`
	TransferredBytes int64      `json:"transferredBytes"`
	BytesPerSec      int64      `json:"bytesPerSec"`
	CurrentFile      string     `json:"currentFile,omitempty"`
	Error            string     `json:"error,omitempty"`
	Logs             []LogEntry `json:"logs"`
}

// Migrator streams files from MEGA -> rclone crypt -> Google Drive.
type Migrator struct {
	megaClient  *Client
	driveClient *drive.Client

	mu          sync.RWMutex
	progress    Progress
	cancelFn    context.CancelFunc
	subscribers map[chan Progress]struct{}
}

func NewMigrator(mc *Client, dc *drive.Client) *Migrator {
	return &Migrator{
		megaClient:  mc,
		driveClient: dc,
		progress:    Progress{State: JobIdle, Logs: []LogEntry{}},
		subscribers: make(map[chan Progress]struct{}),
	}
}

func (m *Migrator) Snapshot() Progress {
	m.mu.RLock()
	defer m.mu.RUnlock()
	cp := m.progress
	cp.Logs = append([]LogEntry(nil), m.progress.Logs...)
	return cp
}

// Subscribe returns a channel that receives live Progress updates (for SSE).
func (m *Migrator) Subscribe() (chan Progress, func()) {
	ch := make(chan Progress, 16)
	m.mu.Lock()
	m.subscribers[ch] = struct{}{}
	snap := m.progress
	snap.Logs = append([]LogEntry(nil), m.progress.Logs...)
	m.mu.Unlock()

	ch <- snap
	return ch, func() {
		m.mu.Lock()
		delete(m.subscribers, ch)
		close(ch)
		m.mu.Unlock()
	}
}

func (m *Migrator) broadcastLocked() {
	cp := m.progress
	cp.Logs = append([]LogEntry(nil), m.progress.Logs...)
	for ch := range m.subscribers {
		select {
		case ch <- cp:
		default:
			// Drop if subscriber is slow
		}
	}
}

func (m *Migrator) addLogLocked(level, msg string) {
	entry := LogEntry{
		Time:    time.Now().UTC().Format("15:04:05"),
		Level:   level,
		Message: msg,
	}
	m.progress.Logs = append(m.progress.Logs, entry)
	if len(m.progress.Logs) > 200 {
		m.progress.Logs = m.progress.Logs[len(m.progress.Logs)-200:]
	}
}

// Cancel stops an in-progress migration.
func (m *Migrator) Cancel() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancelFn != nil {
		m.cancelFn()
	}
}

// Start launches a background migration from megaFolderID ("" = Cloud Drive root) into driveDestFolderID.
func (m *Migrator) Start(cipher *crypt.Cipher, megaFolderID, driveDestFolderID string) error {
	if megaFolderID == "" {
		megaFolderID = m.megaClient.RootID()
	}
	return m.StartItems(cipher, []string{megaFolderID}, driveDestFolderID, true)
}

// StartItems copies specific MEGA files and/or folders into driveDestFolderID.
// If unpackFolderContents is true and a single folder ID is given, copies its children directly into driveDestFolderID.
func (m *Migrator) StartItems(cipher *crypt.Cipher, megaNodeIDs []string, driveDestFolderID string, unpackFolderContents bool) error {
	if !m.megaClient.IsLoggedIn() {
		return errors.New("not logged into MEGA")
	}
	if !m.driveClient.IsConnected() {
		return errors.New("google drive is not connected")
	}
	if cipher == nil {
		return errors.New("vault is locked")
	}
	if len(megaNodeIDs) == 0 {
		return errors.New("no MEGA files or folders selected")
	}

	m.mu.Lock()
	if m.progress.State == JobRunning {
		m.mu.Unlock()
		return errors.New("a transfer job is already running")
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.cancelFn = cancel

	// Count total files and bytes across all selected nodes
	totalFiles := 0
	var totalBytes int64
	for _, id := range megaNodeIDs {
		node, ok := m.megaClient.GetNode(id)
		if !ok {
			continue
		}
		if node.Type == NodeFile {
			totalFiles++
			totalBytes += node.Size
		} else {
			f, _, b := m.megaClient.SummaryStats(id)
			totalFiles += f
			totalBytes += b
		}
	}

	m.progress = Progress{
		State:      JobRunning,
		StartedAt:  time.Now().UTC().Format(time.RFC3339),
		TotalFiles: totalFiles,
		TotalBytes: totalBytes,
		Logs:       []LogEntry{},
	}
	m.addLogLocked("info", fmt.Sprintf("Starting transfer: %d file(s) to encrypt and copy to Google Drive", totalFiles))
	m.broadcastLocked()
	m.mu.Unlock()

	go m.runItems(ctx, cipher, megaNodeIDs, driveDestFolderID, unpackFolderContents)
	return nil
}

func (m *Migrator) runItems(ctx context.Context, cipher *crypt.Cipher, megaNodeIDs []string, driveDestFolderID string, unpackFolderContents bool) {
	startTime := time.Now()
	defer func() {
		m.mu.Lock()
		m.cancelFn = nil
		if m.progress.State == JobRunning {
			if ctx.Err() != nil {
				m.progress.State = JobCancelled
				m.addLogLocked("info", "Transfer cancelled by user")
			} else {
				m.progress.State = JobCompleted
				m.addLogLocked("done", fmt.Sprintf("Transfer finished: %d copied, %d skipped, %d failed",
					m.progress.CompletedFiles, m.progress.SkippedFiles, m.progress.FailedFiles))
			}
			m.progress.FinishedAt = time.Now().UTC().Format(time.RFC3339)
			m.progress.CurrentFile = ""
			m.broadcastLocked()
		}
		m.mu.Unlock()
	}()

	if driveDestFolderID == "" || driveDestFolderID == "root" {
		rootID, err := m.driveClient.EnsureRootFolder(ctx)
		if err != nil {
			m.failJob(fmt.Errorf("resolve Google Drive root folder: %w", err))
			return
		}
		driveDestFolderID = rootID
	}

	var copyNode func(node *Node, dFolderID, pathPrefix string)
	copyNode = func(node *Node, dFolderID, pathPrefix string) {
		if ctx.Err() != nil || node == nil {
			return
		}
		relPath := node.Name
		if pathPrefix != "" {
			relPath = pathPrefix + "/" + node.Name
		}

		if node.Type == NodeFolder || node.Type == NodeRoot {
			encFolderName := cipher.EncryptSegment(node.Name)
			existing, err := m.driveClient.FindChildByName(ctx, dFolderID, encFolderName, true)
			if err != nil {
				m.logError(fmt.Sprintf("Folder lookup failed for %s: %v", relPath, err))
				return
			}
			var subDriveID string
			if existing != nil {
				subDriveID = existing.ID
			} else {
				created, err := m.driveClient.CreateFolder(ctx, dFolderID, encFolderName)
				if err != nil {
					m.logError(fmt.Sprintf("Create folder failed for %s: %v", relPath, err))
					return
				}
				subDriveID = created.ID
			}
			for _, ch := range m.megaClient.ListChildren(node.ID) {
				copyNode(ch, subDriveID, relPath)
			}
			return
		}

		if node.Type != NodeFile {
			return
		}

		m.mu.Lock()
		m.progress.CurrentFile = relPath
		m.broadcastLocked()
		m.mu.Unlock()

		encFileName := cipher.EncryptSegment(node.Name)
		expectedEncSize := crypt.EncryptedSize(node.Size)

		// Idempotency check: skip if already copied with matching encrypted size
		existing, err := m.driveClient.FindChildByName(ctx, dFolderID, encFileName, false)
		if err == nil && existing != nil && existing.Size == expectedEncSize {
			m.mu.Lock()
			m.progress.SkippedFiles++
			m.progress.TransferredBytes += node.Size
			m.addLogLocked("skip", fmt.Sprintf("Skipped (already in Drive): %s", relPath))
			m.broadcastLocked()
			m.mu.Unlock()
			return
		}

		if err := m.transferSingleFile(ctx, cipher, node, dFolderID, encFileName, expectedEncSize, startTime); err != nil {
			if ctx.Err() != nil {
				return
			}
			m.mu.Lock()
			m.progress.FailedFiles++
			m.addLogLocked("error", fmt.Sprintf("Failed %s: %v", relPath, err))
			m.broadcastLocked()
			m.mu.Unlock()
			return
		}

		m.mu.Lock()
		m.progress.CompletedFiles++
		m.addLogLocked("info", fmt.Sprintf("Copied: %s", relPath))
		m.broadcastLocked()
		m.mu.Unlock()
	}

	if unpackFolderContents && len(megaNodeIDs) == 1 {
		for _, ch := range m.megaClient.ListChildren(megaNodeIDs[0]) {
			copyNode(ch, driveDestFolderID, "")
		}
		return
	}

	for _, id := range megaNodeIDs {
		if ctx.Err() != nil {
			return
		}
		node, ok := m.megaClient.GetNode(id)
		if !ok {
			continue
		}
		copyNode(node, driveDestFolderID, "")
	}
}

func (m *Migrator) transferSingleFile(
	ctx context.Context,
	cipher *crypt.Cipher,
	node *Node,
	driveParentID, encFileName string,
	expectedEncSize int64,
	jobStart time.Time,
) error {
	megaStream, err := m.megaClient.OpenFileStream(ctx, node)
	if err != nil {
		return err
	}
	defer func() { _ = megaStream.Close() }()

	// Wrap plaintext stream to track live byte progress
	lastTick := time.Now()
	counting := &countingReader{
		r: megaStream,
		onBytes: func(delta int64) {
			m.mu.Lock()
			m.progress.TransferredBytes += delta
			elapsed := time.Since(jobStart).Seconds()
			if elapsed > 0.2 {
				m.progress.BytesPerSec = int64(float64(m.progress.TransferredBytes) / elapsed)
			}
			if time.Since(lastTick) >= 350*time.Millisecond {
				lastTick = time.Now()
				m.broadcastLocked()
			}
			m.mu.Unlock()
		},
	}

	encReader, err := cipher.EncryptReader(counting)
	if err != nil {
		return err
	}

	_, err = m.driveClient.UploadFile(ctx, driveParentID, encFileName, encReader, expectedEncSize)
	return err
}

func (m *Migrator) failJob(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.progress.State = JobFailed
	m.progress.Error = err.Error()
	m.progress.FinishedAt = time.Now().UTC().Format(time.RFC3339)
	m.addLogLocked("error", err.Error())
	m.broadcastLocked()
}

func (m *Migrator) logError(msg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.addLogLocked("error", msg)
	m.broadcastLocked()
}

type countingReader struct {
	r       io.Reader
	onBytes func(int64)
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 && c.onBytes != nil {
		c.onBytes(int64(n))
	}
	return n, err
}
