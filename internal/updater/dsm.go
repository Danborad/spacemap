package updater

import (
	"fmt"
	"regexp"
	"strconv"

	"spacemap/internal/config"
)

// DSM reads the catalog through the local package service. Never forward DSM
// request data to GitHub or allow a configured mirror to choose an install URL.
type DSMPackage struct {
	Package       string   `json:"package"`
	DisplayName   string   `json:"dname"`
	Description   string   `json:"desc"`
	Version       string   `json:"version"`
	Link          string   `json:"link"`
	Thumbnail     []string `json:"thumbnail"`
	Maintainer    string   `json:"maintainer"`
	MaintainerURL string   `json:"maintainer_url"`
	QuickInstall  bool     `json:"qinst"`
	QuickUpgrade  bool     `json:"qupgrade"`
	QuickStart    bool     `json:"qstart"`
	Startable     string   `json:"startable"`
	Size          int64    `json:"size,omitempty"`
}

var dsmVersion = regexp.MustCompile(`^([0-9]{1,5})\.([0-9]{1,2})\.([0-9]{1,2})$`)

func (m *Manager) dsmPackage(version string) (DSMPackage, bool) {
	parts := dsmVersion.FindStringSubmatch(version)
	file := m.targetPackageName(version)
	if m.cfg.Platform != config.PlatformDSM || parts == nil || file == "" {
		return DSMPackage{}, false
	}
	// Must match INFO in packaging/spk/build-spk.sh.
	major, _ := strconv.Atoi(parts[1])
	minor, _ := strconv.Atoi(parts[2])
	patch, _ := strconv.Atoi(parts[3])
	const repo = "https://github.com/" + defaultRepo
	return DSMPackage{
		Package: "SpaceMap", DisplayName: "SpaceMap", Description: "存储空间分析与重复文件查找",
		Version:    fmt.Sprintf("%s-%d", version, major*10000+minor*100+patch),
		Link:       repo + "/releases/download/v" + version + "/" + file,
		Thumbnail:  []string{"/webman/3rdparty/SpaceMap/images/app_72.png"},
		Maintainer: "Danborad", MaintainerURL: repo,
		QuickStart: true, Startable: "yes",
	}, true
}

// DSMPackages returns the installed version until a check discovers a matching
// official release. Polling the catalog respects the user's auto-check setting.
func (m *Manager) DSMPackages() []DSMPackage {
	m.mu.Lock()
	st, repo := m.status, m.conf.Repo
	m.mu.Unlock()
	if repo == defaultRepo && st.HasUpdate && CompareVersion(st.LatestVersion, m.cfg.Version) > 0 {
		pkg, ok := m.dsmPackage(st.LatestVersion)
		if ok && pkg.Link == st.PackageDownloadURL {
			if st.TotalBytes > 0 {
				pkg.Size = st.TotalBytes
			}
			return []DSMPackage{pkg}
		}
	}
	if pkg, ok := m.dsmPackage(m.cfg.Version); ok {
		return []DSMPackage{pkg}
	}
	return []DSMPackage{}
}
