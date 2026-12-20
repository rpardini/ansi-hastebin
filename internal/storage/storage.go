package storage

import "time"

type Storage interface {
	Set(key string, value string, skip_expiration bool) error
	Get(key string, skip_expiration bool) (string, error)
	Close() error
}

// DeleteAfterStorage persists a paste with a fixed lifetime. Implementations
// must not extend this deadline when the paste is read.
type DeleteAfterStorage interface {
	SetWithDeleteAfter(key, value string, deleteAfter time.Duration) error
}

type ExpiredPasteCleaner interface {
	CleanupExpired() (int, error)
}

// Blob is a stored paste as bytes. Encoding is "" for a plain text paste,
// or the encoding ("zstd", "gzip") of a paste stored compressed.
type Blob struct {
	Data     []byte
	Encoding string
}

// BlobStorage stores pastes as bytes with an encoding, as clients upload
// them, and reads any paste back without decoding it.
type BlobStorage interface {
	// SetBlob stores data in the given encoding. deleteAfter > 0 sets a fixed
	// lifetime like SetWithDeleteAfter; otherwise skipExpiration works as in Set.
	SetBlob(key string, data []byte, encoding string, deleteAfter time.Duration, skipExpiration bool) error
	// GetBlob reads a paste without decoding it; skipExpiration works as in Get.
	GetBlob(key string, skipExpiration bool) (Blob, error)
}
