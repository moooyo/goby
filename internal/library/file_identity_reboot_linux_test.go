//go:build linux

package library

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/moooyo/goby/internal/media"
)

func TestSamePersistedFileIdentityAcrossMountDeviceDrift(t *testing.T) {
	path := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(path, []byte("synthetic-media"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	live := fileIdentity(info)
	dev, ino, ok := parseFileIdentity(live)
	if !ok || dev == 0 || ino == 0 {
		t.Fatalf("unexpected live identity %q", live)
	}
	drifted := fmt.Sprintf("%d:%d", dev+42, ino)
	if !samePersistedFileIdentity(info, live) {
		t.Fatalf("expected exact identity %q to match", live)
	}
	if !samePersistedFileIdentity(info, drifted) {
		t.Fatalf("expected remount-drifted st_dev identity %q to match live %q", drifted, live)
	}
	for _, bad := range []string{
		"",
		"not-an-id",
		fmt.Sprintf("0:%d", ino),
		fmt.Sprintf("%d:0", dev),
		fmt.Sprintf("%d:%d", dev, ino+1),
		fmt.Sprintf("%d:%d", dev+42, ino+1),
	} {
		if samePersistedFileIdentity(info, bad) {
			t.Fatalf("expected invalid/mismatched identity %q to be rejected", bad)
		}
	}
}

func TestMediaSnapshotTagAndMatchersSurviveCIFSRemountDeviceDrift(t *testing.T) {
	path := filepath.Join(t.TempDir(), "movie.mkv")
	if err := os.WriteFile(path, []byte("synthetic-media-payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	live := fileIdentity(info)
	dev, ino, ok := parseFileIdentity(live)
	if !ok {
		t.Fatalf("parseFileIdentity(%q) failed", live)
	}
	drifted := fmt.Sprintf("%d:%d", dev+7, ino)
	wrongIno := fmt.Sprintf("%d:%d", dev+7, ino+1)

	makeSnap := func(id string) indexedMediaSource {
		return indexedMediaSource{
			identity: id,
			mediaFile: MediaFile{
				SourceID:   "src-1",
				Size:       info.Size(),
				ModifiedAt: catalogModifiedTime(info),
				Item:       Item{Media: &media.Info{FileChangeTimeNs: media.FileChangeTime(info)}},
			},
		}
	}
	sLive := makeSnap(live)
	sDrifted := makeSnap(drifted)
	sWrongIno := makeSnap(wrongIno)

	if !sDrifted.matches(info) {
		t.Fatalf("expected indexedMediaSource.matches to tolerate drifted st_dev (%q vs %q)", drifted, live)
	}
	if sWrongIno.matches(info) {
		t.Fatal("expected indexedMediaSource.matches to reject different inode")
	}

	tagLive := mediaSnapshotTag(sLive)
	tagDrifted := mediaSnapshotTag(sDrifted)
	tagWrongIno := mediaSnapshotTag(sWrongIno)
	if tagLive != tagDrifted {
		t.Fatalf("expected ETag to stay invariant across st_dev drift: %s vs %s", tagLive, tagDrifted)
	}
	if tagLive == tagWrongIno {
		t.Fatalf("expected ETag to change when inode changes: %s", tagLive)
	}

	// CacheToken derived from MediaSourceReadVersion stays invariant across st_dev drift.
	v1 := MediaSourceReadVersion{etag: tagLive, publicationRevision: "rev-1", bindingRevision: 1}
	v2 := MediaSourceReadVersion{etag: tagDrifted, publicationRevision: "rev-1", bindingRevision: 1}
	v3 := MediaSourceReadVersion{etag: tagWrongIno, publicationRevision: "rev-1", bindingRevision: 1}
	if v1.CacheToken() == "" || v1.CacheToken() != v2.CacheToken() {
		t.Fatalf("expected CacheToken invariant across st_dev drift: %q vs %q", v1.CacheToken(), v2.CacheToken())
	}
	if v1.CacheToken() == v3.CacheToken() {
		t.Fatal("expected CacheToken to change on inode replacement")
	}

	// Sidecar subtitles, images, and external bitmap subtitle matchers tolerate st_dev drift.
	sub := storedSubtitle{
		Subtitle:     Subtitle{Size: info.Size(), ModifiedAt: catalogModifiedTime(info)},
		identity:     drifted,
		changeTimeNs: media.FileChangeTime(info),
	}
	if !sub.matches(info) {
		t.Fatal("expected storedSubtitle.matches to tolerate drifted st_dev")
	}
	sub.identity = wrongIno
	if sub.matches(info) {
		t.Fatal("expected storedSubtitle.matches to reject wrong inode")
	}

	img := storedImage{
		Image:    Image{Size: info.Size(), ModifiedAt: catalogModifiedTime(info)},
		identity: drifted,
	}
	if !img.matchesFile(info) {
		t.Fatal("expected storedImage.matchesFile to tolerate drifted st_dev")
	}
	img.identity = wrongIno
	if img.matchesFile(info) {
		t.Fatal("expected storedImage.matchesFile to reject wrong inode")
	}

	bmp := BitmapSubtitleComponent{
		Size:         info.Size(),
		Identity:     drifted,
		ModifiedNS:   info.ModTime().UnixNano(),
		ChangeTimeNS: media.FileChangeTime(info),
	}
	if !subtitleTimelineComponentMatches(bmp, info) {
		t.Fatal("expected subtitleTimelineComponentMatches to tolerate drifted st_dev")
	}
	bmp.Identity = wrongIno
	if subtitleTimelineComponentMatches(bmp, info) {
		t.Fatal("expected subtitleTimelineComponentMatches to reject wrong inode")
	}

	delSpec := fileDeletionSpec{
		Identity:   drifted,
		Size:       info.Size(),
		ModifiedAt: catalogModifiedTime(info),
	}
	if !delSpec.matches(info, media.FileChangeTime(info)) {
		t.Fatal("expected fileDeletionSpec.matches to tolerate drifted st_dev")
	}
	delSpec.Identity = wrongIno
	if delSpec.matches(info, media.FileChangeTime(info)) {
		t.Fatal("expected fileDeletionSpec.matches to reject wrong inode")
	}

	editFile := mediaEditFile{
		Identity:     drifted,
		Size:         info.Size(),
		ModifiedAt:   catalogModifiedTime(info),
		ChangeTimeNs: media.FileChangeTime(info),
	}
	if !editFile.matches(info, false) {
		t.Fatal("expected mediaEditFile.matches to tolerate drifted st_dev")
	}
	editFile.Identity = wrongIno
	if editFile.matches(info, false) {
		t.Fatal("expected mediaEditFile.matches to reject wrong inode")
	}
}
