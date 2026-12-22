package scanner

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"sort"
	"sync"
	"time"

	"spacemap/internal/db"
)

const (
	partialSampleSize        = 64 * 1024
	duplicateProgressMinStep = 150 * time.Millisecond
)

// DuplicateGroup 表示一组完全相同内容的重复文件。
type DuplicateGroup struct {
	Hash             string        `json:"hash"`
	Size             int64         `json:"size"`
	Count            int           `json:"count"`
	ReclaimableBytes int64         `json:"reclaimableBytes"`
	Files            []db.FileItem `json:"files"`
}

// DuplicateReport 汇总重复文件检测结果。
type DuplicateReport struct {
	ScanID           int64            `json:"scanId"`
	MinSize          int64            `json:"minSize"`
	GroupCount       int              `json:"groupCount"`
	DuplicateFiles   int              `json:"duplicateFiles"`
	ReclaimableBytes int64            `json:"reclaimableBytes"`
	Groups           []DuplicateGroup `json:"groups"`
}

// DuplicateProgress 描述重复文件查重任务的实时进度与终态结果。
type DuplicateProgress struct {
	Running        bool             `json:"running"`
	ScanID         int64            `json:"scanId"`
	MinSize        int64            `json:"minSize"`
	Status         string           `json:"status"` // "idle" | "running" | "completed" | "cancelled" | "failed"
	Stage          string           `json:"stage"`  // "preparing" | "partial_hash" | "full_hash" | "aggregating" | "done"
	StageLabel     string           `json:"stageLabel"`
	CandidateFiles int              `json:"candidateFiles"`
	PartialDone    int              `json:"partialDone"`
	FullHashTotal  int              `json:"fullHashTotal"`
	FullHashDone   int              `json:"fullHashDone"`
	TotalBytes     int64            `json:"totalBytes"`
	ProcessedBytes int64            `json:"processedBytes"`
	ProgressPct    float64          `json:"progressPct"`
	CurrentPath    string           `json:"currentPath"`
	GroupsFound    int              `json:"groupsFound"`
	ElapsedMs      int64            `json:"elapsedMs"`
	Message        string           `json:"message,omitempty"`
	Report         *DuplicateReport `json:"report,omitempty"`
}

// DuplicateManager 管理异步可取消的重复文件查重生命周期与实时进度。
type DuplicateManager struct {
	database  *db.DB
	mu        sync.Mutex
	running   bool
	cancelFn  context.CancelFunc
	startedAt time.Time
	progress  DuplicateProgress
}

// NewDuplicateManager 创建重复文件查重管理器。
func NewDuplicateManager(database *db.DB) *DuplicateManager {
	return &DuplicateManager{
		database: database,
		progress: DuplicateProgress{
			Status: "idle",
		},
	}
}

// IsRunning 返回当前是否有查重任务正在运行。
func (m *DuplicateManager) IsRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running
}

// Status 返回最新的查重进度快照。
func (m *DuplicateManager) Status() DuplicateProgress {
	m.mu.Lock()
	defer m.mu.Unlock()
	snap := m.progress
	if m.running {
		snap.ElapsedMs = time.Since(m.startedAt).Milliseconds()
	}
	return snap
}

// ClearReport 在文件被删除后清理缓存结果，避免返回陈旧的重复文件列表。
func (m *DuplicateManager) ClearReport() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.running {
		m.progress.Report = nil
	}
}

// Cancel 中止当前正在进行的查重任务。
func (m *DuplicateManager) Cancel() bool {
	m.mu.Lock()
	if !m.running || m.cancelFn == nil {
		m.mu.Unlock()
		return false
	}
	m.progress.StageLabel = "正在停止查重..."
	cancel := m.cancelFn
	m.mu.Unlock()
	cancel()
	return true
}

// StartAsync 异步启动针对 scanID 的重复文件查重任务。
func (m *DuplicateManager) StartAsync(scanID int64, minSize int64) (DuplicateProgress, error) {
	if minSize < 1 {
		minSize = 1
	}
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return DuplicateProgress{}, errors.New("已有重复文件查重任务正在运行，请等待完成或先停止")
	}
	ctx, cancel := context.WithCancel(context.Background())
	startedAt := time.Now()
	m.running = true
	m.cancelFn = cancel
	m.startedAt = startedAt
	m.progress = DuplicateProgress{
		Running:     true,
		ScanID:      scanID,
		MinSize:     minSize,
		Status:      "running",
		Stage:       "preparing",
		StageLabel:  "正在准备查重...",
		ProgressPct: 0,
	}
	initial := m.progress
	m.mu.Unlock()

	go func() {
		report, err := FindDuplicatesWithProgress(ctx, m.database, scanID, minSize, func(p DuplicateProgress) {
			m.mu.Lock()
			if m.running {
				if ctx.Err() != nil {
					p.StageLabel = "正在停止查重..."
				}
				p.Running = true
				p.Status = "running"
				p.ElapsedMs = time.Since(startedAt).Milliseconds()
				m.progress = p
			}
			m.mu.Unlock()
		})

		m.mu.Lock()
		m.running = false
		m.cancelFn = nil
		final := m.progress
		final.Running = false
		final.ScanID = scanID
		final.MinSize = minSize
		final.ElapsedMs = time.Since(startedAt).Milliseconds()
		final.CurrentPath = ""
		final.Stage = "done"

		switch {
		case err == nil:
			final.Status = "completed"
			final.StageLabel = "查重完成"
			final.ProgressPct = 100
			final.GroupsFound = report.GroupCount
			final.Report = report
			final.Message = ""
		case errors.Is(err, context.Canceled):
			final.Status = "cancelled"
			final.StageLabel = "已停止查重"
			final.Report = nil
			final.Message = "已停止重复文件扫描（已完成文件的哈希缓存已保留，下次查重将自动跳过）"
		default:
			final.Status = "failed"
			final.StageLabel = "查重失败"
			final.Report = nil
			final.Message = err.Error()
		}
		m.progress = final
		m.mu.Unlock()
	}()

	return initial, nil
}

// FindDuplicates 使用三阶段策略精确查重（大小预筛 -> 首尾 64KB 哈希 -> 全量 SHA-256），
// 并且自动排除共享相同 inode 的硬链接（因为硬链接不额外占用空间）。
func FindDuplicates(ctx context.Context, database *db.DB, scanID int64, minSize int64) (*DuplicateReport, error) {
	return FindDuplicatesWithProgress(ctx, database, scanID, minSize, nil)
}

// FindDuplicatesWithProgress 在三阶段精确查重过程中按节流间隔回调实时进度，并在取消时立即返回 context.Canceled。
func FindDuplicatesWithProgress(ctx context.Context, database *db.DB, scanID int64, minSize int64, onProgress func(DuplicateProgress)) (*DuplicateReport, error) {
	if minSize < 1 {
		minSize = 1
	}

	startedAt := time.Now()
	lastEmit := time.Time{}
	prog := DuplicateProgress{
		Running:     true,
		ScanID:      scanID,
		MinSize:     minSize,
		Status:      "running",
		Stage:       "preparing",
		StageLabel:  "正在筛选同大小候选文件...",
		ProgressPct: 0,
	}

	emit := func(force bool) {
		if onProgress == nil {
			return
		}
		now := time.Now()
		if !force && !lastEmit.IsZero() && now.Sub(lastEmit) < duplicateProgressMinStep {
			return
		}
		lastEmit = now
		snap := prog
		snap.ElapsedMs = now.Sub(startedAt).Milliseconds()
		onProgress(snap)
	}

	emit(true)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	candidates, err := database.GetDuplicateSizeCandidates(scanID, minSize)
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// 按文件大小分桶，并排除单桶不足 2 个或全部指向同一 inode（硬链接）的桶
	bySize := make(map[int64][]db.FileItem)
	for _, f := range candidates {
		bySize[f.Size] = append(bySize[f.Size], f)
	}

	type sizeBucket struct {
		size  int64
		files []db.FileItem
	}
	var buckets []sizeBucket
	candidateFiles := 0
	for size, list := range bySize {
		if len(list) < 2 || allSameInode(list) {
			continue
		}
		buckets = append(buckets, sizeBucket{size: size, files: list})
		candidateFiles += len(list)
	}
	sort.Slice(buckets, func(i, j int) bool {
		return buckets[i].size > buckets[j].size
	})

	prog.CandidateFiles = candidateFiles
	if candidateFiles == 0 {
		return &DuplicateReport{
			ScanID:  scanID,
			MinSize: minSize,
			Groups:  []DuplicateGroup{},
		}, nil
	}

	// 第一阶段：计算局部指纹（大小 + 首尾 64KB）
	prog.Stage = "partial_hash"
	prog.StageLabel = "阶段 1/2：首尾 64KB 指纹预筛"
	emit(true)

	byPartial := make(map[string][]db.FileItem)
	for _, b := range buckets {
		for _, f := range b.files {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			prog.CurrentPath = f.Path
			emit(false)

			pHash := f.PartialHash
			if pHash == "" {
				h, err := computePartialHash(f.Path, b.size)
				if err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					prog.PartialDone++
					prog.ProgressPct = 30.0 * float64(prog.PartialDone) / float64(candidateFiles)
					emit(false)
					continue // 文件可能已被外部移动或无权限
				}
				pHash = h
				f.PartialHash = pHash
				_ = database.UpdateFileHashes(f.ID, f.PartialHash, f.FullHash)
			}
			byPartial[pHash] = append(byPartial[pHash], f)
			prog.PartialDone++
			prog.ProgressPct = 30.0 * float64(prog.PartialDone) / float64(candidateFiles)
			emit(false)
		}
	}

	// 汇总需要进入全量 SHA-256 阶段的文件桶
	var fullBuckets []sizeBucket
	var fullHashTotal int
	var totalBytes int64
	for _, list := range byPartial {
		if len(list) < 2 || allSameInode(list) {
			continue
		}
		fullBuckets = append(fullBuckets, sizeBucket{size: list[0].Size, files: list})
		fullHashTotal += len(list)
		for _, f := range list {
			totalBytes += f.Size
		}
	}
	sort.Slice(fullBuckets, func(i, j int) bool {
		return fullBuckets[i].size > fullBuckets[j].size
	})

	prog.FullHashTotal = fullHashTotal
	prog.TotalBytes = totalBytes

	calcFullPct := func() float64 {
		if fullHashTotal == 0 {
			return 99.0
		}
		ratio := 0.0
		if totalBytes > 0 {
			ratio = float64(prog.ProcessedBytes) / float64(totalBytes)
		} else {
			ratio = float64(prog.FullHashDone) / float64(fullHashTotal)
		}
		if ratio < 0 {
			ratio = 0
		}
		if ratio > 1 {
			ratio = 1
		}
		return 30.0 + 69.0*ratio
	}

	// 第二阶段：对局部指纹碰撞的文件计算全量 SHA-256
	byFull := make(map[string][]db.FileItem)
	countedGroups := make(map[string]bool)

	if fullHashTotal > 0 {
		prog.Stage = "full_hash"
		prog.StageLabel = "阶段 2/2：全量 SHA-256 校验"
		prog.ProgressPct = calcFullPct()
		emit(true)

		for _, b := range fullBuckets {
			for _, f := range b.files {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				prog.CurrentPath = f.Path
				emit(false)

				fHash := f.FullHash
				if fHash != "" {
					prog.ProcessedBytes += f.Size
					prog.FullHashDone++
				} else {
					var fileRead int64
					h, err := computeFullHashWithProgress(ctx, f.Path, func(delta int64) {
						fileRead += delta
						prog.ProcessedBytes += delta
						prog.ProgressPct = calcFullPct()
						emit(false)
					})
					if err != nil {
						if ctx.Err() != nil {
							return nil, ctx.Err()
						}
						if remain := f.Size - fileRead; remain > 0 {
							prog.ProcessedBytes += remain
						}
						prog.FullHashDone++
						prog.ProgressPct = calcFullPct()
						emit(false)
						continue
					}
					if remain := f.Size - fileRead; remain > 0 {
						prog.ProcessedBytes += remain
					}
					fHash = h
					f.FullHash = fHash
					_ = database.UpdateFileHashes(f.ID, f.PartialHash, f.FullHash)
					prog.FullHashDone++
				}

				byFull[fHash] = append(byFull[fHash], f)
				if !countedGroups[fHash] && len(byFull[fHash]) >= 2 && countDistinctPhysicalCopies(byFull[fHash]) >= 2 {
					countedGroups[fHash] = true
					prog.GroupsFound++
				}
				prog.ProgressPct = calcFullPct()
				emit(false)
			}
		}
	}

	// 第三阶段：整理重复组并排除单组内仅由同一 inode 构成的情况
	prog.Stage = "aggregating"
	prog.StageLabel = "正在汇总重复文件分组..."
	prog.ProgressPct = 99.0
	prog.CurrentPath = ""
	emit(true)

	var groups []DuplicateGroup
	var totalReclaim int64
	var totalFiles int

	for fullHash, list := range byFull {
		if len(list) < 2 || allSameInode(list) {
			continue
		}
		// 统计组内不重复的 inode 数量，用于准确估算可释放空间
		distinctInodes := countDistinctPhysicalCopies(list)
		if distinctInodes < 2 {
			continue
		}
		// 按修改时间从旧到新排，方便前端决定保留最旧或最新
		sort.Slice(list, func(i, j int) bool {
			if list[i].Mtime == list[j].Mtime {
				return list[i].Path < list[j].Path
			}
			return list[i].Mtime < list[j].Mtime
		})
		reclaimable := int64(distinctInodes-1) * list[0].Size
		totalReclaim += reclaimable
		totalFiles += len(list)
		groups = append(groups, DuplicateGroup{
			Hash:             fullHash,
			Size:             list[0].Size,
			Count:            len(list),
			ReclaimableBytes: reclaimable,
			Files:            list,
		})
	}

	sort.Slice(groups, func(i, j int) bool {
		if groups[i].ReclaimableBytes == groups[j].ReclaimableBytes {
			return groups[i].Size > groups[j].Size
		}
		return groups[i].ReclaimableBytes > groups[j].ReclaimableBytes
	})

	if groups == nil {
		groups = []DuplicateGroup{}
	}

	return &DuplicateReport{
		ScanID:           scanID,
		MinSize:          minSize,
		GroupCount:       len(groups),
		DuplicateFiles:   totalFiles,
		ReclaimableBytes: totalReclaim,
		Groups:           groups,
	}, nil
}

func allSameInode(list []db.FileItem) bool {
	if len(list) < 2 {
		return true
	}
	first := list[0].InodeKey
	if first == "" {
		return false
	}
	for _, it := range list[1:] {
		if it.InodeKey == "" || it.InodeKey != first {
			return false
		}
	}
	return true
}

func countDistinctPhysicalCopies(list []db.FileItem) int {
	seen := make(map[string]struct{})
	count := 0
	for _, it := range list {
		if it.InodeKey == "" {
			count++
			continue
		}
		if _, ok := seen[it.InodeKey]; !ok {
			seen[it.InodeKey] = struct{}{}
			count++
		}
	}
	return count
}

func computePartialHash(filePath string, expectedSize int64) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	actualSize := info.Size()
	if actualSize != expectedSize {
		expectedSize = actualSize
	}

	h := sha256.New()
	var sizeBuf [8]byte
	binary.LittleEndian.PutUint64(sizeBuf[:], uint64(expectedSize))
	_, _ = h.Write(sizeBuf[:])

	buf := make([]byte, partialSampleSize)
	if expectedSize <= partialSampleSize*2 {
		if _, err := io.CopyBuffer(h, f, buf); err != nil {
			return "", err
		}
		return hex.EncodeToString(h.Sum(nil)), nil
	}

	if _, err := io.ReadFull(f, buf); err != nil {
		return "", err
	}
	_, _ = h.Write(buf)

	if _, err := f.Seek(expectedSize-partialSampleSize, io.SeekStart); err != nil {
		return "", err
	}
	if _, err := io.ReadFull(f, buf); err != nil {
		return "", err
	}
	_, _ = h.Write(buf)
	return hex.EncodeToString(h.Sum(nil)), nil
}

func computeFullHashWithProgress(ctx context.Context, filePath string, onChunk func(delta int64)) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	buf := make([]byte, 256*1024)
	for {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		n, err := f.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
			if onChunk != nil {
				onChunk(int64(n))
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
