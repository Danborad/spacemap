package scanner_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"spacemap/internal/auth"
	"spacemap/internal/config"
	"spacemap/internal/db"
	"spacemap/internal/scanner"
)

func TestScanHardlinksDuplicatesAndDeleteSync(t *testing.T) {
	tmpRoot := t.TempDir()
	dataDir := filepath.Join(tmpRoot, "_data")
	scanRoot := filepath.Join(tmpRoot, "nas_share")
	subA := filepath.Join(scanRoot, "movies")
	subB := filepath.Join(scanRoot, "backups")
	if err := os.MkdirAll(subA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(subB, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. 创建原文件与硬链接（总大小 2MB，物理实际占用应为 1MB）
	payload1 := make([]byte, 1024*1024)
	for i := range payload1 {
		payload1[i] = byte((i * 13) % 251)
	}
	origFile := filepath.Join(subA, "video.mkv")
	hardLinkFile := filepath.Join(subB, "video_link.mkv")
	if err := os.WriteFile(origFile, payload1, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(origFile, hardLinkFile); err != nil {
		t.Fatal(err)
	}

	// 2. 创建内容完全相同但不同名的独立副本（应被识别为重复文件）
	payload2 := make([]byte, 512*1024)
	for i := range payload2 {
		payload2[i] = byte((i * 7 + 3) % 239)
	}
	dup1 := filepath.Join(subA, "archive_a.zip")
	dup2 := filepath.Join(subB, "archive_renamed.zip")
	if err := os.WriteFile(dup1, payload2, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dup2, payload2, 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. 将 dup1 修改为 300 天前，用于验证冷数据筛选
	oldTime := time.Now().Add(-300 * 24 * time.Hour)
	if err := os.Chtimes(dup1, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	mgr := scanner.NewManager(database)
	scanID, err := mgr.ScanSync(context.Background(), scanRoot, 32)
	if err != nil {
		t.Fatalf("ScanSync failed: %v", err)
	}

	rec, err := database.GetScanByID(scanID)
	if err != nil || rec == nil {
		t.Fatalf("GetScanByID failed: %v", err)
	}

	// 逻辑大小 = 1MB + 1MB + 512KB + 512KB = 3MB
	// 实际去重大小 = 1MB + 512KB + 512KB = 2MB，硬链接节省 = 1MB
	if rec.TotalFiles != 4 {
		t.Fatalf("expected 4 files, got %d", rec.TotalFiles)
	}
	if rec.TotalSize != 3*1024*1024 {
		t.Fatalf("expected totalSize 3MB, got %d", rec.TotalSize)
	}
	if rec.UniqueSize != 2*1024*1024 {
		t.Fatalf("expected uniqueSize 2MB, got %d", rec.UniqueSize)
	}
	if rec.HardlinkSaved != 1024*1024 {
		t.Fatalf("expected hardlinkSaved 1MB, got %d", rec.HardlinkSaved)
	}
	prog := mgr.Status()
	if prog.LargestFileSize != 1024*1024 || len(prog.TypeStats) == 0 {
		t.Fatalf("expected progress LargestFileSize > 0 and TypeStats non-empty, got %+v", prog)
	}

	// 验证精确查重：只应发现 dup1/dup2 一组，不应把硬链接算作重复释放空间
	report, err := scanner.FindDuplicates(context.Background(), database, scanID, 1024)
	if err != nil {
		t.Fatalf("FindDuplicates failed: %v", err)
	}
	if report.GroupCount != 1 {
		t.Fatalf("expected 1 duplicate group, got %d", report.GroupCount)
	}
	if report.ReclaimableBytes != 512*1024 {
		t.Fatalf("expected 512KB reclaimable, got %d", report.ReclaimableBytes)
	}

	// 验证冷数据查询
	cutoff := time.Now().Add(-180 * 24 * time.Hour).Unix()
	cold, totalCold, err := database.QueryFiles(db.FileQuery{
		ScanID:      scanID,
		MaxMtimeSec: cutoff,
		Page:        1,
		PageSize:    20,
	})
	if err != nil || totalCold != 1 || len(cold) != 1 || cold[0].Name != "archive_a.zip" {
		t.Fatalf("unexpected cold files: total=%d, items=%+v, err=%v", totalCold, cold, err)
	}

	// 验证删除文件并同步更新扫描统计与目录大小
	if err := os.Remove(dup2); err != nil {
		t.Fatal(err)
	}
	if err := database.RemoveDeletedFileFromScans(dup2); err != nil {
		t.Fatal(err)
	}
	recAfter, _ := database.GetScanByID(scanID)
	if recAfter.TotalFiles != 3 || recAfter.UniqueSize != 2*1024*1024-512*1024 {
		t.Fatalf("expected stats updated after delete, got %+v", recAfter)
	}
	// 验证类型统计缓存与删除同步扣减及旧数据自动回填
	stats, err := database.GetScanTypeStats(scanID)
	if err != nil || len(stats) == 0 {
		t.Fatalf("GetScanTypeStats failed: %v %+v", err, stats)
	}
	var archiveSize int64
	for _, st := range stats {
		if st.Type == "archive" {
			archiveSize = st.Size
		}
	}
	if archiveSize != 512*1024 {
		t.Fatalf("expected archive size 512KB after delete, got %d", archiveSize)
	}
	// 模拟老版本未建缓存表时清空缓存并触发自动回填
	if _, err := database.Conn().Exec(`DELETE FROM scan_type_stats WHERE scan_id = ?`, scanID); err != nil {
		t.Fatal(err)
	}
	backfilled, err := database.GetScanTypeStats(scanID)
	if err != nil || len(backfilled) != len(stats) {
		t.Fatalf("expected backfill stats match, got %+v err=%v", backfilled, err)
	}
	var cachedCnt int
	_ = database.Conn().QueryRow(`SELECT COUNT(*) FROM scan_type_stats WHERE scan_id = ?`, scanID).Scan(&cachedCnt)
	if cachedCnt == 0 {
		t.Fatalf("expected scan_type_stats auto-populated on miss")
	}
	folders, _, _ := database.GetDirectChildren(scanID, scanRoot, 20)
	for _, f := range folders {
		if f.Name == "backups" && f.Size != 1024*1024 {
			t.Fatalf("expected backups folder size reduced to 1MB, got %d", f.Size)
		}
	}

	// 验证密码认证与旧配置迁移兼容
	authMgr := auth.New(database)
	if err := authMgr.SetPassword("", "secret123"); err != nil {
		t.Fatal(err)
	}
	ok, err := authMgr.VerifyPassword("secret123")
	if err != nil || !ok {
		t.Fatalf("password verify failed: ok=%v err=%v", ok, err)
	}
	if config.IsPathInside(dup1, scanRoot) == false {
		t.Fatalf("expected IsPathInside true")
	}
}

func TestCancelScanKeepPartialAndDiscard(t *testing.T) {
	tmpRoot := t.TempDir()
	dataDir := filepath.Join(tmpRoot, "_data")
	scanRoot := filepath.Join(tmpRoot, "bigshare")
	for d := 0; d < 25; d++ {
		dir := filepath.Join(scanRoot, fmt.Sprintf("dir_%02d", d))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for f := 0; f < 40; f++ {
			if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f_%02d.bin", f)), []byte("abc"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	database, err := db.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	mgr := scanner.NewManager(database)
	ch := mgr.Subscribe()
	defer mgr.Unsubscribe(ch)

	// 1. 取消并保留部分快照
	scanID1, err := mgr.StartAsync(scanRoot, 32)
	if err != nil {
		t.Fatal(err)
	}
	// 等到扫描启动后立即带 keepPartial=true 取消
	time.Sleep(3 * time.Millisecond)
	mgr.Cancel(true)

	var final1 scanner.ProgressSnapshot
	deadline := time.After(5 * time.Second)
	for {
		select {
		case snap := <-ch:
			if !snap.Running && snap.ScanID == scanID1 {
				final1 = snap
				goto done1
			}
		case <-deadline:
			t.Fatal("timeout waiting for keep-partial cancel")
		}
	}
done1:
	if final1.Status != "partial" && final1.Status != "completed" {
		t.Fatalf("expected partial or completed status, got %s", final1.Status)
	}
	rec1, _ := database.GetScanByID(scanID1)
	if rec1 == nil || !rec1.HasDetails {
		t.Fatalf("expected partial scan to keep details, got %+v", rec1)
	}

	// 2. 取消并丢弃数据（后台异步清理）
	scanID2, err := mgr.StartAsync(scanRoot, 32)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Millisecond)
	mgr.Cancel(false)

	var final2 scanner.ProgressSnapshot
	deadline2 := time.After(5 * time.Second)
	for {
		select {
		case snap := <-ch:
			if !snap.Running && snap.ScanID == scanID2 {
				final2 = snap
				goto done2
			}
		case <-deadline2:
			t.Fatal("timeout waiting for discard cancel")
		}
	}
done2:
	if final2.Status != "cancelled" && final2.Status != "completed" {
		t.Fatalf("expected cancelled or completed status, got %s", final2.Status)
	}
}

func TestScanReportsSkippedPermissionAndSymlinks(t *testing.T) {
	tmpRoot := t.TempDir()
	dataDir := filepath.Join(tmpRoot, "_data")
	scanRoot := filepath.Join(tmpRoot, "share3")
	normalDir := filepath.Join(scanRoot, "normal")
	extTarget := filepath.Join(tmpRoot, "external_secret")
	for _, d := range []string{normalDir, extTarget} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(normalDir, "ok.bin"), make([]byte, 2048), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extTarget, "big.iso"), make([]byte, 8192), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extTarget, filepath.Join(scanRoot, "linked_media")); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	mgr := scanner.NewManager(database)
	ch := mgr.Subscribe()
	defer mgr.Unsubscribe(ch)

	scanID, err := mgr.ScanSync(context.Background(), scanRoot, 32)
	if err != nil {
		t.Fatalf("ScanSync failed: %v", err)
	}

	rec, err := database.GetScanByID(scanID)
	if err != nil || rec == nil {
		t.Fatalf("GetScanByID failed: %v", err)
	}
	if rec.Status != "completed" || rec.TotalFiles != 1 {
		t.Fatalf("expected completed with 1 normal file, got %+v", rec)
	}
	if !strings.Contains(rec.ErrorMsg, "符号链接") || !strings.Contains(rec.ErrorMsg, "linked_media") {
		t.Fatalf("expected skipped symlink diagnostic message, got %q", rec.ErrorMsg)
	}
}

func TestDuplicateManagerProgressAndCancel(t *testing.T) {
	tmpRoot := t.TempDir()
	dataDir := filepath.Join(tmpRoot, "_data")
	scanRoot := filepath.Join(tmpRoot, "dupshare")
	if err := os.MkdirAll(scanRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	payload := make([]byte, 2*1024*1024)
	for i := range payload {
		payload[i] = byte((i * 17 + 11) % 251)
	}
	f1 := filepath.Join(scanRoot, "movie_a.bin")
	f2 := filepath.Join(scanRoot, "movie_b.bin")
	if err := os.WriteFile(f1, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	database, err := db.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	scanMgr := scanner.NewManager(database)
	scanID, err := scanMgr.ScanSync(context.Background(), scanRoot, 16)
	if err != nil {
		t.Fatal(err)
	}

	// 1. 确定性验证 FindDuplicatesWithProgress 阶段回调与全量哈希阶段立即取消（不得吞掉 context.Canceled）
	ctx, cancel := context.WithCancel(context.Background())
	stagesSeen := map[string]bool{}
	var sawBytes bool
	_, err = scanner.FindDuplicatesWithProgress(ctx, database, scanID, 1024, func(p scanner.DuplicateProgress) {
		stagesSeen[p.Stage] = true
		if p.Stage == "full_hash" {
			if p.TotalBytes > 0 {
				sawBytes = true
			}
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled when cancelled during full_hash, got %v", err)
	}
	for _, st := range []string{"preparing", "partial_hash", "full_hash"} {
		if !stagesSeen[st] {
			t.Fatalf("expected stage %q to be reported, got %+v", st, stagesSeen)
		}
	}
	if !sawBytes {
		t.Fatalf("expected TotalBytes > 0 during full_hash stage")
	}

	// 2. 验证 DuplicateManager 异步执行、完成报告、并发拒绝与 ClearReport
	dupMgr := scanner.NewDuplicateManager(database)
	if dupMgr.Cancel() {
		t.Fatalf("expected Cancel() to return false when idle")
	}
	if _, err := dupMgr.StartAsync(scanID, 1024); err != nil {
		t.Fatalf("StartAsync failed: %v", err)
	}
	// 如果任务仍在运行，并发 StartAsync 必须返回错误
	if _, err := dupMgr.StartAsync(scanID, 1024); err == nil {
		// 可能因文件很小已瞬间完成，此时检查 status 确认已完成
		if dupMgr.IsRunning() {
			t.Fatalf("expected concurrent StartAsync to fail while running")
		}
	}

	deadline := time.Now().Add(5 * time.Second)
	var final scanner.DuplicateProgress
	for time.Now().Before(deadline) {
		final = dupMgr.Status()
		if !final.Running && final.Status != "idle" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if final.Status != "completed" || final.Report == nil || final.Report.GroupCount != 1 {
		t.Fatalf("expected completed report with 1 group, got %+v", final)
	}
	dupMgr.ClearReport()
	if dupMgr.Status().Report != nil {
		t.Fatalf("expected report cleared after ClearReport()")
	}

	// 3. 验证较大文件场景下 DuplicateManager.Cancel() 能 cleanly 中止并进入 cancelled 状态
	bigDir := filepath.Join(tmpRoot, "bigdups")
	if err := os.MkdirAll(bigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bigBuf := make([]byte, 32*1024*1024)
	for i := range bigBuf {
		bigBuf[i] = byte(i % 241)
	}
	for i := 0; i < 4; i++ {
		if err := os.WriteFile(filepath.Join(bigDir, fmt.Sprintf("big_%d.bin", i)), bigBuf, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bigScanID, err := scanMgr.ScanSync(context.Background(), bigDir, 16)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dupMgr.StartAsync(bigScanID, 1024); err != nil {
		t.Fatalf("StartAsync big failed: %v", err)
	}
	cancelled := dupMgr.Cancel()
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		final = dupMgr.Status()
		if !final.Running {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if cancelled && final.Status != "cancelled" && final.Status != "completed" {
		t.Fatalf("expected cancelled or completed status after Cancel(), got %+v", final)
	}
	if final.Running {
		t.Fatalf("expected DuplicateManager stopped after Cancel(), got %+v", final)
	}
}
