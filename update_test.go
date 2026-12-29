package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReleaseAssetName(t *testing.T) {
	for _, test := range []struct {
		goos, goarch, want string
	}{
		{"darwin", "amd64", "onchat-darwin-amd64"},
		{"darwin", "arm64", "onchat-darwin-arm64"},
		{"linux", "amd64", "onchat-linux-amd64"},
		{"linux", "arm64", "onchat-linux-arm64"},
		{"windows", "amd64", "onchat-windows-amd64.exe"},
	} {
		got, err := releaseAssetName(test.goos, test.goarch)
		if err != nil || got != test.want {
			t.Errorf("releaseAssetName(%q,%q) = %q, %v; want %q", test.goos, test.goarch, got, err, test.want)
		}
	}
	if _, err := releaseAssetName("windows", "arm64"); err == nil {
		t.Error("windows/arm64 should not have a release asset yet")
	}
}

func TestParseChecksum(t *testing.T) {
	sum := sha256.Sum256([]byte("binary"))
	text := fmt.Sprintf("%x  onchat-darwin-arm64\n", sum)
	got, err := parseChecksum([]byte(text), "onchat-darwin-arm64")
	if err != nil {
		t.Fatal(err)
	}
	if got != sum {
		t.Fatalf("checksum = %x, want %x", got, sum)
	}
	if _, err := parseChecksum([]byte(text), "onchat-linux-amd64"); err == nil {
		t.Fatal("missing asset checksum should return an error")
	}
}

func TestCompareVersions(t *testing.T) {
	for _, test := range []struct {
		left, right string
		want        int
	}{
		{"v0.2.2", "v0.2.1", 1},
		{"0.3.0", "v0.2.9", 1},
		{"v1.0.0", "v1.0.0", 0},
		{"v0.2.2", "v0.3.0", -1},
		{"dev", "v0.3.0", 0},
	} {
		if got := compareVersions(test.left, test.right); got != test.want {
			t.Errorf("compareVersions(%q,%q) = %d, want %d", test.left, test.right, got, test.want)
		}
	}
}

func TestUpdateSelfInstallsVerifiedBinary(t *testing.T) {
	binary := []byte("#!/bin/sh\necho onchat-update\n")
	sum := sha256.Sum256(binary)
	checksums := fmt.Sprintf("%x  onchat-darwin-arm64\n", sum)

	server := newFakeReleaseServer(t, "v9.9.9", binary, checksums)
	defer server.Close()

	target := filepath.Join(t.TempDir(), "onchat")
	if err := os.WriteFile(target, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	err := updateSelf(context.Background(), updateOptions{
		Repository:     defaultRepository,
		APIBaseURL:     server.URL,
		CurrentVersion: "v0.2.2",
		GOOS:           "darwin",
		GOARCH:         "arm64",
		TargetPath:     target,
		HTTPClient:     server.Client(),
		Output:         &output,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, binary) {
		t.Fatalf("target binary was not replaced: %q", got)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&0o111 == 0 {
		t.Fatalf("installed binary is not executable: %v", info.Mode())
	}
	if !strings.Contains(output.String(), "更新完成：v0.2.2 → v9.9.9") {
		t.Fatalf("unexpected output: %q", output.String())
	}
}

func TestUpdateSelfCheckOnlyDoesNotReplace(t *testing.T) {
	binary := []byte("new")
	sum := sha256.Sum256(binary)
	checksums := fmt.Sprintf("%x  onchat-darwin-arm64\n", sum)
	server := newFakeReleaseServer(t, "v9.9.9", binary, checksums)
	defer server.Close()

	target := filepath.Join(t.TempDir(), "onchat")
	original := []byte("old")
	if err := os.WriteFile(target, original, 0o755); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	err := updateSelf(context.Background(), updateOptions{
		APIBaseURL:     server.URL,
		CurrentVersion: "v0.2.2",
		CheckOnly:      true,
		GOOS:           "darwin",
		GOARCH:         "arm64",
		TargetPath:     target,
		HTTPClient:     server.Client(),
		Output:         &output,
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("check-only replaced binary: %q, %v", got, err)
	}
	if !strings.Contains(output.String(), "发现新版本") {
		t.Fatalf("output did not report update: %q", output.String())
	}
}

func TestUpdateSelfRejectsBadChecksum(t *testing.T) {
	binary := []byte("tampered")
	checksums := fmt.Sprintf("%x  onchat-darwin-arm64\n", sha256.Sum256([]byte("expected")))
	server := newFakeReleaseServer(t, "v9.9.9", binary, checksums)
	defer server.Close()

	directory := t.TempDir()
	target := filepath.Join(directory, "onchat")
	original := []byte("old")
	if err := os.WriteFile(target, original, 0o755); err != nil {
		t.Fatal(err)
	}
	err := updateSelf(context.Background(), updateOptions{
		APIBaseURL:     server.URL,
		CurrentVersion: "v0.2.2",
		GOOS:           "darwin",
		GOARCH:         "arm64",
		TargetPath:     target,
		HTTPClient:     server.Client(),
		Output:         &bytes.Buffer{},
	})
	if err == nil || !strings.Contains(err.Error(), "SHA256 校验失败") {
		t.Fatalf("expected checksum error, got %v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("failed update changed target: %q, %v", got, err)
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".onchat-update-") {
			t.Fatalf("temporary update file was left behind: %s", entry.Name())
		}
	}
}

func newFakeReleaseServer(t *testing.T, tag string, binary []byte, checksums string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/yn-darwin/on-chat/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		baseURL := "http://" + r.Host
		release := githubRelease{TagName: tag, Assets: []githubReleaseAsset{
			{Name: "onchat-darwin-arm64", BrowserDownloadURL: baseURL + "/binary"},
			{Name: "onchat_checksums.txt", BrowserDownloadURL: baseURL + "/checksums"},
		}}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(release)
	})
	mux.HandleFunc("/binary", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(binary)
	})
	mux.HandleFunc("/checksums", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(checksums))
	})
	return httptest.NewServer(mux)
}
