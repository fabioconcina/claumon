package updater

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/fabioconcina/claumon/internal/quarantine"
)

const (
	repoOwner = "fabioconcina"
	repoName  = "claumon"
)

type Release struct {
	TagName string `json:"tag_name"`
	Assets  []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

// CheckLatest fetches the latest release from GitHub and returns it.
func CheckLatest() (*Release, error) {
	url := fmt.Sprintf("https://api.github.com/repos/%s/%s/releases/latest", repoOwner, repoName)
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return nil, fmt.Errorf("checking latest release: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub API returned %d", resp.StatusCode)
	}

	var rel Release
	if err := json.NewDecoder(resp.Body).Decode(&rel); err != nil {
		return nil, fmt.Errorf("parsing release: %w", err)
	}
	return &rel, nil
}

// BrewUpgradeCommand upgrades a Homebrew formula install. The explicit
// "brew update" matters: Homebrew only auto-refreshes taps about once a day,
// so a bare upgrade right after a release can report "already up-to-date".
const BrewUpgradeCommand = "brew update && brew upgrade claumon"

// UpdateCommand returns the command that upgrades the running install:
// BrewCommand(restart) when Homebrew manages the binary, "claumon update"
// (the self-updater, which restarts the service itself) otherwise. restart
// is the command that restarts the background service, "" if none.
func UpdateCommand(restart string) string {
	if InstalledViaHomebrew() {
		return BrewCommand(restart)
	}
	return "claumon update"
}

// BrewCommand returns BrewUpgradeCommand followed by restart, if any. brew
// leaves a running service on the old binary (and on macOS can leave it
// stopped), so the upgrade only takes effect once the service restarts.
func BrewCommand(restart string) string {
	if restart == "" {
		return BrewUpgradeCommand
	}
	return BrewUpgradeCommand + " && " + restart
}

// InstalledViaHomebrew reports whether the running binary lives in a
// Homebrew Cellar keg. Self-updating such a binary would swap the file
// under Homebrew, which keeps believing the old version is installed.
func InstalledViaHomebrew() bool {
	execPath, err := os.Executable()
	if err != nil {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(execPath); err == nil {
		execPath = resolved
	}
	return isHomebrewPath(execPath)
}

// isHomebrewPath matches <prefix>/Cellar/claumon/<version>/bin/claumon for
// any Homebrew prefix (/opt/homebrew, /usr/local, /home/linuxbrew/.linuxbrew).
func isHomebrewPath(execPath string) bool {
	return strings.Contains(filepath.ToSlash(execPath), "/Cellar/"+repoName+"/")
}

// AssetName returns the expected binary name for the current platform.
func AssetName() string {
	name := fmt.Sprintf("%s-%s-%s", repoName, runtime.GOOS, runtime.GOARCH)
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return name
}

// describeSuffix matches what git describe appends to the nearest tag in a
// local build: commits since the tag, the commit hash, and a dirty marker.
var describeSuffix = regexp.MustCompile(`(-\d+-g[0-9a-f]+)?(-dirty)?$`)

// NeedsUpdate returns true if the latest version differs from current. A
// local build is compared by the tag it was built on, so a build ahead of the
// latest release isn't offered that release as an "update".
func NeedsUpdate(current, latest string) bool {
	current = describeSuffix.ReplaceAllString(strings.TrimPrefix(current, "v"), "")
	latest = strings.TrimPrefix(latest, "v")
	return current != latest && current != "dev"
}

// Update downloads the given release and replaces the current binary.
// Returns the new version string.
func Update(rel *Release) (string, error) {
	asset := AssetName()
	downloadURL := assetURL(rel, asset)
	if downloadURL == "" {
		return "", fmt.Errorf("no release asset found for %s", asset)
	}
	log.Printf("[update] Downloading %s...", asset)

	tmpPath, err := downloadToTemp(downloadURL)
	if err != nil {
		return "", err
	}
	defer os.Remove(tmpPath) // already gone when it was renamed into place

	if err := verifyChecksum(rel, asset, tmpPath); err != nil {
		return "", err
	}
	if err := os.Chmod(tmpPath, 0755); err != nil {
		return "", fmt.Errorf("setting permissions: %w", err)
	}

	execPath, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolving executable path: %w", err)
	}
	execPath, err = filepath.EvalSymlinks(execPath)
	if err != nil {
		return "", fmt.Errorf("resolving symlinks: %w", err)
	}
	if err := replaceBinary(tmpPath, execPath); err != nil {
		return "", err
	}
	return rel.TagName, nil
}

// assetURL returns the download URL of the named release asset, or "".
func assetURL(rel *Release, name string) string {
	for _, a := range rel.Assets {
		if a.Name == name {
			return a.BrowserDownloadURL
		}
	}
	return ""
}

// downloadToTemp saves url to a temp file and returns its path. The caller
// removes the file.
func downloadToTemp(url string) (path string, err error) {
	client := &http.Client{Timeout: 120 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return "", fmt.Errorf("downloading release: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download returned %d", resp.StatusCode)
	}

	tmpFile, err := os.CreateTemp("", "claumon-update-*")
	if err != nil {
		return "", fmt.Errorf("creating temp file: %w", err)
	}
	if _, err := io.Copy(tmpFile, resp.Body); err != nil {
		tmpFile.Close()
		os.Remove(tmpFile.Name())
		return "", fmt.Errorf("writing binary: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		os.Remove(tmpFile.Name())
		return "", fmt.Errorf("closing temp file: %w", err)
	}
	return tmpFile.Name(), nil
}

// replaceBinary installs newPath at execPath, putting the old binary back if
// that fails.
func replaceBinary(newPath, execPath string) error {
	oldPath := execPath + ".old"
	os.Remove(oldPath)
	if err := os.Rename(execPath, oldPath); err != nil {
		return fmt.Errorf("cannot replace binary at %s: %w", execPath, err)
	}

	// A rename works on the same filesystem; otherwise fall back to a copy.
	if err := os.Rename(newPath, execPath); err != nil {
		if copyErr := copyFile(newPath, execPath); copyErr != nil {
			if err := os.Rename(oldPath, execPath); err != nil {
				return fmt.Errorf("installing new binary: %w (the old one could not be put back and is at %s: %v)", copyErr, oldPath, err)
			}
			return fmt.Errorf("installing new binary: %w", copyErr)
		}
	}

	quarantine.Clear(execPath)

	// Clean up old binary (best effort, may fail on Windows while running)
	os.Remove(oldPath)
	return nil
}

// verifyChecksum downloads the checksums file from the release and verifies
// the SHA256 of the downloaded binary. Every release publishes checksums.txt,
// so a release without one is treated as broken, not as unverifiable.
func verifyChecksum(rel *Release, asset, filePath string) error {
	checksumURL := checksumAssetURL(rel)
	if checksumURL == "" {
		return fmt.Errorf("release %s has no checksums file; refusing to install an unverified binary", rel.TagName)
	}

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(checksumURL)
	if err != nil {
		return fmt.Errorf("downloading checksums: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("checksums download returned %d", resp.StatusCode)
	}

	var expected string
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		parts := strings.Fields(scanner.Text())
		if len(parts) == 2 && parts[1] == asset {
			expected = parts[0]
			break
		}
	}
	if expected == "" {
		return fmt.Errorf("no checksum found for %s in checksums file", asset)
	}

	f, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("opening file for checksum: %w", err)
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("computing checksum: %w", err)
	}

	actual := hex.EncodeToString(h.Sum(nil))
	if actual != expected {
		return fmt.Errorf("checksum mismatch: expected %s, got %s", expected, actual)
	}

	log.Printf("[update] Checksum verified (%s)", expected[:12])
	return nil
}

// checksumAssetURL returns the download URL of the release's checksums file,
// or "" if it has none.
func checksumAssetURL(rel *Release) string {
	for _, a := range rel.Assets {
		if strings.Contains(a.Name, "checksums") {
			return a.BrowserDownloadURL
		}
	}
	return ""
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
