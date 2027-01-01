package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"spacemap/internal/auth"
	"spacemap/internal/config"
	"spacemap/internal/db"
	"spacemap/internal/scanner"
	"spacemap/internal/scheduler"
	"spacemap/internal/updater"
)

func TestCORSMiddleware(t *testing.T) {
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	t.Run("ugos loopback gateway allows desktop origin", func(t *testing.T) {
		s := &Server{cfg: &config.Config{Platform: config.PlatformUGOS}}
		h := s.corsMiddleware(okHandler)

		req := httptest.NewRequest(http.MethodPost, "/api/scan/start", nil)
		req.RemoteAddr = "127.0.0.1:52341"
		req.Host = "127.0.0.1:41023"
		req.Header.Set("Origin", "http://192.168.1.10:9999")

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for UGOS loopback proxy, got %d (%s)", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://192.168.1.10:9999" {
			t.Fatalf("unexpected Allow-Origin header: %q", got)
		}
	})

	t.Run("non-ugos external cross-origin request rejected", func(t *testing.T) {
		s := &Server{cfg: &config.Config{Platform: config.PlatformFnOS}}
		h := s.corsMiddleware(okHandler)

		req := httptest.NewRequest(http.MethodPost, "/api/scan/start", nil)
		req.RemoteAddr = "192.168.1.99:55555"
		req.Host = "192.168.1.10:7080"
		req.Header.Set("Origin", "http://evil.example")

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for cross-origin external client, got %d", rec.Code)
		}
	})

	t.Run("same host origin allowed", func(t *testing.T) {
		s := &Server{cfg: &config.Config{Platform: config.PlatformFnOS}}
		h := s.corsMiddleware(okHandler)

		req := httptest.NewRequest(http.MethodPost, "/api/scan/start", nil)
		req.RemoteAddr = "192.168.1.50:54321"
		req.Host = "192.168.1.10:7080"
		req.Header.Set("Origin", "http://192.168.1.10:7080")

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 for same-origin request, got %d", rec.Code)
		}
	})
}

func TestDuplicateAsyncEndpoints(t *testing.T) {
	tmpRoot := t.TempDir()
	dataDir := filepath.Join(tmpRoot, "_data")
	scanRoot := filepath.Join(tmpRoot, "share")
	if err := os.MkdirAll(scanRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	payload := make([]byte, 256*1024)
	for i := range payload {
		payload[i] = byte((i*29 + 5) % 253)
	}
	if err := os.WriteFile(filepath.Join(scanRoot, "dup_1.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scanRoot, "dup_2.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	cfg := &config.Config{
		Version:  config.DefaultVersion,
		DataDir:  dataDir,
		Platform: config.PlatformDocker,
	}
	authMgr := auth.New(database)
	scanMgr := scanner.NewManager(database)
	sched := scheduler.New(cfg, database, scanMgr)
	upd := updater.New(cfg, database, scanMgr.IsRunning, nil)
	srv := New(cfg, database, authMgr, scanMgr, sched, upd)

	scanID, err := scanMgr.ScanSync(context.Background(), scanRoot, 16)
	if err != nil {
		t.Fatalf("ScanSync failed: %v", err)
	}

	// 1. 启动异步查重（fast 模式）
	startReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/scans/%d/duplicates/start", scanID), bytes.NewBufferString(`{"minSize":1024,"mode":"fast"}`))
	startReq.Header.Set("Content-Type", "application/json")
	startRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(startRec, startReq)
	if startRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on duplicates/start, got %d (%s)", startRec.Code, startRec.Body.String())
	}

	// 2. 轮询状态直到 completed
	type statusResp struct {
		Success bool                      `json:"success"`
		Data    scanner.DuplicateProgress `json:"data"`
	}
	var st statusResp
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		req := httptest.NewRequest(http.MethodGet, "/api/duplicates/status", nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200 on duplicates/status, got %d (%s)", rec.Code, rec.Body.String())
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &st); err != nil {
			t.Fatalf("decode status failed: %v", err)
		}
		if !st.Data.Running && st.Data.Status != "idle" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !st.Success || st.Data.Status != "completed" || st.Data.Report == nil || st.Data.Report.GroupCount != 1 {
		t.Fatalf("expected completed duplicate report with 1 group, got %+v", st)
	}

	// 3. 空闲状态下调用 cancel 返回 200 且 cancelled=false
	cancelReq := httptest.NewRequest(http.MethodPost, "/api/duplicates/cancel", bytes.NewBufferString(`{}`))
	cancelReq.Header.Set("Content-Type", "application/json")
	cancelRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(cancelRec, cancelReq)
	if cancelRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on duplicates/cancel, got %d (%s)", cancelRec.Code, cancelRec.Body.String())
	}
	var cancelResp struct {
		Success bool `json:"success"`
		Data    struct {
			Cancelled bool `json:"cancelled"`
		} `json:"data"`
	}
	if err := json.Unmarshal(cancelRec.Body.Bytes(), &cancelResp); err != nil {
		t.Fatalf("decode cancel response failed: %v", err)
	}
	if !cancelResp.Success || cancelResp.Data.Cancelled {
		t.Fatalf("expected cancelled=false when idle, got %+v", cancelResp)
	}
}

func TestHardlinkFilesEndpoint(t *testing.T) {
	tmpRoot := t.TempDir()
	dataDir := filepath.Join(tmpRoot, "_data")
	scanRoot := filepath.Join(tmpRoot, "share")
	if err := os.MkdirAll(scanRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	const fileSize = 256 * 1024
	payload := make([]byte, fileSize)
	for i := range payload {
		payload[i] = byte((i*13 + 9) % 251)
	}
	srcFile := filepath.Join(scanRoot, "orig.bin")
	dstFile := filepath.Join(scanRoot, "copy.bin")
	if err := os.WriteFile(srcFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dstFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	t.Setenv("SCAN_PATHS", scanRoot)
	cfg := &config.Config{
		Version:  config.DefaultVersion,
		DataDir:  dataDir,
		Platform: config.PlatformDocker,
	}
	authMgr := auth.New(database)
	scanMgr := scanner.NewManager(database)
	sched := scheduler.New(cfg, database, scanMgr)
	upd := updater.New(cfg, database, scanMgr.IsRunning, nil)
	srv := New(cfg, database, authMgr, scanMgr, sched, upd)

	scanID, err := scanMgr.ScanSync(context.Background(), scanRoot, 16)
	if err != nil {
		t.Fatalf("ScanSync failed: %v", err)
	}
	report, err := scanner.FindDuplicates(context.Background(), database, scanID, 1024)
	if err != nil || report.GroupCount != 1 {
		t.Fatalf("expected 1 duplicate group, got %+v err=%v", report, err)
	}

	reqBody, _ := json.Marshal(map[string]any{
		"scanId": scanID,
		"groups": []map[string]any{
			{
				"hash":    report.Groups[0].Hash,
				"source":  srcFile,
				"targets": []string{dstFile},
			},
		},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/files/hardlink", bytes.NewReader(reqBody))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /api/files/hardlink, got %d (%s)", rec.Code, rec.Body.String())
	}

	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			Linked     []scanner.HardlinkLinkedItem  `json:"linked"`
			Skipped    []scanner.HardlinkSkippedItem `json:"skipped"`
			Failed     []scanner.HardlinkFailedItem  `json:"failed"`
			SavedBytes int64                         `json:"savedBytes"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response failed: %v", err)
	}
	if !resp.Success || len(resp.Data.Linked) != 1 || len(resp.Data.Failed) != 0 || resp.Data.SavedBytes != fileSize {
		t.Fatalf("unexpected hardlink response: %+v", resp)
	}

	info1, _ := os.Lstat(srcFile)
	info2, _ := os.Lstat(dstFile)
	st1 := info1.Sys().(*syscall.Stat_t)
	st2 := info2.Sys().(*syscall.Stat_t)
	if st1.Ino != st2.Ino || st1.Nlink != 2 {
		t.Fatalf("expected same inode with nlink=2, got %d(%d) vs %d", st1.Ino, st1.Nlink, st2.Ino)
	}

	scanAfter, _ := database.GetScanByID(scanID)
	if scanAfter.HardlinkSaved != fileSize {
		t.Fatalf("expected hardlink_saved=%d, got %d", fileSize, scanAfter.HardlinkSaved)
	}

	// 2. 缺少或非法 SHA-256 必须被拒绝
	badHashBody, _ := json.Marshal(map[string]any{
		"scanId": scanID,
		"groups": []map[string]any{
			{
				"hash":    "not-a-valid-sha256",
				"source":  srcFile,
				"targets": []string{dstFile},
			},
		},
	})
	bhReq := httptest.NewRequest(http.MethodPost, "/api/files/hardlink", bytes.NewReader(badHashBody))
	bhReq.Header.Set("Content-Type", "application/json")
	bhRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(bhRec, bhReq)
	var bhResp struct {
		Success bool `json:"success"`
		Data    struct {
			Linked []scanner.HardlinkLinkedItem `json:"linked"`
			Failed []scanner.HardlinkFailedItem `json:"failed"`
		} `json:"data"`
	}
	_ = json.Unmarshal(bhRec.Body.Bytes(), &bhResp)
	if len(bhResp.Data.Linked) != 0 || len(bhResp.Data.Failed) != 1 {
		t.Fatalf("expected invalid hash rejected, got %+v", bhResp)
	}

	// 3. 叶子符号链接必须被拒绝（不得删除/替换符号链接或穿透操作其目标文件）
	symPath := filepath.Join(scanRoot, "sym_copy.bin")
	if err := os.Symlink(dstFile, symPath); err != nil {
		t.Fatal(err)
	}
	symBody, _ := json.Marshal(map[string]any{
		"scanId": scanID,
		"groups": []map[string]any{
			{
				"hash":    report.Groups[0].Hash,
				"source":  srcFile,
				"targets": []string{symPath},
			},
		},
	})
	symReq := httptest.NewRequest(http.MethodPost, "/api/files/hardlink", bytes.NewReader(symBody))
	symReq.Header.Set("Content-Type", "application/json")
	symRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(symRec, symReq)
	var symResp struct {
		Success bool `json:"success"`
		Data    struct {
			Linked []scanner.HardlinkLinkedItem `json:"linked"`
			Failed []scanner.HardlinkFailedItem `json:"failed"`
		} `json:"data"`
	}
	_ = json.Unmarshal(symRec.Body.Bytes(), &symResp)
	if len(symResp.Data.Linked) != 0 || len(symResp.Data.Failed) != 1 {
		t.Fatalf("expected symlink target rejected, got %+v", symResp)
	}
	if symInfo, err := os.Lstat(symPath); err != nil || symInfo.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("expected symlink preserved untouched, info=%v err=%v", symInfo, err)
	}
}

func TestVerifiedDuplicateDeletion(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SCAN_PATHS", root)
	a, b, c := filepath.Join(root, "a"), filepath.Join(root, "b"), filepath.Join(root, "c")
	payload := make([]byte, 2<<20)
	for _, p := range []string{a, b, c} {
		if p == c {
			payload[96<<10] = 1
		}
		if err := os.WriteFile(p, payload, 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{Platform: config.PlatformDocker, DataDir: t.TempDir()}
	d, err := db.Open(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	m := scanner.NewManager(d)
	s := New(cfg, d, auth.New(d), m, scheduler.New(cfg, d, m), updater.New(cfg, d, m.IsRunning, nil))
	ctx := context.Background()
	id, err := m.ScanSync(ctx, root, 16)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := scanner.FindDuplicatesWithOptions(ctx, d, id, 1, "fast", nil)
	if err != nil || rep.GroupCount != 1 || rep.DuplicateFiles != 3 {
		t.Fatalf("sample group: %+v %v", rep, err)
	}
	group := func(src, dst string) scanner.HardlinkGroupRequest {
		return scanner.HardlinkGroupRequest{Source: src, Targets: []string{dst}, Hash: rep.Groups[0].Hash}
	}
	post := func(ctx context.Context, route string, body any) *httptest.ResponseRecorder {
		t.Helper()
		buf, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest("POST", route, bytes.NewReader(buf)).WithContext(ctx))
		return rec
	}
	request := func(ctx context.Context, groups ...scanner.HardlinkGroupRequest) *httptest.ResponseRecorder {
		return post(ctx, "/api/duplicates/delete", map[string]any{"scanId": id, "groups": groups})
	}
	if r := request(ctx, group(a, b), group(b, a)); r.Code != 400 {
		t.Errorf("cyclic keepers: %v", r.Code)
	}
	if r := request(ctx, group(a, c)); r.Code != 200 || !bytes.Contains(r.Body.Bytes(), []byte(`"deleted":[]`)) {
		t.Errorf("sample false positive: %s", r.Body.String())
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	request(cancelled, group(a, b))
	for _, p := range []string{a, b, c} {
		if _, err := os.Stat(p); err != nil {
			t.Fatal(err)
		}
	}
	strict, err := scanner.FindDuplicates(ctx, d, id, 1)
	if err != nil || strict.GroupCount != 1 || strict.DuplicateFiles != 2 {
		t.Fatalf("strict group: %+v %v", strict, err)
	}
	exact := group(a, b)
	exact.Hash = strict.Groups[0].Hash
	// A file substituted at the same path must not inherit the user's selection.
	original := b + ".orig"
	if err := os.Rename(b, original); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, make([]byte, 2<<20), 0600); err != nil {
		t.Fatal(err)
	}
	if r := request(ctx, exact); r.Code != 200 || !bytes.Contains(r.Body.Bytes(), []byte(`"deleted":[]`)) {
		t.Fatalf("replaced: %s", r.Body.String())
	}
	if _, err := os.Stat(b); err != nil {
		t.Fatal("deleted replacement")
	}
	if err := os.Rename(original, b); err != nil {
		t.Fatal(err)
	}
	if r := request(ctx, exact); r.Code != 200 {
		t.Fatalf("valid: %s", r.Body.String())
	}
	if _, err := os.Stat(b); !os.IsNotExist(err) {
		t.Fatal("copy was not removed")
	}
	if _, err := os.Stat(a); err != nil {
		t.Fatal("missing keeper")
	}
	if r := post(ctx, "/api/files/delete", map[string]any{"paths": []string{c}}); r.Code != 200 {
		t.Fatal(r.Body.String())
	}
	if _, err := os.Stat(c); !os.IsNotExist(err) {
		t.Fatal("ordinary deletion failed")
	}
}

func TestBackgroundHardlinkProgress(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SCAN_PATHS", root)
	cfg := &config.Config{Platform: config.PlatformDocker, DataDir: t.TempDir()}
	d, err := db.Open(cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	mgr := scanner.NewManager(d)
	authDB, err := db.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer authDB.Close()
	srv := New(cfg, d, auth.New(authDB), mgr, nil, nil)
	defer srv.StopHardlinks(context.Background())
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	const size = 2 << 20
	for _, name := range []string{a, b} {
		if err := os.WriteFile(name, make([]byte, size), 0600); err != nil {
			t.Fatal(err)
		}
	}
	id, err := mgr.ScanSync(context.Background(), root, 1)
	if err != nil {
		t.Fatal(err)
	}
	report, err := scanner.FindDuplicates(context.Background(), d, id, 1)
	if err != nil || report.GroupCount != 1 {
		t.Fatalf("report %v, %v", report, err)
	}
	request := func(method, url string, body any, code int) linkProgress {
		t.Helper()
		payload, _ := json.Marshal(body)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/api/files/hardlink/"+url, bytes.NewReader(payload))
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != code {
			t.Fatalf("%s: %d %s", url, rec.Code, rec.Body.String())
		}
		var resp struct{ Data linkProgress }
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp.Data
	}
	body := map[string]any{"scanId": id, "groups": []scanner.HardlinkGroupRequest{{Hash: report.Groups[0].Hash, Source: a, Targets: []string{b, b, filepath.Join(root, "missing")}}}}
	// Hold the only DB connection so cancellation and conflict checks are deterministic.
	d.Conn().SetMaxOpenConns(1)
	conn, err := d.Conn().Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	p := request("POST", "start", body, 200)
	if !p.Running || p.Total != 3 || p.ID == "" {
		t.Fatal(p)
	}
	request("POST", "start", body, 409)
	request("POST", "cancel", map[string]string{"id": "stale"}, 409)
	request("POST", "cancel", map[string]string{"id": p.ID}, 200)
	conn.Close()
	wait := func(id string) linkProgress {
		for i := 0; i < 500; i++ {
			p := request("GET", "status?id="+id, nil, 200)
			if !p.Running {
				return p
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatal("hardlink timed out")
		return linkProgress{}
	}
	if x := wait(p.ID); !x.Cancelled || x.Linked != 0 {
		t.Fatal(x)
	}
	next := request("POST", "start", body, 200)
	x := wait(next.ID)
	if x.Linked != 1 || x.Skipped != 1 || x.Failed != 1 || x.VerifiedBytes != size || x.TotalBytes != 3*size || x.ProcessedBytes != x.TotalBytes || x.SavedBytes != size || x.Result == nil || len(x.Result.Linked) != 1 {
		t.Fatalf("bad final progress: %+v", x)
	}
	if request("GET", "status?id="+p.ID, nil, 200).Result != nil {
		t.Fatal("stale request received another result")
	}
	check := func(filter string, want int) db.HardlinkPage {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/api/files/hardlink/history?rootPath="+url.QueryEscape(root)+filter, nil)
		srv.Handler().ServeHTTP(rec, req)
		var resp struct{ Data db.HardlinkPage }
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &resp) != nil || resp.Data.Total != want {
			t.Fatal(rec.Body.String())
		}
		return resp.Data
	}
	check("&status=cancelled", 3)
	check("&status=skipped", 1)
	check("&status=failed&q=missing", 1)
	if err := d.DeleteScan(id); err != nil {
		t.Fatal(err)
	}
	linked := check("&status=linked", 1).Items[0]
	if linked.Source != a || linked.Target != b || linked.SavedBytes != size || linked.TimeMs <= 0 {
		t.Fatal(linked)
	}
	t.Setenv("SCAN_PATHS", t.TempDir())
	request("GET", "history?rootPath="+url.QueryEscape(root), nil, 403)
}

func TestDSMDesktopOrigin(t *testing.T) {
	s := &Server{cfg: &config.Config{Platform: config.PlatformDSM}}
	h := s.corsMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) }))
	for _, tc := range []struct {
		origin string
		code   int
	}{
		{"http://nas.local:5000", 204},
		{"http://another.local:5000", 403},
		{"http://nas.local:8080", 403},
		{"https://nas.local:5000", 403},
		{"null", 403},
	} {
		r := httptest.NewRequest("OPTIONS", "http://nas.local:7080/api/roots", nil)
		r.Header.Set("Origin", tc.origin)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.code {
			t.Errorf("%s: %d", tc.origin, w.Code)
		}
		if tc.code == 204 && (w.Header().Get("Access-Control-Allow-Credentials") != "true" || w.Header().Get("Access-Control-Allow-Origin") != tc.origin) {
			t.Error(w.Header())
		}
	}
}

func TestDSMPackageSource(t *testing.T) {
	for _, platform := range []config.PlatformType{config.PlatformDSM, config.PlatformFnOS} {
		cfg := &config.Config{Platform: platform, Version: "2.6.6"}
		s := New(cfg, nil, &auth.Manager{}, nil, nil, updater.New(cfg, nil, nil, nil))
		for _, tc := range []struct {
			method, path, remote string
			want                 int
		}{
			{"GET", "/dsm/packages?arch=other", "127.0.0.1:1234", 200},
			{"POST", "/dsm/packages/", "[::1]:1234", 200},
			{"GET", "/dsm/packages", "192.168.1.10:1234", 404},
			{"GET", "/dsm/packages/other", "127.0.0.1:1234", 404},
		} {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.RemoteAddr = tc.remote
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)
			want := tc.want
			if platform != config.PlatformDSM {
				want = 404
			}
			if rec.Code != want {
				t.Fatalf("%s %s: %d, want %d", platform, tc.path, rec.Code, want)
			}
			if want == 200 {
				var payload struct {
					Packages []updater.DSMPackage `json:"packages"`
				}
				if json.Unmarshal(rec.Body.Bytes(), &payload) != nil || len(payload.Packages) != 1 || payload.Packages[0].Package != "SpaceMap" {
					t.Fatalf("bad response: %s", rec.Body.String())
				}
			}
		}
	}
}
