package scanner_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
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
		payload2[i] = byte((i*7 + 3) % 239)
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
		payload[i] = byte((i*17 + 11) % 251)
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

func TestHardlinkDuplicatesAtomicAndDBSync(t *testing.T) {
	tmpRoot := t.TempDir()
	dataDir := filepath.Join(tmpRoot, "_data")
	scanRoot := filepath.Join(tmpRoot, "hlshare")
	if err := os.MkdirAll(scanRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	const fileSize = 512 * 1024
	payload := make([]byte, fileSize)
	for i := range payload {
		payload[i] = byte((i*31 + 7) % 251)
	}

	// A 为独立保留文件；B1、B2 共享同一 inode B（验证多链 inode 只有最后一个被替换时才计入释放字节）
	fileA := filepath.Join(scanRoot, "file_a.bin")
	fileB1 := filepath.Join(scanRoot, "file_b1.bin")
	fileB2 := filepath.Join(scanRoot, "file_b2.bin")
	if err := os.WriteFile(fileA, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileB1, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(fileB1, fileB2); err != nil {
		t.Fatal(err)
	}

	// C1、C2 初始相同，但查重后模拟 C2 内容被外部修改，验证防误合并保护
	payloadC := make([]byte, 256*1024)
	for i := range payloadC {
		payloadC[i] = byte((i*19 + 3) % 239)
	}
	fileC1 := filepath.Join(scanRoot, "file_c1.bin")
	fileC2 := filepath.Join(scanRoot, "file_c2.bin")
	if err := os.WriteFile(fileC1, payloadC, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileC2, payloadC, 0o644); err != nil {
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
	report, err := scanner.FindDuplicates(context.Background(), database, scanID, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if report.GroupCount != 2 {
		t.Fatalf("expected 2 duplicate groups, got %d", report.GroupCount)
	}

	var hashAB string
	for _, g := range report.Groups {
		if g.Size == fileSize {
			hashAB = g.Hash
		}
	}

	// 1. 替换 B1 -> A：此时 B2 仍持有旧 inode B，savedBytes 必须为 0
	out1, err := scanner.HardlinkFile(context.Background(), database, scanID, fileA, fileB1, hashAB)
	if err != nil {
		t.Fatalf("HardlinkFile B1 failed: %v", err)
	}
	if out1.SavedBytes != 0 || out1.SkippedReason != "" {
		t.Fatalf("expected savedBytes=0 when old inode still has 2 links, got %+v", out1)
	}
	if err := database.UpdateHardlinkedFileInScans(fileB1, out1.OldInodeKey, out1.InodeKey); err != nil {
		t.Fatal(err)
	}

	// 2. 替换 B2 -> A：此时旧 inode B 最后一条链被移除，savedBytes 必须等于 fileSize，unique_size 降低且 hardlink_saved 增加
	recBefore, _ := database.GetScanByID(scanID)
	out2, err := scanner.HardlinkFile(context.Background(), database, scanID, fileA, fileB2, hashAB)
	if err != nil {
		t.Fatalf("HardlinkFile B2 failed: %v", err)
	}
	if out2.SavedBytes != fileSize {
		t.Fatalf("expected savedBytes=%d when last link removed, got %+v", fileSize, out2)
	}
	if err := database.UpdateHardlinkedFileInScans(fileB2, out2.OldInodeKey, out2.InodeKey); err != nil {
		t.Fatal(err)
	}

	// 验证磁盘上三个文件共享同一 inode
	infoA, _ := os.Lstat(fileA)
	infoB1, _ := os.Lstat(fileB1)
	infoB2, _ := os.Lstat(fileB2)
	stA := infoA.Sys().(*syscall.Stat_t)
	stB1 := infoB1.Sys().(*syscall.Stat_t)
	stB2 := infoB2.Sys().(*syscall.Stat_t)
	if stA.Ino != stB1.Ino || stA.Ino != stB2.Ino || stA.Nlink != 3 {
		t.Fatalf("expected A/B1/B2 share same inode with nlink=3, got A=%d(%d) B1=%d B2=%d", stA.Ino, stA.Nlink, stB1.Ino, stB2.Ino)
	}

	recAfter, _ := database.GetScanByID(scanID)
	if recAfter.TotalFiles != recBefore.TotalFiles || recAfter.TotalSize != recBefore.TotalSize {
		t.Fatalf("expected totalFiles and totalSize unchanged, before=%+v after=%+v", recBefore, recAfter)
	}
	if recAfter.UniqueSize != recBefore.UniqueSize-fileSize || recAfter.HardlinkSaved != recBefore.HardlinkSaved+fileSize {
		t.Fatalf("expected unique_size -%d and hardlink_saved +%d, before=%+v after=%+v", fileSize, fileSize, recBefore, recAfter)
	}

	// 3. 再次查重：A/B1/B2 组应不再作为重复组出现，只剩 C 组
	report2, err := scanner.FindDuplicates(context.Background(), database, scanID, 1024)
	if err != nil {
		t.Fatal(err)
	}
	if report2.GroupCount != 1 {
		t.Fatalf("expected only 1 remaining duplicate group (C), got %d", report2.GroupCount)
	}

	// 4. 重复对已硬链接的 B1 -> A 调用必须跳过
	outSkip, err := scanner.HardlinkFile(context.Background(), database, scanID, fileA, fileB1, hashAB)
	if err != nil || outSkip.SkippedReason == "" {
		t.Fatalf("expected skipped reason for already hardlinked file, got out=%+v err=%v", outSkip, err)
	}

	// 5. 篡改 C2 首字节后调用 HardlinkFile 必须拒绝且保持 C2 修改后的内容完好无损
	modified := append([]byte(nil), payloadC...)
	modified[0] ^= 0xFF
	if err := os.WriteFile(fileC2, modified, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.HardlinkFile(context.Background(), database, scanID, fileC1, fileC2, ""); err == nil {
		t.Fatalf("expected HardlinkFile to refuse modified target file")
	}
	gotC2, _ := os.ReadFile(fileC2)
	if gotC2[0] != modified[0] {
		t.Fatalf("expected modified C2 content preserved untouched")
	}
}

func TestHardlinkSafetyGuards(t *testing.T) {
	tmpRoot := t.TempDir()
	dataDir := filepath.Join(tmpRoot, "_data")
	scanRoot := filepath.Join(tmpRoot, "safe")
	if err := os.MkdirAll(scanRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. 中间字节篡改 + 伪造原始 mtime（首尾 64KB 完全一致！）必须被逐字节比对拦截
	const midSize = 512 * 1024
	midPayload := make([]byte, midSize)
	for i := range midPayload {
		midPayload[i] = byte((i*23 + 17) % 251)
	}
	m1 := filepath.Join(scanRoot, "m1.bin")
	m2 := filepath.Join(scanRoot, "m2.bin")
	if err := os.WriteFile(m1, midPayload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m2, midPayload, 0o644); err != nil {
		t.Fatal(err)
	}
	m2OrigInfo, _ := os.Lstat(m2)
	origMtime := m2OrigInfo.ModTime()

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
	rep, err := scanner.FindDuplicates(context.Background(), database, scanID, 1024)
	if err != nil || rep.GroupCount != 1 {
		t.Fatalf("expected 1 dup group, got %+v err=%v", rep, err)
	}

	midModified := append([]byte(nil), midPayload...)
	midOffset := midSize / 2
	midModified[midOffset] ^= 0xAA
	if err := os.WriteFile(m2, midModified, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(m2, origMtime, origMtime); err != nil {
		t.Fatal(err)
	}

	if _, err := scanner.HardlinkFile(context.Background(), database, scanID, m1, m2, rep.Groups[0].Hash); err == nil {
		t.Fatalf("expected HardlinkFile to refuse middle-byte tampered file even with identical mtime")
	}
	gotM2, _ := os.ReadFile(m2)
	if gotM2[midOffset] != midModified[midOffset] {
		t.Fatalf("expected middle-byte tampered m2 preserved intact")
	}

	// 2. 空文件跳过
	e1 := filepath.Join(scanRoot, "empty1.bin")
	e2 := filepath.Join(scanRoot, "empty2.bin")
	if err := os.WriteFile(e1, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e2, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	outEmpty, err := scanner.HardlinkFile(context.Background(), database, scanID, e1, e2, "")
	if err != nil || outEmpty.SkippedReason == "" {
		t.Fatalf("expected empty file skipped, got out=%+v err=%v", outEmpty, err)
	}

	// 3. 历史快照隔离：旧快照同路径但 inode_key 不同，UpdateHardlinkedFileInScans 不得修改旧快照
	oldScanID, err := database.CreateScan(scanRoot, time.Now().Add(-time.Hour).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := database.Conn().Exec(
		`INSERT INTO scan_files(scan_id, path, parent_path, name, ext, file_type, size, mtime, inode_key) VALUES(?,?,?,?,?,?,?,?,?)`,
		oldScanID, m2, scanRoot, "m2.bin", "bin", "other", midSize, origMtime.Unix(), "99999:88888",
	); err != nil {
		t.Fatal(err)
	}
	if err := database.UpdateHardlinkedFileInScans(m2, "111:222", "111:333"); err != nil {
		t.Fatal(err)
	}
	oldItem, err := database.GetScanFileByPath(oldScanID, m2)
	if err != nil || oldItem == nil || oldItem.InodeKey != "99999:88888" {
		t.Fatalf("expected unrelated historical scan inode untouched, got %+v err=%v", oldItem, err)
	}
}

func TestFastFullHashDeterminismAndCancel(t *testing.T) {
	tmpRoot := t.TempDir()
	dataDir := filepath.Join(tmpRoot, "_data")
	scanRoot := filepath.Join(tmpRoot, "b2tshare")
	if err := os.MkdirAll(scanRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	// 构造 > 9 MiB 文件，跨越多个 4 MiB 并发分块
	const sz = 9*1024*1024 + 12345
	buf := make([]byte, sz)
	for i := range buf {
		buf[i] = byte((i*19 + 3) % 251)
	}
	f1 := filepath.Join(scanRoot, "a.bin")
	f2 := filepath.Join(scanRoot, "b.bin")
	f3 := filepath.Join(scanRoot, "c_diff.bin")
	if err := os.WriteFile(f1, buf, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, buf, 0o644); err != nil {
		t.Fatal(err)
	}
	bufDiff := append([]byte(nil), buf...)
	bufDiff[5*1024*1024+777] ^= 0x01 // 修改第 2 个分块内的单字节
	if err := os.WriteFile(f3, bufDiff, 0o644); err != nil {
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

	rep, err := scanner.FindDuplicatesWithOptions(context.Background(), database, scanID, 1024, scanner.DuplicateModeFull, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.GroupCount != 1 || rep.DuplicateFiles != 2 {
		t.Fatalf("expected only a/b matched and c_diff excluded, got %+v", rep)
	}
	if !strings.HasPrefix(rep.Groups[0].Hash, "b2t:") || !scanner.IsFullContentHash(rep.Groups[0].Hash) {
		t.Fatalf("expected b2t: hash prefix, got %q", rep.Groups[0].Hash)
	}

	// 验证立即取消
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := scanner.FindDuplicatesWithOptions(ctx, database, scanID, 1024, scanner.DuplicateModeFull, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestDuplicateFastModeAndHardlinkAutoFullVerify(t *testing.T) {
	tmpRoot := t.TempDir()
	dataDir := filepath.Join(tmpRoot, "_data")
	scanRoot := filepath.Join(tmpRoot, "fastshare")
	if err := os.MkdirAll(scanRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	// 构造 2 MiB 真实重复对（a, b）与仅改写未采样区域的伪造对（x, y）
	const sz = 2 * 1024 * 1024
	buf := make([]byte, sz)
	for i := range buf {
		buf[i] = byte((i*41 + 9) % 253)
	}
	a := filepath.Join(scanRoot, "dup_a.bin")
	b := filepath.Join(scanRoot, "dup_b.bin")
	x := filepath.Join(scanRoot, "fake_x.bin")
	y := filepath.Join(scanRoot, "fake_y.bin")
	if err := os.WriteFile(a, buf, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, buf, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(x, buf, 0o644); err != nil {
		t.Fatal(err)
	}
	fakeBuf := append([]byte(nil), buf...)
	// 落在两个 64KB 采样点之间的未采样字节（16 点间距约 135KB，偏移 96KB 未必采样）
	fakeBuf[96*1024] ^= 0x55
	if err := os.WriteFile(y, fakeBuf, 0o644); err != nil {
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

	rep, err := scanner.FindDuplicatesWithOptions(context.Background(), database, scanID, 1024, scanner.DuplicateModeFast, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Mode != scanner.DuplicateModeFast || rep.GroupCount < 1 {
		t.Fatalf("expected fast mode duplicate group(s), got %+v", rep)
	}
	if !strings.HasPrefix(rep.Groups[0].Hash, "fast:") || !scanner.IsValidDuplicateHash(rep.Groups[0].Hash) {
		t.Fatalf("expected fast: prefix hash, got %q", rep.Groups[0].Hash)
	}

	// 即使传入 fast: 指纹，HardlinkFile 对 fake_x vs fake_y 也必须拒绝！
	if _, err := scanner.HardlinkFile(context.Background(), database, scanID, x, y, rep.Groups[0].Hash); err == nil {
		t.Fatalf("expected HardlinkFile to refuse non-identical pair even with fast: hash")
	}
	gotY, _ := os.ReadFile(y)
	if gotY[96*1024] != fakeBuf[96*1024] {
		t.Fatalf("expected fake_y untouched")
	}

	// 对真实重复对 dup_a vs dup_b 必须成功硬链接
	out, err := scanner.HardlinkFile(context.Background(), database, scanID, a, b, rep.Groups[0].Hash)
	if err != nil || out.SavedBytes != sz {
		t.Fatalf("expected hardlink success for genuine fast-matched pair, got out=%+v err=%v", out, err)
	}
}

func TestDuplicatePersistentCacheAndPartialOnCancel(t *testing.T) {
	tmpRoot := t.TempDir()
	dataDir := filepath.Join(tmpRoot, "_data")
	scanRoot := filepath.Join(tmpRoot, "cacheshare")
	if err := os.MkdirAll(scanRoot, 0o755); err != nil {
		t.Fatal(err)
	}

	// 两组文件：g1 较大先被处理；g2 较小在之后处理
	bigBuf := make([]byte, 2*1024*1024)
	smallBuf := make([]byte, 1*1024*1024)
	for i := range bigBuf {
		bigBuf[i] = byte((i*7 + 1) % 251)
	}
	for i := range smallBuf {
		smallBuf[i] = byte((i*11 + 5) % 239)
	}
	for _, pair := range []struct {
		name string
		data []byte
	}{
		{"g1_a.bin", bigBuf},
		{"g1_b.bin", bigBuf},
		{"g2_a.bin", smallBuf},
		{"g2_b.bin", smallBuf},
	} {
		if err := os.WriteFile(filepath.Join(scanRoot, pair.name), pair.data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	database, err := db.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()

	scanMgr := scanner.NewManager(database)
	scanID1, err := scanMgr.ScanSync(context.Background(), scanRoot, 16)
	if err != nil {
		t.Fatal(err)
	}

	// 1. 首次运行写入 file_hash_cache，确认在发现第 1 组后取消能返回 Partial 报告
	ctx, cancel := context.WithCancel(context.Background())
	partialRep, err := scanner.FindDuplicatesWithOptions(ctx, database, scanID1, 1024, scanner.DuplicateModeFull, func(p scanner.DuplicateProgress) {
		if p.Stage == "full_hash" && p.GroupsFound >= 1 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if partialRep == nil || !partialRep.Partial || partialRep.GroupCount < 1 {
		t.Fatalf("expected partial report preserving found group(s), got %+v", partialRep)
	}

	// 2. 新建第 2 次扫描快照，应直接命中跨扫描 file_hash_cache
	scanID2, err := scanMgr.ScanSync(context.Background(), scanRoot, 16)
	if err != nil {
		t.Fatal(err)
	}
	rep2, err := scanner.FindDuplicatesWithOptions(context.Background(), database, scanID2, 1024, scanner.DuplicateModeFull, nil)
	if err != nil || rep2.GroupCount != 2 {
		t.Fatalf("expected 2 groups on second scan, got %+v err=%v", rep2, err)
	}
	var cacheCount int
	_ = database.Conn().QueryRow(`SELECT COUNT(*) FROM file_hash_cache WHERE algo = 'b2t'`).Scan(&cacheCount)
	if cacheCount != 4 {
		t.Fatalf("expected 4 persistent b2t cache entries, got %d", cacheCount)
	}
}

func TestStaleHashesAndLargeHardlink(t *testing.T) {
	root := t.TempDir()
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	for _, p := range []string{a, b} {
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		err = f.Truncate(129 << 20)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	d, err := db.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	m := scanner.NewManager(d)
	ctx := context.Background()
	id, err := m.ScanSync(ctx, root, 10)
	if err != nil {
		t.Fatal(err)
	}
	report, err := scanner.FindDuplicates(ctx, d, id, 1)
	if err != nil || report.GroupCount != 1 {
		t.Fatalf("initial: %+v %v", report, err)
	}
	before, err := os.Stat(b)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	f, err := os.OpenFile(b, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteAt([]byte{1}, 1<<20)
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(b, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		checkID := id
		if i == 1 {
			checkID, err = m.ScanSync(ctx, root, 10)
			if err != nil {
				t.Fatal(err)
			}
		}
		got, err := scanner.FindDuplicates(ctx, d, checkID, 1)
		if err != nil || got.GroupCount != 0 {
			t.Errorf("stale cache scan %d: %+v %v", checkID, got, err)
		}
	}
	if _, err = scanner.HardlinkFile(ctx, d, id, a, b, report.Groups[0].Hash); err == nil {
		t.Error("merged different files")
	}
	after, err := os.Stat(b)
	if err != nil || !os.SameFile(before, after) {
		t.Error("target replaced")
	}
}

func TestWideDirectoryAcrossBatches(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "wide")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	const n = 2105
	for i := 0; i < n; i++ {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprint(i)), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(filepath.Join(dir, "0"), filepath.Join(root, "copy")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(root, filepath.Join(dir, "cycle")); err != nil {
		t.Fatal(err)
	}
	d, err := db.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	m := scanner.NewManager(d)
	id, err := m.ScanSync(context.Background(), root, 10)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := d.GetScanByID(id)
	if err != nil || rec.TotalFiles != n+1 || rec.TotalFolders != 1 || rec.TotalSize != n+1 || rec.UniqueSize != n || rec.HardlinkSaved != 1 || m.Status().SkippedSymlinks != 1 {
		t.Fatalf("summary: %+v %v", rec, err)
	}
	folders, _, err := d.GetDirectChildren(id, root, 10)
	if err != nil || len(folders) != 1 || folders[0].FileCount != n || folders[0].Size != n {
		t.Fatalf("folder totals: %+v %v", folders, err)
	}
}

func TestHardlinkCancelDuringComparison(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "source"), filepath.Join(dir, "copy")
	const size = 2 << 20
	for _, path := range []string{src, dst} {
		if err := os.WriteFile(path, make([]byte, size), 0600); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var done int64
	_, err := scanner.HardlinkFileWithProgress(ctx, nil, 0, src, dst, "", func(n int64) { done += n; cancel() })
	if !errors.Is(err, context.Canceled) || done <= 0 || done >= size {
		t.Fatalf("progress: %d err: %v", done, err)
	}
	a, _ := os.Stat(src)
	b, _ := os.Stat(dst)
	if os.SameFile(a, b) {
		t.Fatal("cancel replaced target")
	}
}
