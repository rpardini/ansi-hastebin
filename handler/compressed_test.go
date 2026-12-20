package handler

import (
	"bytes"
	"compress/gzip"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/armbian/ansi-hastebin/internal/storage"
	"github.com/go-chi/chi/v5"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

var logText = []byte(strings.Repeat("\x1b[32mI\x1b[0m: build log line\n", 2000))

// pipedZstd is `printf 'hello from a pipe\n' | zstd`: the CLI cannot know the
// size of a pipe, so the frame does not declare it.
var pipedZstd = []byte{0x28, 0xb5, 0x2f, 0xfd, 0x04, 0x58, 0x91, 0x00, 0x00, 'h', 'e', 'l', 'l', 'o', ' ', 'f', 'r',
	'o', 'm', ' ', 'a', ' ', 'p', 'i', 'p', 'e', '\n', 0xa3, 0x2a, 0x19, 0x5e}

func zstdFrame(t *testing.T, sized bool) []byte {
	t.Helper()
	if !sized {
		return pipedZstd
	}
	enc, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	return enc.EncodeAll(logText, nil)
}

func gzipStream(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, err := w.Write(logText)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes()
}

func compressedRouter(t *testing.T) (*DocumentHandler, *mockStorage, http.Handler) {
	t.Helper()
	store := &mockStorage{data: map[string]string{}}
	h := NewDocumentHandler(6, 1024, store, &mockKeyGenerator{fixedKey: "test123"})
	h.MaxCompressedLength = 1 << 20
	h.MaxDecompressedLength = 1 << 20
	router := chi.NewRouter()
	h.RegisterRoutes(router)
	return h, store, router
}

func request(router http.Handler, method, path string, body []byte, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.Host = "paste.example"
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	return rec
}

func TestCompressedUpload(t *testing.T) {
	for _, tc := range []struct {
		name, path, encoding string
		data                 []byte
	}{
		{"zstd", "/log/zstd", "zstd", zstdFrame(t, true)},
		{"gzip", "/log/gzip", "gzip", gzipStream(t)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, method := range []string{http.MethodPost, http.MethodPut} {
				_, store, router := compressedRouter(t)
				resp := request(router, method, tc.path, tc.data, nil)
				require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
				require.Equal(t, "\nhttps://paste.example/test123\n\n", resp.Body.String())
				require.Equal(t, storage.Blob{Data: tc.data, Encoding: tc.encoding}, store.blobs["test123"])
			}
		})
	}
}

func TestCompressedUploadRejects(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		data       []byte
		status     int
		hint       string
	}{
		{"piped zstd", "/log/zstd", zstdFrame(t, false), 400, "does not declare its decompressed size"},
		{"plain text as zstd", "/log/zstd", logText[:100], 400, "not zstd data"},
		{"zstd as gzip", "/log/gzip", zstdFrame(t, true), 400, "not gzip data"},
		{"truncated", "/log/zstd", zstdFrame(t, true)[:50], 400, "invalid"},
		{"empty", "/log/gzip", nil, 400, "not gzip data"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, store, router := compressedRouter(t)
			resp := request(router, http.MethodPost, tc.path, tc.data, nil)
			require.Equal(t, tc.status, resp.Code)
			require.Contains(t, resp.Body.String(), tc.hint)
			require.Contains(t, resp.Body.String(), "| gzip | curl --data-binary @- https://paste.example/log/gzip")
			require.Empty(t, store.blobs)
		})
	}

	t.Run("decompressed too large", func(t *testing.T) {
		h, _, router := compressedRouter(t)
		h.MaxDecompressedLength = int64(len(logText)) - 1
		resp := request(router, http.MethodPost, "/log/zstd", zstdFrame(t, true), nil)
		require.Equal(t, http.StatusRequestEntityTooLarge, resp.Code)
		require.Contains(t, resp.Body.String(), "too large")
	})

	t.Run("compressed too large", func(t *testing.T) {
		h, _, router := compressedRouter(t)
		h.MaxCompressedLength = 10
		resp := request(router, http.MethodPost, "/log/gzip", gzipStream(t), nil)
		require.Equal(t, http.StatusRequestEntityTooLarge, resp.Code)
	})

	t.Run("delete-after", func(t *testing.T) {
		h, store, router := compressedRouter(t)
		resp := request(router, http.MethodPost, "/log/gzip", gzipStream(t), map[string]string{"X-Delete-After": "1h"})
		require.Equal(t, http.StatusForbidden, resp.Code)
		h.DeleteAfterEnabled = true
		resp = request(router, http.MethodPost, "/log/gzip", gzipStream(t), map[string]string{"X-Delete-After": "nope"})
		require.Equal(t, http.StatusBadRequest, resp.Code)
		resp = request(router, http.MethodPost, "/log/gzip", gzipStream(t), map[string]string{"X-Delete-After": "1h"})
		require.Equal(t, http.StatusOK, resp.Code)
		require.Equal(t, "gzip", store.blobs["test123"].Encoding)
	})

	t.Run("storage error", func(t *testing.T) {
		_, store, router := compressedRouter(t)
		store.err = errors.New("disk full")
		resp := request(router, http.MethodPost, "/log/zstd", zstdFrame(t, true), nil)
		require.Equal(t, http.StatusInternalServerError, resp.Code)
	})

	t.Run("backend without blobs", func(t *testing.T) {
		h := NewDocumentHandler(6, 1024, &textOnlyStorage{}, &mockKeyGenerator{fixedKey: "test123"})
		router := chi.NewRouter()
		h.RegisterRoutes(router)
		resp := request(router, http.MethodPost, "/log/zstd", zstdFrame(t, true), nil)
		require.Equal(t, http.StatusNotImplemented, resp.Code)
	})
}

type textOnlyStorage struct{}

func (textOnlyStorage) Get(string, bool) (string, error) { return "", errors.New("not found") }
func (textOnlyStorage) Set(string, string, bool) error   { return nil }
func (textOnlyStorage) Close() error                     { return nil }

func TestCompressedRead(t *testing.T) {
	frame := zstdFrame(t, true)
	// Like `zstd --long=24`: window 2^24, size 0, one empty raw block.
	longWindow := []byte{0x28, 0xB5, 0x2F, 0xFD, 0x80, 14 << 3, 0, 0, 0, 0, 0x01, 0x00, 0x00}
	_, store, router := compressedRouter(t)
	store.blobs = map[string]storage.Blob{
		"zst":  {Data: frame, Encoding: "zstd"},
		"long": {Data: longWindow, Encoding: "zstd"},
		"gz":   {Data: gzipStream(t), Encoding: "gzip"},
	}
	store.data["plain"] = "hello"
	browser := map[string]string{"Accept-Encoding": "gzip, deflate, br, zstd"}

	t.Run("blob native", func(t *testing.T) {
		resp := request(router, http.MethodGet, "/blob/zst", nil, browser)
		require.Equal(t, http.StatusOK, resp.Code)
		require.Equal(t, "zstd", resp.Header().Get("Content-Encoding"))
		require.Equal(t, "content-encoding", resp.Header().Get("X-Paste-Transfer"))
		require.Equal(t, "zstd", resp.Header().Get("X-Paste-Encoding"))
		require.Equal(t, "text/plain; charset=UTF-8", resp.Header().Get("Content-Type"))
		require.Equal(t, strconv.Itoa(len(logText)), resp.Header().Get("X-Decompressed-Size"))
		require.Contains(t, resp.Header().Values("Vary"), "Accept-Encoding")
		require.Equal(t, frame, resp.Body.Bytes())
	})

	t.Run("blob raw", func(t *testing.T) {
		for name, headers := range map[string]map[string]string{
			"no accept-encoding": nil,
			"forced raw":         {"Accept-Encoding": "zstd", "X-Paste-Raw": "1"},
			"q=0":                {"Accept-Encoding": "gzip, zstd;q=0"},
		} {
			resp := request(router, http.MethodGet, "/blob/zst", nil, headers)
			require.Equal(t, http.StatusOK, resp.Code, name)
			require.Empty(t, resp.Header().Get("Content-Encoding"), name)
			require.Equal(t, "raw", resp.Header().Get("X-Paste-Transfer"), name)
			require.Equal(t, "application/zstd", resp.Header().Get("Content-Type"), name)
			require.Equal(t, frame, resp.Body.Bytes(), name)
		}
	})

	t.Run("blob large window is never native", func(t *testing.T) {
		resp := request(router, http.MethodGet, "/blob/long", nil, browser)
		require.Equal(t, "raw", resp.Header().Get("X-Paste-Transfer"))
	})

	t.Run("blob gzip and plain", func(t *testing.T) {
		resp := request(router, http.MethodGet, "/blob/gz", nil, browser)
		require.Equal(t, "gzip", resp.Header().Get("Content-Encoding"))
		require.Equal(t, strconv.Itoa(len(logText)), resp.Header().Get("X-Decompressed-Size"))
		resp = request(router, http.MethodGet, "/blob/plain.ans", nil, browser)
		require.Equal(t, "identity", resp.Header().Get("X-Paste-Encoding"))
		require.Empty(t, resp.Header().Get("Content-Encoding"))
		require.Equal(t, "hello", resp.Body.String())
		resp = request(router, http.MethodHead, "/blob/zst", nil, nil)
		require.Equal(t, http.StatusOK, resp.Code)
		require.Empty(t, resp.Body.Bytes())
		require.Equal(t, "application/zstd", resp.Header().Get("Content-Type"))
		resp = request(router, http.MethodGet, "/blob/nope", nil, browser)
		require.Equal(t, http.StatusNotFound, resp.Code)
	})

	t.Run("raw", func(t *testing.T) {
		resp := request(router, http.MethodGet, "/raw/zst", nil, nil)
		require.Equal(t, http.StatusNotAcceptable, resp.Code)
		require.Contains(t, resp.Body.String(), "curl --compressed https://paste.example/raw/zst")
		require.Contains(t, resp.Body.String(), "curl -s https://paste.example/blob/zst | zstd -d")
		resp = request(router, http.MethodGet, "/raw/gz", nil, map[string]string{"Accept-Encoding": "zstd"})
		require.Equal(t, http.StatusNotAcceptable, resp.Code)
		require.Contains(t, resp.Body.String(), "| gzip -d")

		resp = request(router, http.MethodGet, "/raw/zst", nil, map[string]string{"Accept-Encoding": "deflate, gzip, br, zstd"})
		require.Equal(t, http.StatusOK, resp.Code)
		require.Equal(t, "zstd", resp.Header().Get("Content-Encoding"))
		require.Equal(t, frame, resp.Body.Bytes())
		// curl takes windows browsers refuse.
		resp = request(router, http.MethodGet, "/raw/long", nil, map[string]string{"Accept-Encoding": "zstd"})
		require.Equal(t, "zstd", resp.Header().Get("Content-Encoding"))
	})

	t.Run("documents", func(t *testing.T) {
		resp := request(router, http.MethodGet, "/documents/zst", nil, browser)
		require.Equal(t, http.StatusNotAcceptable, resp.Code)
		require.JSONEq(t, `{"message": "This paste is stored zstd-compressed; read it from /blob/zst.", "encoding": "zstd", "blob": "/blob/zst"}`, resp.Body.String())
		resp = request(router, http.MethodGet, "/documents/plain", nil, nil)
		require.Equal(t, http.StatusOK, resp.Code)
		require.JSONEq(t, `{"data": "hello", "key": "plain"}`, resp.Body.String())
	})
}

func TestAcceptsEncoding(t *testing.T) {
	for header, want := range map[string]bool{
		"":                           false,
		"zstd":                       true,
		"gzip, deflate, br, zstd":    true,
		"ZSTD;q=0.5":                 true,
		"zstd;q=0":                   false,
		"zstd; q=0.0, gzip":          false,
		"zstdx, xzstd":               false,
		"*":                          false,
		"identity, gzip;q=1.0, zstd": true,
	} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Accept-Encoding", header)
		require.Equal(t, want, acceptsEncoding(req, "zstd"), header)
	}
}
