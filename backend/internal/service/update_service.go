package service

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"golang.org/x/mod/semver"
)

var (
	ErrNoUpdateAvailable         = infraerrors.Conflict("ALREADY_UP_TO_DATE", "no update available; current version is latest")
	ErrRollbackVersionNotAllowed = infraerrors.BadRequest("ROLLBACK_VERSION_NOT_ALLOWED", "version is not in the allowed rollback list")
	ErrInPlaceUpdateUnsupported  = infraerrors.BadRequest("IN_PLACE_UPDATE_UNSUPPORTED", "in-place update is not supported for this release; update via container image instead")
)

const (
	updateCacheTTL = 1200 // 20 minutes
	githubRepo     = "Syh1906/sub2api"

	// Security: allowed download domains for updates
	allowedDownloadHost = "github.com"
	allowedAssetHost    = "objects.githubusercontent.com"

	// Security: max download size (500MB)
	maxDownloadSize = 500 * 1024 * 1024

	// Rollback: expose at most the 3 most recent versions older than current
	maxRollbackVersions = 3
	// Single-page GitHub release window used to filter rollback candidates without extra API requests
	rollbackFetchPageSize = 30
)

// UpdateCache defines cache operations for update service
type UpdateCache interface {
	GetUpdateInfo(ctx context.Context) (string, error)
	SetUpdateInfo(ctx context.Context, data string, ttl time.Duration) error
}

// GitHubReleaseClient 获取 GitHub release 信息的接口
type GitHubReleaseClient interface {
	FetchLatestRelease(ctx context.Context, repo string) (*GitHubRelease, error)
	FetchRecentReleases(ctx context.Context, repo string, perPage int) ([]*GitHubRelease, error)
	DownloadFile(ctx context.Context, url, dest string, maxSize int64) error
	FetchChecksumFile(ctx context.Context, url string) ([]byte, error)
}

// UpdateService handles software updates
type UpdateService struct {
	cache          UpdateCache
	githubClient   GitHubReleaseClient
	currentVersion string
	buildType      string // "source" for manual builds, "release" for CI builds
}

// NewUpdateService creates a new UpdateService
func NewUpdateService(cache UpdateCache, githubClient GitHubReleaseClient, version, buildType string) *UpdateService {
	return &UpdateService{
		cache:          cache,
		githubClient:   githubClient,
		currentVersion: version,
		buildType:      buildType,
	}
}

// UpdateInfo contains update information
type UpdateInfo struct {
	CurrentVersion   string       `json:"current_version"`
	LatestVersion    string       `json:"latest_version"`
	HasUpdate        bool         `json:"has_update"`
	InPlaceSupported bool         `json:"in_place_supported"`
	ReleaseInfo      *ReleaseInfo `json:"release_info,omitempty"`
	Cached           bool         `json:"cached"`
	Warning          string       `json:"warning,omitempty"`
	BuildType        string       `json:"build_type"` // "source" or "release"
}

// ReleaseInfo contains GitHub release details
type ReleaseInfo struct {
	Name        string  `json:"name"`
	Body        string  `json:"body"`
	PublishedAt string  `json:"published_at"`
	HTMLURL     string  `json:"html_url"`
	Assets      []Asset `json:"assets,omitempty"`
}

// Asset represents a release asset
type Asset struct {
	Name        string `json:"name"`
	DownloadURL string `json:"download_url"`
	Size        int64  `json:"size"`
}

// GitHubRelease represents GitHub API response
type GitHubRelease struct {
	TagName     string        `json:"tag_name"`
	Name        string        `json:"name"`
	Body        string        `json:"body"`
	PublishedAt string        `json:"published_at"`
	HTMLURL     string        `json:"html_url"`
	Draft       bool          `json:"draft"`
	Prerelease  bool          `json:"prerelease"`
	Assets      []GitHubAsset `json:"assets"`
}

// RollbackVersion describes a release version the system can roll back to
type RollbackVersion struct {
	Version          string `json:"version"` // without "v" prefix, e.g. "0.1.146"
	PublishedAt      string `json:"published_at"`
	HTMLURL          string `json:"html_url"`
	InPlaceSupported bool   `json:"in_place_supported"`
}

type GitHubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
}

// CheckUpdate checks for available updates
func (s *UpdateService) CheckUpdate(ctx context.Context, force bool) (*UpdateInfo, error) {
	// Try cache first
	if !force {
		if cached, err := s.getFromCache(ctx); err == nil && cached != nil {
			return cached, nil
		}
	}

	// Fetch from GitHub
	info, err := s.fetchLatestRelease(ctx)
	if err != nil {
		// Return cached on error
		if cached, cacheErr := s.getFromCache(ctx); cacheErr == nil && cached != nil {
			cached.Warning = "Using cached data: " + err.Error()
			return cached, nil
		}
		return &UpdateInfo{
			CurrentVersion: s.currentVersion,
			LatestVersion:  s.currentVersion,
			HasUpdate:      false,
			Warning:        err.Error(),
			BuildType:      s.buildType,
		}, nil
	}

	// Cache result
	s.saveToCache(ctx, info)
	return info, nil
}

// PerformUpdate downloads and applies the update
// Uses atomic file replacement pattern for safe in-place updates
func (s *UpdateService) PerformUpdate(ctx context.Context) error {
	info, err := s.fetchLatestRelease(ctx)
	if err != nil {
		return err
	}
	s.saveToCache(ctx, info)

	if !info.HasUpdate {
		return ErrNoUpdateAvailable
	}

	return s.applyReleaseAssets(ctx, info.ReleaseInfo.Assets)
}

// findCompatibleReleaseAsset returns the downloadable archive URL and optional
// checksum URL supported by extractBinary for the current platform.
// Only standard .tar.gz release archives are matched so unsupported attachments
// (such as .zip, .tar.gz.sig, .tgz, .deb, .rpm) never report in-place support.
func (s *UpdateService) findCompatibleReleaseAsset(releaseAssets []Asset) (downloadURL, checksumURL string) {
	expectedSuffix := "_" + s.getArchiveName() + ".tar.gz"
	for _, asset := range releaseAssets {
		if downloadURL == "" && strings.HasSuffix(asset.Name, expectedSuffix) {
			downloadURL = asset.DownloadURL
		}
		if asset.Name == "checksums.txt" {
			checksumURL = asset.DownloadURL
		}
	}
	return downloadURL, checksumURL
}

func (s *UpdateService) hasCompatibleReleaseAsset(releaseAssets []Asset) bool {
	downloadURL, _ := s.findCompatibleReleaseAsset(releaseAssets)
	return downloadURL != ""
}

func convertReleaseAssets(ghAssets []GitHubAsset) []Asset {
	assets := make([]Asset, len(ghAssets))
	for i, a := range ghAssets {
		assets[i] = Asset{
			Name:        a.Name,
			DownloadURL: a.BrowserDownloadURL,
			Size:        a.Size,
		}
	}
	return assets
}

// applyReleaseAssets downloads the platform archive from the given release assets,
// verifies its checksum, and atomically swaps the running binary.
// Shared by PerformUpdate (latest) and RollbackToVersion (specific older version).
func (s *UpdateService) applyReleaseAssets(ctx context.Context, releaseAssets []Asset) error {
	downloadURL, checksumURL := s.findCompatibleReleaseAsset(releaseAssets)
	if downloadURL == "" {
		return ErrInPlaceUpdateUnsupported
	}

	// SECURITY: Validate download URL is from trusted domain
	if err := validateDownloadURL(downloadURL); err != nil {
		return fmt.Errorf("invalid download URL: %w", err)
	}
	if checksumURL != "" {
		if err := validateDownloadURL(checksumURL); err != nil {
			return fmt.Errorf("invalid checksum URL: %w", err)
		}
	}

	// Get current executable path
	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("failed to get executable path: %w", err)
	}
	exePath, err = filepath.EvalSymlinks(exePath)
	if err != nil {
		return fmt.Errorf("failed to resolve symlinks: %w", err)
	}

	exeDir := filepath.Dir(exePath)

	// Create temp directory in the SAME directory as executable
	// This ensures os.Rename is atomic (same filesystem)
	tempDir, err := os.MkdirTemp(exeDir, ".sub2api-update-*")
	if err != nil {
		return fmt.Errorf("failed to create temp dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(tempDir) }()

	// Download archive
	archivePath := filepath.Join(tempDir, filepath.Base(downloadURL))
	if err := s.downloadFile(ctx, downloadURL, archivePath); err != nil {
		return fmt.Errorf("download failed: %w", err)
	}

	// Verify checksum if available
	if checksumURL != "" {
		if err := s.verifyChecksum(ctx, archivePath, checksumURL); err != nil {
			return fmt.Errorf("checksum verification failed: %w", err)
		}
	}

	// Extract binary from archive
	newBinaryPath := filepath.Join(tempDir, "sub2api")
	if err := s.extractBinary(archivePath, newBinaryPath); err != nil {
		return fmt.Errorf("extraction failed: %w", err)
	}

	// Set executable permission before replacement
	if err := os.Chmod(newBinaryPath, 0755); err != nil {
		return fmt.Errorf("chmod failed: %w", err)
	}

	// Atomic replacement using rename pattern:
	// 1. Rename current -> backup (atomic on Unix)
	// 2. Rename new -> current (atomic on Unix, same filesystem)
	// If step 2 fails, restore backup
	backupPath := exePath + ".backup"

	// Remove old backup if exists
	_ = os.Remove(backupPath)

	// Step 1: Move current binary to backup
	if err := os.Rename(exePath, backupPath); err != nil {
		return fmt.Errorf("backup failed: %w", err)
	}

	// Step 2: Move new binary to target location (atomic, same filesystem)
	if err := os.Rename(newBinaryPath, exePath); err != nil {
		// Restore backup on failure
		if restoreErr := os.Rename(backupPath, exePath); restoreErr != nil {
			return fmt.Errorf("replace failed and restore failed: %w (restore error: %v)", err, restoreErr)
		}
		return fmt.Errorf("replace failed (restored backup): %w", err)
	}

	// Success - backup file is kept for rollback capability
	// It will be cleaned up on next successful update
	return nil
}

// Rollback restores the previous version
func (s *UpdateService) Rollback() error {
	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("failed to get executable path: %w", err)
	}
	exePath, err = filepath.EvalSymlinks(exePath)
	if err != nil {
		return fmt.Errorf("failed to resolve symlinks: %w", err)
	}

	backupFile := exePath + ".backup"
	if _, err := os.Stat(backupFile); os.IsNotExist(err) {
		return fmt.Errorf("no backup found")
	}

	// Replace current with backup
	if err := os.Rename(backupFile, exePath); err != nil {
		return fmt.Errorf("rollback failed: %w", err)
	}

	return nil
}

// ListRollbackVersions returns up to maxRollbackVersions release versions that are
// strictly older than the current version (the current version itself is excluded),
// newest first. Draft and prerelease entries are skipped.
func (s *UpdateService) ListRollbackVersions(ctx context.Context) ([]RollbackVersion, error) {
	releases, err := s.fetchRollbackCandidates(ctx)
	if err != nil {
		return nil, err
	}

	versions := make([]RollbackVersion, 0, len(releases))
	for _, r := range releases {
		versions = append(versions, RollbackVersion{
			Version:          strings.TrimPrefix(strings.TrimSpace(r.TagName), "v"),
			PublishedAt:      r.PublishedAt,
			HTMLURL:          r.HTMLURL,
			InPlaceSupported: s.hasCompatibleReleaseAsset(convertReleaseAssets(r.Assets)),
		})
	}
	return versions, nil
}

// RollbackToVersion downloads and installs a specific older version.
// The target must be one of the versions returned by ListRollbackVersions;
// anything else (including the current version) is rejected.
func (s *UpdateService) RollbackToVersion(ctx context.Context, version string) error {
	target := strings.TrimPrefix(strings.TrimSpace(version), "v")
	if target == "" {
		return ErrRollbackVersionNotAllowed
	}

	releases, err := s.fetchRollbackCandidates(ctx)
	if err != nil {
		return err
	}

	var match *GitHubRelease
	for _, r := range releases {
		if strings.TrimPrefix(strings.TrimSpace(r.TagName), "v") == target {
			match = r
			break
		}
	}
	if match == nil {
		return ErrRollbackVersionNotAllowed
	}

	return s.applyReleaseAssets(ctx, convertReleaseAssets(match.Assets))
}

// fetchRollbackCandidates fetches the most recent rollbackFetchPageSize releases
// and keeps up to maxRollbackVersions valid semver entries strictly older than
// the current version, newest first.
func (s *UpdateService) fetchRollbackCandidates(ctx context.Context) ([]*GitHubRelease, error) {
	releases, err := s.githubClient.FetchRecentReleases(ctx, githubRepo, rollbackFetchPageSize)
	if err != nil {
		return nil, err
	}

	currentParsed, currentOK := parseVersion(s.currentVersion)
	if !currentOK {
		return []*GitHubRelease{}, nil
	}

	type candidateRelease struct {
		release *GitHubRelease
		version parsedVersion
	}

	seen := make(map[string]bool, len(releases))
	candidates := make([]candidateRelease, 0, maxRollbackVersions)
	for _, r := range releases {
		if r == nil || r.Draft || r.Prerelease {
			continue
		}
		v := strings.TrimPrefix(strings.TrimSpace(r.TagName), "v")
		if v == "" || seen[v] {
			continue
		}
		parsed, ok := parseVersion(r.TagName)
		if !ok {
			continue
		}
		// Only versions strictly older than current (also excludes current itself)
		if compareParsedVersions(parsed, currentParsed) >= 0 {
			continue
		}
		seen[v] = true
		candidates = append(candidates, candidateRelease{
			release: r,
			version: parsed,
		})
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		return compareParsedVersions(candidates[i].version, candidates[j].version) > 0
	})

	if len(candidates) > maxRollbackVersions {
		candidates = candidates[:maxRollbackVersions]
	}

	result := make([]*GitHubRelease, len(candidates))
	for i, c := range candidates {
		result[i] = c.release
	}
	return result, nil
}

func (s *UpdateService) fetchLatestRelease(ctx context.Context) (*UpdateInfo, error) {
	release, err := s.githubClient.FetchLatestRelease(ctx, githubRepo)
	if err != nil {
		return nil, err
	}

	rawTag := strings.TrimSpace(release.TagName)
	latestParsed, latestOK := parseVersion(rawTag)
	latestVersion := rawTag
	if latestOK {
		latestVersion = strings.TrimPrefix(rawTag, "v")
	}
	currentParsed, currentOK := parseVersion(s.currentVersion)
	assets := convertReleaseAssets(release.Assets)

	return &UpdateInfo{
		CurrentVersion:   s.currentVersion,
		LatestVersion:    latestVersion,
		HasUpdate:        currentOK && latestOK && compareParsedVersions(currentParsed, latestParsed) < 0,
		InPlaceSupported: s.hasCompatibleReleaseAsset(assets),
		ReleaseInfo: &ReleaseInfo{
			Name:        release.Name,
			Body:        release.Body,
			PublishedAt: release.PublishedAt,
			HTMLURL:     release.HTMLURL,
			Assets:      assets,
		},
		Cached:    false,
		BuildType: s.buildType,
	}, nil
}

func (s *UpdateService) downloadFile(ctx context.Context, downloadURL, dest string) error {
	return s.githubClient.DownloadFile(ctx, downloadURL, dest, maxDownloadSize)
}

func (s *UpdateService) getArchiveName() string {
	osName := runtime.GOOS
	arch := runtime.GOARCH
	return fmt.Sprintf("%s_%s", osName, arch)
}

// validateDownloadURL checks if the URL is from an allowed domain
// SECURITY: This prevents SSRF and ensures downloads only come from trusted GitHub domains
func validateDownloadURL(rawURL string) error {
	parsedURL, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid URL: %w", err)
	}

	// Must be HTTPS
	if parsedURL.Scheme != "https" {
		return fmt.Errorf("only HTTPS URLs are allowed")
	}

	// Check against allowed hosts
	host := parsedURL.Host
	// GitHub release URLs can be from github.com or objects.githubusercontent.com
	if host != allowedDownloadHost &&
		!strings.HasSuffix(host, "."+allowedDownloadHost) &&
		host != allowedAssetHost &&
		!strings.HasSuffix(host, "."+allowedAssetHost) {
		return fmt.Errorf("download from untrusted host: %s", host)
	}

	return nil
}

func (s *UpdateService) verifyChecksum(ctx context.Context, filePath, checksumURL string) error {
	// Download checksums file
	checksumData, err := s.githubClient.FetchChecksumFile(ctx, checksumURL)
	if err != nil {
		return fmt.Errorf("failed to download checksums: %w", err)
	}

	// Calculate file hash
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	actualHash := hex.EncodeToString(h.Sum(nil))

	// Find expected hash in checksums file
	fileName := filepath.Base(filePath)
	scanner := bufio.NewScanner(strings.NewReader(string(checksumData)))
	for scanner.Scan() {
		line := scanner.Text()
		parts := strings.Fields(line)
		if len(parts) == 2 && parts[1] == fileName {
			if parts[0] == actualHash {
				return nil
			}
			return fmt.Errorf("checksum mismatch: expected %s, got %s", parts[0], actualHash)
		}
	}

	return fmt.Errorf("checksum not found for %s", fileName)
}

func (s *UpdateService) extractBinary(archivePath, destPath string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	var reader io.Reader = f

	// Handle gzip compression
	if strings.HasSuffix(archivePath, ".gz") || strings.HasSuffix(archivePath, ".tar.gz") || strings.HasSuffix(archivePath, ".tgz") {
		gzr, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer func() { _ = gzr.Close() }()
		reader = gzr
	}

	// Handle tar archive
	if strings.Contains(archivePath, ".tar") {
		tr := tar.NewReader(reader)
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}

			// SECURITY: Prevent Zip Slip / Path Traversal attack
			// Only allow files with safe base names, no directory traversal
			baseName := filepath.Base(hdr.Name)

			// Check for path traversal attempts
			if strings.Contains(hdr.Name, "..") {
				return fmt.Errorf("path traversal attempt detected: %s", hdr.Name)
			}

			// Validate the entry is a regular file
			if hdr.Typeflag != tar.TypeReg {
				continue // Skip directories and special files
			}

			// Only extract the specific binary we need
			if baseName == "sub2api" || baseName == "sub2api.exe" {
				// Additional security: limit file size (max 500MB)
				const maxBinarySize = 500 * 1024 * 1024
				if hdr.Size > maxBinarySize {
					return fmt.Errorf("binary too large: %d bytes (max %d)", hdr.Size, maxBinarySize)
				}

				out, err := os.Create(destPath)
				if err != nil {
					return err
				}

				// Use LimitReader to prevent decompression bombs
				limited := io.LimitReader(tr, maxBinarySize)
				if _, err := io.Copy(out, limited); err != nil {
					_ = out.Close()
					return err
				}
				if err := out.Close(); err != nil {
					return err
				}
				return nil
			}
		}
		return fmt.Errorf("binary not found in archive")
	}

	// Direct copy for non-tar files (with size limit)
	const maxBinarySize = 500 * 1024 * 1024
	out, err := os.Create(destPath)
	if err != nil {
		return err
	}

	limited := io.LimitReader(reader, maxBinarySize)
	if _, err := io.Copy(out, limited); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

type updateCacheEntry struct {
	Repo        string       `json:"repo"`
	Latest      string       `json:"latest"`
	ReleaseInfo *ReleaseInfo `json:"release_info"`
	Timestamp   int64        `json:"timestamp"`
}

func (s *UpdateService) getFromCache(ctx context.Context) (*UpdateInfo, error) {
	data, err := s.cache.GetUpdateInfo(ctx)
	if err != nil {
		return nil, err
	}

	var cached updateCacheEntry
	if err := json.Unmarshal([]byte(data), &cached); err != nil {
		return nil, err
	}

	if cached.Repo != githubRepo {
		return nil, fmt.Errorf("cache repo mismatch")
	}

	if time.Now().Unix()-cached.Timestamp > updateCacheTTL {
		return nil, fmt.Errorf("cache expired")
	}

	var assets []Asset
	if cached.ReleaseInfo != nil {
		assets = cached.ReleaseInfo.Assets
	}

	return &UpdateInfo{
		CurrentVersion:   s.currentVersion,
		LatestVersion:    cached.Latest,
		HasUpdate:        hasNewerVersion(s.currentVersion, cached.Latest),
		InPlaceSupported: s.hasCompatibleReleaseAsset(assets),
		ReleaseInfo:      cached.ReleaseInfo,
		Cached:           true,
		BuildType:        s.buildType,
	}, nil
}

func (s *UpdateService) saveToCache(ctx context.Context, info *UpdateInfo) {
	cacheData := updateCacheEntry{
		Repo:        githubRepo,
		Latest:      info.LatestVersion,
		ReleaseInfo: info.ReleaseInfo,
		Timestamp:   time.Now().Unix(),
	}

	data, _ := json.Marshal(cacheData)
	_ = s.cache.SetUpdateInfo(ctx, string(data), time.Duration(updateCacheTTL)*time.Second)
}

type parsedVersion struct {
	// base is a valid SemVer string with leading "v" and no "+build" or "-fork.N" suffix.
	base string
	// fork is a strictly positive decimal revision without leading zeros ("1", "23", ...);
	// empty string represents the base release without a "-fork.N" revision.
	fork string
}

func hasNewerVersion(current, latest string) bool {
	pa, aOK := parseVersion(current)
	pb, bOK := parseVersion(latest)
	if !aOK || !bOK {
		return false
	}
	return compareParsedVersions(pa, pb) < 0
}

func compareParsedVersions(a, b parsedVersion) int {
	if cmp := semver.Compare(a.base, b.base); cmp != 0 {
		return cmp
	}
	if a.fork == b.fork {
		return 0
	}
	if a.fork == "" {
		return -1
	}
	if b.fork == "" {
		return 1
	}
	if len(a.fork) != len(b.fork) {
		if len(a.fork) < len(b.fork) {
			return -1
		}
		return 1
	}
	if a.fork < b.fork {
		return -1
	}
	return 1
}

func parseVersion(raw string) (parsedVersion, bool) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return parsedVersion{}, false
	}
	if !strings.HasPrefix(v, "v") {
		v = "v" + v
	}
	if !semver.IsValid(v) {
		return parsedVersion{}, false
	}
	withoutBuild := strings.TrimSuffix(v, semver.Build(v))
	// Require full major.minor.patch core (rejects "2026" and "2026.12").
	corePart := strings.TrimSuffix(withoutBuild, semver.Prerelease(withoutBuild))
	if strings.Count(corePart, ".") != 2 {
		return parsedVersion{}, false
	}

	if base, fork, ok := splitForkSuffix(withoutBuild); ok {
		return parsedVersion{base: base, fork: fork}, true
	}
	return parsedVersion{base: withoutBuild}, true
}

func splitForkSuffix(withoutBuild string) (base, fork string, ok bool) {
	sep := strings.LastIndex(withoutBuild, "-fork.")
	if sep <= 0 {
		return "", "", false
	}
	forkNum := withoutBuild[sep+len("-fork."):]
	if !isStrictPositiveDecimal(forkNum) {
		return "", "", false
	}
	candidateBase := withoutBuild[:sep]
	// Only treat a single trailing "-fork.N" as a fork revision; reject multi-fork
	// chains regardless of nesting depth (e.g. "-fork.1-fork.2" or "-fork.1-fork.2-fork.3").
	if strings.Contains(candidateBase, "-fork.") || !semver.IsValid(candidateBase) {
		return "", "", false
	}
	return candidateBase, forkNum, true
}

func isStrictPositiveDecimal(raw string) bool {
	if len(raw) == 0 || raw[0] < '1' || raw[0] > '9' {
		return false
	}
	for i := 1; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return false
		}
	}
	return true
}
