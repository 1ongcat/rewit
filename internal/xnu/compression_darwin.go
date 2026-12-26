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
	CompressionLZ4   uint32 = 0x100
	CompressionZLIB  uint32 = 0x205
	CompressionLZMA  uint32 = 0x306
	CompressionLZFSE uint32 = 0x801

	lzfseFrameMagic        = "RWZ1"
	lzfseFrameHeaderSize   = 12 // 4-byte magic + uint64 little-endian original size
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

// CompressLZFSE compresses src using Apple's native libcompression.dylib LZFSE
// encoder via zero-CGO purego dynamic binding.
func CompressLZFSE(src []byte) ([]byte, error) {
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
			CompressionLZFSE,
		)
		if n > 0 {
			return dst[:n], nil
		}
		dstCap = dstCap*2 + 256
	}
	return nil, errors.New("xnu: libcompression LZFSE encode returned 0")
}

// DecompressLZFSE decompresses raw LZFSE payload src into a buffer of size dstSize.
func DecompressLZFSE(src []byte, dstSize int) ([]byte, error) {
	if err := initCompression(); err != nil {
		return nil, err
	}
	if dstSize == 0 {
		return nil, nil
	}
	if len(src) == 0 {
		return nil, errors.New("xnu: empty LZFSE payload for non-empty target")
	}
	if dstSize < 0 || dstSize > maxLZFSEDecompressSize {
		return nil, fmt.Errorf("xnu: invalid LZFSE dstSize %d", dstSize)
	}

	dst := make([]byte, dstSize)
	n := fnCompressionDecodeBuffer(
		&dst[0],
		uintptr(len(dst)),
		&src[0],
		uintptr(len(src)),
		0,
		CompressionLZFSE,
	)
	if n == 0 {
		return nil, errors.New("xnu: libcompression LZFSE decode failed")
	}
	return dst[:n], nil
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

// DecompressLZFSEFramed decodes an RWZ1-framed LZFSE blob back to its exact bytes.
func DecompressLZFSEFramed(framed []byte) ([]byte, error) {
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
