package blob

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/moooyo/goby/internal/platform/s3client"
)

// StoreConfig selects either an S3-compatible object store (when S3Endpoint and
// S3Bucket are both set) or a local content-addressed filesystem store.
type StoreConfig struct {
	BlobDir        string
	S3Endpoint     string
	S3Region       string
	S3Bucket       string
	S3AccessKey    string
	S3SecretKey    string
	S3SessionToken string
	S3Prefix       string
	S3PathStyle    bool
}

// BuildStore constructs the configured blob Store and returns the underlying
// *s3client.Client when S3 mode is active (nil for local CAS).
func BuildStore(cfg StoreConfig) (Store, *s3client.Client, error) {
	if cfg.S3Endpoint != "" && cfg.S3Bucket != "" {
		s3c, err := s3client.New(s3client.Config{
			Endpoint:        cfg.S3Endpoint,
			Region:          cfg.S3Region,
			Bucket:          cfg.S3Bucket,
			AccessKeyID:     cfg.S3AccessKey,
			SecretAccessKey: cfg.S3SecretKey,
			SessionToken:    cfg.S3SessionToken,
			UsePathStyle:    cfg.S3PathStyle,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("init S3 client: %w", err)
		}
		store, err := NewS3Store(s3c, cfg.S3Prefix)
		if err != nil {
			return nil, nil, fmt.Errorf("init S3 blob store: %w", err)
		}
		return store, s3c, nil
	}

	blobDir := cfg.BlobDir
	if blobDir == "" {
		blobDir = filepath.Join(os.TempDir(), "goby-blobs")
	}
	store, err := NewLocalCAS(blobDir)
	if err != nil {
		return nil, nil, fmt.Errorf("init local blob CAS: %w", err)
	}
	return store, nil, nil
}
