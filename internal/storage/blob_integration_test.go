//go:build integration

package storage

import (
	"bytes"
	"compress/gzip"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

func TestStorageBlob(t *testing.T) {
	text := bytes.Repeat([]byte("\x1b[1mbuild\x1b[0m log line\n"), 1000)
	enc, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	zstdData := enc.EncodeAll(text, nil)
	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	_, err = gw.Write(text)
	require.NoError(t, err)
	require.NoError(t, gw.Close())
	// A zstd frame holds bytes that are not valid UTF-8 and a NUL.
	require.Contains(t, string(zstdData), "\xb5")

	for _, tc := range []struct {
		name string
		open func(*testing.T) Storage
	}{
		{"redis", func(t *testing.T) Storage {
			host, port, cleanup := setupRedisContainer(t)
			t.Cleanup(cleanup)
			return NewRedisStorage(host, port, "", "", time.Hour)
		}},
		{"memcached", func(t *testing.T) Storage {
			host, port, cleanup := setupMemcachedContainer(t)
			t.Cleanup(cleanup)
			return NewMemcachedStorage(host, port, 3600)
		}},
		{"mongodb", func(t *testing.T) Storage {
			host, port, cleanup := setupMongoContainer(t)
			t.Cleanup(cleanup)
			return NewMongoDBStorage(host, port, "", "", "testdb", time.Hour)
		}},
		{"postgres", func(t *testing.T) Storage {
			host, port, cleanup := setupTestContainer(t)
			t.Cleanup(cleanup)
			return NewPostgresStorage(host, port, "test", "test", "testdb", 3600)
		}},
		{"s3", func(t *testing.T) Storage {
			host, port, cleanup := setupMinio(t)
			t.Cleanup(cleanup)
			return NewS3Storage(host, port, minioUser, minioPass, minioRegion, minioBucket)
		}},
		{"file", func(t *testing.T) Storage {
			return NewFileStorage(t.TempDir(), "zstd", 0)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := tc.open(t)
			t.Cleanup(func() { require.NoError(t, store.Close()) })
			blobs, ok := store.(BlobStorage)
			require.True(t, ok)
			missing := func(key string) bool {
				blob, err := blobs.GetBlob(key, false)
				return err != nil || len(blob.Data) == 0
			}

			require.NoError(t, blobs.SetBlob("gzip", gz.Bytes(), "gzip", 0, false))
			blob, err := blobs.GetBlob("gzip", false)
			require.NoError(t, err)
			require.Equal(t, Blob{Data: gz.Bytes(), Encoding: "gzip"}, blob)

			require.NoError(t, store.Set("plain", string(text), false))
			blob, err = blobs.GetBlob("plain", false)
			require.NoError(t, err)
			if tc.name == "file" { // STORAGE_COMPRESSION=zstd: stored compressed by the server
				require.Equal(t, "zstd", blob.Encoding)
			} else {
				require.Equal(t, Blob{Data: text}, blob)
			}

			// A fixed lifetime expires the paste and its encoding together; a
			// text paste written later under the same key is plain again.
			require.NoError(t, blobs.SetBlob("fixed", zstdData, "zstd", 3*time.Second, false))
			blob, err = blobs.GetBlob("fixed", false)
			require.NoError(t, err)
			require.Equal(t, Blob{Data: zstdData, Encoding: "zstd"}, blob)
			require.Eventually(t, func() bool { return missing("fixed") }, 8*time.Second, 100*time.Millisecond)
			if tc.name != "file" {
				require.NoError(t, store.Set("fixed", "replacement", false))
				blob, err = blobs.GetBlob("fixed", false)
				require.NoError(t, err)
				require.Equal(t, Blob{Data: []byte("replacement")}, blob)
			}
		})
	}
}
