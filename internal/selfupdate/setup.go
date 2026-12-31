package selfupdate

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// PrepareWindowsSetup downloads and verifies Setup without launching it.
func PrepareWindowsSetup(ctx context.Context, opts Options) (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return prepareWindowsSetup(ctx, opts, filepath.Join(cache, "surge", "updates"))
}

func prepareWindowsSetup(ctx context.Context, opts Options, cache string) (string, error) {
	release, _, err := latestUpdate(opts)
	if err != nil {
		return "", err
	}
	tag := strings.TrimPrefix(strings.TrimSpace(release.TagName), "v")
	name := "Surge_" + tag + "_windows_setup.exe"
	setup, ok := findAsset(release.Assets, name)
	if !ok {
		return "", fmt.Errorf("release %s has no Windows Setup asset", release.TagName)
	}
	checksum, ok := findAsset(release.Assets, name+".sha256")
	if !ok {
		return "", fmt.Errorf("release %s has no Windows Setup checksum", release.TagName)
	}

	if err := os.MkdirAll(cache, 0o700); err != nil {
		return "", err
	}
	staging, err := os.MkdirTemp(cache, "setup-")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.RemoveAll(staging) }()

	client := opts.Client
	if client == nil {
		client = &http.Client{}
	}
	checksumPath := filepath.Join(staging, "setup.sha256")
	if err := download(ctx, client, checksum.BrowserDownloadURL, checksumPath); err != nil {
		return "", err
	}
	setupPath := filepath.Join(staging, "setup.exe")
	if err := download(ctx, client, setup.BrowserDownloadURL, setupPath); err != nil {
		return "", err
	}
	if err := verifyChecksum(setupPath, checksumPath, setup.Name); err != nil {
		return "", err
	}

	// Keep one verified installer in the cache. An unsuccessful download leaves
	// the previously verified installer alone and never returns its path.
	target := filepath.Join(cache, "surge-setup.exe")
	if err := os.Rename(setupPath, target); err != nil {
		return "", err
	}
	return target, nil
}
