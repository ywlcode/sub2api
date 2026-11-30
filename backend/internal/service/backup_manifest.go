package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
	"time"
)

// Only completed uploads have this independently discoverable object. Its
// checksum covers the gzip byte stream, including the trailer, before splitting.
type backupManifest struct {
	Version    int          `json:"version"`
	SiteID     string       `json:"site_id,omitempty"`
	ID         string       `json:"id"`
	BackupType string       `json:"backup_type"`
	Compact    bool         `json:"compact"`
	StartedAt  string       `json:"started_at"`
	FinishedAt string       `json:"finished_at"`
	FileName   string       `json:"file_name"`
	SizeBytes  int64        `json:"size_bytes"`
	SHA256     string       `json:"sha256"`
	S3Key      string       `json:"s3_key,omitempty"`
	Parts      []BackupPart `json:"parts,omitempty"`
}

func backupManifestKey(cfg *BackupS3Config, started time.Time, id string) string {
	prefix := strings.TrimRight(cfg.Prefix, "/")
	if prefix == "" {
		prefix = "backups"
	}
	return prefix + "/manifests/" + started.UTC().Format("20060102T150405Z") + "-" + id + ".json"
}

func uploadBackupFile(ctx context.Context, store BackupObjectStore, key, filename, kind string, size int64) error {
	n, err := store.UploadFile(ctx, key, filename, kind)
	if err == nil && n != size {
		return fmt.Errorf("short upload of %s: got %d bytes, want %d", path.Base(key), n, size)
	}
	return err
}

func (s *BackupService) uploadBackupArchive(ctx context.Context, record *BackupRecord, store BackupObjectStore, cfg *BackupS3Config, archivePath string) error {
	err := s.uploadBackupPayload(ctx, record, store, cfg, archivePath)
	if err == nil {
		record.FinishedAt = time.Now().Format(time.RFC3339)
		manifest := backupManifest{
			Version: 1, SiteID: s.siteID, ID: record.ID, BackupType: record.BackupType,
			Compact: record.Compact, StartedAt: record.StartedAt, FinishedAt: record.FinishedAt,
			FileName: record.FileName, SizeBytes: record.SizeBytes, SHA256: record.SHA256,
			S3Key: record.S3Key, Parts: record.Parts,
		}
		var data []byte
		data, err = json.Marshal(manifest)
		if err == nil {
			var n int64
			n, err = store.Upload(ctx, record.ManifestKey, bytes.NewReader(data), "application/json")
			if err == nil && n != int64(len(data)) {
				err = fmt.Errorf("short manifest upload: got %d bytes, want %d", n, len(data))
			}
		}
		if err == nil {
			return nil
		}
		err = fmt.Errorf("publish backup manifest: %w", err)
	}
	// A timed out PUT may have reached storage. Withdraw the completion marker
	// before removing payloads, even when the original request was cancelled.
	cleanupCtx, cancel := context.WithTimeout(context.Background(), backupObjectCleanupTimeout)
	defer cancel()
	return errors.Join(err, deleteBackupObjectKeys(cleanupCtx, store, record))
}
