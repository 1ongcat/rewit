package dag

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"rewit/internal/flock"
	"rewit/internal/xnu"
)

func (s *FileStore) load() error {
	_, oplogErr := os.Stat(s.OplogPath)
	_, archiveErr := os.Stat(s.ArchiveDir())
	if errors.Is(oplogErr, os.ErrNotExist) && errors.Is(archiveErr, os.ErrNotExist) {
		return nil
	}
	return flock.WithRLock(s.OplogPath+".lock", func() error {
		archiveFiles, err := listArchiveFiles(s.ArchiveDir())
		if err != nil {
			return err
		}
		for _, archivePath := range archiveFiles {
			if err := s.loadFile(archivePath); err != nil {
				return err
			}
		}
		return s.loadFile(s.OplogPath)
	})
}

func (s *FileStore) loadFile(path string) error {
	var reader io.Reader
	if strings.HasSuffix(path, archiveLZFSEExt) {
		raw, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("dag: read compressed oplog %s: %w", path, err)
		}
		plain, err := xnu.DecompressLZFSEFramed(raw)
		if err != nil {
			return fmt.Errorf("dag: decompress oplog %s: %w", path, err)
		}
		reader = bytes.NewReader(plain)
	} else {
		f, err := os.Open(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("dag: open oplog %s: %w", path, err)
		}
		defer f.Close()
		reader = f
	}

	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var entry OplogEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			return fmt.Errorf("dag: parse oplog %s line %d: %w", path, lineNum, err)
		}
		s.applyEntry(entry)
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("dag: scan oplog %s: %w", path, err)
	}
	return nil
}

func (s *FileStore) writeEntry(entry OplogEntry) error {
	if err := os.MkdirAll(filepath.Dir(s.OplogPath), 0o755); err != nil {
		return fmt.Errorf("dag: create oplog dir: %w", err)
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("dag: marshal oplog entry: %w", err)
	}
	data = append(data, '\n')

	return flock.WithLock(s.OplogPath+".lock", func() error {
		f, err := os.OpenFile(s.OplogPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return fmt.Errorf("dag: open oplog for append: %w", err)
		}
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			return fmt.Errorf("dag: append oplog: %w", err)
		}
		if err := xnu.BarrierFsync(f); err != nil {
			_ = f.Close()
			return fmt.Errorf("dag: barrier fsync oplog: %w", err)
		}
		if err := f.Close(); err != nil {
			return err
		}
		if os.Getenv("REWIT_ENFORCE_APPEND_ONLY") == "1" {
			_ = xnu.AddFlags(s.OplogPath, xnu.FlagAppend)
		}
		return nil
	})
}

// SetAppendOnly toggles APFS UF_APPEND kernel protection on oplog.jsonl.
func (s *FileStore) SetAppendOnly(enabled bool) error {
	if enabled {
		return xnu.AddFlags(s.OplogPath, xnu.FlagAppend)
	}
	return xnu.ClearFlags(s.OplogPath, xnu.FlagAppend)
}

func (s *FileStore) applyEntry(entry OplogEntry) {
	switch entry.Op {
	case OpStep, OpFork:
		if entry.Node == nil {
			return
		}
		n := *entry.Node
		if n.Decision == nil && entry.Decision != nil {
			d := cloneDecision(*entry.Decision)
			n.Decision = &d
		}
		s.nodes[n.ID] = n
		s.order = append(s.order, n.ID)
		if n.ParentID != "" {
			s.children[n.ParentID] = append(s.children[n.ParentID], n.ID)
		}
		s.branches[n.Branch] = n.ID
		s.activeBranch = n.Branch
		if n.Decision != nil && !n.Decision.IsEmpty() {
			ts := entry.Timestamp
			if ts.IsZero() {
				ts = n.CreatedAt
			}
			s.decisions = append(s.decisions, DecisionRecord{
				Op:        entry.Op,
				StepID:    n.ID,
				Branch:    n.Branch,
				Decision:  cloneDecision(*n.Decision),
				Timestamp: ts,
			})
		}
	case OpRewind:
		if entry.TargetID != "" && entry.Branch != "" {
			s.branches[entry.Branch] = entry.TargetID
			s.activeBranch = entry.Branch
		}
		if entry.Decision != nil && !entry.Decision.IsEmpty() {
			s.decisions = append(s.decisions, DecisionRecord{
				Op:        OpRewind,
				StepID:    entry.TargetID,
				Branch:    entry.Branch,
				Decision:  cloneDecision(*entry.Decision),
				Timestamp: entry.Timestamp,
			})
		}
	case OpVerify:
		if entry.TargetID != "" {
			if n, ok := s.nodes[entry.TargetID]; ok {
				n.Verified = true
				if entry.Node != nil && entry.Node.VerifiedBy != "" {
					n.VerifiedBy = entry.Node.VerifiedBy
				}
				s.nodes[entry.TargetID] = n
			}
		}
	}
}
