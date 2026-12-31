//go:build darwin

package xnu

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync"

	"github.com/ebitengine/purego"
)

const (
	// Apple Compression framework algorithm identifiers (<compression.h>).
	CompressionLZ4     uint32 = 0x100
	CompressionLZ4Raw  uint32 = 0x101 // buffer-API-only on macOS
	CompressionZLIB    uint32 = 0x205
	CompressionLZMA    uint32 = 0x306
	CompressionLZFSE   uint32 = 0x801
	CompressionLZRAVEN uint32 = 0xD05 // buffer-API-only on macOS 27+

	lzfseFrameMagic        = "RWZ1"
	lzfseFrameHeaderSize   = 12 // 4-byte magic + uint64 little-endian original size
	multiFrameMagic        = "RWZ2"
	multiFrameHeaderSize   = 16 // 4-byte magic + uint32 algo + uint64 little-endian original size
	maxLZFSEDecompressSize = 256 << 20
)

var (
	compressionOnce sync.Once
	compressionErr  error

	fnCompressionEncodeBuffer func(dst *byte, dstSize uintptr, src *byte, srcSize uintptr, scratch uintptr, algo uint32) uintptr
	fnCompressionDecodeBuffer func(dst *byte, dstSize uintptr, src *byte, srcSize uintptr, scratch uintptr, algo uint32) uintptr
)

func initCompression() error {
	compressionOnce.Do(func() {
		lib, err := purego.Dlopen("/usr/lib/libcompression.dylib", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			compressionErr = fmt.Errorf("xnu: dlopen libcompression.dylib: %w", err)
			return
		}
		purego.RegisterLibFunc(&fnCompressionEncodeBuffer, lib, "compression_encode_buffer")
		purego.RegisterLibFunc(&fnCompressionDecodeBuffer, lib, "compression_decode_buffer")
	})
	return compressionErr
}

// CompressBuffer compresses src using Apple's native libcompression.dylib
// buffer API (compression_encode_buffer) via zero-CGO purego dynamic binding.
// WHY: COMPRESSION_LZ4_RAW (0x101) and COMPRESSION_LZRAVEN (0xD05) are
// buffer-API-only on macOS 27+, so all codecs use compression_encode_buffer.
func CompressBuffer(src []byte, algo uint32) ([]byte, error) {
	if err := initCompression(); err != nil {
		return nil, err
	}
	if len(src) == 0 {
		return nil, nil
	}

	dstCap := len(src) + 64
	if dstCap < 128 {
		dstCap = 128
	}
	for attempt := 0; attempt < 3; attempt++ {
		dst := make([]byte, dstCap)
		n := fnCompressionEncodeBuffer(
			&dst[0],
			uintptr(len(dst)),
			&src[0],
			uintptr(len(src)),
			0,
			algo,
		)
		if n > 0 {
			return dst[:n], nil
		}
		dstCap = dstCap*2 + 256
	}
	return nil, fmt.Errorf("xnu: libcompression encode (algo=0x%x) returned 0", algo)
}

// DecompressBuffer decompresses raw libcompression payload src into a buffer
// of size dstSize using the specified algorithm identifier.
func DecompressBuffer(src []byte, dstSize int, algo uint32) ([]byte, error) {
	if err := initCompression(); err != nil {
		return nil, err
	}
	if dstSize == 0 {
		return nil, nil
	}
	if len(src) == 0 {
		return nil, fmt.Errorf("xnu: empty payload (algo=0x%x) for non-empty target", algo)
	}
	if dstSize < 0 || dstSize > maxLZFSEDecompressSize {
		return nil, fmt.Errorf("xnu: invalid decompress dstSize %d", dstSize)
	}

	dst := make([]byte, dstSize)
	n := fnCompressionDecodeBuffer(
		&dst[0],
		uintptr(len(dst)),
		&src[0],
		uintptr(len(src)),
		0,
		algo,
	)
	if n == 0 {
		return nil, fmt.Errorf("xnu: libcompression decode (algo=0x%x) failed", algo)
	}
	return dst[:n], nil
}

// CompressLZFSE compresses src using Apple's native libcompression.dylib LZFSE encoder.
func CompressLZFSE(src []byte) ([]byte, error) {
	return CompressBuffer(src, CompressionLZFSE)
}

// DecompressLZFSE decompresses raw LZFSE payload src into a buffer of size dstSize.
func DecompressLZFSE(src []byte, dstSize int) ([]byte, error) {
	return DecompressBuffer(src, dstSize, CompressionLZFSE)
}

// CompressLZRAVEN compresses src using Apple's native COMPRESSION_LZRAVEN (0xD05) encoder.
func CompressLZRAVEN(src []byte) ([]byte, error) {
	return CompressBuffer(src, CompressionLZRAVEN)
}

// DecompressLZRAVEN decompresses a raw COMPRESSION_LZRAVEN payload into a buffer of size dstSize.
func DecompressLZRAVEN(src []byte, dstSize int) ([]byte, error) {
	return DecompressBuffer(src, dstSize, CompressionLZRAVEN)
}

// CompressLZ4Raw compresses src using Apple's native COMPRESSION_LZ4_RAW (0x101) encoder.
func CompressLZ4Raw(src []byte) ([]byte, error) {
	return CompressBuffer(src, CompressionLZ4Raw)
}

// DecompressLZ4Raw decompresses a raw COMPRESSION_LZ4_RAW payload into a buffer of size dstSize.
func DecompressLZ4Raw(src []byte, dstSize int) ([]byte, error) {
	return DecompressBuffer(src, dstSize, CompressionLZ4Raw)
}

// CompressLZFSEFramed encodes src into a self-describing RWZ1-framed LZFSE blob
// storing the exact uncompressed length in a 12-byte header.
func CompressLZFSEFramed(src []byte) ([]byte, error) {
	compressed, err := CompressLZFSE(src)
	if err != nil {
		return nil, err
	}
	out := make([]byte, lzfseFrameHeaderSize+len(compressed))
	copy(out[0:4], lzfseFrameMagic)
	binary.LittleEndian.PutUint64(out[4:12], uint64(len(src)))
	copy(out[12:], compressed)
	return out, nil
}

// DecompressLZFSEFramed decodes an RWZ1-framed LZFSE blob (or RWZ2 multi-codec
// frame) back to its exact bytes.
func DecompressLZFSEFramed(framed []byte) ([]byte, error) {
	if len(framed) >= multiFrameHeaderSize && string(framed[0:4]) == multiFrameMagic {
		return DecompressFramed(framed)
	}
	if len(framed) < lzfseFrameHeaderSize || string(framed[0:4]) != lzfseFrameMagic {
		return nil, errors.New("xnu: invalid LZFSE frame header")
	}
	origSize := binary.LittleEndian.Uint64(framed[4:12])
	if origSize > maxLZFSEDecompressSize {
		return nil, fmt.Errorf("xnu: LZFSE frame size %d exceeds safety cap", origSize)
	}
	if origSize == 0 {
		return []byte{}, nil
	}
	out, err := DecompressLZFSE(framed[12:], int(origSize))
	if err != nil {
		return nil, err
	}
	if uint64(len(out)) != origSize {
		return nil, fmt.Errorf("xnu: LZFSE decoded length %d != header %d", len(out), origSize)
	}
	return out, nil
}

// CompressFramed encodes src into a self-describing RWZ2 multi-codec frame
// storing both algorithm ID (e.g. CompressionLZRAVEN, CompressionLZ4Raw,
// CompressionLZFSE) and uncompressed length in a 16-byte header.
func CompressFramed(src []byte, algo uint32) ([]byte, error) {
	compressed, err := CompressBuffer(src, algo)
	if err != nil {
		return nil, err
	}
	out := make([]byte, multiFrameHeaderSize+len(compressed))
	copy(out[0:4], multiFrameMagic)
	binary.LittleEndian.PutUint32(out[4:8], algo)
	binary.LittleEndian.PutUint64(out[8:16], uint64(len(src)))
	copy(out[16:], compressed)
	return out, nil
}

// DecompressFramed decodes either an RWZ2 multi-codec frame or a legacy RWZ1 LZFSE frame.
func DecompressFramed(framed []byte) ([]byte, error) {
	if len(framed) >= lzfseFrameHeaderSize && string(framed[0:4]) == lzfseFrameMagic {
		return DecompressLZFSEFramed(framed)
	}
	if len(framed) < multiFrameHeaderSize || string(framed[0:4]) != multiFrameMagic {
		return nil, errors.New("xnu: invalid compressed frame header")
	}
	algo := binary.LittleEndian.Uint32(framed[4:8])
	origSize := binary.LittleEndian.Uint64(framed[8:16])
	if origSize > maxLZFSEDecompressSize {
		return nil, fmt.Errorf("xnu: frame size %d exceeds safety cap", origSize)
	}
	if origSize == 0 {
		return []byte{}, nil
	}
	out, err := DecompressBuffer(framed[16:], int(origSize), algo)
	if err != nil {
		return nil, err
	}
	if uint64(len(out)) != origSize {
		return nil, fmt.Errorf("xnu: decoded length %d != header %d", len(out), origSize)
	}
	return out, nil
}
