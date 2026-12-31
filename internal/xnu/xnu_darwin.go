//go:build darwin

// Package xnu provides pure-Go (zero-CGO) macOS XNU and APFS kernel primitives
// for atomic publishing, immutability flags, O(1) file identity/ETags,
// bulk directory metadata scans, hardware rusage telemetry, E-core QoS,
// monotonic uptime clocks, and Unix socket peer PID verification.
package xnu

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	// FlagImmutable maps to BSD/APFS UF_IMMUTABLE (uchg).
	FlagImmutable uint32 = unix.UF_IMMUTABLE
	// FlagAppend maps to BSD/APFS UF_APPEND (uappnd).
	FlagAppend uint32 = unix.UF_APPEND
	// FlagFirmlink maps to Darwin SF_FIRMLINK (0x00800000, APFS firmlink).
	FlagFirmlink uint32 = 0x00800000
	// FlagDataless maps to Darwin SF_DATALESS (0x40000000, iCloud/dataless file).
	FlagDataless uint32 = 0x40000000
	// FlagSynthetic maps to Darwin SF_SYNTHETIC (0xc0000000, read-only synthetic flags).
	FlagSynthetic uint32 = 0xc0000000

	// XNU Darwin syscall numbers (<sys/syscall.h>) for pure-Go zero-CGO calls.
	sysGetattrlist       = 220
	sysIopolicysys       = 322
	sysProcInfo          = 336
	sysProcRlimitControl = 446
	sysGetattrlistbulk   = 461
	iopolCmdSet          = 0x00000002
	iopolTypeDisk        = 0
	iopolScopeProcess    = 0
	iopolDefault         = 0
	iopolThrottle        = 3

	// XNU SYS_PROC_INFO / proc_rlimit_control constants (<sys/proc_info.h> / <sys/resource.h>).
	procInfoCallRusage      = 9
	rusageFlavorV6          = 6
	rlimitFootprintInterval = 0x4
	footprintIntervalReset  = 0x1

	// getattrlist object types (vtype in <sys/vnode.h>) and options (<sys/attr.h>).
	vreg                 = 1
	vdir                 = 2
	vlnk                 = 5
	fsoptAttrCmnExtended = 0x00000020
)

// ErrXattrNotFound is returned when an extended attribute does not exist.
var ErrXattrNotFound = errors.New("xnu: xattr not found")

// RenameSwap atomically exchanges two filesystem paths (files or directories)
// on the same volume via renamex_np(RENAME_SWAP).
func RenameSwap(a, b string) error {
	if err := unix.RenamexNp(a, b, unix.RENAME_SWAP); err != nil {
		return fmt.Errorf("xnu: renamex_np(RENAME_SWAP) %s <-> %s: %w", a, b, err)
	}
	return nil
}

// RenameExcl atomically moves src to dst only if dst does not already exist
// via renamex_np(RENAME_EXCL), providing kernel-enforced optimistic publish.
func RenameExcl(src, dst string) error {
	if err := unix.RenamexNp(src, dst, unix.RENAME_EXCL); err != nil {
		return fmt.Errorf("xnu: renamex_np(RENAME_EXCL) %s -> %s: %w", src, dst, err)
	}
	return nil
}

// BarrierFsync issues an APFS write-ordering barrier (F_BARRIERFSYNC) on f,
// falling back to f.Sync() if the filesystem does not support barriers.
func BarrierFsync(f *os.File) error {
	if f == nil {
		return errors.New("xnu: nil file for barrier fsync")
	}
	_, err := unix.FcntlInt(f.Fd(), unix.F_BARRIERFSYNC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EINVAL) {
			return f.Sync()
		}
		return fmt.Errorf("xnu: fcntl(F_BARRIERFSYNC): %w", err)
	}
	return nil
}

// SetNoCache toggles Darwin F_NOCACHE on f so sequential scans (such as SHA-256
// hashing large files during snapshot indexing) do not evict hot pages from the
// macOS Unified Buffer Cache.
func SetNoCache(f *os.File, enable bool) error {
	if f == nil {
		return errors.New("xnu: nil file for SetNoCache")
	}
	val := 0
	if enable {
		val = 1
	}
	if _, err := unix.FcntlInt(f.Fd(), unix.F_NOCACHE, val); err != nil {
		return fmt.Errorf("xnu: fcntl(F_NOCACHE=%d): %w", val, err)
	}
	return nil
}

// GetFlags returns the BSD/APFS file flags (st_flags) for path without following symlinks.
func GetFlags(path string) (uint32, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return 0, fmt.Errorf("xnu: lstat %s: %w", path, err)
	}
	return st.Flags, nil
}

// SetFlags replaces the BSD/APFS user flags on path via chflags(2).
func SetFlags(path string, flags uint32) error {
	if err := unix.Chflags(path, int(flags)); err != nil {
		return fmt.Errorf("xnu: chflags %s (0x%x): %w", path, flags, err)
	}
	return nil
}

// AddFlags sets additional BSD/APFS flags on path while preserving existing flags.
func AddFlags(path string, flags uint32) error {
	cur, err := GetFlags(path)
	if err != nil {
		return err
	}
	if cur&flags == flags {
		return nil
	}
	return SetFlags(path, cur|flags)
}

// ClearFlags removes specified BSD/APFS flags on path while preserving remaining flags.
func ClearFlags(path string, flags uint32) error {
	cur, err := GetFlags(path)
	if err != nil {
		return err
	}
	if cur&flags == 0 {
		return nil
	}
	return SetFlags(path, cur&^flags)
}

// SetXattr writes an extended attribute on path (XATTR_NOFOLLOW).
func SetXattr(path, name string, data []byte) error {
	if err := unix.Setxattr(path, name, data, unix.XATTR_NOFOLLOW); err != nil {
		return fmt.Errorf("xnu: setxattr %s [%s]: %w", path, name, err)
	}
	return nil
}

// GetXattr reads an extended attribute from path (Lgetxattr / no-follow).
func GetXattr(path, name string) ([]byte, error) {
	sz, err := unix.Lgetxattr(path, name, nil)
	if err != nil {
		if errors.Is(err, unix.ENOATTR) {
			return nil, ErrXattrNotFound
		}
		return nil, fmt.Errorf("xnu: getxattr size %s [%s]: %w", path, name, err)
	}
	if sz == 0 {
		return []byte{}, nil
	}
	buf := make([]byte, sz)
	n, err := unix.Lgetxattr(path, name, buf)
	if err != nil {
		if errors.Is(err, unix.ENOATTR) {
			return nil, ErrXattrNotFound
		}
		return nil, fmt.Errorf("xnu: getxattr %s [%s]: %w", path, name, err)
	}
	return buf[:n], nil
}

// ListXattr returns all extended attribute names on path (Llistxattr / no-follow).
func ListXattr(path string) ([]string, error) {
	sz, err := unix.Llistxattr(path, nil)
	if err != nil {
		return nil, fmt.Errorf("xnu: listxattr size %s: %w", path, err)
	}
	if sz == 0 {
		return nil, nil
	}
	buf := make([]byte, sz)
	n, err := unix.Llistxattr(path, buf)
	if err != nil {
		return nil, fmt.Errorf("xnu: listxattr %s: %w", path, err)
	}
	var names []string
	for _, part := range strings.Split(string(buf[:n]), "\x00") {
		if part != "" {
			names = append(names, part)
		}
	}
	return names, nil
}

// RemoveXattr deletes an extended attribute from path (Lremovexattr / no-follow).
func RemoveXattr(path, name string) error {
	err := unix.Lremovexattr(path, name)
	if err != nil && !errors.Is(err, unix.ENOATTR) {
		return fmt.Errorf("xnu: removexattr %s [%s]: %w", path, name, err)
	}
	return nil
}

// FileIdentity captures O(1) APFS file metadata suitable for ETag and change detection.
type FileIdentity struct {
	ObjID     uint64      `json:"obj_id"`
	GenCount  uint32      `json:"gen_count"`
	Flags     uint32      `json:"flags,omitempty"`
	Size      int64       `json:"size"`
	AllocSize int64       `json:"alloc_size,omitempty"`
	ModTime   time.Time   `json:"mod_time"`
	Mode      os.FileMode `json:"mode,omitempty"`
	IsDir     bool        `json:"is_dir"`
	IsSymlink bool        `json:"is_symlink,omitempty"`
	IsRegular bool        `json:"is_regular,omitempty"`
}

// IsDataless reports whether the file has SF_DATALESS set (e.g. unmaterialized iCloud file).
func (fi FileIdentity) IsDataless() bool {
	return fi.Flags&FlagDataless != 0
}

// IsFirmlink reports whether the entry is an APFS firmlink (SF_FIRMLINK).
func (fi FileIdentity) IsFirmlink() bool {
	return fi.Flags&FlagFirmlink != 0
}

// IsSynthetic reports whether the entry carries any SF_SYNTHETIC flag.
func (fi FileIdentity) IsSynthetic() bool {
	return fi.Flags&FlagSynthetic != 0
}

// ShouldSkipScan reports whether workspace scanners should skip this entry
// to avoid triggering iCloud hydration or traversing APFS firmlinks/synthetic paths.
func (fi FileIdentity) ShouldSkipScan() bool {
	return fi.IsDataless() || fi.IsFirmlink() || fi.IsSynthetic()
}

func fileModeFromAttr(objType, accessMask uint32) os.FileMode {
	m := os.FileMode(accessMask & 0o777)
	if accessMask&unix.S_ISUID != 0 {
		m |= os.ModeSetuid
	}
	if accessMask&unix.S_ISGID != 0 {
		m |= os.ModeSetgid
	}
	if accessMask&unix.S_ISVTX != 0 {
		m |= os.ModeSticky
	}
	switch objType {
	case vdir:
		m |= os.ModeDir
	case vlnk:
		m |= os.ModeSymlink
	}
	return m
}

// ETag returns a deterministic O(1) APFS entity tag derived from ObjID, GenCount, Size, and ModTime.
func (fi FileIdentity) ETag() string {
	return fmt.Sprintf("apfs:%x:%x:%x:%x", fi.ObjID, fi.GenCount, fi.Size, fi.ModTime.UnixNano())
}

// BulkEntry pairs a directory entry name with its FileIdentity from getattrlistbulk(2).
type BulkEntry struct {
	Name     string
	Identity FileIdentity
}

// attrlist matches Darwin struct attrlist (<sys/attr.h>).
type attrlist struct {
	BitmapCount uint16
	Reserved    uint16
	CommonAttr  uint32
	VolAttr     uint32
	DirAttr     uint32
	FileAttr    uint32
	ForkAttr    uint32
}

// StatIdentity queries APFS ObjID, GenCount, ModTime, ObjType, and Size in a single getattrlist(2) syscall.
func StatIdentity(path string) (FileIdentity, error) {
	pBytes, err := unix.BytePtrFromString(path)
	if err != nil {
		return FileIdentity{}, err
	}
	// Request attributes in canonical getattrlist bit order:
	// CommonAttr:
	//   ATTR_CMN_OBJTYPE    (0x00000008) -> uint32 (4)
	//   ATTR_CMN_OBJID      (0x00000020) -> fsobj_id_t { uint32, uint32 } (8)
	//   ATTR_CMN_MODTIME    (0x00000400) -> timespec { int64, int64 } (16)
	//   ATTR_CMN_ACCESSMASK (0x00020000) -> uint32 (4)
	//   ATTR_CMN_FLAGS      (0x00040000) -> uint32 (4)
	//   ATTR_CMN_GEN_COUNT  (0x00080000) -> uint32 (4)
	// FileAttr (canonical bit order):
	//   ATTR_FILE_ALLOCSIZE  (0x00000004) -> int64 (8) [only present for regular files]
	//   ATTR_FILE_DATALENGTH (0x00000200) -> int64 (8) [only present for regular files]
	al := attrlist{
		BitmapCount: unix.ATTR_BIT_MAP_COUNT,
		CommonAttr: unix.ATTR_CMN_OBJTYPE |
			unix.ATTR_CMN_OBJID |
			unix.ATTR_CMN_MODTIME |
			unix.ATTR_CMN_ACCESSMASK |
			unix.ATTR_CMN_FLAGS |
			unix.ATTR_CMN_GEN_COUNT,
		FileAttr: unix.ATTR_FILE_ALLOCSIZE | unix.ATTR_FILE_DATALENGTH,
	}
	var buf [128]byte
	_, _, errno := unix.Syscall6(
		sysGetattrlist,
		uintptr(unsafe.Pointer(pBytes)),
		uintptr(unsafe.Pointer(&al)),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
		uintptr(unix.FSOPT_NOFOLLOW|fsoptAttrCmnExtended),
		0,
	)
	if errno != 0 {
		return FileIdentity{}, fmt.Errorf("xnu: getattrlist %s: %w", path, errno)
	}

	// Layout: uint32 length (4) + objtype (4) + objid (8) + modtime (16) + accessmask (4) + flags (4) + gencount (4) [+ allocsize (8) + datalength (8)]
	totalLen := int(binary.LittleEndian.Uint32(buf[0:4]))
	if totalLen < 44 || totalLen > len(buf) {
		return FileIdentity{}, fmt.Errorf("xnu: getattrlist %s: unexpected length %d", path, totalLen)
	}
	objType := binary.LittleEndian.Uint32(buf[4:8])
	objID := binary.LittleEndian.Uint64(buf[8:16])
	sec := int64(binary.LittleEndian.Uint64(buf[16:24]))
	nsec := int64(binary.LittleEndian.Uint64(buf[24:32]))
	accessMask := binary.LittleEndian.Uint32(buf[32:36])
	flags := binary.LittleEndian.Uint32(buf[36:40])
	genCount := binary.LittleEndian.Uint32(buf[40:44])

	fi := FileIdentity{
		ObjID:     objID,
		GenCount:  genCount,
		Flags:     flags,
		ModTime:   time.Unix(sec, nsec).UTC(),
		Mode:      fileModeFromAttr(objType, accessMask),
		IsDir:     objType == vdir,
		IsSymlink: objType == vlnk,
		IsRegular: objType == vreg,
	}
	if !fi.IsDir && totalLen >= 60 {
		fi.AllocSize = int64(binary.LittleEndian.Uint64(buf[44:52]))
		fi.Size = int64(binary.LittleEndian.Uint64(buf[52:60]))
	}
	return fi, nil
}

// ReadDirIdentities scans a directory in batches using XNU getattrlistbulk(2),
// returning each entry's name and O(1) APFS FileIdentity without per-file stat(2) syscalls.
func ReadDirIdentities(dir string) ([]BulkEntry, error) {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("xnu: open dir %s: %w", dir, err)
	}
	defer func() { _ = unix.Close(fd) }()

	return ReadDirIdentitiesFD(fd)
}

// ReadDirIdentitiesFD scans an already-opened directory file descriptor in batches
// using XNU getattrlistbulk(2), enabling zero-TOCTOU dirfd-confined traversal.
func ReadDirIdentitiesFD(fd int) ([]BulkEntry, error) {
	// Canonical bit order for getattrlistbulk:
	//   ATTR_CMN_RETURNED_ATTRS (0x80000000) -> attribute_set_t (20 bytes)
	//   ATTR_CMN_NAME           (0x00000001) -> attrreference_t (8 bytes: int32 offset, uint32 len)
	//   ATTR_CMN_OBJTYPE        (0x00000008) -> uint32 (4 bytes)
	//   ATTR_CMN_OBJID          (0x00000020) -> uint64 (8 bytes)
	//   ATTR_CMN_MODTIME        (0x00000400) -> timespec (16 bytes)
	//   ATTR_CMN_ACCESSMASK     (0x00020000) -> uint32 (4 bytes)
	//   ATTR_CMN_FLAGS          (0x00040000) -> uint32 (4 bytes)
	//   ATTR_CMN_GEN_COUNT      (0x00080000) -> uint32 (4 bytes)
	//   ATTR_FILE_ALLOCSIZE     (0x00000004) -> int64 (8 bytes, only if returned.FileAttr has it)
	//   ATTR_FILE_DATALENGTH    (0x00000200) -> int64 (8 bytes, only if returned.FileAttr has it)
	al := attrlist{
		BitmapCount: unix.ATTR_BIT_MAP_COUNT,
		CommonAttr: unix.ATTR_CMN_RETURNED_ATTRS |
			unix.ATTR_CMN_NAME |
			unix.ATTR_CMN_OBJTYPE |
			unix.ATTR_CMN_OBJID |
			unix.ATTR_CMN_MODTIME |
			unix.ATTR_CMN_ACCESSMASK |
			unix.ATTR_CMN_FLAGS |
			unix.ATTR_CMN_GEN_COUNT,
		FileAttr: unix.ATTR_FILE_ALLOCSIZE | unix.ATTR_FILE_DATALENGTH,
	}

	buf := make([]byte, 32*1024)
	var out []BulkEntry

	for {
		r1, _, errno := unix.Syscall6(
			sysGetattrlistbulk,
			uintptr(fd),
			uintptr(unsafe.Pointer(&al)),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(len(buf)),
			uintptr(fsoptAttrCmnExtended),
			0,
		)
		if errno != 0 {
			return nil, fmt.Errorf("xnu: getattrlistbulk fd=%d: %w", fd, errno)
		}
		count := int(r1)
		if count == 0 {
			break
		}

		offset := 0
		for i := 0; i < count; i++ {
			if offset+4 > len(buf) {
				break
			}
			entryLen := int(binary.LittleEndian.Uint32(buf[offset : offset+4]))
			if entryLen <= 0 || offset+entryLen > len(buf) {
				break
			}
			rec := buf[offset : offset+entryLen]
			offset += entryLen

			pos := 4
			// attribute_set_t: 5 * uint32 (common, vol, dir, file, fork)
			if pos+20 > len(rec) {
				continue
			}
			retCommon := binary.LittleEndian.Uint32(rec[pos : pos+4])
			retFile := binary.LittleEndian.Uint32(rec[pos+12 : pos+16])
			pos += 20

			var name string
			if retCommon&unix.ATTR_CMN_NAME != 0 {
				if pos+8 > len(rec) {
					continue
				}
				nameOff := int(int32(binary.LittleEndian.Uint32(rec[pos : pos+4])))
				nameLen := int(binary.LittleEndian.Uint32(rec[pos+4 : pos+8]))
				absNameStart := pos + nameOff
				absNameEnd := absNameStart + nameLen
				if absNameStart >= 0 && absNameEnd <= len(rec) && nameLen > 0 {
					raw := rec[absNameStart:absNameEnd]
					// Trim trailing NUL terminator.
					if raw[len(raw)-1] == 0 {
						raw = raw[:len(raw)-1]
					}
					name = string(raw)
				}
				pos += 8
			}

			var objType uint32
			if retCommon&unix.ATTR_CMN_OBJTYPE != 0 && pos+4 <= len(rec) {
				objType = binary.LittleEndian.Uint32(rec[pos : pos+4])
				pos += 4
			}

			var objID uint64
			if retCommon&unix.ATTR_CMN_OBJID != 0 && pos+8 <= len(rec) {
				objID = binary.LittleEndian.Uint64(rec[pos : pos+8])
				pos += 8
			}

			var modTime time.Time
			if retCommon&unix.ATTR_CMN_MODTIME != 0 && pos+16 <= len(rec) {
				sec := int64(binary.LittleEndian.Uint64(rec[pos : pos+8]))
				nsec := int64(binary.LittleEndian.Uint64(rec[pos+8 : pos+16]))
				modTime = time.Unix(sec, nsec).UTC()
				pos += 16
			}

			var accessMask uint32
			if retCommon&unix.ATTR_CMN_ACCESSMASK != 0 && pos+4 <= len(rec) {
				accessMask = binary.LittleEndian.Uint32(rec[pos : pos+4])
				pos += 4
			}

			var flags uint32
			if retCommon&unix.ATTR_CMN_FLAGS != 0 && pos+4 <= len(rec) {
				flags = binary.LittleEndian.Uint32(rec[pos : pos+4])
				pos += 4
			}

			var genCount uint32
			if retCommon&unix.ATTR_CMN_GEN_COUNT != 0 && pos+4 <= len(rec) {
				genCount = binary.LittleEndian.Uint32(rec[pos : pos+4])
				pos += 4
			}

			var allocSize int64
			if retFile&unix.ATTR_FILE_ALLOCSIZE != 0 && pos+8 <= len(rec) {
				allocSize = int64(binary.LittleEndian.Uint64(rec[pos : pos+8]))
				pos += 8
			}

			var size int64
			if retFile&unix.ATTR_FILE_DATALENGTH != 0 && pos+8 <= len(rec) {
				size = int64(binary.LittleEndian.Uint64(rec[pos : pos+8]))
			}

			if name == "" || name == "." || name == ".." {
				continue
			}
			out = append(out, BulkEntry{
				Name: name,
				Identity: FileIdentity{
					ObjID:     objID,
					GenCount:  genCount,
					Flags:     flags,
					Size:      size,
					AllocSize: allocSize,
					ModTime:   modTime,
					Mode:      fileModeFromAttr(objType, accessMask),
					IsDir:     objType == vdir,
					IsSymlink: objType == vlnk,
					IsRegular: objType == vreg,
				},
			})
		}
	}

	return out, nil
}

// ProcRusage captures Apple Silicon hardware-level process resource telemetry
// from XNU proc_pid_rusage (rusage_info_v6).
type ProcRusage struct {
	UserTimeNs               uint64 `json:"user_time_ns"`
	SystemTimeNs             uint64 `json:"system_time_ns"`
	PhysFootprint            uint64 `json:"phys_footprint_bytes"`
	LifetimeMaxPhysFootprint uint64 `json:"lifetime_max_phys_footprint_bytes"`
	IntervalMaxPhysFootprint uint64 `json:"interval_max_phys_footprint_bytes,omitempty"`
	NeuralFootprint          uint64 `json:"neural_footprint_bytes,omitempty"`
	DiskReadBytes            uint64 `json:"disk_read_bytes"`
	DiskWriteBytes           uint64 `json:"disk_write_bytes"`
	Instructions             uint64 `json:"instructions,omitempty"`
	Cycles                   uint64 `json:"cycles,omitempty"`
	BilledEnergy             uint64 `json:"billed_energy_nj,omitempty"`
}

// rusageInfoV6 matches Darwin struct rusage_info_v6 (<sys/resource.h>, 464 bytes).
// WHY: XNU proc_pid_rusage(RUSAGE_INFO_V6) copies the full 464-byte struct
// including ri_conclave_footprint, ri_page_wait_time_mach, ri_page_cache_hits,
// and ri_reserved[6]; omitting trailing fields causes stack corruption.
type rusageInfoV6 struct {
	UUID                       [16]byte
	UserTime                   uint64
	SystemTime                 uint64
	PkgIdleWkups               uint64
	InterruptWkups             uint64
	Pageins                    uint64
	WiredSize                  uint64
	ResidentSize               uint64
	PhysFootprint              uint64
	ProcStartAbstime           uint64
	ProcExitAbstime            uint64
	ChildUserTime              uint64
	ChildSystemTime            uint64
	ChildPkgIdleWkups          uint64
	ChildInterruptWkups        uint64
	ChildPageins               uint64
	ChildElapsedAbstime        uint64
	DiskIOBytesRead            uint64
	DiskIOBytesWritten         uint64
	CPUTimeQoSDefault          uint64
	CPUTimeQoSMaintenance      uint64
	CPUTimeQoSBackground       uint64
	CPUTimeQoSUtility          uint64
	CPUTimeQoSLegacy           uint64
	CPUTimeQoSUserInitiated    uint64
	CPUTimeQoSUserInteractive  uint64
	BilledSystemTime           uint64
	ServicedSystemTime         uint64
	LogicalWrites              uint64
	LifetimeMaxPhysFootprint   uint64
	Instructions               uint64
	Cycles                     uint64
	BilledEnergy               uint64
	ServicedEnergy             uint64
	IntervalMaxPhysFootprint   uint64
	RunnableTime               uint64
	Flags                      uint64
	UserPtime                  uint64
	SystemPtime                uint64
	Pinstructions              uint64
	Pcycles                    uint64
	EnergyNJ                   uint64
	PenergyNJ                  uint64
	SecureTimeInSystem         uint64
	SecurePtimeInSystem        uint64
	NeuralFootprint            uint64
	LifetimeMaxNeuralFootprint uint64
	IntervalMaxNeuralFootprint uint64
	ConclaveFootprint          uint64
	PageWaitTimeMach           uint64
	PageCacheHits              uint64
	Reserved                   [6]uint64
}

// GetProcRusage queries XNU rusage_info_v6 for pid (use os.Getpid() for self).
func GetProcRusage(pid int) (ProcRusage, error) {
	var raw rusageInfoV6
	_, _, errno := unix.Syscall6(
		sysProcInfo,
		uintptr(procInfoCallRusage),
		uintptr(pid),
		uintptr(rusageFlavorV6),
		0,
		uintptr(unsafe.Pointer(&raw)),
		unsafe.Sizeof(raw),
	)
	if errno != 0 {
		return ProcRusage{}, fmt.Errorf("xnu: proc_pid_rusage(%d): %w", pid, errno)
	}
	return ProcRusage{
		UserTimeNs:               raw.UserTime,
		SystemTimeNs:             raw.SystemTime,
		PhysFootprint:            raw.PhysFootprint,
		LifetimeMaxPhysFootprint: raw.LifetimeMaxPhysFootprint,
		IntervalMaxPhysFootprint: raw.IntervalMaxPhysFootprint,
		NeuralFootprint:          raw.NeuralFootprint,
		DiskReadBytes:            raw.DiskIOBytesRead,
		DiskWriteBytes:           raw.DiskIOBytesWritten,
		Instructions:             raw.Instructions,
		Cycles:                   raw.Cycles,
		BilledEnergy:             raw.BilledEnergy,
	}, nil
}

// ResetFootprintInterval resets the kernel's interval max phys_footprint counter
// for pid (use <= 0 for current process) via proc_rlimit_control(RLIMIT_FOOTPRINT_INTERVAL).
func ResetFootprintInterval(pid int) error {
	target := pid
	if target <= 0 {
		target = -1
	}
	// WHY: XNU proc_rlimit_control expects FOOTPRINT_INTERVAL_RESET (0x1) passed
	// directly as the pointer-sized arg value, not as a pointer to an integer.
	_, _, errno := unix.Syscall(
		sysProcRlimitControl,
		uintptr(target),
		uintptr(rlimitFootprintInterval),
		uintptr(footprintIntervalReset),
	)
	if errno != 0 {
		return fmt.Errorf("xnu: proc_rlimit_control(RLIMIT_FOOTPRINT_INTERVAL, pid=%d): %w", pid, errno)
	}
	return nil
}

// iopolParam matches Darwin struct _iopol_param_t for SYS_iopolicysys.
type iopolParam struct {
	Scope  int32
	IOType int32
	Policy int32
}

// SetBackgroundPriority switches the current process between E-core background QoS
// (PRIO_DARWIN_BG) and normal foreground scheduling.
func SetBackgroundPriority(enable bool) error {
	prio := 0
	if enable {
		prio = unix.PRIO_DARWIN_BG
	}
	if err := unix.Setpriority(unix.PRIO_DARWIN_PROCESS, 0, prio); err != nil {
		return fmt.Errorf("xnu: setpriority(PRIO_DARWIN_PROCESS, %d): %w", prio, err)
	}
	return nil
}

// SetIOThrottle enables or disables IOPOL_THROTTLE disk I/O throttling for the current process.
func SetIOThrottle(enable bool) error {
	pol := int32(iopolDefault)
	if enable {
		pol = iopolThrottle
	}
	param := iopolParam{
		Scope:  iopolScopeProcess,
		IOType: iopolTypeDisk,
		Policy: pol,
	}
	_, _, errno := unix.Syscall(
		sysIopolicysys,
		uintptr(iopolCmdSet),
		uintptr(unsafe.Pointer(&param)),
		0,
	)
	if errno != 0 {
		return fmt.Errorf("xnu: setiopolicy_np(IOPOL_THROTTLE=%v): %w", enable, errno)
	}
	return nil
}

// ApplyBackgroundQoS places the current process in E-core + throttled I/O mode
// and returns a restore function.
func ApplyBackgroundQoS() (restore func(), err error) {
	if err := SetBackgroundPriority(true); err != nil {
		return nil, err
	}
	if err := SetIOThrottle(true); err != nil {
		_ = SetBackgroundPriority(false)
		return nil, err
	}
	return func() {
		_ = SetIOThrottle(false)
		_ = SetBackgroundPriority(false)
	}, nil
}

// MonotonicUptime returns the raw monotonic system uptime via CLOCK_UPTIME_RAW,
// immune to wall-clock NTP adjustments and system sleep jumps.
func MonotonicUptime() (time.Duration, error) {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_UPTIME_RAW, &ts); err != nil {
		return 0, fmt.Errorf("xnu: clock_gettime(CLOCK_UPTIME_RAW): %w", err)
	}
	return time.Duration(ts.Sec)*time.Second + time.Duration(ts.Nsec)*time.Nanosecond, nil
}

// PeerPID returns the kernel-verified PID of the remote process connected to an AF_UNIX socket
// via getsockopt(SOL_LOCAL, LOCAL_PEERPID).
func PeerPID(conn *net.UnixConn) (int, error) {
	if conn == nil {
		return 0, errors.New("xnu: nil UnixConn")
	}
	rawConn, err := conn.SyscallConn()
	if err != nil {
		return 0, fmt.Errorf("xnu: syscall conn: %w", err)
	}
	var pid int
	var sockErr error
	if err := rawConn.Control(func(fd uintptr) {
		pid, sockErr = unix.GetsockoptInt(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERPID)
	}); err != nil {
		return 0, fmt.Errorf("xnu: rawConn.Control: %w", err)
	}
	if sockErr != nil {
		return 0, fmt.Errorf("xnu: getsockopt(LOCAL_PEERPID): %w", sockErr)
	}
	return pid, nil
}

// AtomicWriteFile writes data to a temporary file in the same directory, issues
// an APFS barrier fsync, and atomically publishes it to path via os.Rename.
func AtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("xnu: mkdir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".rewit-atomic-*")
	if err != nil {
		return fmt.Errorf("xnu: create temp in %s: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("xnu: write temp %s: %w", tmpName, err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("xnu: chmod temp %s: %w", tmpName, err)
	}
	if err := BarrierFsync(tmp); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("xnu: rename %s -> %s: %w", tmpName, path, err)
	}
	cleanup = false
	return nil
}

// IsEEXIST reports whether err wraps EEXIST (e.g. from RenameExcl conflict).
func IsEEXIST(err error) bool {
	return errors.Is(err, syscall.EEXIST) || errors.Is(err, os.ErrExist)
}
