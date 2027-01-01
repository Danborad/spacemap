package scanner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"spacemap/internal/config"
	"spacemap/internal/db"
)

const (
	dirBatchSize    = 256
	batchFlushSize  = 2000
	maxSkipSamples  = 8
	maxSkipLogLines = 20
)

// ProgressSnapshot 描述当前正在运行的扫描进度，用于状态查询与 SSE 推送。
type ProgressSnapshot struct {
	Running         bool          `json:"running"`
	ScanID          int64         `json:"scanId"`
	RootPath        string        `json:"rootPath"`
	CurrentPath     string        `json:"currentPath"`
	ScannedFiles    int64         `json:"scannedFiles"`
	ScannedFolders  int64         `json:"scannedFolders"`
	ScannedSize     int64         `json:"scannedSize"`
	UniqueSize      int64         `json:"uniqueSize"`
	HardlinkSaved   int64         `json:"hardlinkSaved"`
	SkippedDirs     int64         `json:"skippedDirs,omitempty"`
	PermDeniedDirs  int64         `json:"permDeniedDirs,omitempty"`
	SkippedSymlinks int64         `json:"skippedSymlinks,omitempty"`
	LargestFileSize int64         `json:"largestFileSize,omitempty"`
	TypeStats       []db.TypeStat `json:"typeStats,omitempty"`
	ElapsedMs       int64         `json:"elapsedMs"`
	Status          string        `json:"status"`
	Message         string        `json:"message,omitempty"`
}

// Manager 管理文件扫描生命周期、硬链接去重及 SSE 实时进度订阅。
type Manager struct {
	dsm      bool
	database *db.DB

	mu          sync.Mutex
	running     bool
	cancelFn    context.CancelFunc
	keepPartial atomic.Bool
	progress    ProgressSnapshot
	subscribers map[chan ProgressSnapshot]struct{}
}

// NewManager 创建扫描管理器。
func NewManager(database *db.DB) *Manager {
	return &Manager{
		dsm:         config.DetectPlatform() == config.PlatformDSM,
		database:    database,
		subscribers: make(map[chan ProgressSnapshot]struct{}),
	}
}

// IsRunning 返回当前是否有扫描任务正在执行。
func (m *Manager) IsRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running
}

// Status 返回最新的扫描进度快照。
func (m *Manager) Status() ProgressSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.progress
	if s.Running && s.ElapsedMs == 0 {
		// 由运行循环持续更新
	}
	return s
}

// Subscribe 订阅实时扫描进度事件流。
func (m *Manager) Subscribe() chan ProgressSnapshot {
	ch := make(chan ProgressSnapshot, 16)
	m.mu.Lock()
	m.subscribers[ch] = struct{}{}
	snap := m.progress
	m.mu.Unlock()
	ch <- snap
	return ch
}

// Unsubscribe 取消订阅进度流。
func (m *Manager) Unsubscribe(ch chan ProgressSnapshot) {
	m.mu.Lock()
	if _, ok := m.subscribers[ch]; ok {
		delete(m.subscribers, ch)
		close(ch)
	}
	m.mu.Unlock()
}

func (m *Manager) broadcast(snap ProgressSnapshot) {
	m.mu.Lock()
	m.progress = snap
	subs := make([]chan ProgressSnapshot, 0, len(m.subscribers))
	for ch := range m.subscribers {
		subs = append(subs, ch)
	}
	m.mu.Unlock()

	for _, ch := range subs {
		select {
		case ch <- snap:
		default:
			// 慢客户端跳过旧帧，防止阻塞扫描
		}
	}
}

// StartAsync 异步启动针对 rootPath 的全量扫描，返回创建的 scanID。
func (m *Manager) StartAsync(rootPath string, maxDepth int) (int64, error) {
	if maxDepth <= 0 {
		maxDepth = 64
	}
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return 0, errors.New("已有扫描任务正在运行，请等待完成或先取消")
	}
	ctx, cancel := context.WithCancel(context.Background())
	startedAt := time.Now()
	scanID, err := m.database.CreateScan(rootPath, startedAt.UnixMilli())
	if err != nil {
		cancel()
		m.mu.Unlock()
		return 0, fmt.Errorf("创建扫描记录失败: %w", err)
	}
	m.running = true
	m.cancelFn = cancel
	m.keepPartial.Store(false)
	m.progress = ProgressSnapshot{
		Running:     true,
		ScanID:      scanID,
		RootPath:    rootPath,
		CurrentPath: rootPath,
		Status:      "running",
	}
	m.mu.Unlock()

	m.broadcast(m.progress)
	go m.runScan(ctx, scanID, rootPath, maxDepth, startedAt)
	return scanID, nil
}

// ScanSync 同步执行一次扫描（适用于定时任务或单元测试）。
func (m *Manager) ScanSync(ctx context.Context, rootPath string, maxDepth int) (int64, error) {
	if maxDepth <= 0 {
		maxDepth = 64
	}
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return 0, errors.New("已有扫描任务正在运行")
	}
	scanCtx, cancel := context.WithCancel(ctx)
	startedAt := time.Now()
	scanID, err := m.database.CreateScan(rootPath, startedAt.UnixMilli())
	if err != nil {
		cancel()
		m.mu.Unlock()
		return 0, err
	}
	m.running = true
	m.cancelFn = cancel
	m.keepPartial.Store(false)
	m.progress = ProgressSnapshot{
		Running:     true,
		ScanID:      scanID,
		RootPath:    rootPath,
		CurrentPath: rootPath,
		Status:      "running",
	}
	m.mu.Unlock()

	m.broadcast(m.progress)
	err = m.runScan(scanCtx, scanID, rootPath, maxDepth, startedAt)
	return scanID, err
}

// Cancel 中止当前正在进行的扫描；keepPartial 为 true 时保留已扫描部分数据为部分快照。
func (m *Manager) Cancel(keepPartial bool) bool {
	m.mu.Lock()
	cancel := m.cancelFn
	running := m.running
	if running && cancel != nil {
		m.keepPartial.Store(keepPartial)
	}
	m.mu.Unlock()
	if running && cancel != nil {
		cancel()
		return true
	}
	return false
}

type scanAccumulator struct {
	scanID          int64
	rootPath        string
	maxDepth        int
	startedAt       time.Time
	seenInodes      map[string]struct{}
	folderBuf       []db.FolderItem
	fileBuf         []db.FileItem
	totalSize       int64
	uniqueSize      int64
	hardlinkSaved   int64
	totalFiles      int64
	totalFolders    int64
	skippedDirs     int64
	permDeniedDirs  int64
	skippedSymlinks int64
	skippedFiles    int64
	skipLogCount    int
	skippedSamples  []string
	largestFileSize int64
	typeSizes       map[string]int64
	typeCounts      map[string]int64
	currentPath     string
	lastBroadcast   time.Time
}

func (a *scanAccumulator) buildTypeStats() []db.TypeStat {
	if len(a.typeSizes) == 0 && len(a.typeCounts) == 0 {
		return nil
	}
	stats := make([]db.TypeStat, 0, len(a.typeCounts))
	for typ, cnt := range a.typeCounts {
		sz := a.typeSizes[typ]
		if sz > 0 || cnt > 0 {
			stats = append(stats, db.TypeStat{
				Type:  typ,
				Count: cnt,
				Size:  sz,
			})
		}
	}
	sort.Slice(stats, func(i, j int) bool {
		if stats[i].Size != stats[j].Size {
			return stats[i].Size > stats[j].Size
		}
		return stats[i].Type < stats[j].Type
	})
	return stats
}

func (a *scanAccumulator) addSkipSample(msg string) {
	if msg != "" && len(a.skippedSamples) < maxSkipSamples {
		a.skippedSamples = append(a.skippedSamples, msg)
	}
}

func (a *scanAccumulator) buildSkipSummary() string {
	if a.skippedDirs == 0 && a.skippedSymlinks == 0 && a.skippedFiles == 0 {
		return ""
	}
	var parts []string
	if a.permDeniedDirs > 0 {
		parts = append(parts, fmt.Sprintf("%d 个无权限目录", a.permDeniedDirs))
	}
	if otherDirs := a.skippedDirs - a.permDeniedDirs; otherDirs > 0 {
		parts = append(parts, fmt.Sprintf("%d 个不可读目录", otherDirs))
	}
	if a.skippedSymlinks > 0 {
		parts = append(parts, fmt.Sprintf("%d 个符号链接", a.skippedSymlinks))
	}
	if a.skippedFiles > 0 {
		parts = append(parts, fmt.Sprintf("%d 个不可读文件", a.skippedFiles))
	}
	msg := fmt.Sprintf("扫描已结束，但跳过了 %s", strings.Join(parts, "、"))
	if len(a.skippedSamples) > 0 {
		msg += fmt.Sprintf("（例如：%s）", strings.Join(a.skippedSamples, "；"))
	}
	if a.permDeniedDirs > 0 || a.skippedFiles > 0 {
		msg += "。若统计容量小于 NAS 文件管理显示值，请在文件管理中打开对应共享文件夹「属性 → 权限」，确认权限设置并勾选“应用到此文件夹、子文件夹及文件”。"
	} else {
		msg += "。"
	}
	return msg
}

func (m *Manager) runScan(ctx context.Context, scanID int64, rootPath string, maxDepth int, startedAt time.Time) error {
	defer func() {
		m.mu.Lock()
		m.running = false
		m.cancelFn = nil
		m.mu.Unlock()
	}()

	acc := &scanAccumulator{
		scanID:        scanID,
		rootPath:      rootPath,
		maxDepth:      maxDepth,
		startedAt:     startedAt,
		seenInodes:    make(map[string]struct{}),
		folderBuf:     make([]db.FolderItem, 0, batchFlushSize),
		fileBuf:       make([]db.FileItem, 0, batchFlushSize),
		typeSizes:     make(map[string]int64, 8),
		typeCounts:    make(map[string]int64, 8),
		currentPath:   rootPath,
		lastBroadcast: startedAt,
	}

	_, _, scanErr := m.walkDir(ctx, acc, rootPath, "", 0)

	keepPartial := errors.Is(scanErr, context.Canceled) && m.keepPartial.Load()
	if scanErr == nil || keepPartial {
		if flushErr := m.flushBuffers(acc); flushErr != nil {
			keepPartial = false
			scanErr = flushErr
		}
	}

	status := "completed"
	errMsg := ""
	if scanErr != nil {
		if keepPartial {
			status = "partial"
			errMsg = "用户取消扫描（已保留部分快照）"
			if skipMsg := acc.buildSkipSummary(); skipMsg != "" {
				errMsg += "；" + skipMsg
			}
		} else if errors.Is(scanErr, context.Canceled) {
			status = "cancelled"
			errMsg = "用户已取消扫描"
		} else {
			status = "failed"
			errMsg = scanErr.Error()
		}
	} else {
		errMsg = acc.buildSkipSummary()
	}

	if err := m.database.CompleteScan(
		scanID,
		rootPath,
		status,
		acc.totalSize,
		acc.uniqueSize,
		acc.hardlinkSaved,
		acc.totalFiles,
		acc.totalFolders,
		errMsg,
	); err != nil {
		status = "failed"
		scanErr = fmt.Errorf("保存扫描快照失败: %w", err)
		errMsg = scanErr.Error()
	}

	m.broadcast(ProgressSnapshot{
		Running:         false,
		ScanID:          scanID,
		RootPath:        rootPath,
		CurrentPath:     acc.currentPath,
		ScannedFiles:    acc.totalFiles,
		ScannedFolders:  acc.totalFolders,
		ScannedSize:     acc.totalSize,
		UniqueSize:      acc.uniqueSize,
		HardlinkSaved:   acc.hardlinkSaved,
		SkippedDirs:     acc.skippedDirs,
		PermDeniedDirs:  acc.permDeniedDirs,
		SkippedSymlinks: acc.skippedSymlinks,
		LargestFileSize: acc.largestFileSize,
		TypeStats:       acc.buildTypeStats(),
		ElapsedMs:       time.Since(startedAt).Milliseconds(),
		Status:          status,
		Message:         errMsg,
	})
	return scanErr
}

func (m *Manager) walkDir(ctx context.Context, acc *scanAccumulator, dirPath, parentPath string, depth int) (size int64, fileCount int64, err error) {
	if ctx.Err() != nil {
		return 0, 0, ctx.Err()
	}
	if depth > acc.maxDepth {
		return 0, 0, nil
	}

	acc.currentPath = dirPath
	m.maybeBroadcast(acc)

	recordReadError := func(readErr error) {
		acc.skippedDirs++
		if errors.Is(readErr, os.ErrPermission) {
			acc.permDeniedDirs++
			acc.addSkipSample(fmt.Sprintf("%s (无读取权限)", dirPath))
		} else {
			acc.addSkipSample(fmt.Sprintf("%s (%v)", dirPath, readErr))
		}
		if acc.skipLogCount < maxSkipLogLines {
			acc.skipLogCount++
			log.Printf("跳过无法读取目录 %s: %v", dirPath, readErr)
		}
	}
	dir, err := os.OpenFile(dirPath, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		recordReadError(err)
		return 0, 0, nil
	}

	defer dir.Close()
	var dirSize int64
	var dirFiles int64
	var directSubFolders int64
	var walkErr error

	// Read in filesystem order. Only one batch per active directory is retained.
	for walkErr == nil {
		if walkErr = ctx.Err(); walkErr != nil {
			break
		}
		entries, readErr := dir.ReadDir(dirBatchSize)
		for _, ent := range entries {
			if ctx.Err() != nil {
				walkErr = ctx.Err()
				break
			}
			name := ent.Name()
			if m.dsm && config.IsDSMMetadata(name) {
				continue
			}
			fullPath := filepath.Join(dirPath, name)
			typ := ent.Type()

			// 跳过符号链接，防止循环引用与跨目录重复计算
			if typ&os.ModeSymlink != 0 {
				acc.skippedSymlinks++
				acc.addSkipSample(fmt.Sprintf("%s (软链接已跳过)", fullPath))
				continue
			}

			// 若底层文件系统 d_type 明确为目录，直接递归
			if typ != 0 && ent.IsDir() {
				directSubFolders++
				acc.totalFolders++
				subSize, subFiles, subErr := m.walkDir(ctx, acc, fullPath, dirPath, depth+1)
				dirSize += subSize
				dirFiles += subFiles
				if subErr != nil {
					walkErr = subErr
					break
				}
				continue
			}

			// 兼容 d_type == DT_UNKNOWN (typ == 0) 或普通文件：统一 Lstat 判断真实类型
			info, statErr := os.Lstat(fullPath)
			if statErr != nil {
				acc.skippedFiles++
				if errors.Is(statErr, os.ErrPermission) {
					acc.addSkipSample(fmt.Sprintf("%s (无读取权限)", fullPath))
				}
				continue
			}
			if info.Mode()&os.ModeSymlink != 0 {
				acc.skippedSymlinks++
				acc.addSkipSample(fmt.Sprintf("%s (软链接已跳过)", fullPath))
				continue
			}
			if info.IsDir() {
				directSubFolders++
				acc.totalFolders++
				subSize, subFiles, subErr := m.walkDir(ctx, acc, fullPath, dirPath, depth+1)
				dirSize += subSize
				dirFiles += subFiles
				if subErr != nil {
					walkErr = subErr
					break
				}
				continue
			}
			if !info.Mode().IsRegular() {
				continue
			}

			fileSize := info.Size()
			inodeKey := ""
			isDuplicateLink := false
			if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
				inodeKey = fmt.Sprintf("%d:%d", st.Dev, st.Ino)
				if st.Nlink > 1 {
					if _, seen := acc.seenInodes[inodeKey]; seen {
						isDuplicateLink = true
					} else {
						acc.seenInodes[inodeKey] = struct{}{}
					}
				}
			}

			acc.totalFiles++
			acc.totalSize += fileSize
			if isDuplicateLink {
				acc.hardlinkSaved += fileSize
			} else {
				acc.uniqueSize += fileSize
			}

			dirSize += fileSize
			dirFiles++

			fileType := ClassifyFile(name)
			if fileSize > acc.largestFileSize {
				acc.largestFileSize = fileSize
			}
			acc.typeSizes[fileType] += fileSize
			acc.typeCounts[fileType]++

			ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")
			acc.fileBuf = append(acc.fileBuf, db.FileItem{
				Path:       fullPath,
				ParentPath: dirPath,
				Name:       name,
				Ext:        ext,
				FileType:   fileType,
				Size:       fileSize,
				Mtime:      info.ModTime().Unix(),
				InodeKey:   inodeKey,
			})

			if len(acc.fileBuf)+len(acc.folderBuf) >= batchFlushSize {
				if flushErr := m.flushBuffers(acc); flushErr != nil {
					return 0, 0, flushErr
				}
			}
			m.maybeBroadcast(acc)
		}

		if readErr != nil {
			if !errors.Is(readErr, io.EOF) {
				recordReadError(readErr)
			}
			break
		}
	}
	if walkErr != nil && !(errors.Is(walkErr, context.Canceled) && m.keepPartial.Load()) {
		return 0, 0, walkErr
	}

	if depth > 0 {
		acc.folderBuf = append(acc.folderBuf, db.FolderItem{
			Path:        dirPath,
			ParentPath:  parentPath,
			Name:        filepath.Base(dirPath),
			Depth:       depth,
			Size:        dirSize,
			FileCount:   dirFiles,
			FolderCount: directSubFolders,
		})
		if len(acc.fileBuf)+len(acc.folderBuf) >= batchFlushSize {
			if flushErr := m.flushBuffers(acc); flushErr != nil {
				return 0, 0, flushErr
			}
		}
	}

	return dirSize, dirFiles, walkErr
}

func (m *Manager) flushBuffers(acc *scanAccumulator) error {
	if len(acc.folderBuf) == 0 && len(acc.fileBuf) == 0 {
		return nil
	}
	err := m.database.InsertScanBatch(acc.scanID, acc.folderBuf, acc.fileBuf)
	acc.folderBuf = acc.folderBuf[:0]
	acc.fileBuf = acc.fileBuf[:0]
	return err
}

func (m *Manager) maybeBroadcast(acc *scanAccumulator) {
	now := time.Now()
	if now.Sub(acc.lastBroadcast) < 250*time.Millisecond {
		return
	}
	acc.lastBroadcast = now
	m.broadcast(ProgressSnapshot{
		Running:         true,
		ScanID:          acc.scanID,
		RootPath:        acc.rootPath,
		CurrentPath:     acc.currentPath,
		ScannedFiles:    acc.totalFiles,
		ScannedFolders:  acc.totalFolders,
		ScannedSize:     acc.totalSize,
		UniqueSize:      acc.uniqueSize,
		HardlinkSaved:   acc.hardlinkSaved,
		SkippedDirs:     acc.skippedDirs,
		PermDeniedDirs:  acc.permDeniedDirs,
		SkippedSymlinks: acc.skippedSymlinks,
		LargestFileSize: acc.largestFileSize,
		TypeStats:       acc.buildTypeStats(),
		ElapsedMs:       now.Sub(acc.startedAt).Milliseconds(),
		Status:          "running",
	})
}

// ClassifyFile 根据扩展名归类文件类型。
func ClassifyFile(filename string) string {
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".mp4", ".avi", ".mkv", ".mov", ".wmv", ".flv", ".webm", ".m4v", ".3gp", ".ts", ".mts", ".m2ts", ".rmvb", ".vob", ".iso":
		return "video"
	case ".mp3", ".wav", ".flac", ".aac", ".ogg", ".m4a", ".wma", ".aiff", ".ape", ".opus":
		return "audio"
	case ".jpg", ".jpeg", ".png", ".gif", ".bmp", ".svg", ".webp", ".tiff", ".tif", ".ico", ".heic", ".raw", ".cr2", ".nef", ".arw", ".psd":
		return "image"
	case ".pdf", ".doc", ".docx", ".txt", ".rtf", ".odt", ".md", ".wps", ".xls", ".xlsx", ".csv", ".ppt", ".pptx", ".epub", ".mobi":
		return "document"
	case ".zip", ".rar", ".7z", ".tar", ".gz", ".bz2", ".xz", ".zst", ".tgz", ".dmg":
		return "archive"
	case ".js", ".jsx", ".tsx", ".html", ".css", ".scss", ".py", ".go", ".rs", ".java", ".c", ".cpp", ".h", ".php", ".json", ".xml", ".yaml", ".yml", ".sql", ".sh":
		return "code"
	default:
		return "other"
	}
}
