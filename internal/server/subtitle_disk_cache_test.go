package server

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSubtitleDiskCacheRoundTripReopenAndMerge(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sub-cache")
	cache, err := openSubtitleDiskCache(dir, 16<<20, 64)
	if err != nil {
		t.Fatalf("openSubtitleDiskCache: %v", err)
	}
	key := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	track5 := []byte("[Script Info]\nTitle: Track5\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:01.00,0:00:03.00,Default,,0,0,0,,Hello\n")
	track7 := []byte("[Script Info]\nTitle: Track7\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:02.00,0:00:04.00,Default,,0,0,0,,World\n")

	if err := cache.Put(key, "item-1", "src-1", []subtitleDiskTrack{
		{Index: 5, Codec: "ass", Format: "ass", Data: track5},
	}); err != nil {
		t.Fatalf("Put track 5: %v", err)
	}
	// Merging track 7 into the same key preserves track 5.
	if err := cache.Put(key, "item-1", "src-1", []subtitleDiskTrack{
		{Index: 7, Codec: "ass", Format: "ass", Data: track7},
	}); err != nil {
		t.Fatalf("Put merge track 7: %v", err)
	}
	// Leave a stale tmp file behind to test startup cleanup.
	if err := os.WriteFile(filepath.Join(dir, ".tmp-leftover"), []byte("partial"), 0o600); err != nil {
		t.Fatalf("write stale tmp: %v", err)
	}
	if err := cache.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := openSubtitleDiskCache(dir, 16<<20, 64)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()

	if _, err := os.Stat(filepath.Join(dir, ".tmp-leftover")); !os.IsNotExist(err) {
		t.Fatalf("expected stale tmp file to be removed on startup, err=%v", err)
	}
	got5, ok := reopened.Get(key, 5, "ass", "ass")
	if !ok || !bytes.Equal(got5, track5) {
		t.Fatalf("expected track 5 hit after reopen, ok=%v len=%d", ok, len(got5))
	}
	got7, ok := reopened.Get(key, 7, "ass", "ass")
	if !ok || !bytes.Equal(got7, track7) {
		t.Fatalf("expected track 7 hit after reopen, ok=%v len=%d", ok, len(got7))
	}
	if _, ok := reopened.Get(key, 9, "ass", "ass"); ok {
		t.Fatalf("unexpected hit for missing track 9")
	}

	reopened.RetireSource("item-1", "src-1")
	if _, ok := reopened.Get(key, 5, "ass", "ass"); ok {
		t.Fatalf("expected miss after RetireSource")
	}
	if entries, total := reopened.stats(); entries != 0 || total != 0 {
		t.Fatalf("expected empty stats after RetireSource, got entries=%d total=%d", entries, total)
	}
}

func TestSubtitleDiskCacheCorruptPurgeAndLRUEviction(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "sub-cache")
	cache, err := openSubtitleDiskCache(dir, 4096, 2)
	if err != nil {
		t.Fatalf("openSubtitleDiskCache: %v", err)
	}
	defer cache.Close()

	k1 := "1111111111111111111111111111111111111111111111111111111111111111"
	k2 := "2222222222222222222222222222222222222222222222222222222222222222"
	k3 := "3333333333333333333333333333333333333333333333333333333333333333"
	payload := bytes.Repeat([]byte("A"), 512)

	if err := cache.Put(k1, "i1", "s1", []subtitleDiskTrack{{Index: 1, Codec: "srt", Format: "srt", Data: payload}}); err != nil {
		t.Fatalf("Put k1: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	if err := cache.Put(k2, "i2", "s2", []subtitleDiskTrack{{Index: 1, Codec: "srt", Format: "srt", Data: payload}}); err != nil {
		t.Fatalf("Put k2: %v", err)
	}
	time.Sleep(5 * time.Millisecond)
	// Touch k1 so k2 becomes the LRU entry.
	if _, ok := cache.Get(k1, 1, "srt", "srt"); !ok {
		t.Fatalf("expected k1 hit")
	}
	time.Sleep(5 * time.Millisecond)
	if err := cache.Put(k3, "i3", "s3", []subtitleDiskTrack{{Index: 1, Codec: "srt", Format: "srt", Data: payload}}); err != nil {
		t.Fatalf("Put k3: %v", err)
	}
	if _, ok := cache.Get(k2, 1, "srt", "srt"); ok {
		t.Fatalf("expected k2 to be evicted by LRU maxEntries=2")
	}
	if _, ok := cache.Get(k1, 1, "srt", "srt"); !ok {
		t.Fatalf("expected k1 to survive LRU eviction")
	}

	// Corrupt k3 payload byte on disk and verify self-healing purge.
	k3Path := filepath.Join(dir, k3+subtitleBundleSuffix)
	raw, err := os.ReadFile(k3Path)
	if err != nil {
		t.Fatalf("read k3: %v", err)
	}
	raw[len(raw)-1] ^= 0xff
	if err := os.WriteFile(k3Path, raw, 0o600); err != nil {
		t.Fatalf("tamper k3: %v", err)
	}
	if _, ok := cache.Get(k3, 1, "srt", "srt"); ok {
		t.Fatalf("expected corrupt k3 to miss")
	}
	if _, err := os.Stat(k3Path); !os.IsNotExist(err) {
		t.Fatalf("expected corrupt k3 file to be unlinked, err=%v", err)
	}
}

func TestSubtitleToolDigestSurvivesCopyAcrossInodes(t *testing.T) {
	dir := t.TempDir()
	binA := filepath.Join(dir, "ffmpeg-a")
	binB := filepath.Join(dir, "ffmpeg-b")
	content := []byte("#!/bin/sh\nexit 0\n")
	if err := os.WriteFile(binA, content, 0o755); err != nil {
		t.Fatalf("write binA: %v", err)
	}
	if err := os.WriteFile(binB, content, 0o755); err != nil {
		t.Fatalf("write binB: %v", err)
	}
	pathA, infoA := subtitleExtractionTool(binA)
	pathB, infoB := subtitleExtractionTool(binB)
	digA, okA := subtitleExtractionToolDigest(pathA, infoA)
	digB, okB := subtitleExtractionToolDigest(pathB, infoB)
	if !okA || !okB || digA == "" || digA != digB {
		t.Fatalf("expected identical tool digest across copies, got (%q,%v) vs (%q,%v)", digA, okA, digB, okB)
	}
}
