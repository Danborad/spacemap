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

func TestDSMFileStationPaths(t *testing.T) {
	roots := []RootEntry{{Name: "IDeology", Path: "/volume2/IDeology", Source: "dsm:shared"}}
	denied := []RootEntry{{Name: "Download", Path: "/volume1/Download", Source: "dsm:denied"}}
	for in, want := range map[string]string{
		"/IDeology": "/volume2/IDeology", "IDeology/视频": "/volume2/IDeology/视频",
		"/volume2/IDeology/照片": "/volume2/IDeology/照片",
	} {
		got, err := dsmSavedPath(in, roots, denied)
		if err != nil || got != want {
			t.Fatalf("%s -> %q: %v", in, got, err)
		}
	}
	for _, in := range []string{"/Download", "/volume1/Download", "/IDeology/../Download", "/IDeology2", "/volume1/@appstore", "/", "/etc"} {
		if got, err := dsmSavedPath(in, roots, denied); err == nil {
			t.Fatalf("accepted %q: %s", in, got)
		}
	}
	roots = append(roots, RootEntry{Name: "IDeology", Path: "/volume3/IDeology"})
	if _, err := dsmSavedPath("IDeology", roots, nil); err == nil {
		t.Fatal("ambiguous alias")
	}
}

func TestDSMSavedSubdirectory(t *testing.T) {
	dir := t.TempDir()
	share := filepath.Join(dir, "IDeology")
	sub := filepath.Join(share, "测试")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SCAN_PATHS", share)
	cfg := Config{Platform: PlatformDSM}
	r, err := cfg.ValidateSavedPath("/IDeology/测试")
	if err != nil || r.Path != sub {
		t.Fatalf("%+v %v", r, err)
	}
	if err := os.Symlink(dir, filepath.Join(share, "escape")); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.ValidateSavedPath("IDeology/escape"); err == nil {
		t.Fatal("symlink escaped authorized share")
	}
}
