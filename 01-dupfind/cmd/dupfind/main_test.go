package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFormatBytes(t *testing.T) {
	for n, want := range map[int64]string{
		0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 1536: "1.5 KiB",
		5 << 20: "5.0 MiB", 3 << 30: "3.0 GiB",
	} {
		if got := formatBytes(n); got != want {
			t.Errorf("formatBytes(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestRun(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"one", "two"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("same bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{dir}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, stderr: %s", code, &stderr)
	}
	if want := "2 copies of 10 B (10 B wasted"; !strings.Contains(stdout.String(), want) {
		t.Errorf("stdout %q lacks %q", &stdout, want)
	}

	stdout.Reset()
	if code := run(context.Background(), []string{"-json", dir}, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d", code)
	}
	var groups []struct {
		Size  int64    `json:"size"`
		Paths []string `json:"paths"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &groups); err != nil {
		t.Fatalf("bad JSON %q: %v", &stdout, err)
	}
	if len(groups) != 1 || groups[0].Size != 10 || len(groups[0].Paths) != 2 {
		t.Errorf("groups = %+v", groups)
	}
}

func TestUsageErrors(t *testing.T) {
	for _, args := range [][]string{{"-nope"}, {"a", "b"}, {"/does/not/exist"}} {
		var out, errOut bytes.Buffer
		if code := run(context.Background(), args, &out, &errOut); code != 2 {
			t.Errorf("run(%q) = %d, want 2", args, code)
		}
	}
}

func TestInterruptedAndTimeout(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // as if Ctrl-C arrived before the scan started
	var out, errOut bytes.Buffer
	if code := run(ctx, []string{dir}, &out, &errOut); code != 130 {
		t.Errorf("cancelled: exit %d, want 130 (stderr %q)", code, &errOut)
	}
	errOut.Reset()
	if code := run(context.Background(), []string{"-timeout", "1ns", dir}, &out, &errOut); code != 1 ||
		!strings.Contains(errOut.String(), "gave up after 1ns") {
		t.Errorf("timeout: exit %d, stderr %q", code, &errOut)
	}
}
