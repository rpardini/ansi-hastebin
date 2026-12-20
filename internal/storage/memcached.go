package storage

import (
	"fmt"
	"strconv"
	"time"

	"github.com/bradfitz/gomemcache/memcache"
	"github.com/rs/zerolog/log"
)

const fixedExpirationFlag uint32 = 1

// Encoding flags of compressed pastes, next to fixedExpirationFlag.
const (
	zstdEncodingFlag uint32 = 2
	gzipEncodingFlag uint32 = 4
)

var memcachedEncodingFlags = map[string]uint32{"": 0, "zstd": zstdEncodingFlag, "gzip": gzipEncodingFlag}

type MemcachedStorage struct {
	client     *memcache.Client
	expiration int
}

func (s *MemcachedStorage) SetWithDeleteAfter(key, value string, deleteAfter time.Duration) error {
	seconds := int32((deleteAfter + time.Second - 1) / time.Second)
	return s.client.Set(&memcache.Item{Key: key, Value: []byte(value), Expiration: seconds, Flags: fixedExpirationFlag})
}

func NewMemcachedStorage(host string, port int, expiration int) *MemcachedStorage {
	client := memcache.New(host + ":" + strconv.Itoa(port))

	// Check if connection is established
	if err := client.Ping(); err != nil {
		log.Error().Err(err).Msg("Failed to connect to Memcached")
	}

	return &MemcachedStorage{client: client, expiration: expiration}
}

var _ Storage = (*MemcachedStorage)(nil)
var _ BlobStorage = (*MemcachedStorage)(nil)

func (s *MemcachedStorage) Set(key string, value string, skip_expiration bool) error {
	item := &memcache.Item{
		Key:        key,
		Value:      []byte(value),
		Expiration: int32(s.expiration),
	}
	if skip_expiration {
		item.Expiration = 0
		item.Flags = fixedExpirationFlag
	}
	return s.client.Set(item)
}

func (s *MemcachedStorage) Get(key string, skip_expiration bool) (string, error) {
	blob, err := s.GetBlob(key, skip_expiration)
	return string(blob.Data), err
}

// SetBlob keeps the encoding in the item flags. Memcached's default item size
// limit is 1 MB.
func (s *MemcachedStorage) SetBlob(key string, data []byte, encoding string, deleteAfter time.Duration, skipExpiration bool) error {
	flags, ok := memcachedEncodingFlags[encoding]
	if !ok {
		return fmt.Errorf("unsupported encoding %q", encoding)
	}
	item := &memcache.Item{Key: key, Value: data, Expiration: int32(s.expiration), Flags: flags}
	switch {
	case deleteAfter > 0:
		item.Expiration = int32((deleteAfter + time.Second - 1) / time.Second)
		item.Flags |= fixedExpirationFlag
	case skipExpiration:
		item.Expiration = 0
		item.Flags |= fixedExpirationFlag
	}
	return s.client.Set(item)
}

func (s *MemcachedStorage) GetBlob(key string, skipExpiration bool) (Blob, error) {
	item, err := s.client.Get(key)
	if err != nil {
		return Blob{}, err
	}

	if !skipExpiration && s.expiration > 0 && item.Flags&fixedExpirationFlag == 0 {
		if err := s.client.Touch(key, int32(s.expiration)); err != nil {
			return Blob{}, err
		}
	}

	var encoding string
	for name, flag := range memcachedEncodingFlags {
		if flag != 0 && item.Flags&flag != 0 {
			encoding = name
		}
	}
	return Blob{Data: item.Value, Encoding: encoding}, nil
}

func (s *MemcachedStorage) Close() error {
	return s.client.Close()
}
