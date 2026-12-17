package storagepool

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"hydrastream/internal/domain"
)

// Save writes a video segment according to the user-selected ArchiveMode and 95% quota rules.
func (m *ArchiveManager) Save(ctx context.Context, frag *domain.RecordingFragment, data []byte) error {
	if err := frag.Validate(); err != nil {
		return err
	}
	cleanStream := filepath.Base(filepath.Clean(frag.StreamID))
	if cleanStream == "" || cleanStream == "." || cleanStream == "/" {
		return domain.ErrInvalidFragmentStreamID
	}
	frag.StreamID = cleanStream
	if frag.ID == "" {
		frag.ID = fmt.Sprintf("frag_%s_%d", cleanStream, time.Now().UnixNano())
	}
	frag.ID = filepath.Base(filepath.Clean(frag.ID))
	if len(data) > 0 {
		frag.FileSizeBytes = int64(len(data))
	}

	m.mu.Lock()
	m.refreshDiskStatsLocked()
	mode := m.config.Mode
	pauseAt := m.cleaner.PauseAtPct
	isContinuous := strings.EqualFold(frag.RecordingMode, "continuous") || frag.RecordingMode == ""

	if mode != domain.ArchiveModeInternalS3 && mode != domain.ArchiveModeExternalS3 {
		st := m.statusLocked()
		if st.PausedByQuota && isContinuous {
			m.mu.Unlock()
			return domain.ErrStoragePausedByQuota
		}
	}
	m.mu.Unlock()

	switch mode {
	case domain.ArchiveModeInternalS3, domain.ArchiveModeExternalS3:
		return m.saveS3(ctx, frag, data)
	case domain.ArchiveModeParity:
		return m.saveParity(ctx, frag, data, pauseAt)
	case domain.ArchiveModeMirror:
		return m.saveMirror(ctx, frag, data, pauseAt)
	default:
		return m.saveJBOD(frag, data, pauseAt)
	}
}

// FindByID retrieves fragment metadata and payload (reconstructing via XOR automatically if 1 parity disk failed).
func (m *ArchiveManager) FindByID(ctx context.Context, streamID, fragmentID string) (*domain.RecordingFragment, []byte, error) {
	m.mu.RLock()
	sm := m.index[streamID]
	var rec *indexedFragment
	if sm != nil {
		rec = sm[fragmentID]
	}
	s3c := m.s3Client
	m.mu.RUnlock()

	if rec == nil {
		return nil, nil, domain.ErrFragmentNotFound
	}
	data, err := m.readIndexedPayload(ctx, rec, s3c)
	if err != nil {
		return rec.frag, nil, err
	}
	return rec.frag, data, nil
}

// ListByStream returns fragments in [start, end] ordered newest-first.
func (m *ArchiveManager) ListByStream(_ context.Context, streamID string, start, end time.Time, limit int) ([]*domain.RecordingFragment, error) {
	m.mu.RLock()
	sm := m.index[streamID]
	out := make([]*domain.RecordingFragment, 0, len(sm))
	for _, rec := range sm {
		f := rec.frag
		if !start.IsZero() && f.EndTime.Before(start) {
			continue
		}
		if !end.IsZero() && f.StartTime.After(end) {
			continue
		}
		out = append(out, f)
	}
	m.mu.RUnlock()

	sort.Slice(out, func(i, j int) bool { return out[i].StartTime.After(out[j].StartTime) })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// Delete removes all underlying files/shards for a fragment.
func (m *ArchiveManager) Delete(_ context.Context, streamID, fragmentID string) error {
	m.mu.Lock()
	sm := m.index[streamID]
	if sm == nil || sm[fragmentID] == nil {
		m.mu.Unlock()
		return domain.ErrFragmentNotFound
	}
	rec := sm[fragmentID]
	delete(sm, fragmentID)
	m.mu.Unlock()

	for _, p := range rec.paths {
		if p != "" {
			_ = os.Remove(p)
		}
	}
	return nil
}

// ExportClip concatenates matching fragments in [from, to] in chronological order for direct :8080 download.
func (m *ArchiveManager) ExportClip(ctx context.Context, streamID string, from, to time.Time) ([]byte, string, error) {
	list, err := m.ListByStream(ctx, streamID, from, to, 1000)
	if err != nil || len(list) == 0 {
		return nil, "", domain.ErrFragmentNotFound
	}
	sort.Slice(list, func(i, j int) bool { return list[i].StartTime.Before(list[j].StartTime) })

	var buf bytes.Buffer
	contentType := "video/mp4"
	for _, f := range list {
		if f.ContentType != "" {
			contentType = f.ContentType
		}
		_, b, err := m.FindByID(ctx, streamID, f.ID)
		if err == nil && len(b) > 0 {
			_, _ = buf.Write(b)
		}
	}
	if buf.Len() == 0 {
		return nil, "", domain.ErrFragmentNotFound
	}
	return buf.Bytes(), contentType, nil
}
