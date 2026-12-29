package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const (
	defaultRepository     = "yn-darwin/on-chat"
	defaultReleaseAPIBase = "https://api.github.com"
)

var version = "dev"

type updateOptions struct {
	Repository     string
	APIBaseURL     string
	WantedVersion  string
	CurrentVersion string
	CheckOnly      bool
	Force          bool
	GOOS           string
	GOARCH         string
	TargetPath     string
	HTTPClient     *http.Client
	Output         io.Writer
}

type githubRelease struct {
	TagName string               `json:"tag_name"`
	Assets  []githubReleaseAsset `json:"assets"`
}

type githubReleaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

func runUpdateCLI(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("onchat update", flag.ContinueOnError)
	flags.SetOutput(stderr)
	wantedVersion := flags.String("version", "", "要安装的版本（例如 v0.2.2）；默认最新稳定版")
	checkOnly := flags.Bool("check", false, "只检查是否有新版本，不下载或替换二进制")
	force := flags.Bool("force", false, "即使版本相同也重新下载并安装")
	flags.Usage = func() {
		fmt.Fprintln(stderr, "用法: onchat update [选项]")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(stderr, "参数错误: %v\n", err)
		return 2
	}

	executable, err := os.Executable()
	if err != nil {
		fmt.Fprintf(stderr, "无法定位当前程序: %v\n", err)
		return 1
	}
	if resolved, err := filepath.EvalSymlinks(executable); err == nil {
		executable = resolved
	}

	options := updateOptions{
		Repository:     defaultRepository,
		APIBaseURL:     defaultReleaseAPIBase,
		WantedVersion:  *wantedVersion,
		CurrentVersion: version,
		CheckOnly:      *checkOnly,
		Force:          *force,
		GOOS:           runtime.GOOS,
		GOARCH:         runtime.GOARCH,
		TargetPath:     executable,
		HTTPClient:     &http.Client{Timeout: 5 * time.Minute},
		Output:         stdout,
	}
	if err := updateSelf(context.Background(), options); err != nil {
		fmt.Fprintf(stderr, "更新失败: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "如果 onchat serve 或 onchat admin 正在运行，请重启后使用新版本。")
	return 0
}

func updateSelf(ctx context.Context, options updateOptions) error {
	output := options.Output
	if output == nil {
		output = io.Discard
	}
	client := options.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	repository := options.Repository
	if repository == "" {
		repository = defaultRepository
	}
	apiBase := options.APIBaseURL
	if apiBase == "" {
		apiBase = defaultReleaseAPIBase
	}

	assetName, err := releaseAssetName(options.GOOS, options.GOARCH)
	if err != nil {
		return err
	}
	wanted := normalizeVersion(options.WantedVersion)
	if wanted == "vlatest" {
		wanted = ""
	}

	releaseURL := apiBase + "/repos/" + repository + "/releases/latest"
	if wanted != "" {
		releaseURL = apiBase + "/repos/" + repository + "/releases/tags/" + wanted
	}
	var release githubRelease
	if err := getGitHubJSON(ctx, client, releaseURL, &release); err != nil {
		return err
	}
	latest := normalizeVersion(release.TagName)
	if latest == "" {
		return errors.New("Release 信息中缺少 tag_name")
	}
	if wanted != "" && latest != wanted {
		return fmt.Errorf("请求版本 %s，但 Release 返回 %s", wanted, latest)
	}

	current := ""
	if _, _, _, ok := parseSemver(options.CurrentVersion); ok {
		current = normalizeVersion(options.CurrentVersion)
	}
	fmt.Fprintf(output, "当前版本：%s\n", options.CurrentVersion)
	fmt.Fprintf(output, "Release 版本：%s\n", latest)

	if options.CheckOnly {
		switch compareVersions(latest, current) {
		case 1:
			fmt.Fprintln(output, "发现新版本，运行 onchat update 即可升级。")
		case 0:
			if current == "" {
				fmt.Fprintln(output, "当前是开发构建，无法按版本号比较；可直接运行 onchat update 安装最新 Release。")
			} else {
				fmt.Fprintln(output, "当前已是最新版本。")
			}
		case -1:
			fmt.Fprintln(output, "当前版本比最新 Release 更新。")
		}
		return nil
	}

	if !options.Force && current != "" && current == latest {
		fmt.Fprintln(output, "当前已是最新版本；如需重新安装，可使用 onchat update -force。")
		return nil
	}

	var binaryAsset *githubReleaseAsset
	var checksumsAsset *githubReleaseAsset
	for index := range release.Assets {
		asset := &release.Assets[index]
		switch asset.Name {
		case assetName:
			binaryAsset = asset
		case "onchat_checksums.txt":
			checksumsAsset = asset
		}
	}
	if binaryAsset == nil {
		return fmt.Errorf("Release %s 缺少当前平台二进制 %s", latest, assetName)
	}
	if checksumsAsset == nil {
		return errors.New("Release 缺少 onchat_checksums.txt")
	}

	fmt.Fprintf(output, "下载校验文件：%s\n", checksumsAsset.Name)
	checksums, err := downloadBytes(ctx, client, checksumsAsset.BrowserDownloadURL)
	if err != nil {
		return err
	}
	expectedSum, err := parseChecksum(checksums, assetName)
	if err != nil {
		return err
	}

	directory := filepath.Dir(options.TargetPath)
	tempFile, err := os.CreateTemp(directory, ".onchat-update-*")
	if err != nil {
		return fmt.Errorf("创建临时文件失败: %w", err)
	}
	tempPath := tempFile.Name()
	installed := false
	defer func() {
		if !installed {
			_ = os.Remove(tempPath)
		}
	}()

	fmt.Fprintf(output, "下载二进制：%s\n", assetName)
	hash := sha256.New()
	if err := downloadToWriter(ctx, client, binaryAsset.BrowserDownloadURL, io.MultiWriter(tempFile, hash)); err != nil {
		tempFile.Close()
		return err
	}
	if err := tempFile.Chmod(0o755); err != nil {
		tempFile.Close()
		return err
	}
	if err := tempFile.Close(); err != nil {
		return err
	}

	actualSum := hex.EncodeToString(hash.Sum(nil))
	expectedHex := hex.EncodeToString(expectedSum[:])
	if actualSum != expectedHex {
		return fmt.Errorf("SHA256 校验失败：下载得到 %s，校验文件要求 %s", actualSum, expectedHex)
	}
	if err := replaceExecutable(options.TargetPath, tempPath, options.GOOS); err != nil {
		return err
	}
	installed = true
	fmt.Fprintf(output, "更新完成：%s → %s\n", options.CurrentVersion, latest)
	return nil
}

func releaseAssetName(goos, goarch string) (string, error) {
	switch goos {
	case "darwin":
		switch goarch {
		case "amd64":
			return "onchat-darwin-amd64", nil
		case "arm64":
			return "onchat-darwin-arm64", nil
		}
	case "linux":
		switch goarch {
		case "amd64":
			return "onchat-linux-amd64", nil
		case "arm64":
			return "onchat-linux-arm64", nil
		}
	case "windows":
		if goarch == "amd64" {
			return "onchat-windows-amd64.exe", nil
		}
	}
	return "", fmt.Errorf("当前平台 %s/%s 没有预编译 Release 资产", goos, goarch)
}

func parseChecksum(data []byte, assetName string) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		if name != assetName {
			continue
		}
		decoded, err := hex.DecodeString(fields[0])
		if err != nil || len(decoded) != sha256.Size {
			return sum, fmt.Errorf("校验和格式错误: %q", fields[0])
		}
		copy(sum[:], decoded)
		return sum, nil
	}
	if err := scanner.Err(); err != nil {
		return sum, err
	}
	return sum, fmt.Errorf("校验文件中找不到 %s", assetName)
}

func normalizeVersion(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if !strings.HasPrefix(value, "v") {
		value = "v" + value
	}
	return value
}

func parseSemver(value string) (int, int, int, bool) {
	value = normalizeVersion(value)
	value = strings.TrimPrefix(value, "v")
	if index := strings.IndexAny(value, "-+"); index >= 0 {
		value = value[:index]
	}
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return 0, 0, 0, false
	}
	numbers := make([]int, 3)
	for index, part := range parts {
		number, err := strconv.Atoi(part)
		if err != nil || number < 0 {
			return 0, 0, 0, false
		}
		numbers[index] = number
	}
	return numbers[0], numbers[1], numbers[2], true
}

func compareVersions(left, right string) int {
	leftMajor, leftMinor, leftPatch, leftOK := parseSemver(left)
	rightMajor, rightMinor, rightPatch, rightOK := parseSemver(right)
	if !leftOK || !rightOK {
		return 0
	}
	switch {
	case leftMajor != rightMajor:
		return compareInt(leftMajor, rightMajor)
	case leftMinor != rightMinor:
		return compareInt(leftMinor, rightMinor)
	default:
		return compareInt(leftPatch, rightPatch)
	}
}

func compareInt(left, right int) int {
	if left < right {
		return -1
	}
	if left > right {
		return 1
	}
	return 0
}

func replaceExecutable(targetPath, tempPath, goos string) error {
	if goos != "windows" {
		return os.Rename(tempPath, targetPath)
	}
	backupPath := targetPath + ".old"
	_ = os.Remove(backupPath)
	if err := os.Rename(targetPath, backupPath); err != nil {
		return fmt.Errorf("无法备份旧程序: %w", err)
	}
	if err := os.Rename(tempPath, targetPath); err != nil {
		if restoreErr := os.Rename(backupPath, targetPath); restoreErr != nil {
			return fmt.Errorf("替换程序失败: %w；恢复旧程序也失败: %v", err, restoreErr)
		}
		return fmt.Errorf("替换程序失败，已恢复旧程序: %w", err)
	}
	return nil
}

func getGitHubJSON(ctx context.Context, client *http.Client, requestURL string, target any) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", "onchat-update")
	request.Header.Set("Accept", "application/vnd.github+json")
	if token := os.Getenv("GITHUB_TOKEN"); token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("请求 GitHub Release 失败: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		detail, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return fmt.Errorf("GitHub API 返回 %s: %s", response.Status, strings.TrimSpace(string(detail)))
	}
	return json.NewDecoder(response.Body).Decode(target)
}

func downloadBytes(ctx context.Context, client *http.Client, requestURL string) ([]byte, error) {
	response, err := openDownload(ctx, client, requestURL)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	return io.ReadAll(response.Body)
}

func downloadToWriter(ctx context.Context, client *http.Client, requestURL string, writer io.Writer) error {
	response, err := openDownload(ctx, client, requestURL)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	_, err = io.Copy(writer, response.Body)
	return err
}

func openDownload(ctx context.Context, client *http.Client, requestURL string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, requestURL, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", "onchat-update")
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("下载失败: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		defer response.Body.Close()
		detail, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
		return nil, fmt.Errorf("下载地址返回 %s: %s", response.Status, strings.TrimSpace(string(detail)))
	}
	return response, nil
}
