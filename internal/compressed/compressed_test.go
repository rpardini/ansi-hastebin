package compressed

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

var text = []byte(strings.Repeat("\x1b[32mI\x1b[0m: some build log line with a counter\n", 5000))

func zstdAll(t *testing.T, data []byte, opts ...zstd.EOption) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil, opts...)
	require.NoError(t, err)
	return enc.EncodeAll(data, nil)
}

// zstdStream compresses like `zstd < pipe`: no content size unless size >= 0.
func zstdStream(t *testing.T, data []byte, size int64, opts ...zstd.EOption) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(nil, opts...)
	require.NoError(t, err)
	enc.ResetContentSize(&buf, size)
	_, err = enc.Write(data)
	require.NoError(t, err)
	require.NoError(t, enc.Close())
	return buf.Bytes()
}

func gzipData(t *testing.T, data []byte, header gzip.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	w.Header = header
	_, err := w.Write(data)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return buf.Bytes()
}

func TestParseZstd(t *testing.T) {
	strict := Limits{MaxSize: 1 << 20, RequireSize: true}

	frame := zstdAll(t, text)
	info, err := ParseZstd(frame, strict)
	require.NoError(t, err)
	require.Equal(t, int64(len(text)), info.DecompressedSize)
	require.True(t, info.NativeOK)
	require.Equal(t, EncodingZstd, info.Encoding)

	sized := zstdStream(t, text, int64(len(text)), zstd.WithEncoderCRC(true))
	info, err = ParseZstd(sized, strict)
	require.NoError(t, err)
	require.Equal(t, int64(len(text)), info.DecompressedSize)

	t.Run("multi frame and skippable", func(t *testing.T) {
		skippable := binary.LittleEndian.AppendUint32(nil, 0x184D2A5E)
		skippable = binary.LittleEndian.AppendUint32(skippable, 3)
		skippable = append(skippable, 1, 2, 3)
		data := append(append(append([]byte{}, frame...), skippable...), frame...)
		info, err := ParseZstd(data, strict)
		require.NoError(t, err)
		require.Equal(t, int64(2*len(text)), info.DecompressedSize)
	})

	t.Run("no size", func(t *testing.T) {
		// `printf 'hello from a pipe\n' | zstd`: checksum, 2 MiB window, no size.
		cli := []byte{0x28, 0xb5, 0x2f, 0xfd, 0x04, 0x58, 0x91, 0x00, 0x00, 'h', 'e', 'l', 'l', 'o', ' ', 'f', 'r',
			'o', 'm', ' ', 'a', ' ', 'p', 'i', 'p', 'e', '\n', 0xa3, 0x2a, 0x19, 0x5e}
		_, err := ParseZstd(cli, strict)
		require.ErrorIs(t, err, ErrNoSize)
		info, err := ParseZstd(cli, Limits{})
		require.NoError(t, err)
		require.Equal(t, int64(2<<20), info.Window)

		piped := zstdStream(t, text, -1)
		_, err = ParseZstd(piped, strict)
		require.ErrorIs(t, err, ErrNoSize)
		info, err = ParseZstd(piped, Limits{})
		require.NoError(t, err)
		require.Equal(t, int64(-1), info.DecompressedSize)
	})

	t.Run("too large", func(t *testing.T) {
		_, err := ParseZstd(frame, Limits{MaxSize: int64(len(text)) - 1, RequireSize: true})
		require.ErrorIs(t, err, ErrTooLarge)
	})

	t.Run("large window is not native", func(t *testing.T) {
		// Like `zstd --long=24`: window descriptor 2^24, 4-byte size 0, one empty raw last block.
		big := []byte{0x28, 0xB5, 0x2F, 0xFD, 0x80, 14 << 3, 0, 0, 0, 0, 0x01, 0x00, 0x00}
		info, err := ParseZstd(big, strict)
		require.NoError(t, err)
		require.Equal(t, int64(16<<20), info.Window)
		require.False(t, info.NativeOK)

		huge := append([]byte{}, big...)
		huge[5] = 18 << 3 // 2^28 > MaxWindow
		_, err = ParseZstd(huge, strict)
		require.ErrorIs(t, err, ErrWindowTooLarge)
	})

	t.Run("dictionary", func(t *testing.T) {
		// Single segment, 1-byte dictionary ID, 1-byte size, then one empty raw last block.
		data := []byte{0x28, 0xB5, 0x2F, 0xFD, 0x21, 0x07, 0x00, 0x01, 0x00, 0x00}
		_, err := ParseZstd(data, strict)
		require.ErrorIs(t, err, ErrDictionary)
		data[5] = 0 // dictionary ID 0 is no dictionary
		info, err := ParseZstd(data, strict)
		require.NoError(t, err)
		require.Equal(t, int64(0), info.DecompressedSize)
	})

	t.Run("corrupt", func(t *testing.T) {
		for name, data := range map[string][]byte{
			"empty":        {},
			"text":         []byte("hello world, not zstd"),
			"gzip":         gzipData(t, text, gzip.Header{}),
			"truncated":    frame[:len(frame)/2],
			"magic only":   frame[:4],
			"trailing":     append(append([]byte{}, frame...), 0x01),
			"reserved bit": append([]byte{0x28, 0xB5, 0x2F, 0xFD, frame[4] | 0x08}, frame[5:]...),
		} {
			_, err := ParseZstd(data, strict)
			require.Error(t, err, name)
		}
	})
}

func TestParseGzip(t *testing.T) {
	strict := Limits{MaxSize: 1 << 20}
	for name, header := range map[string]gzip.Header{
		"plain":   {},
		"name":    {Name: "build.log"},
		"comment": {Comment: "x", Extra: []byte{1, 2, 3, 4}},
	} {
		info, err := ParseGzip(gzipData(t, text, header), strict)
		require.NoError(t, err, name)
		require.Equal(t, int64(len(text)), info.DecompressedSize, name)
		require.True(t, info.NativeOK)
	}

	data := gzipData(t, text, gzip.Header{})
	_, err := ParseGzip(data, Limits{MaxSize: 10})
	require.ErrorIs(t, err, ErrTooLarge)

	hcrc := append([]byte{}, data...)
	hcrc[3] |= 0x02
	hcrc = append(hcrc[:10], append([]byte{0xAA, 0xBB}, hcrc[10:]...)...)
	_, err = ParseGzip(hcrc, strict)
	require.NoError(t, err)

	for name, bad := range map[string][]byte{
		"empty":     {},
		"text":      []byte("hello"),
		"zstd":      zstdAll(t, text),
		"short":     data[:12],
		"method":    append([]byte{0x1f, 0x8b, 7}, data[3:]...),
		"reserved":  append([]byte{0x1f, 0x8b, 8, 0x80}, data[4:]...),
		"long name": append([]byte{0x1f, 0x8b, 8, 0x08, 0, 0, 0, 0, 0, 3}, bytes.Repeat([]byte{'a'}, 20)...),
	} {
		_, err := ParseGzip(bad, strict)
		require.Error(t, err, name)
	}
}

func TestParse(t *testing.T) {
	_, err := Parse("br", nil, Limits{})
	require.ErrorIs(t, err, ErrUnknownEncoding)
	_, err = Parse(EncodingGzip, gzipData(t, text, gzip.Header{}), Limits{})
	require.NoError(t, err)
}
