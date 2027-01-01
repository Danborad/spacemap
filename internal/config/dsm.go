package config

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Only usable directories go to add. Names visible at volume level but
// unreadable to the package are diagnostics, never authorization roots.
func discoverDSMVolumes(root string, add func(string, string, string)) []RootEntry {
	var unavailable []RootEntry
	volumes, _ := os.ReadDir(root)
	for _, volume := range volumes {
		number, ok := strings.CutPrefix(volume.Name(), "volume")
		if !ok || number == "" || strings.Trim(number, "0123456789") != "" || !volume.IsDir() {
			continue
		}
		dir := filepath.Join(root, volume.Name())
		shares, _ := os.ReadDir(dir)
		for _, share := range shares {
			name := share.Name()
			if !share.IsDir() || strings.ContainsAny(name[:1], "@.#") || name == "lost+found" || name == "aquota.user" || name == "aquota.group" {
				continue
			}
			path := filepath.Join(dir, name)
			if err := checkDSMDirectory(path); err != nil {
				source := "dsm:unavailable"
				if os.IsPermission(err) {
					source = "dsm:denied"
				}
				unavailable = append(unavailable, RootEntry{Path: path, Name: name, Source: source})
				continue
			}
			add(path, name, "dsm:shared")
		}
	}
	return unavailable
}

func checkDSMDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	// DSM ACLs can allow seeing a directory without listing its contents.
	if _, err = f.Readdirnames(1); err != nil && err != io.EOF {
		return err
	}
	_, err = os.Stat(path + "/.")
	return err
}

// Accept File Station share paths as well as canonical Linux paths. Resolve
// aliases only against the current inventory, never by guessing a volume.
func dsmSavedPath(input string, roots, unavailable []RootEntry) (string, error) {
	for _, part := range strings.Split(input, "/") {
		if part == ".." || part == "." {
			return "", errors.New("请使用共享文件夹路径，不要包含 . 或 ..")
		}
	}
	cleaned := filepath.Clean("/" + input)
	if isInsideAnyRoot(cleaned, roots) {
		return cleaned, nil
	}
	name, tail, _ := strings.Cut(strings.TrimPrefix(cleaned, "/"), "/")
	var matches []RootEntry
	for _, entry := range append(append([]RootEntry{}, roots...), unavailable...) {
		if IsPathInside(cleaned, entry.Path) {
			matches = []RootEntry{entry}
			break
		}
		if entry.Name == name {
			matches = append(matches, entry)
		}
	}
	if len(matches) == 0 {
		return "", errors.New("未找到此共享文件夹，请核对名称、卷号和 SpaceMap 的共享文件夹权限")
	}
	if len(matches) > 1 {
		return "", errors.New("多个存储卷有同名共享文件夹，请填写完整路径，如 /volume1/共享名")
	}
	entry := matches[0]
	if entry.Source == "dsm:denied" {
		return "", fmt.Errorf("请在群晖为系统内部用户 SpaceMap 授予「%s」读取权限，再刷新目录", entry.Name)
	}
	if entry.Source == "dsm:unavailable" {
		return "", fmt.Errorf("共享文件夹「%s」暂时无法访问，请检查挂载和权限", entry.Name)
	}
	return filepath.Join(entry.Path, tail), nil
}

// Skip DSM-generated thumbnails, snapshots and the network recycle bin.
func IsDSMMetadata(name string) bool {
	switch name {
	case "@eaDir", "#recycle", "#snapshot", "@SynoResource", "@tmp":
		return true
	}
	return false
}
