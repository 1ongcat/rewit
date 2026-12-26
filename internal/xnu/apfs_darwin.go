//go:build darwin

package xnu

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	// XNU Darwin syscall number for fcntl(2) (<sys/syscall.h>).
	sysFcntl = 92

	// Darwin <sys/attr.h> volume capability flags.
	volCapFmtDecmpfsCompression uint32 = 0x00010000
	volCapIntClone              uint32 = 0x00010000
	volCapIntSnapshot           uint32 = 0x00020000
	volCapIntRenameSwap         uint32 = 0x00040000
	volCapIntRenameExcl         uint32 = 0x00080000
)

// VolumeCaps describes the read-only APFS/filesystem capabilities of a volume
// queried via statfs(2) + getattrlist(ATTR_VOL_CAPABILITIES) with zero writes.
type VolumeCaps struct {
	FSType             string `json:"fs_type"`
	MountPoint         string `json:"mount_point"`
	Clone              bool   `json:"clone"`
	RenameSwap         bool   `json:"rename_swap"`
	RenameExcl         bool   `json:"rename_excl"`
	Snapshot           bool   `json:"snapshot"`
	DecmpfsCompression bool   `json:"decmpfs_compression"`
}

// QueryVolumeCaps inspects volume capabilities for path via statfs(2) and
// getattrlist(ATTR_VOL_INFO | ATTR_VOL_CAPABILITIES) without mutating disk state.
func QueryVolumeCaps(path string) (VolumeCaps, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return VolumeCaps{}, fmt.Errorf("xnu: statfs %s: %w", path, err)
	}
	fsType := cStringFromInt8(st.Fstypename[:])
	mountPoint := cStringFromInt8(st.Mntonname[:])

	pBytes, err := unix.BytePtrFromString(mountPoint)
	if err != nil {
		return VolumeCaps{}, err
	}
	al := attrlist{
		BitmapCount: unix.ATTR_BIT_MAP_COUNT,
		VolAttr:     unix.ATTR_VOL_INFO | unix.ATTR_VOL_CAPABILITIES,
	}
	// Layout: uint32 length (4) + vol_capabilities_attr_t (32: capabilities[4] + valid[4]).
	var buf [64]byte
	_, _, errno := unix.Syscall6(
		sysGetattrlist,
		uintptr(unsafe.Pointer(pBytes)),
		uintptr(unsafe.Pointer(&al)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		0,
		0,
	)
	if errno != 0 {
		return VolumeCaps{}, fmt.Errorf("xnu: getattrlist(ATTR_VOL_CAPABILITIES) %s: %w", mountPoint, errno)
	}
	totalLen := int(binary.LittleEndian.Uint32(buf[0:4]))
	if totalLen < 36 || totalLen > len(buf) {
		return VolumeCaps{}, fmt.Errorf("xnu: getattrlist(ATTR_VOL_CAPABILITIES) %s: unexpected length %d", mountPoint, totalLen)
	}

	capFmt := binary.LittleEndian.Uint32(buf[4:8])
	capInt := binary.LittleEndian.Uint32(buf[8:12])
	valFmt := binary.LittleEndian.Uint32(buf[20:24])
	valInt := binary.LittleEndian.Uint32(buf[24:28])

	effFmt := capFmt & valFmt
	effInt := capInt & valInt

	return VolumeCaps{
		FSType:             fsType,
		MountPoint:         mountPoint,
		Clone:              (effInt & volCapIntClone) != 0,
		RenameSwap:         (effInt & volCapIntRenameSwap) != 0,
		RenameExcl:         (effInt & volCapIntRenameExcl) != 0,
		Snapshot:           (effInt & volCapIntSnapshot) != 0,
		DecmpfsCompression: (effFmt & volCapFmtDecmpfsCompression) != 0,
	}, nil
}

func cStringFromInt8(b []byte) string {
	if idx := bytes.IndexByte(b, 0); idx >= 0 {
		return string(b[:idx])
	}
	return string(b)
}

// PhysicalExtent represents a contiguous physical byte range on the underlying
// APFS container returned by fcntl(F_LOG2PHYS_EXT).
type PhysicalExtent struct {
	DevOffset int64 `json:"dev_offset"`
	Length    int64 `json:"length"`
}

// APFSSpaceStats distinguishes logical file sizes from actual deduplicated
// physical disk usage across APFS COW clones.
type APFSSpaceStats struct {
	Files               int   `json:"files"`
	LogicalBytes        int64 `json:"logical_bytes"`
	AllocatedBytes      int64 `json:"allocated_bytes"`
	UniquePhysicalBytes int64 `json:"unique_physical_bytes"`
	SharedCOWBytes      int64 `json:"shared_cow_bytes"`
}

// FileExtents queries the physical disk extents of path via Darwin
// fcntl(F_LOG2PHYS_EXT). Two APFS COW clones sharing blocks report identical
// DevOffset values.
func FileExtents(path string, fileSize int64) ([]PhysicalExtent, error) {
	if fileSize <= 0 {
		return nil, nil
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(fd) }()

	var extents []PhysicalExtent
	var logicalOff int64
	// struct log2phys is #pragma pack(4), 20 bytes:
	//   [0:4]   uint32 l2p_flags
	//   [4:12]  int64  l2p_contigbytes
	//   [12:20] int64  l2p_devoffset (input: logical offset, output: physical offset)
	var raw [20]byte
	for logicalOff < fileSize {
		clear(raw[:])
		remaining := fileSize - logicalOff
		binary.LittleEndian.PutUint64(raw[4:12], uint64(remaining))
		binary.LittleEndian.PutUint64(raw[12:20], uint64(logicalOff))

		_, _, errno := unix.Syscall(sysFcntl, uintptr(fd), uintptr(unix.F_LOG2PHYS_EXT), uintptr(unsafe.Pointer(&raw[0])))
		if errno != 0 {
			if errors.Is(errno, unix.ERANGE) || errors.Is(errno, unix.ENOTSUP) || errors.Is(errno, unix.EINVAL) {
				break
			}
			return extents, fmt.Errorf("xnu: fcntl(F_LOG2PHYS_EXT) %s: %w", path, errno)
		}

		contig := int64(binary.LittleEndian.Uint64(raw[4:12]))
		devOff := int64(binary.LittleEndian.Uint64(raw[12:20]))
		if contig <= 0 {
			break
		}
		if devOff >= 0 {
			extents = append(extents, PhysicalExtent{
				DevOffset: devOff,
				Length:    contig,
			})
		}
		logicalOff += contig
	}
	return extents, nil
}

// ComputeAPFSSpace walks one or more directories via getattrlistbulk(2)
// (ATTR_FILE_ALLOCSIZE + ATTR_FILE_DATALENGTH) and fcntl(F_LOG2PHYS_EXT) to
// compute logical, allocated, deduplicated unique physical, and shared COW bytes.
func ComputeAPFSSpace(roots ...string) (APFSSpaceStats, error) {
	var stats APFSSpaceStats
	var allExtents []PhysicalExtent
	var totalExtentBytes int64
	var unmappedAlloc int64

	var walk func(dir string) error
	walk = func(dir string) error {
		entries, err := ReadDirIdentities(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		for _, e := range entries {
			full := filepath.Join(dir, e.Name)
			if e.Identity.IsDir && !e.Identity.IsSymlink {
				if err := walk(full); err != nil {
					return err
				}
				continue
			}
			if !e.Identity.IsRegular {
				continue
			}
			stats.Files++
			stats.LogicalBytes += e.Identity.Size
			stats.AllocatedBytes += e.Identity.AllocSize
			if e.Identity.Size <= 0 || e.Identity.AllocSize <= 0 {
				continue
			}
			exts, err := FileExtents(full, e.Identity.Size)
			if err != nil || len(exts) == 0 {
				unmappedAlloc += e.Identity.AllocSize
				continue
			}
			for _, ex := range exts {
				allExtents = append(allExtents, ex)
				totalExtentBytes += ex.Length
			}
		}
		return nil
	}

	for _, root := range roots {
		if root == "" {
			continue
		}
		if err := walk(root); err != nil {
			return stats, err
		}
	}

	uniqueExtentBytes := mergeExtentIntervals(allExtents)
	stats.UniquePhysicalBytes = uniqueExtentBytes + unmappedAlloc
	if totalExtentBytes > uniqueExtentBytes {
		stats.SharedCOWBytes = totalExtentBytes - uniqueExtentBytes
	}
	return stats, nil
}

func mergeExtentIntervals(exts []PhysicalExtent) int64 {
	if len(exts) == 0 {
		return 0
	}
	sort.Slice(exts, func(i, j int) bool {
		if exts[i].DevOffset != exts[j].DevOffset {
			return exts[i].DevOffset < exts[j].DevOffset
		}
		return exts[i].Length < exts[j].Length
	})
	var total int64
	curStart := exts[0].DevOffset
	curEnd := curStart + exts[0].Length
	for _, ex := range exts[1:] {
		s := ex.DevOffset
		e := s + ex.Length
		if s <= curEnd {
			if e > curEnd {
				curEnd = e
			}
		} else {
			total += curEnd - curStart
			curStart = s
			curEnd = e
		}
	}
	total += curEnd - curStart
	return total
}
