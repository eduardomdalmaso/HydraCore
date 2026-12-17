package cloudspool

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"hydrastream/internal/domain"
)

// OutboxWAL provides crash-safe atomic JSON persistence on local disk for segments recorded during Master outage.
type OutboxWAL struct {
	mu  sync.Mutex
	dir string
}

// NewOutboxWAL initializes the persistent outbox directory under baseDir/outbox.
func NewOutboxWAL(baseDir string) (*OutboxWAL, error) {
	if strings.TrimSpace(baseDir) == "" {
		baseDir = "recordings"
	}
	dir := filepath.Join(baseDir, "outbox")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create outbox directory: %w", err)
	}
	return &OutboxWAL{dir: dir}, nil
}

// Save writes or updates an OutboxSegmentEntry atomically using temp-file + rename.
func (w *OutboxWAL) Save(entry domain.OutboxSegmentEntry) error {
	cleanID := sanitizeFileID(entry.FragmentID)
	if cleanID == "" {
		return fmt.Errorf("invalid empty fragment_id for outbox")
	}
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = time.Now().UTC()
	}

	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}

	w.mu.Lock()
	defer w.mu.Unlock()

	finalPath := filepath.Join(w.dir, cleanID+".json")
	tmpPath := finalPath + ".tmp"
	if err := os.WriteFile(tmpPath, raw, 0644); err != nil {
		return fmt.Errorf("failed to write outbox temp file: %w", err)
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("failed to commit outbox entry: %w", err)
	}
	return nil
}

// ListPending returns up to limit pending outbox entries ordered chronologically by StartTime.
func (w *OutboxWAL) ListPending(limit int) ([]domain.OutboxSegmentEntry, error) {
	w.mu.Lock()
	entries, err := os.ReadDir(w.dir)
	w.mu.Unlock()
	if err != nil {
		return nil, err
	}

	items := make([]domain.OutboxSegmentEntry, 0, len(entries))
	for _, de := range entries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(w.dir, de.Name()))
		if err != nil {
			continue
		}
		var item domain.OutboxSegmentEntry
		if err := json.Unmarshal(b, &item); err == nil && item.FragmentID != "" {
			items = append(items, item)
		}
	}

	sort.Slice(items, func(i, j int) bool {
		if !items[i].StartTime.Equal(items[j].StartTime) {
			return items[i].StartTime.Before(items[j].StartTime)
		}
		return items[i].FragmentID < items[j].FragmentID
	})

	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	return items, nil
}

// Count returns the total number of pending segments waiting in the Outbox WAL.
func (w *OutboxWAL) Count() int {
	w.mu.Lock()
	entries, err := os.ReadDir(w.dir)
	w.mu.Unlock()
	if err != nil {
		return 0
	}
	count := 0
	for _, de := range entries {
		if !de.IsDir() && strings.HasSuffix(de.Name(), ".json") {
			count++
		}
	}
	return count
}

// Remove deletes a reconciled entry from the Outbox WAL.
func (w *OutboxWAL) Remove(fragmentID string) error {
	cleanID := sanitizeFileID(fragmentID)
	if cleanID == "" {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	err := os.Remove(filepath.Join(w.dir, cleanID+".json"))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func sanitizeFileID(id string) string {
	clean := filepath.Base(filepath.Clean(strings.TrimSpace(id)))
	if clean == "." || clean == "/" || clean == "" {
		return ""
	}
	return clean
}
