//go:build unit

package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Recover using only the completion marker and the objects it names. No lookup
// in backup_records is possible when the machine that created the dump is down.
func TestBackupManifestRemoteRecovery(t *testing.T) {
	for _, tc := range []struct {
		name  string
		parts bool
	}{
		{"single", false},
		{"split", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newMockSettingRepo()
			seedS3Config(t, repo)
			content := entropyBackupFixture(512)
			store := newMockObjectStore()
			svc := newTestBackupService(repo, &compactTestDumper{mockDumper: mockDumper{dumpData: content}}, store)
			svc.siteID = "backup-source"
			if tc.parts {
				svc.partSizeBytes = 32
			}
			if tc.parts {
				_, err := svc.StartBackup(t.Context(), "manual", 1)
				require.NoError(t, err)
				svc.wg.Wait()
			} else {
				_, err := svc.createBackup(t.Context(), "scheduled", 1, &BackupScheduleConfig{Compact: true})
				require.NoError(t, err)
			}
			var keys []string
			for key := range store.objects {
				if strings.HasPrefix(key, "backups/manifests/") {
					keys = append(keys, key)
				}
			}
			require.Len(t, keys, 1)
			var manifest backupManifest
			require.NoError(t, json.Unmarshal(store.objects[keys[0]], &manifest))
			require.Equal(t, 1, manifest.Version)
			require.Equal(t, svc.siteID, manifest.SiteID)
			require.Equal(t, !tc.parts, manifest.Compact)
			require.Equal(t, "postgres", manifest.BackupType)
			require.NotEmpty(t, manifest.FinishedAt)
			var compressed bytes.Buffer
			if tc.parts {
				require.Empty(t, manifest.S3Key)
				require.Greater(t, len(manifest.Parts), 1)
				for i, part := range manifest.Parts {
					data := store.objects[part.S3Key]
					require.Equal(t, i+1, part.Index)
					require.EqualValues(t, len(data), part.SizeBytes)
					require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(data)), part.SHA256)
					compressed.Write(data)
				}
			} else {
				require.Empty(t, manifest.Parts)
				require.NotEmpty(t, manifest.S3Key)
				compressed.Write(store.objects[manifest.S3Key])
			}
			require.EqualValues(t, compressed.Len(), manifest.SizeBytes)
			require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(compressed.Bytes())), manifest.SHA256)
			require.Equal(t, gzipBackupBytes(t, content), compressed.Bytes())
			record, err := svc.GetBackupRecord(t.Context(), manifest.ID)
			require.NoError(t, err)
			require.Equal(t, keys[0], record.ManifestKey)
			require.Equal(t, manifest.SHA256, record.SHA256)
			require.Equal(t, manifest.FinishedAt, record.FinishedAt)
			store.failDeleteKeys[record.ManifestKey] = fmt.Errorf("unavailable")
			require.Error(t, svc.DeleteBackup(t.Context(), manifest.ID))
			require.Greater(t, len(store.objects), 1, "available marker still references complete data")
			delete(store.failDeleteKeys, record.ManifestKey)
			require.NoError(t, svc.DeleteBackup(t.Context(), manifest.ID))
			require.Empty(t, store.objects)
		})
	}
}

type failedManifestStore struct{ *mockObjectStore }

func (s *failedManifestStore) Upload(ctx context.Context, key string, r io.Reader, kind string) (int64, error) {
	_, err := s.mockObjectStore.Upload(ctx, key, r, kind)
	if err != nil {
		return 0, err
	}
	return 0, fmt.Errorf("manifest response lost")
}

func TestBackupManifestFailureWithdrawsMarkerAndPayload(t *testing.T) {
	repo := newMockSettingRepo()
	seedS3Config(t, repo)
	store := &failedManifestStore{newMockObjectStore()}
	svc := newTestBackupService(repo, &mockDumper{dumpData: []byte("dump")}, store.mockObjectStore)
	svc.storeFactory = func(context.Context, *BackupS3Config) (BackupObjectStore, error) { return store, nil }
	record, err := svc.CreateBackup(t.Context(), "manual", 1)
	require.ErrorContains(t, err, "publish backup manifest")
	require.Equal(t, "failed", record.Status)
	require.Empty(t, store.objects)
	require.Equal(t, []string{record.ManifestKey, record.S3Key}, store.deletedKeys)
}
