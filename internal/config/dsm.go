package config

import (
	"os"
	"path/filepath"
	"strings"
)

// DSM puts shares directly under /volumeN. Only enumerate directories the
// package account can actually list. Never follow aliases into another volume.
func discoverDSMVolumes(root string, add func(string, string, string)) {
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
			f, err := os.Open(path)
			if err != nil {
				continue
			}
			f.Close()
			add(path, name, "dsm:shared")
		}
	}
}

// Skip DSM-generated thumbnails, snapshots and the network recycle bin.
func IsDSMMetadata(name string) bool {
	switch name {
	case "@eaDir", "#recycle", "#snapshot", "@SynoResource", "@tmp":
		return true
	}
	return false
}
