package storage

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/redis/go-redis/v9"
)

type RedisStorage struct {
	client     *redis.Client
	expiration time.Duration
}

func NewRedisStorage(host string, port int, username string, password string, expiration time.Duration) *RedisStorage {
	client := redis.NewClient(&redis.Options{
		Addr:     host + ":" + strconv.Itoa(port),
		Username: username,
		Password: password,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Check if connection is established with 5s timeout
	if status := client.Ping(ctx); status.Err() != nil {
		log.Fatal().Err(status.Err()).Msg("Failed to connect to Redis")
	}

	return &RedisStorage{client: client, expiration: expiration}
}

var _ Storage = (*RedisStorage)(nil)
var _ BlobStorage = (*RedisStorage)(nil)

// The marker has the same lifetime as its value and disappears with it.
func redisExpiryMarker(key string) string { return key + ":fixed-expiration" }

func redisEncodingMarker(key string) string { return key + ":encoding" }

func (s *RedisStorage) Set(key, value string, skipExpiration bool) error {
	expiry := s.expiration
	if skipExpiration {
		expiry = 0
	}
	return s.set(key, value, "", expiry, skipExpiration)
}

func (s *RedisStorage) SetWithDeleteAfter(key, value string, deleteAfter time.Duration) error {
	return s.set(key, value, "", deleteAfter, true)
}

// SetBlob stores the encoding in a marker key next to the paste, written in
// the same transaction and with the same lifetime.
func (s *RedisStorage) SetBlob(key string, data []byte, encoding string, deleteAfter time.Duration, skipExpiration bool) error {
	if deleteAfter > 0 {
		return s.set(key, data, encoding, deleteAfter, true)
	}
	expiry := s.expiration
	if skipExpiration {
		expiry = 0
	}
	return s.set(key, data, encoding, expiry, skipExpiration)
}

func (s *RedisStorage) set(key string, value any, encoding string, expiry time.Duration, fixed bool) error {
	ctx := context.Background()
	_, err := s.client.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.Set(ctx, key, value, expiry)
		if fixed {
			pipe.Set(ctx, redisExpiryMarker(key), "1", expiry)
		} else {
			pipe.Del(ctx, redisExpiryMarker(key))
		}
		if encoding != "" {
			pipe.Set(ctx, redisEncodingMarker(key), encoding, expiry)
		} else {
			pipe.Del(ctx, redisEncodingMarker(key))
		}
		return nil
	})
	return err
}

// redisRead returns {value, encoding} and slides the expiration of the paste
// and its encoding marker unless the paste has a fixed lifetime or ARGV[1] is 0.
var redisRead = redis.NewScript(`
local value = redis.call('GET', KEYS[1])
if not value then
    return false
end
local encoding = redis.call('GET', KEYS[3]) or ''
if ARGV[1] ~= '0' and redis.call('EXISTS', KEYS[2]) == 0 then
    redis.call('PEXPIRE', KEYS[1], ARGV[1])
    if encoding ~= '' then
        redis.call('PEXPIRE', KEYS[3], ARGV[1])
    end
end
return {value, encoding}
`)

func (s *RedisStorage) Get(key string, skipExpiration bool) (string, error) {
	blob, err := s.GetBlob(key, skipExpiration)
	return string(blob.Data), err
}

func (s *RedisStorage) GetBlob(key string, skipExpiration bool) (Blob, error) {
	ctx := context.Background()
	ttl := "0"
	if !skipExpiration && s.expiration > 0 {
		ttl = strconv.FormatInt(max(1, s.expiration.Milliseconds()), 10)
	}
	result, err := redisRead.Run(ctx, s.client, []string{key, redisExpiryMarker(key), redisEncodingMarker(key)}, ttl).StringSlice()
	if err != nil {
		return Blob{}, err
	}
	if len(result) != 2 {
		return Blob{}, fmt.Errorf("unexpected redis reply for %q", key)
	}
	return Blob{Data: []byte(result[0]), Encoding: result[1]}, nil
}

func (s *RedisStorage) Close() error {
	return s.client.Close()
}
