package sshpass

import (
	"net/http"

	"github.com/chuccp/win-sshpass/internal/selfupdate"
)

// DefaultUpdateRepo is the update source repository.
const DefaultUpdateRepo = selfupdate.DefaultUpdateRepo

// ReleaseAsset describes a downloadable release asset.
type ReleaseAsset = selfupdate.ReleaseAsset

// ReleaseInfo describes a GitHub release.
type ReleaseInfo = selfupdate.ReleaseInfo

// UpdateOptions configures self-update.
type UpdateOptions = selfupdate.UpdateOptions

// UpdateResult reports the outcome of self-update.
type UpdateResult = selfupdate.UpdateResult

// SelfUpdate replaces the running executable with a newer release.
func SelfUpdate(opts UpdateOptions) (*UpdateResult, error) {
	return selfupdate.SelfUpdateWithVersion(opts, Version)
}

// CompareVersions compares two version strings.
func CompareVersions(a, b string) int { return selfupdate.CompareVersions(a, b) }

// FetchLatestRelease looks up the latest release for a repository.
func FetchLatestRelease(repo string, client *http.Client) (*ReleaseInfo, error) {
	return selfupdate.FetchLatestRelease(repo, client)
}

// FetchReleaseByTag looks up a release by tag.
func FetchReleaseByTag(repo, tag string, client *http.Client) (*ReleaseInfo, error) {
	return selfupdate.FetchReleaseByTag(repo, tag, client)
}

// SelectReleaseAsset selects an asset for a GOOS/GOARCH pair.
func SelectReleaseAsset(assets []ReleaseAsset, goos, goarch string) (*ReleaseAsset, error) {
	return selfupdate.SelectReleaseAsset(assets, goos, goarch)
}

// DownloadFile downloads a file with optional progress reporting.
func DownloadFile(url, destPath, description string, client *http.Client, progress ProgressFunc) (int64, error) {
	return selfupdate.DownloadFile(url, destPath, description, client, progress)
}

// ExtractBinary extracts the executable from a release archive.
func ExtractBinary(archivePath, destPath string) error {
	return selfupdate.ExtractBinary(archivePath, destPath)
}
