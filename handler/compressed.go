package handler

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/armbian/ansi-hastebin/internal/compressed"
	"github.com/armbian/ansi-hastebin/internal/storage"
	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/rs/zerolog/log"
)

const (
	defaultMaxCompressedLength = 16 << 20
	// rawRequestHeader makes GET /blob/{id} skip Content-Encoding, so the
	// frontend can test its own decoders.
	rawRequestHeader = "X-Paste-Raw"
)

var compressedPasteCreated = promauto.NewCounterVec(prometheus.CounterOpts{
	Name: "hastebin_paste_created_compressed",
	Help: "The total number of pastes uploaded already compressed",
}, []string{"encoding"})

var encodingTools = map[string]string{compressed.EncodingZstd: "zstd -d", compressed.EncodingGzip: "gzip -d"}

// HandleCompressedLog returns a handler that stores a client-compressed paste
// as-is, after checking its headers, and replies like /log.
func (h *DocumentHandler) HandleCompressedLog(encoding string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		store, ok := h.Store.(storage.BlobStorage)
		if !ok {
			http.Error(w, "Compressed uploads are not supported by this storage backend.", http.StatusNotImplemented)
			return
		}
		limit := int64(h.MaxCompressedLength)
		if limit <= 0 {
			limit = defaultMaxCompressedLength
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		data, err := io.ReadAll(r.Body)
		if err != nil {
			var maxBytesErr *http.MaxBytesError
			if errors.As(err, &maxBytesErr) {
				http.Error(w, fmt.Sprintf("Compressed upload exceeds %d bytes.", limit), http.StatusRequestEntityTooLarge)
				return
			}
			log.Error().Err(err).Msg("Failed to read request body")
			http.Error(w, "Error reading request body.", http.StatusInternalServerError)
			return
		}

		info, err := compressed.Parse(encoding, data, compressed.Limits{MaxSize: h.MaxDecompressedLength, RequireSize: true})
		if err != nil {
			status := http.StatusBadRequest
			if errors.Is(err, compressed.ErrTooLarge) {
				status = http.StatusRequestEntityTooLarge
			}
			log.Info().Err(err).Str("encoding", encoding).Msg("Rejected compressed upload")
			http.Error(w, uploadHint(r.Host, encoding, err), status)
			return
		}

		key := h.KeyGenerator.Generate(h.KeyLength)
		deleteAfter, err := h.parseDeleteAfter(r.Header.Get("X-Delete-After"))
		if err == nil {
			err = store.SetBlob(key, data, encoding, deleteAfter, false)
		}
		if err != nil {
			switch {
			case errors.Is(err, errInvalidDeleteAfter):
				http.Error(w, "Invalid delete-after value.", http.StatusBadRequest)
			case errors.Is(err, errDeleteAfterDisabled):
				http.Error(w, "Delete-after is disabled.", http.StatusForbidden)
			default:
				log.Error().Err(err).Str("key", key).Msg("Failed to store compressed document")
				http.Error(w, "Error storing document.", http.StatusInternalServerError)
			}
			return
		}

		pasteCreated.Inc()
		compressedPasteCreated.WithLabelValues(encoding).Inc()
		log.Info().Str("key", key).Str("encoding", encoding).Int("size", len(data)).
			Int64("decompressed_size", info.DecompressedSize).Msg("Added compressed document")
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprintf(w, "\nhttps://%s/%s\n\n", r.Host, key)
	}
}

func uploadHint(host, encoding string, err error) string {
	var b strings.Builder
	switch {
	case errors.Is(err, compressed.ErrNoSize):
		b.WriteString("The zstd frame does not declare its decompressed size (was the input a pipe?).\n")
	case errors.Is(err, compressed.ErrTooLarge):
		b.WriteString("The decompressed paste would be too large: " + err.Error() + ".\n")
	case errors.Is(err, compressed.ErrNotZstd), errors.Is(err, compressed.ErrNotGzip):
		b.WriteString("The body is not " + encoding + " data. Plain text goes to /log.\n")
	default:
		b.WriteString("The " + encoding + " data is invalid: " + err.Error() + ".\n")
	}
	b.WriteString("Use one of:\n")
	fmt.Fprintf(&b, "  zstd -19 -c build.log | curl --data-binary @- https://%s/log/zstd\n", host)
	fmt.Fprintf(&b, "  dmesg --color=always | gzip | curl --data-binary @- https://%s/log/gzip\n", host)
	fmt.Fprintf(&b, "  dmesg --color=always | curl --data-binary @- https://%s/log\n", host)
	return b.String()
}

// readBlob reads a paste without decoding it. found is false for missing,
// expired or empty pastes.
func (h *DocumentHandler) readBlob(key string) (storage.Blob, bool) {
	if store, ok := h.Store.(storage.BlobStorage); ok {
		blob, err := store.GetBlob(key, false)
		return blob, err == nil && len(blob.Data) > 0
	}
	data, err := h.Store.Get(key, false)
	return storage.Blob{Data: []byte(data)}, err == nil && data != ""
}

// acceptsEncoding reports whether the Accept-Encoding header lists encoding
// with a non-zero quality.
func acceptsEncoding(r *http.Request, encoding string) bool {
	for _, header := range r.Header.Values("Accept-Encoding") {
		for item := range strings.SplitSeq(header, ",") {
			token, params, _ := strings.Cut(strings.TrimSpace(item), ";")
			if !strings.EqualFold(strings.TrimSpace(token), encoding) {
				continue
			}
			name, value, ok := strings.Cut(strings.TrimSpace(params), "=")
			if ok && strings.EqualFold(strings.TrimSpace(name), "q") {
				if q, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil && q <= 0 {
					return false
				}
			}
			return true
		}
	}
	return false
}

// writeCompressed sends a stored compressed paste as-is: with Content-Encoding
// when native is true, otherwise as an application/<encoding> body.
func writeCompressed(w http.ResponseWriter, r *http.Request, blob storage.Blob, info compressed.Info, native bool) {
	header := w.Header()
	header.Set("X-Paste-Encoding", blob.Encoding)
	if info.DecompressedSize >= 0 {
		header.Set("X-Decompressed-Size", strconv.FormatInt(info.DecompressedSize, 10))
	}
	if native {
		header.Set("Content-Type", "text/plain; charset=UTF-8")
		header.Set("Content-Encoding", blob.Encoding)
		header.Set("X-Paste-Transfer", "content-encoding")
	} else {
		header.Set("Content-Type", "application/"+blob.Encoding)
		header.Set("X-Paste-Transfer", "raw")
	}
	header.Set("Content-Length", strconv.Itoa(len(blob.Data)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		pasteRead.Inc()
		w.Write(blob.Data)
	}
}

// storedInfo reads the headers of a stored compressed paste. Old pastes that
// STORAGE_COMPRESSION wrote may lack a size; a damaged one is never sent native.
func storedInfo(key string, blob storage.Blob) compressed.Info {
	info, err := compressed.Parse(blob.Encoding, blob.Data, compressed.Limits{})
	if err != nil {
		log.Warn().Err(err).Str("key", key).Str("encoding", blob.Encoding).Msg("Stored compressed paste has bad headers")
		return compressed.Info{Encoding: blob.Encoding, DecompressedSize: -1}
	}
	return info
}

// HandleBlobGet serves a paste for the web viewer: plain text as-is, and a
// compressed paste without decoding it, natively when the client accepts it.
func (h *DocumentHandler) HandleBlobGet(w http.ResponseWriter, r *http.Request) {
	key, _, _ := strings.Cut(chi.URLParam(r, "id"), ".")
	blob, found := h.readBlob(key)
	if !found {
		http.Error(w, `{"message": "Document not found."}`, http.StatusNotFound)
		return
	}
	w.Header().Add("Vary", "Accept-Encoding")
	w.Header().Add("Vary", rawRequestHeader)
	if blob.Encoding == "" {
		w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
		w.Header().Set("X-Paste-Encoding", "identity")
		w.Header().Set("Content-Length", strconv.Itoa(len(blob.Data)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			pasteRead.Inc()
			w.Write(blob.Data)
		}
		return
	}
	info := storedInfo(key, blob)
	native := info.NativeOK && r.Header.Get(rawRequestHeader) == "" && acceptsEncoding(r, blob.Encoding)
	writeCompressed(w, r, blob, info, native)
}

// compressedNotAcceptable answers a client that cannot take the encoding of a
// compressed paste; the server never decodes pastes.
func compressedNotAcceptable(w http.ResponseWriter, r *http.Request, key string, blob storage.Blob, asJSON bool) {
	w.Header().Add("Vary", "Accept-Encoding")
	if asJSON {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotAcceptable)
		json.NewEncoder(w).Encode(struct {
			Message  string `json:"message"`
			Encoding string `json:"encoding"`
			Blob     string `json:"blob"`
		}{
			Message:  "This paste is stored " + blob.Encoding + "-compressed; read it from /blob/" + key + ".",
			Encoding: blob.Encoding,
			Blob:     "/blob/" + key,
		})
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
	w.WriteHeader(http.StatusNotAcceptable)
	fmt.Fprintf(w, "This paste is stored %s-compressed and your client did not send \"Accept-Encoding: %s\".\nUse one of:\n", blob.Encoding, blob.Encoding)
	fmt.Fprintf(w, "  curl --compressed https://%s/raw/%s\n", r.Host, key)
	fmt.Fprintf(w, "  curl -s https://%s/blob/%s | %s\n", r.Host, key, encodingTools[blob.Encoding])
}
