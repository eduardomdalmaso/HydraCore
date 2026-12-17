package main

import (
	"context"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"hydrastream/internal/adapters/secondary/cloudspool"
	"hydrastream/internal/adapters/secondary/storagepool"
	"hydrastream/internal/application"
	"hydrastream/internal/domain"
	"hydrastream/internal/ports"
)

func setupStorageAndCloudFailover(
	streamService *application.StreamService,
	balancer *application.BalancerService,
	recPub ports.RecordingEventPublisher,
) (*cloudspool.FailoverRepository, func()) {
	spoolDir := strings.TrimSpace(os.Getenv("CLOUD_FAILOVER_SPOOL_DIR"))
	if spoolDir == "" {
		spoolDir = "recordings"
	}

	archiveMgr, err := storagepool.NewArchiveManager(spoolDir, func(level domain.LogLevel, msg string) {
		streamService.RecordLog(level, "storage_pool", msg, nil)
	})
	if err != nil {
		log.Printf("⚠️ [ArchiveStorage] Fallback to in-memory spool (%v)\n", err)
		return nil, func() {}
	}
	streamService.SetArchiveManager(archiveMgr)
	archiveMgr.Start(context.Background(), 30*time.Second)

	endpoint := strings.TrimSpace(os.Getenv("CLOUD_S3_ENDPOINT"))
	bucket := strings.TrimSpace(os.Getenv("CLOUD_S3_BUCKET"))

	bulkCfg := domain.DefaultBulkSegmentConfig()
	if sec, err := strconv.Atoi(strings.TrimSpace(os.Getenv("CLOUD_FAILOVER_BULK_SECONDS"))); err == nil && sec > 0 {
		bulkCfg.BulkFlushDuration = time.Duration(sec) * time.Second
	}
	if mb, err := strconv.ParseInt(strings.TrimSpace(os.Getenv("CLOUD_FAILOVER_MAX_FLUSH_MB")), 10, 64); err == nil && mb > 0 {
		bulkCfg.BulkMaxBytes = mb * 1024 * 1024
	}

	var s3Client ports.ObjectStorageClient
	if endpoint != "" && bucket != "" {
		cli, err := cloudspool.NewS3SigV4Client(cloudspool.S3Config{
			Endpoint:  endpoint,
			Region:    os.Getenv("CLOUD_S3_REGION"),
			Bucket:    bucket,
			AccessKey: os.Getenv("CLOUD_S3_ACCESS_KEY"),
			SecretKey: os.Getenv("CLOUD_S3_SECRET_KEY"),
		})
		if err != nil {
			log.Printf("⚠️ [CloudFailover] Invalid S3 config (%v); running local ArchiveManager + Outbox WAL\n", err)
		} else {
			s3Client = cli
		}
	}

	repo, err := cloudspool.NewFailoverRepositoryWithLocal(archiveMgr, spoolDir, bucket, s3Client, balancer, recPub, bulkCfg)
	if err != nil {
		streamService.SetFragmentRepository(archiveMgr)
		return nil, archiveMgr.Stop
	}

	streamService.SetFragmentRepository(repo)
	repo.Start(context.Background(), 3*time.Second)
	log.Printf(
		"💾 [RecordingServer] ArchiveManager + Outbox Failover active | Dir=%s | CloudBucket=%s\n",
		spoolDir, bucket,
	)
	return repo, func() {
		repo.Stop()
		archiveMgr.Stop()
	}
}
