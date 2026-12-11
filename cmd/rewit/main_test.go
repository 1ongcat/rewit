package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"rewit/internal/snapshot"
)

func TestCLI_SnapshotWorkflow(t *testing.T) {
	ws := t.TempDir()
	filePath := filepath.Join(ws, "note.txt")
	if err := os.WriteFile(filePath, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer

	if err := run([]string{"snapshot", "init", "-C", ws}, &out, &errBuf); err != nil {
		t.Fatalf("init failed: %v (%s)", err, errBuf.String())
	}

	out.Reset()
	if err := run([]string{"snapshot", "create", "-C", ws, "-json", "s1"}, &out, &errBuf); err != nil {
		t.Fatalf("create failed: %v (%s)", err, errBuf.String())
	}
	var created snapshot.Info
	if err := json.Unmarshal(out.Bytes(), &created); err != nil {
		t.Fatalf("decode create json: %v", err)
	}
	if created.ID != "s1" {
		t.Fatalf("created ID = %q, want s1", created.ID)
	}

	if err := os.WriteFile(filePath, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	if err := run([]string{"snapshot", "list", "-C", ws, "-json"}, &out, &errBuf); err != nil {
		t.Fatalf("list failed: %v", err)
	}
	var list []snapshot.Info
	if err := json.Unmarshal(out.Bytes(), &list); err != nil {
		t.Fatalf("decode list json: %v", err)
	}
	if len(list) != 1 || list[0].ID != "s1" {
		t.Fatalf("unexpected list: %+v", list)
	}

	forkDst := filepath.Join(t.TempDir(), "fork-s1")
	out.Reset()
	if err := run([]string{"snapshot", "fork", "-C", ws, "s1", forkDst}, &out, &errBuf); err != nil {
		t.Fatalf("fork failed: %v", err)
	}
	gotFork, err := os.ReadFile(filepath.Join(forkDst, "note.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotFork) != "v1" {
		t.Fatalf("fork note.txt = %q, want v1", gotFork)
	}

	out.Reset()
	if err := run([]string{"snapshot", "restore", "-C", ws, "s1"}, &out, &errBuf); err != nil {
		t.Fatalf("restore failed: %v", err)
	}
	gotWS, err := os.ReadFile(filePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotWS) != "v1" {
		t.Fatalf("restored note.txt = %q, want v1", gotWS)
	}

	out.Reset()
	if err := run([]string{"snapshot", "compress", "-C", ws, "s1"}, &out, &errBuf); err != nil {
		t.Fatalf("compress failed: %v", err)
	}

	aarDst := filepath.Join(t.TempDir(), "s1.aar")
	out.Reset()
	if err := run([]string{"snapshot", "archive", "-C", ws, "s1", aarDst}, &out, &errBuf); err != nil {
		t.Fatalf("archive failed: %v", err)
	}
	if _, err := os.Stat(aarDst); err != nil {
		t.Fatalf("expected archive at %s: %v", aarDst, err)
	}

	out.Reset()
	if err := run([]string{"snapshot", "delete", "-C", ws, "s1"}, &out, &errBuf); err != nil {
		t.Fatalf("delete failed: %v", err)
	}
}
