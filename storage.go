package main

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// ANSI color codes
const (
	colorReset  = "\033[0m"
	colorGreen  = "\033[32m"
	colorRed    = "\033[31m"
	colorYellow = "\033[33m"
)

// Check if output supports colors
func supportsColor() bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	if os.Getenv("TERM") == "dumb" {
		return false
	}
	return isatty()
}

// Simple TTY check (works on Unix-like systems)
func isatty() bool {
	fd := os.Stdout.Fd()
	return fd == 1 || fd == 2 // stdout or stderr
}

// Colorize text if colors are supported
func colorize(color, text string) string {
	if supportsColor() {
		return color + text + colorReset
	}
	return text
}

type LockFile struct {
	Dependencies map[string]Dependency `json:"dependencies"`
}

type Dependency struct {
	Ref  string `json:"ref"`
	SHA  string `json:"sha"`
	Hash string `json:"hash,omitempty"`
}

type CheckResult struct {
	Status       string // "ok", "missing", "out_of_sync", "update_available"
	LatestSHA    string // populated when Status == "update_available"
	InstalledSHA string // populated when Status == "out_of_sync" ("" if unknown)
}

// installedMarker is a file written into each dependency directory recording
// the commit SHA that was extracted there, so we can tell when the lock file
// has moved on (e.g. after pulling a change to .deps.lock).
const installedMarker = ".deps-sha"

// installedSHA returns the commit SHA installed on disk for repoURL, or ""
// if the dependency is missing or was installed before markers existed.
func installedSHA(repoURL string) string {
	data, err := os.ReadFile(filepath.Join(getDepPath(repoURL), installedMarker))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// isInstalled reports whether the version on disk matches the lock file pin.
func isInstalled(repoURL string, dep Dependency) bool {
	return installedSHA(repoURL) == dep.SHA
}

// installPinned downloads the exact commit pinned in the lock file and
// verifies it against the recorded hash (if any). It returns the tarball hash.
func installPinned(repoURL string, dep Dependency) (string, error) {
	owner, repo, err := parseGitHubURL(repoURL)
	if err != nil {
		return "", fmt.Errorf("parsing URL: %v", err)
	}

	hash, err := downloadRepo(owner, repo, dep.SHA, repoURL)
	if err != nil {
		return "", fmt.Errorf("downloading: %v", err)
	}

	if dep.Hash != "" && hash != dep.Hash {
		// Hash mismatch — remove the downloaded content
		os.RemoveAll(getDepPath(repoURL))
		return "", fmt.Errorf("hash mismatch (expected %s, got %s)", shortHash(dep.Hash), shortHash(hash))
	}

	return hash, nil
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

func loadLockFile() *LockFile {
	lockFile := &LockFile{
		Dependencies: make(map[string]Dependency),
	}

	data, err := os.ReadFile(".deps.lock")
	if err != nil {
		// File doesn't exist, return empty lock file
		return lockFile
	}

	err = json.Unmarshal(data, lockFile)
	if err != nil {
		fmt.Printf("Warning: could not parse existing .deps.lock: %v\n", err)
		return &LockFile{
			Dependencies: make(map[string]Dependency),
		}
	}

	return lockFile
}

func saveLockFile(lockFile *LockFile) error {
	data, err := json.MarshalIndent(lockFile, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(".deps.lock", data, 0644)
}

func checkDependency(repoURL string, dep Dependency) (CheckResult, error) {
	// Check if directory exists
	depPath := getDepPath(repoURL)
	if _, err := os.Stat(depPath); os.IsNotExist(err) {
		return CheckResult{Status: "missing"}, nil
	}

	// Check that what's on disk is the version pinned in the lock file
	if installed := installedSHA(repoURL); installed != dep.SHA {
		return CheckResult{Status: "out_of_sync", InstalledSHA: installed}, nil
	}

	// Resolve the current SHA for the tracked ref to detect updates
	owner, repo, err := parseGitHubURL(repoURL)
	if err != nil {
		return CheckResult{}, fmt.Errorf("parsing URL: %v", err)
	}

	currentSHA, _, err := resolveRef(owner, repo, dep.Ref)
	if err != nil {
		return CheckResult{}, fmt.Errorf("resolving ref %s: %v", dep.Ref, err)
	}

	if currentSHA != dep.SHA {
		return CheckResult{Status: "update_available", LatestSHA: currentSHA}, nil
	}

	return CheckResult{Status: "ok"}, nil
}

func updateDependency(repoURL string, dep Dependency, lockFile *LockFile) bool {
	owner, repo, err := parseGitHubURL(repoURL)
	if err != nil {
		fmt.Printf("✗ Error parsing URL %s: %v\n", repoURL, err)
		return false
	}

	// Resolve current state of the original ref
	currentSHA, currentRef, err := resolveRef(owner, repo, dep.Ref)
	if err != nil {
		fmt.Printf("%s Error resolving %s@%s: %v\n", colorize(colorRed, "✗"), repoURL, dep.Ref, err)
		return false
	}

	if currentSHA == dep.SHA {
		if isInstalled(repoURL, dep) {
			fmt.Printf("%s %s@%s (%s) - no update available\n", colorize(colorGreen, "✓"), repoURL, dep.Ref, dep.SHA[:8])
			return false
		}

		// The lock file is current but the copy on disk isn't (e.g. the lock
		// file was updated by a pull) — bring the install in line with it.
		fmt.Printf("Installing %s@%s (%s)...\n", repoURL, dep.Ref, dep.SHA[:8])
		hash, err := installPinned(repoURL, dep)
		if err != nil {
			fmt.Printf("%s %s: %v\n", colorize(colorRed, "✗"), repoURL, err)
			return false
		}
		fmt.Printf("%s Installed %s@%s (%s)\n", colorize(colorGreen, "✓"), repoURL, dep.Ref, dep.SHA[:8])

		if dep.Hash == "" {
			dep.Hash = hash
			lockFile.Dependencies[repoURL] = dep
			return true
		}
		return false
	}

	fmt.Printf("Update available for %s:\n", repoURL)
	fmt.Printf("  Current: %s (%s)\n", dep.SHA[:8], dep.Ref)
	fmt.Printf("  Latest:  %s (%s)\n", currentSHA[:8], currentRef)

	// Download updated version
	hash, err := downloadRepo(owner, repo, currentSHA, repoURL)
	if err != nil {
		fmt.Printf("%s Error downloading update: %v\n", colorize(colorRed, "✗"), err)
		return false
	}

	// Update lock file entry
	lockFile.Dependencies[repoURL] = Dependency{
		Ref:  dep.Ref,
		SHA:  currentSHA,
		Hash: hash,
	}

	fmt.Printf("%s Updated %s to %s (%s)\n", colorize(colorGreen, "✓"), repoURL, currentRef, currentSHA[:8])
	return true
}

func downloadRepo(owner, repo, sha, repoURL string) (string, error) {
	// Create .deps directory if it doesn't exist
	err := os.MkdirAll(".deps", 0755)
	if err != nil {
		return "", err
	}

	// Download tarball
	tarballURL := fmt.Sprintf("%s/repos/%s/%s/tarball/%s", githubAPIBaseURL, owner, repo, sha)

	resp, err := httpClient.Get(tarballURL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return "", fmt.Errorf("GitHub API returned status %d", resp.StatusCode)
	}

	// Hash the tarball content as we stream it through
	hasher := sha256.New()
	reader := io.TeeReader(resp.Body, hasher)

	// Extract tarball
	depPath := getDepPath(repoURL)
	err = extractTarball(reader, depPath)
	if err != nil {
		return "", err
	}

	hash := hex.EncodeToString(hasher.Sum(nil))

	// Record which commit is now on disk. Written last, so an interrupted
	// extraction is never mistaken for a complete install.
	err = os.WriteFile(filepath.Join(depPath, installedMarker), []byte(sha+"\n"), 0644)
	if err != nil {
		return "", err
	}

	fmt.Printf("Downloaded to %s\n", depPath)
	return hash, nil
}

func extractTarball(r io.Reader, destPath string) error {
	// Remove existing directory
	os.RemoveAll(destPath)

	// Create destination directory
	err := os.MkdirAll(destPath, 0755)
	if err != nil {
		return err
	}

	// Open gzip reader
	gzr, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gzr.Close()

	// Open tar reader
	tr := tar.NewReader(gzr)

	// Track the root directory name (GitHub adds a prefix like "repo-sha/")
	var rootDir string

	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}

		// Skip pax headers and other non-standard entries
		if header.Typeflag == tar.TypeXGlobalHeader || header.Name == "pax_global_header" {
			continue
		}

		// Detect the root directory from the first real directory entry
		if rootDir == "" && strings.Contains(header.Name, "/") {
			parts := strings.Split(header.Name, "/")
			if len(parts) > 0 && strings.Contains(parts[0], "-") {
				rootDir = parts[0] + "/"
			}
		}

		// Skip the root directory entry itself
		if header.Typeflag == tar.TypeDir && rootDir != "" && header.Name == rootDir[:len(rootDir)-1] {
			continue
		}

		// Skip entries that don't start with our detected root directory
		if rootDir == "" || !strings.HasPrefix(header.Name, rootDir) {
			continue
		}

		// Remove the root directory prefix to flatten the structure
		name := strings.TrimPrefix(header.Name, rootDir)
		if name == "" {
			continue
		}

		target := filepath.Join(destPath, name)

		switch header.Typeflag {
		case tar.TypeDir:
			err = os.MkdirAll(target, os.FileMode(header.Mode))
			if err != nil {
				return err
			}
		case tar.TypeReg:
			err = os.MkdirAll(filepath.Dir(target), 0755)
			if err != nil {
				return err
			}

			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY, os.FileMode(header.Mode))
			if err != nil {
				return err
			}

			_, err = io.Copy(f, tr)
			f.Close()
			if err != nil {
				return err
			}
		}
	}

	return nil
}

func getDepPath(repoURL string) string {
	return filepath.Join(".deps", repoURL)
}
