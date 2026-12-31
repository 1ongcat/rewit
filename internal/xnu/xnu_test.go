//go:build darwin

package xnu

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRenameExclAndRenameSwap(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.txt")
	b := filepath.Join(dir, "b.txt")
	c := filepath.Join(dir, "c.txt")

	if err := os.WriteFile(a, []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte("beta"), 0o644); err != nil {
		t.Fatal(err)
	}

	// RenameExcl must fail with EEXIST if dst exists.
	if err := RenameExcl(a, b); !IsEEXIST(err) {
		t.Fatalf("expected EEXIST from RenameExcl, got: %v", err)
	}

	// RenameExcl succeeds when dst does not exist.
	if err := RenameExcl(a, c); err != nil {
		t.Fatalf("RenameExcl to new dst failed: %v", err)
	}

	// RenameSwap exchanges b and c atomically.
	if err := RenameSwap(b, c); err != nil {
		t.Fatalf("RenameSwap failed: %v", err)
	}
	gotB, _ := os.ReadFile(b)
	gotC, _ := os.ReadFile(c)
	if string(gotB) != "alpha" || string(gotC) != "beta" {
		t.Fatalf("unexpected swap contents: b=%q c=%q", gotB, gotC)
	}
}

func TestFlagsAppendAndImmutable(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "oplog.jsonl")
	if err := os.WriteFile(f, []byte("line1\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// UF_APPEND allows append, blocks truncate/overwrite.
	if err := AddFlags(f, FlagAppend); err != nil {
		t.Fatalf("AddFlags(UF_APPEND): %v", err)
	}
	defer func() { _ = ClearFlags(f, FlagAppend|FlagImmutable) }()

	if err := os.WriteFile(f, []byte("clobber\n"), 0o644); err == nil {
		t.Fatalf("expected truncate/overwrite to fail under UF_APPEND")
	}
	af, err := os.OpenFile(f, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open O_APPEND failed under UF_APPEND: %v", err)
	}
	if _, err := af.WriteString("line2\n"); err != nil {
		t.Fatalf("append failed under UF_APPEND: %v", err)
	}
	if err := BarrierFsync(af); err != nil {
		t.Fatalf("BarrierFsync failed: %v", err)
	}
	_ = af.Close()

	if err := ClearFlags(f, FlagAppend); err != nil {
		t.Fatalf("ClearFlags(UF_APPEND): %v", err)
	}

	// UF_IMMUTABLE blocks even append/remove until cleared.
	if err := AddFlags(f, FlagImmutable); err != nil {
		t.Fatalf("AddFlags(UF_IMMUTABLE): %v", err)
	}
	if err := os.Remove(f); err == nil {
		t.Fatalf("expected remove to fail under UF_IMMUTABLE")
	}
	if err := ClearFlags(f, FlagImmutable); err != nil {
		t.Fatalf("ClearFlags(UF_IMMUTABLE): %v", err)
	}
	if err := os.Remove(f); err != nil {
		t.Fatalf("expected remove to succeed after clearing UF_IMMUTABLE: %v", err)
	}
}

func TestXattrAndFileIdentityBulk(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "artifact.json")
	if err := os.WriteFile(f, []byte(`{"v":1}`), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := SetXattr(f, "com.rewit.state", []byte("LIVE")); err != nil {
		t.Fatalf("SetXattr: %v", err)
	}
	got, err := GetXattr(f, "com.rewit.state")
	if err != nil || !bytes.Equal(got, []byte("LIVE")) {
		t.Fatalf("GetXattr got=%q err=%v", got, err)
	}
	names, err := ListXattr(f)
	if err != nil || len(names) == 0 {
		t.Fatalf("ListXattr names=%v err=%v", names, err)
	}
	if err := RemoveXattr(f, "com.rewit.state"); err != nil {
		t.Fatalf("RemoveXattr: %v", err)
	}
	if _, err := GetXattr(f, "com.rewit.state"); err != ErrXattrNotFound {
		t.Fatalf("expected ErrXattrNotFound, got %v", err)
	}

	id1, err := StatIdentity(f)
	if err != nil {
		t.Fatalf("StatIdentity: %v", err)
	}
	if id1.ObjID == 0 || id1.Size != 7 || id1.IsDir {
		t.Fatalf("unexpected id1: %+v", id1)
	}

	// Modify file content; ETag must change.
	if err := os.WriteFile(f, []byte(`{"v":2,"extra":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	id2, err := StatIdentity(f)
	if err != nil {
		t.Fatalf("StatIdentity after write: %v", err)
	}
	if id1.ETag() == id2.ETag() {
		t.Fatalf("expected ETag to change after modification: %s", id1.ETag())
	}

	entries, err := ReadDirIdentities(dir)
	if err != nil {
		t.Fatalf("ReadDirIdentities: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "artifact.json" || entries[0].Identity.ObjID != id2.ObjID {
		t.Fatalf("unexpected bulk entries: %+v", entries)
	}
	if !entries[0].Identity.IsRegular || entries[0].Identity.IsDir || entries[0].Identity.IsSymlink {
		t.Fatalf("unexpected entry type flags: %+v", entries[0].Identity)
	}
	if entries[0].Identity.Mode.Perm() != 0o644 {
		t.Fatalf("expected perm 0644, got %o", entries[0].Identity.Mode.Perm())
	}

	// Verify symlink and executable permissions in ReadDirIdentities + StatIdentity.
	execFile := filepath.Join(dir, "run.sh")
	if err := os.WriteFile(execFile, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	linkFile := filepath.Join(dir, "link.json")
	if err := os.Symlink("artifact.json", linkFile); err != nil {
		t.Fatal(err)
	}
	linkID, err := StatIdentity(linkFile)
	if err != nil {
		t.Fatalf("StatIdentity symlink: %v", err)
	}
	if !linkID.IsSymlink || linkID.Mode&os.ModeSymlink == 0 {
		t.Fatalf("expected symlink identity, got %+v", linkID)
	}
	bulk2, err := ReadDirIdentities(dir)
	if err != nil {
		t.Fatalf("ReadDirIdentities(2): %v", err)
	}
	byName := make(map[string]FileIdentity, len(bulk2))
	for _, e := range bulk2 {
		byName[e.Name] = e.Identity
	}
	if byName["run.sh"].Mode.Perm() != 0o755 || !byName["run.sh"].IsRegular {
		t.Fatalf("unexpected run.sh identity: %+v", byName["run.sh"])
	}
	if !byName["link.json"].IsSymlink || byName["link.json"].Mode&os.ModeSymlink == 0 {
		t.Fatalf("unexpected link.json identity: %+v", byName["link.json"])
	}

	// Verify SetNoCache toggle on an open file descriptor.
	rf, err := os.Open(f)
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()
	if err := SetNoCache(rf, true); err != nil {
		t.Fatalf("SetNoCache(true): %v", err)
	}
	if err := SetNoCache(rf, false); err != nil {
		t.Fatalf("SetNoCache(false): %v", err)
	}
}

func TestProcRusageQoSClockAndPeerPID(t *testing.T) {
	ru, err := GetProcRusage(os.Getpid())
	if err != nil {
		t.Fatalf("GetProcRusage: %v", err)
	}
	if ru.PhysFootprint == 0 {
		t.Fatalf("expected non-zero PhysFootprint, got %+v", ru)
	}

	restore, err := ApplyBackgroundQoS()
	if err != nil {
		t.Fatalf("ApplyBackgroundQoS: %v", err)
	}
	restore()

	u1, err := MonotonicUptime()
	if err != nil || u1 <= 0 {
		t.Fatalf("MonotonicUptime: %v %v", u1, err)
	}
	u2, err := MonotonicUptime()
	if err != nil || u2 < u1 {
		t.Fatalf("MonotonicUptime non-monotonic: u1=%v u2=%v err=%v", u1, u2, err)
	}

	// Verify LOCAL_PEERPID on an AF_UNIX socket (short path for Darwin 104-byte sun_path limit).
	sockPath := filepath.Join(os.TempDir(), "rewit-xnu-peer.sock")
	_ = os.Remove(sockPath)
	t.Cleanup(func() { _ = os.Remove(sockPath) })
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sockPath, Net: "unix"})
	if err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}
	defer ln.Close()

	done := make(chan int, 1)
	go func() {
		conn, err := ln.AcceptUnix()
		if err != nil {
			done <- -1
			return
		}
		defer conn.Close()
		pid, err := PeerPID(conn)
		if err != nil {
			done <- -2
			return
		}
		done <- pid
	}()

	client, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: sockPath, Net: "unix"})
	if err != nil {
		t.Fatalf("DialUnix: %v", err)
	}
	defer client.Close()

	gotPID := <-done
	if gotPID != os.Getpid() {
		t.Fatalf("PeerPID mismatch: got=%d want=%d", gotPID, os.Getpid())
	}
}

func TestLZFSECompressionRoundTrip(t *testing.T) {
	src := []byte(strings.Repeat(`{"op":"step","id":"step_001","note":"hello apple lzfse"}`+"\n", 200))
	framed, err := CompressLZFSEFramed(src)
	if err != nil {
		t.Fatalf("CompressLZFSEFramed: %v", err)
	}
	if len(framed) >= len(src) {
		t.Fatalf("expected LZFSE compression ratio < 1.0: src=%d framed=%d", len(src), len(framed))
	}
	decoded, err := DecompressLZFSEFramed(framed)
	if err != nil {
		t.Fatalf("DecompressLZFSEFramed: %v", err)
	}
	if !bytes.Equal(decoded, src) {
		t.Fatalf("LZFSE round-trip mismatch: got %d bytes want %d", len(decoded), len(src))
	}

	// Empty payload round-trip.
	emptyFramed, err := CompressLZFSEFramed(nil)
	if err != nil {
		t.Fatalf("CompressLZFSEFramed(nil): %v", err)
	}
	emptyDecoded, err := DecompressLZFSEFramed(emptyFramed)
	if err != nil || len(emptyDecoded) != 0 {
		t.Fatalf("DecompressLZFSEFramed(empty): len=%d err=%v", len(emptyDecoded), err)
	}
}

func TestFSEventsWatcher_RecursiveSubdir(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "a", "b", "c")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}

	w, err := NewFSEventsWatcher([]string{root}, 20*time.Millisecond)
	if err != nil {
		t.Fatalf("NewFSEventsWatcher: %v", err)
	}
	defer w.Close()

	// Drain any initial root creation event if delivered, then write a deep file.
	select {
	case <-w.Events():
	case <-time.After(60 * time.Millisecond):
	}

	if err := os.WriteFile(filepath.Join(nested, "trigger.txt"), []byte("ping"), 0o644); err != nil {
		t.Fatal(err)
	}

	select {
	case <-w.Events():
		// Received FSEvents notification for deep subdirectory write.
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for FSEvents notification on deep subdirectory write")
	}
}

func TestQueryVolumeCapsAndAPFSCOWSpace(t *testing.T) {
	dir := t.TempDir()
	caps, err := QueryVolumeCaps(dir)
	if err != nil {
		t.Fatalf("QueryVolumeCaps: %v", err)
	}
	if caps.FSType != "apfs" || !caps.Clone || !caps.RenameSwap || !caps.RenameExcl {
		t.Fatalf("expected APFS volume capabilities, got %+v", caps)
	}

	// Write a 64 KiB file and create an APFS COW clone of it in the same dir.
	src := filepath.Join(dir, "orig.bin")
	clone := filepath.Join(dir, "clone.bin")
	payload := bytes.Repeat([]byte("APFS-COW-BLOCK-"), 4096) // ~60 KiB
	if err := os.WriteFile(src, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := unix.Clonefile(src, clone, 0); err != nil {
		t.Fatalf("clonefile: %v", err)
	}

	stats, err := ComputeAPFSSpace(dir)
	if err != nil {
		t.Fatalf("ComputeAPFSSpace: %v", err)
	}
	if stats.Files != 2 {
		t.Fatalf("expected 2 files, got %+v", stats)
	}
	if stats.LogicalBytes != int64(2*len(payload)) {
		t.Fatalf("unexpected logical bytes: got=%d want=%d", stats.LogicalBytes, 2*len(payload))
	}
	if stats.SharedCOWBytes <= 0 {
		t.Fatalf("expected SharedCOWBytes > 0 for APFS clonefile pair, got %+v", stats)
	}
	if stats.UniquePhysicalBytes >= stats.LogicalBytes {
		t.Fatalf("expected UniquePhysicalBytes < LogicalBytes due to COW sharing, got %+v", stats)
	}
}

func TestScanIOPolicyAndFileFlags(t *testing.T) {
	restore1, err := ApplyScanIOPolicy()
	if err != nil {
		t.Fatalf("ApplyScanIOPolicy #1: %v", err)
	}
	restore2, err := ApplyScanIOPolicy()
	if err != nil {
		restore1()
		t.Fatalf("ApplyScanIOPolicy #2: %v", err)
	}
	restore2()
	restore1()

	dir := t.TempDir()
	f := filepath.Join(dir, "normal.txt")
	if err := os.WriteFile(f, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	iden, err := StatIdentity(f)
	if err != nil {
		t.Fatalf("StatIdentity: %v", err)
	}
	if iden.ShouldSkipScan() {
		t.Fatalf("regular file should not be skipped: flags=0x%x", iden.Flags)
	}
	if !(FileIdentity{Flags: FlagDataless}).ShouldSkipScan() {
		t.Fatal("expected SF_DATALESS to trigger ShouldSkipScan")
	}
	if !(FileIdentity{Flags: FlagFirmlink}).ShouldSkipScan() {
		t.Fatal("expected SF_FIRMLINK to trigger ShouldSkipScan")
	}
	if !(FileIdentity{Flags: FlagSynthetic}).ShouldSkipScan() {
		t.Fatal("expected SF_SYNTHETIC to trigger ShouldSkipScan")
	}
}

func TestDirFDZeroTOCTOUAndSymlinkEscapeBlocked(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("top-secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(root, "escape")
	if err := os.Symlink(outside, escapeLink); err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(root, "hello.txt")
	if err := os.WriteFile(srcFile, []byte("hello-beneath"), 0o644); err != nil {
		t.Fatal(err)
	}

	rootFD, err := OpenDirConfined(root)
	if err != nil {
		t.Fatalf("OpenDirConfined: %v", err)
	}
	defer func() { _ = unix.Close(rootFD) }()

	// Opening through a symlink escaping root must fail with kernel enforcement.
	if fd, err := OpenAtBeneath(rootFD, "escape/secret.txt", unix.O_RDONLY, 0); err == nil {
		_ = unix.Close(fd)
		t.Fatal("expected OpenAtBeneath to reject symlink escape")
	}

	// ClonefileAt within confined dirfd succeeds.
	if err := ClonefileAt(rootFD, "hello.txt", rootFD, "hello_clone.txt", 0); err != nil {
		t.Fatalf("ClonefileAt: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "hello_clone.txt"))
	if err != nil || string(got) != "hello-beneath" {
		t.Fatalf("cloned content mismatch: got=%q err=%v", string(got), err)
	}

	// ClonefileAt through symlink escape must be rejected by kernel.
	if err := ClonefileAt(rootFD, "hello.txt", rootFD, "escape/pwned.txt", 0); err == nil {
		t.Fatal("expected ClonefileAt to reject symlink escape destination")
	}

	// RenameAtX swap between two files in rootFD.
	if err := os.WriteFile(filepath.Join(root, "swap_a.txt"), []byte("A"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "swap_b.txt"), []byte("B"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RenameAtX(rootFD, "swap_a.txt", rootFD, "swap_b.txt", unix.RENAME_SWAP); err != nil {
		t.Fatalf("RenameAtX(RENAME_SWAP): %v", err)
	}
	aData, _ := os.ReadFile(filepath.Join(root, "swap_a.txt"))
	if string(aData) != "B" {
		t.Fatalf("expected swap_a.txt == B, got %q", string(aData))
	}
}

func TestLZRAVENAndLZ4RawCompressionRoundTrip(t *testing.T) {
	src := []byte(strings.Repeat(`{"tool":"run_command","exit":0,"stdout":"apple silicon native compression"}`+"\n", 150))

	for _, tc := range []struct {
		name string
		algo uint32
	}{
		{"LZ4_RAW", CompressionLZ4Raw},
		{"LZRAVEN", CompressionLZRAVEN},
		{"LZFSE", CompressionLZFSE},
	} {
		t.Run(tc.name, func(t *testing.T) {
			framed, err := CompressFramed(src, tc.algo)
			if err != nil {
				t.Fatalf("CompressFramed(%s): %v", tc.name, err)
			}
			if len(framed) >= len(src) {
				t.Fatalf("%s did not compress: src=%d framed=%d", tc.name, len(src), len(framed))
			}
			decoded, err := DecompressFramed(framed)
			if err != nil {
				t.Fatalf("DecompressFramed(%s): %v", tc.name, err)
			}
			if !bytes.Equal(decoded, src) {
				t.Fatalf("%s round-trip mismatch", tc.name)
			}
			// Legacy DecompressLZFSEFramed must also decode RWZ2 transparently.
			decodedCompat, err := DecompressLZFSEFramed(framed)
			if err != nil || !bytes.Equal(decodedCompat, src) {
				t.Fatalf("%s compat decode failed: err=%v", tc.name, err)
			}
		})
	}
}

func TestSystemEventWatcherLifecycle(t *testing.T) {
	w, err := NewSystemEventWatcher()
	if err != nil {
		t.Fatalf("NewSystemEventWatcher: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("SystemEventWatcher.Close: %v", err)
	}
	// Closing twice must be idempotent.
	if err := w.Close(); err != nil {
		t.Fatalf("SystemEventWatcher.Close (2nd): %v", err)
	}
}

func TestPunchHoleAndFootprintIntervalAndSnapshots(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sparse.bin")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	blk, err := FileBlockSize(f)
	if err != nil || blk <= 0 {
		t.Fatalf("FileBlockSize: blk=%d err=%v", blk, err)
	}
	// Allocate 16 blocks (at least 64 KiB) so APFS can punch a clean aligned hole.
	holeLen := blk * 4
	totalLen := blk * 16
	if _, err := f.Write(bytes.Repeat([]byte{0xAB}, int(totalLen))); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := PunchHole(f, holeLen, holeLen); err != nil {
		t.Fatalf("PunchHole: %v", err)
	}
	// Verify punched region reads back as zeroes.
	checkBuf := make([]byte, 64)
	if _, err := f.ReadAt(checkBuf, holeLen); err != nil {
		t.Fatal(err)
	}
	for i, b := range checkBuf {
		if b != 0 {
			t.Fatalf("expected zero byte at punched offset+%d, got 0x%x", i, b)
		}
	}

	// ResetFootprintInterval + GetProcRusage (rusage_info_v6).
	if err := ResetFootprintInterval(0); err != nil {
		t.Fatalf("ResetFootprintInterval: %v", err)
	}
	ru, err := GetProcRusage(os.Getpid())
	if err != nil {
		t.Fatalf("GetProcRusage(v6): %v", err)
	}
	if ru.PhysFootprint == 0 || ru.LifetimeMaxPhysFootprint == 0 {
		t.Fatalf("expected non-zero phys_footprint metrics, got %+v", ru)
	}

	// ListAPFSSnapshots read-only probe on volume containing dir.
	if _, err := ListAPFSSnapshots(dir); err != nil {
		t.Fatalf("ListAPFSSnapshots(%s): %v", dir, err)
	}
}
