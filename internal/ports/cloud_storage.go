package ports

import "context"

// ObjectStorageClient abstracts S3-compatible cloud object storage (AWS S3, R2, B2, MinIO, GCS).
type ObjectStorageClient interface {
	PutObject(ctx context.Context, key string, data []byte, contentType string) error
	GetObject(ctx context.Context, key string) ([]byte, error)
}

// MasterHealthChecker reports whether the Cluster Master / Control Plane link is currently reachable.
type MasterHealthChecker interface {
	IsMasterOnline() bool
}
