package dag

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"rewit/internal/flock"
	"rewit/internal/xnu"
)

const (
	archiveDirName     = "archive"
	archiveLZFSEExt    = ".lzfse"
	maxArchiveFileSize = 64 * 1024 // 64 KiB per archive chunk
)

// ArchiveReport summarizes an oplog rotation pass.
type ArchiveReport struct {
	ArchivedEntries int      `json:"archived_entries,omitempty"`
	ArchiveFiles    []string `json:"archive_files,omitempty"`
	KeptEntries     int      `json:"kept_entries,omitempty"`
}

// ArchiveDir returns the directory path used for rotated oplog archives.
func (s *FileStore) ArchiveDir() string {
	return filepath.Join(filepath.Dir(s.OplogPath), archiveDirName)
}

// ArchiveBeforeLatestCheckpoint moves oplog entries strictly preceding the latest
// checkpoint node in .rewit/oplog.jsonl into .rewit/archive/oplog-YYYY-MM-DD[_N].jsonl
// (rolling to _1, _2, ... whenever a file would exceed 64 KiB).
// The latest checkpoint node and all subsequent entries remain in oplog.jsonl.
func (s *FileStore) ArchiveBeforeLatestCheckpoint() (ArchiveReport, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var report ArchiveReport
	err := flock.WithLock(s.OplogPath+".lock", func() error {
		lines, entries, err := readOplogLines(s.OplogPath)
		if err != nil {
			return err
		}
		if len(lines) == 0 {
			return nil
		}

		cpIdx := -1
		for i := len(entries) - 1; i >= 0; i-- {
			if entries[i].Op == OpStep && entries[i].Node != nil && isCheckpointNote(entries[i].Node.Note) {
				cpIdx = i
				break
			}
		}
		if cpIdx <= 0 {
			report.KeptEntries = len(lines)
			return nil
		}

		archiveDir := s.ArchiveDir()
		if err := os.MkdirAll(archiveDir, 0o755); err != nil {
			return fmt.Errorf("dag: create archive dir: %w", err)
		}

		touched, err := appendArchiveLines(archiveDir, lines[:cpIdx], entries[:cpIdx], maxArchiveFileSize)
		if err != nil {
			return err
		}

		if err := rewriteOplogAtomic(s.OplogPath, lines[cpIdx:]); err != nil {
			return err
		}

		report = ArchiveReport{
			ArchivedEntries: cpIdx,
			ArchiveFiles:    touched,
			KeptEntries:     len(lines) - cpIdx,
		}
		return nil
	})
	return report, err
}

func readOplogLines(path string) ([]string, []OplogEntry, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("dag: open oplog: %w", err)
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)

	var lines []string
	var entries []OplogEntry
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var entry OplogEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			return nil, nil, fmt.Errorf("dag: parse oplog line %d: %w", lineNum, err)
		}
		lines = append(lines, line)
		entries = append(entries, entry)
	}
	if err := scanner.Err(); err != nil {
		return nil, nil, fmt.Errorf("dag: scan oplog: %w", err)
	}
	return lines, entries, nil
}

func rewriteOplogAtomic(oplogPath string, lines []string) error {
	tmpPath := oplogPath + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("dag: create temp oplog: %w", err)
	}

	var writeErr error
	for _, line := range lines {
		if _, err := f.WriteString(line + "\n"); err != nil {
			writeErr = err
			break
		}
	}
	if writeErr == nil {
		writeErr = xnu.BarrierFsync(f)
	}
	if closeErr := f.Close(); writeErr == nil {
		writeErr = closeErr
	}
	if writeErr != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("dag: write temp oplog: %w", writeErr)
	}
	// Preserve UF_APPEND across atomic replacement if it was set on oplogPath.
	hadAppend := false
	if flags, err := xnu.GetFlags(oplogPath); err == nil && (flags&xnu.FlagAppend) != 0 {
		hadAppend = true
		_ = xnu.ClearFlags(oplogPath, xnu.FlagAppend)
	}
	if err := os.Rename(tmpPath, oplogPath); err != nil {
		_ = os.Remove(tmpPath)
		if hadAppend {
			_ = xnu.AddFlags(oplogPath, xnu.FlagAppend)
		}
		return fmt.Errorf("dag: replace oplog: %w", err)
	}
	if hadAppend {
		_ = xnu.AddFlags(oplogPath, xnu.FlagAppend)
	}
	return nil
}

type archiveChunkState struct {
	chunk int
	size  int64
}

func appendArchiveLines(archiveDir string, lines []string, entries []OplogEntry, maxBytes int64) ([]string, error) {
	states := make(map[string]*archiveChunkState)
	var touched []string
	seenFiles := make(map[string]bool)

	for i, line := range lines {
		date := entryDate(entries[i])
		st, ok := states[date]
		if !ok {
			chunk, size, err := latestChunkForDate(archiveDir, date)
			if err != nil {
				return nil, err
			}
			st = &archiveChunkState{chunk: chunk, size: size}
			states[date] = st
		}

		payload := line + "\n"
		nBytes := int64(len(payload))
		if st.size > 0 && st.size+nBytes > maxBytes {
			st.chunk++
			st.size = 0
		}

		targetPath := filepath.Join(archiveDir, archiveFileName(date, st.chunk))
		f, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return nil, fmt.Errorf("dag: open archive %s: %w", targetPath, err)
		}
		_, writeErr := f.WriteString(payload)
		closeErr := f.Close()
		if writeErr != nil {
			return nil, fmt.Errorf("dag: append archive %s: %w", targetPath, writeErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("dag: close archive %s: %w", targetPath, closeErr)
		}

		st.size += nBytes
		if !seenFiles[targetPath] {
			seenFiles[targetPath] = true
			touched = append(touched, targetPath)
		}
	}
	return touched, nil
}

// CompressColdArchives compresses rotated .jsonl oplog archive chunks older than
// olderThan into self-describing Apple LZFSE (.jsonl.lzfse) files via
// libcompression.dylib, returning the compressed filenames and the earliest
// future due time for remaining hot chunks.
func (s *FileStore) CompressColdArchives(olderThan time.Duration, now time.Time, dryRun bool) ([]string, *time.Time, error) {
	if olderThan <= 0 {
		return nil, nil, nil
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	var compressed []string
	var nextDue time.Time
	err := flock.WithLock(s.OplogPath+".lock", func() error {
		archiveDir := s.ArchiveDir()
		entries, err := xnu.ReadDirIdentities(archiveDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return fmt.Errorf("dag: scan archive dir: %w", err)
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })

		for _, e := range entries {
			if e.Identity.IsDir || strings.HasSuffix(e.Name, archiveLZFSEExt) {
				continue
			}
			if _, _, ok := parseArchiveFilename(e.Name); !ok {
				continue
			}
			dueAt := e.Identity.ModTime.UTC().Add(olderThan)
			if now.Before(dueAt) {
				if nextDue.IsZero() || dueAt.Before(nextDue) {
					nextDue = dueAt
				}
				continue
			}
			if !dryRun {
				srcPath := filepath.Join(archiveDir, e.Name)
				raw, err := os.ReadFile(srcPath)
				if err != nil {
					return fmt.Errorf("dag: read cold archive %s: %w", e.Name, err)
				}
				framed, err := xnu.CompressLZFSEFramed(raw)
				if err != nil {
					return fmt.Errorf("dag: lzfse compress %s: %w", e.Name, err)
				}
				dstPath := srcPath + archiveLZFSEExt
				if err := xnu.AtomicWriteFile(dstPath, framed, 0o644); err != nil {
					return fmt.Errorf("dag: write compressed archive %s: %w", dstPath, err)
				}
				if err := os.Remove(srcPath); err != nil && !errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("dag: remove uncompressed archive %s: %w", srcPath, err)
				}
			}
			compressed = append(compressed, e.Name)
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	if !nextDue.IsZero() {
		t := nextDue.UTC()
		return compressed, &t, nil
	}
	return compressed, nil, nil
}

func latestChunkForDate(archiveDir, date string) (int, int64, error) {
	entries, err := xnu.ReadDirIdentities(archiveDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, nil
		}
		return 0, 0, fmt.Errorf("dag: read archive dir: %w", err)
	}

	maxChunk := -1
	var maxSize int64
	maxCompressed := false
	for _, e := range entries {
		if e.Identity.IsDir {
			continue
		}
		d, chunk, ok := parseArchiveFilename(e.Name)
		if !ok || d != date {
			continue
		}
		isComp := strings.HasSuffix(e.Name, archiveLZFSEExt)
		if chunk > maxChunk || (chunk == maxChunk && isComp) {
			maxChunk = chunk
			maxSize = e.Identity.Size
			maxCompressed = isComp
		}
	}
	if maxChunk < 0 {
		return 0, 0, nil
	}
	// Never append plain JSONL onto an already LZFSE-compressed chunk; roll to next chunk.
	if maxCompressed {
		return maxChunk + 1, 0, nil
	}
	return maxChunk, maxSize, nil
}

type archiveFileMeta struct {
	path  string
	date  string
	chunk int
}

func listArchiveFiles(archiveDir string) ([]string, error) {
	entries, err := xnu.ReadDirIdentities(archiveDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("dag: read archive dir: %w", err)
	}

	var files []archiveFileMeta
	for _, e := range entries {
		if e.Identity.IsDir {
			continue
		}
		date, chunk, ok := parseArchiveFilename(e.Name)
		if !ok {
			continue
		}
		files = append(files, archiveFileMeta{
			path:  filepath.Join(archiveDir, e.Name),
			date:  date,
			chunk: chunk,
		})
	}

	sort.Slice(files, func(i, j int) bool {
		if files[i].date != files[j].date {
			return files[i].date < files[j].date
		}
		if files[i].chunk != files[j].chunk {
			return files[i].chunk < files[j].chunk
		}
		return files[i].path < files[j].path
	})

	out := make([]string, len(files))
	for i, f := range files {
		out[i] = f.path
	}
	return out, nil
}

func parseArchiveFilename(name string) (date string, chunk int, ok bool) {
	trimmed := strings.TrimSuffix(name, archiveLZFSEExt)
	if !strings.HasPrefix(trimmed, "oplog-") || !strings.HasSuffix(trimmed, ".jsonl") {
		return "", 0, false
	}
	stem := strings.TrimSuffix(strings.TrimPrefix(trimmed, "oplog-"), ".jsonl")
	if len(stem) == 10 {
		if _, err := time.Parse("2006-01-02", stem); err != nil {
			return "", 0, false
		}
		return stem, 0, true
	}
	if len(stem) > 11 && stem[10] == '_' {
		datePart := stem[:10]
		if _, err := time.Parse("2006-01-02", datePart); err != nil {
			return "", 0, false
		}
		n, err := strconv.Atoi(stem[11:])
		if err != nil || n < 1 {
			return "", 0, false
		}
		return datePart, n, true
	}
	return "", 0, false
}

func archiveFileName(date string, chunk int) string {
	if chunk <= 0 {
		return fmt.Sprintf("oplog-%s.jsonl", date)
	}
	return fmt.Sprintf("oplog-%s_%d.jsonl", date, chunk)
}

func entryDate(entry OplogEntry) string {
	ts := entry.Timestamp
	if ts.IsZero() && entry.Node != nil {
		ts = entry.Node.CreatedAt
	}
	if ts.IsZero() {
		ts = time.Now()
	}
	return ts.Local().Format("2006-01-02")
}
