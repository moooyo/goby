//go:build linux

package server

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestAdminRootRelocationPreviewAndApplyHTTP(t *testing.T) {
	f := newRootBindingHTTPFixture(t)

	// Scan initial root to create catalog item.
	scanResp := f.request(t, http.MethodPost, "/admin/v1/libraries/"+f.libraryID+"/scan", nil,
		http.Header{"X-CSRF-Token": {f.csrf}}, f.cookie)
	expectStatus(t, scanResp, http.StatusAccepted)
	waitAdminScanHTTPJob(t, f.serverFixture, f.cookie, f.libraryID,
		stringValue(t, objectValue(t, jsonObject(t, scanResp), "Job"), "Id"), false)

	// Move registered directory to a new path inside the same allowed media root.
	relocatedDir := filepath.Join(f.root, "relocated")
	if err := os.Rename(f.registered, relocatedDir); err != nil {
		t.Fatal(err)
	}

	previewURL := f.rootListPath() + "/" + f.rootID + "/relocate/preview"
	relocateURL := f.rootListPath() + "/" + f.rootID + "/relocate"

	// Preview relocation.
	previewResp := f.request(t, http.MethodPost, previewURL, map[string]any{
		"Path": relocatedDir,
	}, http.Header{"X-CSRF-Token": {f.csrf}}, f.cookie)
	expectStatus(t, previewResp, http.StatusOK)
	if previewResp.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("relocation preview must not be cached")
	}
	preview := objectValue(t, jsonObject(t, previewResp), "Preview")
	if stringValue(t, preview, "CurrentPath") != f.registered || stringValue(t, preview, "NewPath") != relocatedDir {
		t.Fatalf("unexpected relocation preview paths: %+v", preview)
	}
	revision := stringValue(t, preview, "Revision")

	// Stale revision must return 409 root_binding_conflict.
	staleResp := f.request(t, http.MethodPost, relocateURL, map[string]any{
		"Revision": "99999",
		"NewPath":  relocatedDir,
	}, http.Header{"X-CSRF-Token": {f.csrf}}, f.cookie)
	expectStatus(t, staleResp, http.StatusConflict)

	// Apply relocation with Scan=true.
	applyResp := f.request(t, http.MethodPost, relocateURL, map[string]any{
		"Revision": revision,
		"NewPath":  relocatedDir,
		"Scan":     true,
	}, http.Header{"X-CSRF-Token": {f.csrf}}, f.cookie)
	expectStatus(t, applyResp, http.StatusOK)
	applyBody := jsonObject(t, applyResp)
	relocation := objectValue(t, applyBody, "Relocation")
	updatedRoot := objectValue(t, relocation, "Root")
	if stringValue(t, updatedRoot, "Id") != f.rootID || stringValue(t, updatedRoot, "Path") != relocatedDir ||
		stringValue(t, updatedRoot, "Revision") == revision {
		t.Fatalf("unexpected updated root after HTTP relocation: %+v", updatedRoot)
	}
	job := objectValue(t, applyBody, "Job")
	waitAdminScanHTTPJob(t, f.serverFixture, f.cookie, f.libraryID, stringValue(t, job, "Id"), false)

	// Subsequent storage binding read reflects the relocated path and verified status.
	binding := f.binding(t)
	if stringValue(t, binding, "Path") != relocatedDir {
		t.Fatalf("binding after relocation still reports path %q, want %q", stringValue(t, binding, "Path"), relocatedDir)
	}
}
