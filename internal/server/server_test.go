package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
		payload[i] = byte((i * 29 + 5) % 253)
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
		Version:  "2.5.0",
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

	// 1. 启动异步查重
	startReq := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/scans/%d/duplicates/start", scanID), bytes.NewBufferString(`{"minSize":1024}`))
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
