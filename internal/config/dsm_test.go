package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDSMVolumeDiscovery(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"volume1/影视", "volume11/Video", "volume1/@appstore", "volume1/.system", "volume1/#snapshot", "volume1/lost+found", "volumeUSB1/usbshare", "volume/other", "etc/hidden"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "etc"), filepath.Join(root, "volume1", "alias")); err != nil {
		t.Fatal(err)
	}
	shares := map[string]string{}
	discoverDSMVolumes(root, func(path, name, source string) {
		if source != "dsm:shared" {
			t.Fatal(source)
		}
		shares[name] = path
	})
	if len(shares) != 2 || shares["影视"] != filepath.Join(root, "volume1/影视") || shares["Video"] != filepath.Join(root, "volume11/Video") {
		t.Fatal(shares)
	}
}

func TestDSMRootsDoNotExpandWithSavedFolders(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	t.Setenv("SCAN_PATHS", root)
	t.Setenv("TRIM_DATA_SHARE_PATHS", "")
	t.Setenv("TRIM_DATA_ACCESSIBLE_PATHS", "")
	cfg := Config{Platform: PlatformDSM}
	if roots := cfg.GetAuthorizedRoots([]string{other}); len(roots) != 1 || roots[0].Path != root {
		t.Fatal(roots)
	}
	if err := os.Mkdir(filepath.Join(root, "#snapshot"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{other, filepath.Join(root, "alias"), filepath.Join(root, "#snapshot")} {
		if _, err := cfg.ValidateSavedPath(path); err == nil {
			t.Fatalf("unexpected authorization: %s", path)
		}
	}
}
