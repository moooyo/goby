//go:build linux

package media

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveVideoSeekToolBatchReusesIdentityAndDetectsReplacement(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "version.log")
	toolPath := filepath.Join(dir, "fake-ffmpeg")
	script := fmt.Sprintf("#!/bin/sh\nprintf 'v\\n' >> %q\nprintf 'fake ffmpeg 1.0\\n'\n", logPath)
	if err := os.WriteFile(toolPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	tool, err := ResolveVideoSeekTool(context.Background(), toolPath)
	if err != nil {
		t.Fatalf("ResolveVideoSeekTool: %v", err)
	}
	for range 5 {
		if err := tool.VerifyUnchanged(); err != nil {
			t.Fatalf("VerifyUnchanged on unchanged binary: %v", err)
		}
	}
	rawLog, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if count := strings.Count(string(rawLog), "v\n"); count != 1 {
		t.Fatalf("expected exactly 1 -version invocation across batch checks, got %d", count)
	}

	// Replace the binary atomically (new inode) and confirm VerifyUnchanged fails.
	replacement := filepath.Join(dir, "fake-ffmpeg.new")
	if err := os.WriteFile(replacement, []byte(script+"# modified\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, toolPath); err != nil {
		t.Fatal(err)
	}
	if err := tool.VerifyUnchanged(); err == nil {
		t.Fatal("VerifyUnchanged accepted replaced executable")
	}
}
