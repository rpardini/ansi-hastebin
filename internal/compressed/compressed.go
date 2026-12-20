// Package compressed checks client-compressed pastes without decompressing
// them: it walks zstd frame and block headers and the gzip header and trailer.
package compressed

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

const (
	EncodingZstd = "zstd"
	EncodingGzip = "gzip"

	// NativeMaxWindow is the largest zstd window browsers accept for
	// Content-Encoding: zstd (RFC 8878 section 3.1.1.1.2 recommends 8 MiB).
	NativeMaxWindow = 8 << 20
	// MaxWindow bounds the memory a decoder needs for one paste.
	MaxWindow = 128 << 20

	zstdBlockMax = 128 << 10
)

var (
	ErrUnknownEncoding = errors.New("unknown encoding")
	ErrNotZstd         = errors.New("not a zstd frame")
	ErrNotGzip         = errors.New("not a gzip stream")
	ErrTruncated       = errors.New("truncated data")
	ErrCorrupt         = errors.New("corrupt header")
	ErrDictionary      = errors.New("zstd frame needs a dictionary")
	ErrWindowTooLarge  = errors.New("zstd window too large")
	ErrNoSize          = errors.New("zstd frame has no decompressed size")
	ErrTooLarge        = errors.New("decompressed size too large")
)

// Limits controls how strict a check is. The zero value accepts any declared
// size and frames without one (used when reading stored pastes).
type Limits struct {
	// MaxSize is the largest decompressed size accepted; 0 means no limit.
	MaxSize int64
	// RequireSize rejects zstd frames that do not declare their size.
	RequireSize bool
}

// Info describes a compressed paste.
type Info struct {
	Encoding string
	// DecompressedSize is the declared output size, or -1 when unknown.
	DecompressedSize int64
	// Window is the largest zstd window of all frames (0 for gzip).
	Window int64
	// NativeOK is true when browsers can decode it as a Content-Encoding.
	NativeOK bool
}

// Parse checks data in the given encoding.
func Parse(encoding string, data []byte, limits Limits) (Info, error) {
	switch encoding {
	case EncodingZstd:
		return ParseZstd(data, limits)
	case EncodingGzip:
		return ParseGzip(data, limits)
	default:
		return Info{}, fmt.Errorf("%w: %q", ErrUnknownEncoding, encoding)
	}
}

// ParseZstd walks every frame of a zstd stream: frame headers, block headers
// and checksums, without decoding any block.
func ParseZstd(data []byte, limits Limits) (Info, error) {
	info := Info{Encoding: EncodingZstd, NativeOK: true}
	var total int64
	known := true
	frames := 0
	for pos := 0; pos < len(data); {
		if len(data)-pos < 4 {
			return info, fmt.Errorf("%w: %d trailing bytes", ErrTruncated, len(data)-pos)
		}
		magic := binary.LittleEndian.Uint32(data[pos:])
		if magic&0xFFFFFFF0 == 0x184D2A50 { // skippable frame
			if len(data)-pos < 8 {
				return info, fmt.Errorf("%w: skippable frame header", ErrTruncated)
			}
			size := int64(binary.LittleEndian.Uint32(data[pos+4:]))
			if size > int64(len(data)-pos-8) {
				return info, fmt.Errorf("%w: skippable frame", ErrTruncated)
			}
			pos += 8 + int(size)
			continue
		}
		if magic != 0xFD2FB528 {
			if frames == 0 {
				return info, ErrNotZstd
			}
			return info, fmt.Errorf("%w: bad magic after frame %d", ErrCorrupt, frames)
		}
		next, size, window, err := zstdFrame(data, pos+4)
		if err != nil {
			return info, fmt.Errorf("frame %d: %w", frames+1, err)
		}
		frames++
		pos = next
		info.Window = max(info.Window, window)
		if size < 0 {
			if limits.RequireSize {
				return info, ErrNoSize
			}
			known = false
			continue
		}
		if size > math.MaxInt64-total {
			return info, ErrTooLarge
		}
		total += size
		if limits.MaxSize > 0 && total > limits.MaxSize {
			return info, fmt.Errorf("%w: more than %d bytes", ErrTooLarge, limits.MaxSize)
		}
	}
	if frames == 0 {
		return info, ErrNotZstd
	}
	info.DecompressedSize = total
	if !known {
		info.DecompressedSize = -1
	}
	info.NativeOK = info.Window <= NativeMaxWindow
	return info, nil
}

// zstdFrame checks one frame whose header starts at pos (after the magic).
// It returns the position after the frame, the declared content size (-1 if
// absent) and the window size.
func zstdFrame(data []byte, pos int) (int, int64, int64, error) {
	if pos >= len(data) {
		return 0, 0, 0, fmt.Errorf("%w: frame header", ErrTruncated)
	}
	fhd := data[pos]
	pos++
	fcsFlag := fhd >> 6
	single := fhd&0x20 != 0
	if fhd&0x08 != 0 {
		return 0, 0, 0, fmt.Errorf("%w: reserved bit set", ErrCorrupt)
	}
	checksum := fhd&0x04 != 0
	dictSize := [4]int{0, 1, 2, 4}[fhd&0x03]
	fcsSize := [4]int{0, 2, 4, 8}[fcsFlag]
	if fcsFlag == 0 && single {
		fcsSize = 1
	}
	headerSize := dictSize + fcsSize
	if !single {
		headerSize++
	}
	if len(data)-pos < headerSize {
		return 0, 0, 0, fmt.Errorf("%w: frame header", ErrTruncated)
	}

	var window int64
	if !single {
		wd := data[pos]
		pos++
		windowLog := 10 + int64(wd>>3)
		if windowLog > 41 {
			return 0, 0, 0, fmt.Errorf("%w: window descriptor", ErrCorrupt)
		}
		base := int64(1) << windowLog
		window = base + base/8*int64(wd&0x07)
	}

	var dictID uint64
	for i := range dictSize {
		dictID |= uint64(data[pos+i]) << (8 * i)
	}
	pos += dictSize
	if dictID != 0 {
		return 0, 0, 0, ErrDictionary
	}

	size := int64(-1)
	switch fcsSize {
	case 1:
		size = int64(data[pos])
	case 2:
		size = int64(binary.LittleEndian.Uint16(data[pos:])) + 256
	case 4:
		size = int64(binary.LittleEndian.Uint32(data[pos:]))
	case 8:
		v := binary.LittleEndian.Uint64(data[pos:])
		if v > math.MaxInt64 {
			return 0, 0, 0, ErrTooLarge
		}
		size = int64(v)
	}
	pos += fcsSize
	if single {
		window = size
	}
	if window > MaxWindow {
		return 0, 0, 0, fmt.Errorf("%w: %d bytes", ErrWindowTooLarge, window)
	}

	blockMax := int64(zstdBlockMax)
	if window > 0 {
		blockMax = min(window, blockMax)
	}
	for {
		if len(data)-pos < 3 {
			return 0, 0, 0, fmt.Errorf("%w: block header", ErrTruncated)
		}
		header := uint32(data[pos]) | uint32(data[pos+1])<<8 | uint32(data[pos+2])<<16
		pos += 3
		last := header&1 != 0
		blockSize := int64(header >> 3)
		if blockSize > blockMax {
			return 0, 0, 0, fmt.Errorf("%w: block of %d bytes", ErrCorrupt, blockSize)
		}
		var payload int64
		switch (header >> 1) & 3 {
		case 0: // raw
			payload = blockSize
		case 1: // RLE: one byte repeated blockSize times
			payload = 1
		case 2: // compressed
			payload = blockSize
		default:
			return 0, 0, 0, fmt.Errorf("%w: reserved block type", ErrCorrupt)
		}
		if payload > int64(len(data)-pos) {
			return 0, 0, 0, fmt.Errorf("%w: block data", ErrTruncated)
		}
		pos += int(payload)
		if last {
			break
		}
	}
	if checksum {
		if len(data)-pos < 4 {
			return 0, 0, 0, fmt.Errorf("%w: checksum", ErrTruncated)
		}
		pos += 4
	}
	return pos, size, window, nil
}

// ParseGzip checks a gzip header and reads the size from its trailer. The
// deflate data itself cannot be checked without inflating it. ISIZE covers
// only the last member and is modulo 2^32.
func ParseGzip(data []byte, limits Limits) (Info, error) {
	info := Info{Encoding: EncodingGzip, NativeOK: true}
	if len(data) < 2 || data[0] != 0x1f || data[1] != 0x8b {
		return info, ErrNotGzip
	}
	if len(data) < 10 {
		return info, fmt.Errorf("%w: header", ErrTruncated)
	}
	if data[2] != 8 {
		return info, fmt.Errorf("%w: compression method %d", ErrCorrupt, data[2])
	}
	flags := data[3]
	if flags&0xE0 != 0 {
		return info, fmt.Errorf("%w: reserved flags set", ErrCorrupt)
	}
	pos := 10
	if flags&0x04 != 0 { // FEXTRA
		if len(data)-pos < 2 {
			return info, fmt.Errorf("%w: extra field", ErrTruncated)
		}
		pos += 2 + int(binary.LittleEndian.Uint16(data[pos:]))
	}
	for _, flag := range []byte{0x08, 0x10} { // FNAME, FCOMMENT
		if flags&flag == 0 {
			continue
		}
		for pos < len(data) && data[pos] != 0 {
			pos++
		}
		pos++
	}
	if flags&0x02 != 0 { // FHCRC
		pos += 2
	}
	// The shortest deflate stream (an empty final stored or fixed block) is 2 bytes.
	if pos+2+8 > len(data) {
		return info, fmt.Errorf("%w: no data", ErrTruncated)
	}
	info.DecompressedSize = int64(binary.LittleEndian.Uint32(data[len(data)-4:]))
	if limits.MaxSize > 0 && info.DecompressedSize > limits.MaxSize {
		return info, fmt.Errorf("%w: more than %d bytes", ErrTooLarge, limits.MaxSize)
	}
	return info, nil
}
