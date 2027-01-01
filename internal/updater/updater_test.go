package updater

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"spacemap/internal/config"
	"spacemap/internal/db"
)

func makeFakeELF(arch string, payloadTag string) []byte {
	buf := make([]byte, 128)
	copy(buf[:4], []byte{0x7f, 'E', 'L', 'F'})
	var machine uint16 = 0x003e
	if arch == "arm64" {
		machine = 0x00b7
	}
	binary.LittleEndian.PutUint16(buf[18:20], machine)
	copy(buf[32:], []byte(payloadTag))
	return buf
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestCompareVersionAndProxy(t *testing.T) {
	if CompareVersion("2.3.1", "2.3.0") != 1 {
		t.Fatalf("expected 2.3.1 > 2.3.0")
	}
	if CompareVersion("v2.3.0", "2.3.0") != 0 {
		t.Fatalf("expected v2.3.0 == 2.3.0")
	}
	if CompareVersion("2.2.9", "2.3.0") != -1 {
		t.Fatalf("expected 2.2.9 < 2.3.0")
	}
	if CompareVersion("2.3.0-beta.1", "2.3.0") != 0 {
		t.Fatalf("expected suffix ignored")
	}

	got := ApplyProxy("https://github.com/Danborad/spacemap/releases/download/v2.3.1/a", "ghfast.top")
	if got != "https://ghfast.top/https://github.com/Danborad/spacemap/releases/download/v2.3.1/a" {
		t.Fatalf("unexpected proxy url: %s", got)
	}
}

func TestCheckAndApplyUpdateFlow(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	execPath := filepath.Join(binDir, "spacemap")
	oldBin := makeFakeELF(runtime.GOARCH, "OLD-2.3.0")
	if err := os.WriteFile(execPath, oldBin, 0o755); err != nil {
		t.Fatal(err)
	}

	newBin := makeFakeELF(runtime.GOARCH, "NEW-2.3.1")
	goodHash := sha256Hex(newBin)
	assetName := "spacemap-linux-" + runtime.GOARCH

	var serveBadHash atomic.Bool
	var serveNonELF atomic.Bool

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			rel := map[string]any{
				"tag_name":     "v2.3.1",
				"html_url":     srv.URL + "/releases/v2.3.1",
				"body":         "修复若干问题并优化体验",
				"published_at": "2026-11-26T00:00:00Z",
				"assets": []map[string]any{
					{
						"name":                 assetName,
						"browser_download_url": srv.URL + "/download/" + assetName,
						"size":                 len(newBin),
					},
					{
						"name":                 "checksums.txt",
						"browser_download_url": srv.URL + "/download/checksums.txt",
						"size":                 128,
					},
				},
			}
			_ = json.NewEncoder(w).Encode(rel)
		case "/download/checksums.txt":
			h := goodHash
			if serveBadHash.Load() {
				h = strings.Repeat("0", 64)
			} else if serveNonELF.Load() {
				h = sha256Hex([]byte("not an elf binary at all"))
			}
			_, _ = fmt.Fprintf(w, "%s  %s\n", h, assetName)
		case "/download/" + assetName:
			if serveNonELF.Load() {
				_, _ = w.Write([]byte("not an elf binary at all"))
				return
			}
			_, _ = w.Write(newBin)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	database, err := db.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	cfg := &config.Config{
		DataDir:  dataDir,
		Platform: config.PlatformFnOS,
		Version:  "2.3.0",
	}

	var restartedPath string
	mgr := New(cfg, database, func() bool { return false }, func(p string) {
		restartedPath = p
	})
	mgr.execPathOverride = execPath

	if _, err := mgr.SaveConfig(UpdateConfig{
		Repo:      srv.URL + "/manifest.json",
		AutoCheck: false,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. 检查更新应发现 v2.3.1
	st, err := mgr.Check(context.Background())
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if !st.HasUpdate || st.LatestVersion != "2.3.1" || !st.CanSelfUpdate {
		t.Fatalf("unexpected status: %+v", st)
	}

	// 2. SHA-256 不匹配必须被拒绝，原二进制保持不变
	serveBadHash.Store(true)
	if err := mgr.ApplySync(context.Background()); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("expected SHA-256 mismatch error, got: %v", err)
	}
	gotCur, _ := os.ReadFile(execPath)
	if string(gotCur) != string(oldBin) {
		t.Fatalf("binary modified on bad sha256")
	}
	serveBadHash.Store(false)

	// 3. 非 ELF 可执行文件必须被拒绝
	serveNonELF.Store(true)
	if err := mgr.ApplySync(context.Background()); err == nil || !strings.Contains(err.Error(), "ELF") {
		t.Fatalf("expected ELF validation error, got: %v", err)
	}
	serveNonELF.Store(false)

	// 4. 合法二进制与正确 SHA-256：应成功原子替换、保留 .bak 并触发重启回调
	if err := mgr.ApplySync(context.Background()); err != nil {
		t.Fatalf("ApplySync failed: %v", err)
	}
	if restartedPath != execPath {
		t.Fatalf("expected restart callback with %s, got %q", execPath, restartedPath)
	}
	updatedBytes, _ := os.ReadFile(execPath)
	if string(updatedBytes) != string(newBin) {
		t.Fatalf("expected updated binary written")
	}
	bakBytes, err := os.ReadFile(execPath + ".bak")
	if err != nil || string(bakBytes) != string(oldBin) {
		t.Fatalf("expected backup binary kept, err=%v", err)
	}

	// 5. Docker 环境禁止就地覆盖自更新
	dockerCfg := &config.Config{
		DataDir:  dataDir,
		Platform: config.PlatformDocker,
		Version:  "2.3.0",
	}
	dockerMgr := New(dockerCfg, database, nil, nil)
	if dockerMgr.GetStatus().CanSelfUpdate {
		t.Fatalf("expected Docker canSelfUpdate false")
	}
}

func TestFallbackToWebRedirectOnRateLimit(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	execPath := filepath.Join(binDir, "spacemap")
	if err := os.WriteFile(execPath, makeFakeELF(runtime.GOARCH, "OLD"), 0o755); err != nil {
		t.Fatal(err)
	}

	var noReleaseMode atomic.Bool
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message":"API rate limit exceeded"}`))
	}))
	defer apiSrv.Close()

	webSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/Danborad/spacemap/releases/latest" {
			if noReleaseMode.Load() {
				w.Header().Set("Location", "/Danborad/spacemap/releases")
			} else {
				w.Header().Set("Location", "/Danborad/spacemap/releases/tag/v2.4.0")
			}
			w.WriteHeader(http.StatusFound)
			return
		}
		http.NotFound(w, r)
	}))
	defer webSrv.Close()

	database, err := db.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	cfg := &config.Config{
		DataDir:  dataDir,
		Platform: config.PlatformFnOS,
		Version:  "2.3.1",
	}
	mgr := New(cfg, database, nil, nil)
	mgr.execPathOverride = execPath
	mgr.githubAPIBase = apiSrv.URL
	mgr.githubWebBase = webSrv.URL

	// 1. 403 限流时自动降级到 Web 302 解析出 v2.4.0
	st, err := mgr.Check(context.Background())
	if err != nil {
		t.Fatalf("expected fallback succeed, got err: %v", err)
	}
	if !st.HasUpdate || st.LatestVersion != "2.4.0" {
		t.Fatalf("expected HasUpdate=true and v2.4.0, got %+v", st)
	}
	expectedDL := webSrv.URL + "/Danborad/spacemap/releases/download/v2.4.0/spacemap-linux-" + runtime.GOARCH
	if st.DownloadURL != expectedDL {
		t.Fatalf("expected download url %s, got %s", expectedDL, st.DownloadURL)
	}

	// 2. 仓库尚无 Release（302 -> /releases）应正常返回 up_to_date 而非报错
	noReleaseMode.Store(true)
	st2, err := mgr.Check(context.Background())
	if err != nil {
		t.Fatalf("expected no error when no releases exist, got: %v", err)
	}
	if st2.HasUpdate || st2.State != "up_to_date" {
		t.Fatalf("expected up_to_date when no release published, got %+v", st2)
	}
	if st2.RepoURL != webSrv.URL+"/Danborad/spacemap" || st2.ReleaseURL != webSrv.URL+"/Danborad/spacemap/releases" {
		t.Fatalf("expected repoUrl and releaseUrl populated, got repo=%q release=%q", st2.RepoURL, st2.ReleaseURL)
	}
}

func TestUGOSDownloadPackageWithSHA256(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "ug_data")
	binDir := filepath.Join(tmp, "ro_bin")
	shareDir := filepath.Join(tmp, "share1")
	for _, d := range []string{dataDir, binDir, shareDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	execPath := filepath.Join(binDir, "spacemap")
	if err := os.WriteFile(execPath, makeFakeELF("amd64", "OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(binDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(binDir, 0o755) })

	pkgBytes := []byte("FAKE-UPK-PACKAGE-PAYLOAD-9.9.9")
	goodHash := sha256Hex(pkgBytes)
	pkgName := "SpaceMap_9.9.9_amd64.upk"

	var badHash atomic.Bool
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			rel := map[string]any{
				"tag_name": "v9.9.9",
				"html_url": srv.URL + "/releases/v9.9.9",
				"assets": []map[string]any{
					{
						"name":                 pkgName,
						"browser_download_url": srv.URL + "/download/" + pkgName,
						"size":                 len(pkgBytes),
					},
					{
						"name":                 "checksums.txt",
						"browser_download_url": srv.URL + "/download/checksums.txt",
						"size":                 96,
					},
				},
			}
			_ = json.NewEncoder(w).Encode(rel)
		case "/download/checksums.txt":
			h := goodHash
			if badHash.Load() {
				h = strings.Repeat("f", 64)
			}
			_, _ = fmt.Fprintf(w, "%s  %s\n", h, pkgName)
		case "/download/" + pkgName:
			_, _ = w.Write(pkgBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	database, err := db.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	cfg := &config.Config{
		DataDir:  dataDir,
		Platform: config.PlatformUGOS,
		Version:  "2.4.3",
	}
	mgr := New(cfg, database, nil, nil)
	mgr.execPathOverride = execPath
	mgr.archOverride = "amd64"
	if _, err := mgr.SaveConfig(UpdateConfig{Repo: srv.URL + "/manifest.json"}); err != nil {
		t.Fatal(err)
	}

	st, err := mgr.Check(context.Background())
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if !st.HasUpdate || st.PackageAssetName != pkgName || st.PackageDownloadURL == "" {
		t.Fatalf("expected packageDownloadUrl populated, got: %+v", st)
	}

	// 1. 哈希错误时应拦截并清理临时文件，且不生成最终 .upk
	badHash.Store(true)
	if _, err := mgr.DownloadPackageSync(context.Background(), shareDir); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("expected SHA-256 mismatch error, got: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(shareDir, pkgName)); !os.IsNotExist(statErr) {
		t.Fatalf("expected no final upk on hash mismatch")
	}
	if _, tmpErr := os.Stat(filepath.Join(shareDir, "."+pkgName+".tmp")); !os.IsNotExist(tmpErr) {
		t.Fatalf("expected temp file cleaned up on hash mismatch")
	}
	badHash.Store(false)

	// 2. 合法下载并校验落盘
	outPath, err := mgr.DownloadPackageSync(context.Background(), shareDir)
	if err != nil {
		t.Fatalf("DownloadPackageSync failed: %v", err)
	}
	expectedPath := filepath.Join(shareDir, pkgName)
	if outPath != expectedPath {
		t.Fatalf("expected %s, got %s", expectedPath, outPath)
	}
	savedBytes, err := os.ReadFile(expectedPath)
	if err != nil || string(savedBytes) != string(pkgBytes) {
		t.Fatalf("saved upk payload mismatch: err=%v", err)
	}
	finalSt := mgr.GetStatus()
	if finalSt.State != "downloaded" || finalSt.DownloadedPackagePath != expectedPath {
		t.Fatalf("unexpected final status: %+v", finalSt)
	}
}

func TestProxyPresetsCancelAndSpeedTest(t *testing.T) {
	// 1. 验证预设列表与候选地址生成策略
	presets := DefaultProxyPresets()
	if len(presets) < 5 {
		t.Fatalf("expected at least 5 proxy presets, got %d", len(presets))
	}
	if ApplyProxy("https://github.com/a/b", "auto") != "https://github.com/a/b" {
		t.Fatalf("expected ApplyProxy to leave URL untouched for 'auto'")
	}
	autoCands := buildCandidateSources("https://github.com/Danborad/spacemap/releases/download/v2.5.1/spacemap-linux-amd64", "auto", true)
	if len(autoCands) < 5 || autoCands[len(autoCands)-1].Label != "GitHub 直连" {
		t.Fatalf("expected auto candidates with direct fallback, got %+v", autoCands)
	}
	localCands := buildCandidateSources("http://127.0.0.1:8080/bin", "auto", true)
	if len(localCands) != 1 || localCands[0].URL != "http://127.0.0.1:8080/bin" {
		t.Fatalf("expected loopback URL not proxied in auto mode, got %+v", localCands)
	}
	apiCands := buildCandidateSources("https://api.github.com/repos/Danborad/spacemap/releases/latest", "https://hk.gh-proxy.org/", false)
	if len(apiCands) != 1 || apiCands[0].URL != "https://api.github.com/repos/Danborad/spacemap/releases/latest" {
		t.Fatalf("expected builtin download-only proxy skipped for api.github.com, got %+v", apiCands)
	}

	// 2. 验证 CancelDownload() 可中止进行中的下载并将状态恢复为 available
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	binDir := filepath.Join(tmp, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	execPath := filepath.Join(binDir, "spacemap")
	if err := os.WriteFile(execPath, makeFakeELF(runtime.GOARCH, "OLD"), 0o755); err != nil {
		t.Fatal(err)
	}

	dlStarted := make(chan struct{}, 1)
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/manifest.json":
			rel := map[string]any{
				"tag_name": "v9.9.9",
				"assets": []map[string]any{
					{
						"name":                 "spacemap-linux-" + runtime.GOARCH,
						"browser_download_url": "http://" + r.Host + "/download/bin",
						"size":                 10 * 1024 * 1024,
					},
				},
			}
			_ = json.NewEncoder(w).Encode(rel)
		case "/download/bin":
			w.Header().Set("Content-Length", "10485760")
			w.WriteHeader(http.StatusOK)
			flusher, _ := w.(http.Flusher)
			_, _ = w.Write([]byte{0x7f, 'E', 'L', 'F'})
			if flusher != nil {
				flusher.Flush()
			}
			select {
			case dlStarted <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
			case <-time.After(10 * time.Second):
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer slowSrv.Close()

	database, err := db.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	cfg := &config.Config{DataDir: dataDir, Platform: config.PlatformFnOS, Version: "2.5.0"}
	mgr := New(cfg, database, nil, nil)
	mgr.execPathOverride = execPath
	if _, err := mgr.SaveConfig(UpdateConfig{Repo: slowSrv.URL + "/manifest.json", AutoCheck: false}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := mgr.StartApply(); err != nil {
		t.Fatalf("StartApply failed: %v", err)
	}
	select {
	case <-dlStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("download did not start in time")
	}
	if !mgr.CancelDownload() {
		t.Fatal("expected CancelDownload to return true while downloading")
	}

	deadline := time.Now().Add(3 * time.Second)
	var st UpdateStatus
	for time.Now().Before(deadline) {
		st = mgr.GetStatus()
		if st.State != "downloading" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if st.State != "available" {
		t.Fatalf("expected state 'available' after CancelDownload, got %+v", st)
	}

	// 3. 验证 TestProxies() 能正确并发测速并返回结果与最快地址
	webSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer webSrv.Close()

	mgr2 := New(cfg, database, nil, nil)
	mgr2.githubWebBase = webSrv.URL
	if _, err := mgr2.SaveConfig(UpdateConfig{Repo: "Danborad/spacemap", ProxyPrefix: webSrv.URL + "/", AutoCheck: false}); err != nil {
		t.Fatal(err)
	}
	results, _ := mgr2.TestProxies(context.Background())
	if len(results) < 5 {
		t.Fatalf("expected proxy test results, got %d", len(results))
	}
	foundDirectOK := false
	for _, r := range results {
		if r.URL == "" && r.OK {
			foundDirectOK = true
		}
	}
	if !foundDirectOK {
		t.Fatalf("expected direct mock probe OK in TestProxies results: %+v", results)
	}
}

func TestDSMPackageUpdate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"tag_name":"v2.6.0","assets":[
        {"name":"SpaceMap_2.6.0_armv8.spk","browser_download_url":"https://example.org/armv8"},
        {"name":"SpaceMap_2.6.0_x86_64.spk","browser_download_url":"https://example.org/x86_64"},
        {"name":"SpaceMap_2.6.0_arm64.upk","browser_download_url":"https://example.org/other"}
        ]}`))
	}))
	defer srv.Close()
	for arch, want := range map[string]string{"amd64": "x86_64", "arm64": "armv8"} {
		cfg := &config.Config{Platform: config.PlatformDSM, DataDir: t.TempDir(), Version: "2.5.7"}
		database, err := db.Open(cfg.DataDir)
		if err != nil {
			t.Fatal(err)
		}
		defer database.Close()
		mgr := New(cfg, database, func() bool { return false }, func(string) { t.Error("DSM must use Package Center") })
		mgr.archOverride = arch
		if _, err := mgr.SaveConfig(UpdateConfig{Repo: srv.URL + "/manifest.json"}); err != nil {
			t.Fatal(err)
		}
		st, err := mgr.Check(context.Background())
		if err != nil || st.CanSelfUpdate || !st.HasUpdate || st.PackageDownloadURL != "https://example.org/"+want {
			t.Fatalf("%s: %+v %v", arch, st, err)
		}
	}
}

func TestDSMCatalog(t *testing.T) {
	const base = "https://github.com/Danborad/spacemap/releases/download/"
	for arch, suffix := range map[string]string{"amd64": "x86_64", "arm64": "armv8"} {
		m := New(&config.Config{Platform: config.PlatformDSM, Version: "2.6.6"}, nil, nil, nil)
		m.archOverride = arch
		installed := m.DSMPackages()
		if len(installed) != 1 || installed[0].Version != "2.6.6-20606" || installed[0].Link != base+"v2.6.6/SpaceMap_2.6.6_"+suffix+".spk" {
			t.Fatalf("bad initial catalog: %+v", installed)
		}
		link := base + "v2.10.3/SpaceMap_2.10.3_" + suffix + ".spk"
		m.status = UpdateStatus{HasUpdate: true, LatestVersion: "2.10.3", PackageDownloadURL: link, TotalBytes: 400}
		if got := m.DSMPackages()[0]; got.Version != "2.10.3-21003" || got.Link != link || got.Size != 400 {
			t.Fatalf("bad update: %+v", got)
		}
		for _, bad := range []string{"", "https://example.org/mirror.spk", link + "?redirect=1", base + "v2.10.3/other.spk"} {
			m.status.PackageDownloadURL = bad
			if got := m.DSMPackages()[0]; got.Link != installed[0].Link {
				t.Fatalf("published invalid asset: %s", got.Link)
			}
		}
		m.status.PackageDownloadURL = link
		m.conf.Repo = "example/custom"
		if m.DSMPackages()[0].Link != installed[0].Link {
			t.Fatal("custom repository reached Package Center")
		}
		for _, invalid := range []string{"1.2", "3.0.0-beta", "../x", "2.100.1"} {
			if _, ok := m.dsmPackage(invalid); ok {
				t.Fatalf("invalid version %q accepted", invalid)
			}
		}
		m.archOverride = "386"
		if len(m.DSMPackages()) != 0 {
			t.Fatal("unsupported architecture")
		}
	}
}
