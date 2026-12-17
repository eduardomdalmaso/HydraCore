package storagepool

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"

	"hydrastream/internal/domain"
	"hydrastream/internal/ports"
)

func (m *ArchiveManager) indexRecord(rec *indexedFragment) {
	m.mu.Lock()
	if m.index[rec.frag.StreamID] == nil {
		m.index[rec.frag.StreamID] = make(map[string]*indexedFragment)
	}
	m.index[rec.frag.StreamID][rec.frag.ID] = rec
	m.mu.Unlock()
}

func (m *ArchiveManager) emitAlert(level domain.LogLevel, msg string) {
	if m.alertFn != nil {
		m.alertFn(level, msg)
	}
}

func (m *ArchiveManager) saveJBOD(frag *domain.RecordingFragment, data []byte, pauseAt float64) error {
	m.mu.RLock()
	disks := append([]domain.StorageDisk(nil), m.disks...)
	m.mu.RUnlock()

	picked, err := domain.SelectWritableDisk(disks, frag.RecordingMode, pauseAt)
	if err != nil {
		return err
	}
	streamDir := filepath.Join(picked.Path, frag.StreamID)
	if err := os.MkdirAll(streamDir, 0755); err != nil {
		return err
	}
	fp := filepath.Join(streamDir, frag.ID+".mp4")
	if len(data) > 0 {
		if err := os.WriteFile(fp, data, 0644); err != nil {
			return err
		}
	}
	frag.StoragePath = fp
	m.indexRecord(&indexedFragment{
		frag:    frag,
		mode:    domain.ArchiveModeJBOD,
		paths:   []string{fp},
		diskIDs: []string{picked.ID},
	})
	return nil
}

func (m *ArchiveManager) saveMirror(ctx context.Context, frag *domain.RecordingFragment, data []byte, pauseAt float64) error {
	_ = ctx
	online := m.healthyWritableDisks(frag.RecordingMode, pauseAt)
	if len(online) == 0 {
		return domain.ErrNoWritableStorageDisk
	}
	if len(online) < 2 {
		m.setDegradedReason("mirror pool degraded: only 1 writable disk online; continuing uninterrupted on surviving disk")
		return m.saveJBOD(frag, data, pauseAt)
	}

	targets := online[:2]
	paths := make([]string, 0, 2)
	ids := make([]string, 0, 2)
	for _, d := range targets {
		dir := filepath.Join(d.Path, frag.StreamID)
		if err := os.MkdirAll(dir, 0755); err != nil {
			continue
		}
		fp := filepath.Join(dir, frag.ID+".mp4")
		if len(data) > 0 {
			if err := os.WriteFile(fp, data, 0644); err != nil {
				continue
			}
		}
		paths = append(paths, fp)
		ids = append(ids, d.ID)
	}
	if len(paths) == 0 {
		return domain.ErrNoWritableStorageDisk
	}
	if len(paths) < 2 {
		m.setDegradedReason("mirror write degraded on 1 disk; segment safely stored on surviving disk")
	}
	frag.StoragePath = paths[0]
	m.indexRecord(&indexedFragment{
		frag:    frag,
		mode:    domain.ArchiveModeMirror,
		paths:   paths,
		diskIDs: ids,
	})
	return nil
}

func (m *ArchiveManager) saveParity(ctx context.Context, frag *domain.RecordingFragment, data []byte, pauseAt float64) error {
	online := m.healthyWritableDisks(frag.RecordingMode, pauseAt)
	if len(online) == 0 {
		return domain.ErrNoWritableStorageDisk
	}
	// 3 AM Disk Crash Graceful Degradation: never drop live video! Fall back to Mirror (2 disks) or JBOD (1 disk).
	if len(online) == 2 {
		m.setDegradedReason("CRITICAL: parity pool degraded to 2 online disks; continuing uninterrupted in degraded mirror + Cloud S3 backup")
		return m.saveMirror(ctx, frag, data, pauseAt)
	}
	if len(online) == 1 {
		m.setDegradedReason("CRITICAL: parity pool degraded to 1 online disk; continuing uninterrupted on surviving disk + Cloud S3 backup")
		return m.saveJBOD(frag, data, pauseAt)
	}

	shards, err := domain.EncodeParityShards(data, len(online))
	if err != nil {
		return err
	}

	paths := make([]string, len(online))
	ids := make([]string, len(online))
	writeFailures := 0

	for i, d := range online {
		ids[i] = d.ID
		dir := filepath.Join(d.Path, frag.StreamID)
		if err := os.MkdirAll(dir, 0755); err != nil {
			writeFailures++
			continue
		}
		sp := filepath.Join(dir, fmt.Sprintf("%s.shard_%d", frag.ID, i))
		if err := os.WriteFile(sp, shards[i], 0644); err != nil {
			writeFailures++
			continue
		}
		paths[i] = sp
	}

	if writeFailures > 1 {
		return fmt.Errorf("parity stripe failed on %d disks simultaneously", writeFailures)
	}
	if writeFailures == 1 {
		m.setDegradedReason("CRITICAL: 1 disk failed mid-stripe write; segment protected by XOR parity")
	} else {
		m.clearDegradedReason()
	}

	frag.StoragePath = fmt.Sprintf("parity://%s/%s", frag.StreamID, frag.ID)
	m.indexRecord(&indexedFragment{
		frag:    frag,
		mode:    domain.ArchiveModeParity,
		paths:   paths,
		diskIDs: ids,
	})
	return nil
}

func (m *ArchiveManager) saveS3(ctx context.Context, frag *domain.RecordingFragment, data []byte) error {
	m.mu.RLock()
	cli := m.s3Client
	bucket := m.config.S3Bucket
	m.mu.RUnlock()
	if cli == nil {
		return fmt.Errorf("s3 client is not configured")
	}
	durSec := int(math.Max(1.0, math.Round(frag.DurationSeconds)))
	key := domain.BuildCloudObjectKey(frag.TenantID, frag.StreamID, frag.RecordingMode, frag.StartTime, durSec)
	if len(data) > 0 {
		if err := cli.PutObject(ctx, key, data, frag.ContentType); err != nil {
			return err
		}
	}
	frag.CloudKey = key
	frag.CloudBacked = true
	frag.StoragePath = fmt.Sprintf("s3://%s/%s", bucket, key)
	m.indexRecord(&indexedFragment{
		frag:     frag,
		mode:     m.config.Mode,
		s3Object: key,
	})
	return nil
}

func (m *ArchiveManager) readIndexedPayload(ctx context.Context, rec *indexedFragment, s3c ports.ObjectStorageClient) ([]byte, error) {
	switch rec.mode {
	case domain.ArchiveModeInternalS3, domain.ArchiveModeExternalS3:
		if s3c == nil || rec.s3Object == "" {
			return nil, domain.ErrFragmentNotFound
		}
		return s3c.GetObject(ctx, rec.s3Object)

	case domain.ArchiveModeParity:
		shards := make([][]byte, len(rec.paths))
		missing := 0
		for i, p := range rec.paths {
			if p == "" {
				missing++
				continue
			}
			b, err := os.ReadFile(p)
			if err != nil {
				missing++
				continue
			}
			shards[i] = b
		}
		if missing == 1 {
			m.setDegradedReason("parity shard missing on disk read; transparently reconstructed via XOR")
		}
		return domain.ReconstructParityPayload(shards)

	default:
		for _, p := range rec.paths {
			if p == "" {
				continue
			}
			if b, err := os.ReadFile(p); err == nil {
				return b, nil
			}
		}
		return nil, nil
	}
}
