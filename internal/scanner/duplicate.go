package scanner

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/blake2b"

	"spacemap/internal/db"
)

const (
	partialSampleSize        = 64 * 1024
	partialSamplePoints      = 5
	fastSamplePoints         = 16
	fullHashChunkSize        = 4 * 1024 * 1024
	duplicateProgressMinStep = 150 * time.Millisecond

	DuplicateModeFull = "full"
	DuplicateModeFast = "fast"

	hashAlgoPartial5 = "p5"
	hashAlgoFast16   = "fast16"
	hashAlgoFullB2T  = "b2t"

	hashPrefixPartial5 = "p5:"
	hashPrefixFast16   = "fast:"
	hashPrefixFullB2T  = "b2t:"
)

// NormalizeDuplicateMode 规范化查重模式（默认全量严格校验）。
func NormalizeDuplicateMode(mode string) string {
	if strings.EqualFold(strings.TrimSpace(mode), DuplicateModeFast) {
		return DuplicateModeFast
	}
	return DuplicateModeFull
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < 64; i++ {
		c := s[i]
		ok := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !ok {
			return false
		}
	}
	return true
}

// IsFullContentHash 判断是否为全量文件内容哈希（兼容旧版 64 位 SHA-256 与新版 b2t:<64-hex> BLAKE2b 树哈希）。
func IsFullContentHash(h string) bool {
	h = strings.TrimSpace(h)
	if strings.HasPrefix(h, hashPrefixFullB2T) {
		return isHex64(h[len(hashPrefixFullB2T):])
	}
	return isHex64(h)
}

// IsValidDuplicateHash 判断是否为合法查重指纹（全量哈希或 16 点快速采样指纹）。
func IsValidDuplicateHash(h string) bool {
	h = strings.TrimSpace(h)
	if IsFullContentHash(h) {
		return true
	}
	if strings.HasPrefix(h, hashPrefixFast16) {
		return isHex64(h[len(hashPrefixFast16):])
	}
	return false
}

// DuplicateGroup 表示一组相同内容的重复文件。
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
	Mode             string           `json:"mode"`
	Partial          bool             `json:"partial,omitempty"`
	SkippedFiles     int              `json:"skippedFiles,omitempty"`
	GroupCount       int              `json:"groupCount"`
	DuplicateFiles   int              `json:"duplicateFiles"`
	ReclaimableBytes int64            `json:"reclaimableBytes"`
	Groups           []DuplicateGroup `json:"groups"`
}

// DuplicateProgress 描述重复文件查重任务的实时进度与终态结果。
type DuplicateProgress struct {
	Running          bool             `json:"running"`
	ScanID           int64            `json:"scanId"`
	MinSize          int64            `json:"minSize"`
	Mode             string           `json:"mode"`
	Status           string           `json:"status"` // "idle" | "running" | "completed" | "cancelled" | "failed"
	Stage            string           `json:"stage"`  // "preparing" | "partial_hash" | "full_hash" | "aggregating" | "done"
	StageLabel       string           `json:"stageLabel"`
	SkippedFiles     int              `json:"skippedFiles,omitempty"`
	CandidateFiles   int              `json:"candidateFiles"`
	PartialDone      int              `json:"partialDone"`
	FullHashTotal    int              `json:"fullHashTotal"`
	FullHashDone     int              `json:"fullHashDone"`
	TotalBytes       int64            `json:"totalBytes"`
	ProcessedBytes   int64            `json:"processedBytes"`
	SpeedBytesPerSec int64            `json:"speedBytesPerSec"`
	EtaMs            int64            `json:"etaMs"`
	ProgressPct      float64          `json:"progressPct"`
	CurrentPath      string           `json:"currentPath"`
	GroupsFound      int              `json:"groupsFound"`
	ElapsedMs        int64            `json:"elapsedMs"`
	Message          string           `json:"message,omitempty"`
	Report           *DuplicateReport `json:"report,omitempty"`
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
			Mode:   DuplicateModeFull,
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

// ClearReport 在文件被删除或硬链接后清理缓存结果，避免返回陈旧的重复文件列表。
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

// StartAsync 以默认全量严格模式异步启动重复文件查重。
func (m *DuplicateManager) StartAsync(scanID int64, minSize int64) (DuplicateProgress, error) {
	return m.StartAsyncWithMode(scanID, minSize, DuplicateModeFull)
}

// StartAsyncWithMode 按指定模式（"full" 或 "fast"）异步启动重复文件查重任务。
func (m *DuplicateManager) StartAsyncWithMode(scanID int64, minSize int64, mode string) (DuplicateProgress, error) {
	if minSize < 1 {
		minSize = 1
	}
	normMode := NormalizeDuplicateMode(mode)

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
		Mode:        normMode,
		Status:      "running",
		Stage:       "preparing",
		StageLabel:  "正在准备查重...",
		ProgressPct: 0,
	}
	initial := m.progress
	m.mu.Unlock()

	go func() {
		report, err := FindDuplicatesWithOptions(ctx, m.database, scanID, minSize, normMode, func(p DuplicateProgress) {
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
		final.Mode = normMode
		final.ElapsedMs = time.Since(startedAt).Milliseconds()
		final.CurrentPath = ""
		final.SpeedBytesPerSec = 0
		final.EtaMs = 0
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
			if report != nil && report.GroupCount > 0 {
				final.GroupsFound = report.GroupCount
				final.Report = report
				final.Message = "已停止查重，已展示停止前找到的分组（已完成文件的哈希缓存已保留，下次查重自动跳过）"
			} else {
				final.Report = nil
				final.Message = "已停止重复文件扫描（已完成文件的哈希缓存已保留，下次查重将自动跳过）"
			}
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

// FindDuplicates 使用全量多核 BLAKE2b 严格模式查重并排除硬链接。
func FindDuplicates(ctx context.Context, database *db.DB, scanID int64, minSize int64) (*DuplicateReport, error) {
	return FindDuplicatesWithOptions(ctx, database, scanID, minSize, DuplicateModeFull, nil)
}

// FindDuplicatesWithProgress 以全量模式执行查重并按节流间隔回调实时进度。
func FindDuplicatesWithProgress(ctx context.Context, database *db.DB, scanID int64, minSize int64, onProgress func(DuplicateProgress)) (*DuplicateReport, error) {
	return FindDuplicatesWithOptions(ctx, database, scanID, minSize, DuplicateModeFull, onProgress)
}

// FindDuplicatesWithOptions 支持全量多核 BLAKE2b 校验（full）与 16 点极速采样校验（fast），
// 内置跨扫描持久哈希缓存与同 inode 去重，并在取消时保留已确认的部分重复组。
func FindDuplicatesWithOptions(ctx context.Context, database *db.DB, scanID int64, minSize int64, mode string, onProgress func(DuplicateProgress)) (*DuplicateReport, error) {
	if minSize < 1 {
		minSize = 1
	}
	normMode := NormalizeDuplicateMode(mode)

	startedAt := time.Now()
	lastEmit := time.Time{}
	prog := DuplicateProgress{
		Running:     true,
		ScanID:      scanID,
		MinSize:     minSize,
		Mode:        normMode,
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

	candidates, err := database.GetDuplicateSizeCandidates(ctx, scanID, minSize)
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// SQL 已按大小降序排列。直接引用连续区间，避免再复制和排序整份候选列表。
	var buckets [][]db.FileItem
	candidateFiles := 0
	for i := 0; i < len(candidates); {
		j := i + 1
		for j < len(candidates) && candidates[j].Size == candidates[i].Size {
			j++
		}
		list := candidates[i:j:j]
		if len(list) >= 2 && !allSameInode(list) {
			buckets = append(buckets, list)
			candidateFiles += len(list)
		}
		i = j
	}

	prog.CandidateFiles = candidateFiles
	if candidateFiles == 0 {
		return &DuplicateReport{
			ScanID:  scanID,
			MinSize: minSize,
			Mode:    normMode,
			Groups:  []DuplicateGroup{},
		}, nil
	}

	// 第一阶段：5 点局部指纹预筛（仅复用当前文件版本的缓存）
	prog.Stage = "partial_hash"
	prog.StageLabel = "阶段 1/2：5 点 320KB 指纹预筛"
	emit(true)

	reader := hashReader{database: database}

	var fullBuckets [][]db.FileItem
	var fullHashTotal int
	var totalBytes int64
	for _, bucket := range buckets {
		byPartial := make(map[string][]db.FileItem)
		for _, f := range bucket {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			prog.CurrentPath = f.Path
			emit(false)

			pHash, err := reader.hash(ctx, f, hashAlgoPartial5, nil)
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if err == nil {
				f.PartialHash = pHash
				byPartial[pHash] = append(byPartial[pHash], f)
			} else {
				prog.SkippedFiles++
			}
			prog.PartialDone++
			prog.ProgressPct = 20.0 * float64(prog.PartialDone) / float64(candidateFiles)
			emit(false)
		}
		// 不同大小的文件无需互相比较。每批只留下需要第二阶段复核的组。
		for _, list := range byPartial {
			if len(list) < 2 || allSameInode(list) {
				continue
			}
			fullBuckets = append(fullBuckets, list)
			fullHashTotal += len(list)
			amount := list[0].Size
			if normMode == DuplicateModeFast {
				amount = min(amount, fastSamplePoints*partialSampleSize)
			}
			totalBytes += int64(len(list)) * amount
		}
	}

	prog.FullHashTotal = fullHashTotal
	prog.TotalBytes = totalBytes

	stage2Start := time.Now()
	var diskReadBytes int64
	var cacheHitBytes int64

	updateStage2Metrics := func() {
		if fullHashTotal == 0 {
			prog.ProgressPct = 99.0
			prog.SpeedBytesPerSec = 0
			prog.EtaMs = 0
			return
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
		prog.ProgressPct = 20.0 + 79.0*ratio

		elapsedSec := time.Since(stage2Start).Seconds()
		if elapsedSec >= 0.3 && diskReadBytes > 0 {
			speed := int64(float64(diskReadBytes) / elapsedSec)
			prog.SpeedBytesPerSec = speed
			remain := totalBytes - cacheHitBytes - diskReadBytes
			if remain > 0 && speed > 0 {
				prog.EtaMs = (remain * 1000) / speed
			} else {
				prog.EtaMs = 0
			}
		}
	}

	// 第二阶段：全量多核 BLAKE2b 校验 或 极速 16 点采样校验
	byFull := make(map[string][]db.FileItem)
	countedGroups := make(map[string]bool)
	algo := hashAlgoFullB2T
	if normMode == DuplicateModeFast {
		algo = hashAlgoFast16
	}

	cancelResult := func() (*DuplicateReport, error) {
		if prog.GroupsFound > 0 {
			report := buildDuplicateReport(scanID, minSize, normMode, true, byFull)
			report.SkippedFiles = prog.SkippedFiles
			return report, ctx.Err()
		}
		return nil, ctx.Err()
	}

	if fullHashTotal > 0 {
		prog.Stage = "full_hash"
		if normMode == DuplicateModeFast {
			prog.StageLabel = "阶段 2/2：极速 16 点采样校验"
		} else {
			prog.StageLabel = "阶段 2/2：全量 BLAKE2b 多核校验"
		}
		updateStage2Metrics()
		emit(true)

		for _, bucket := range fullBuckets {
			for _, f := range bucket {
				if ctx.Err() != nil {
					return cancelResult()
				}
				prog.CurrentPath = f.Path
				emit(false)

				expectedAmt := f.Size
				if normMode == DuplicateModeFast && expectedAmt > fastSamplePoints*partialSampleSize {
					expectedAmt = fastSamplePoints * partialSampleSize
				}

				var fileRead int64
				fHash, err := reader.hash(ctx, f, algo, func(delta int64) {
					fileRead += delta
					diskReadBytes += delta
					prog.ProcessedBytes += delta
					updateStage2Metrics()
					emit(false)
				})
				if ctx.Err() != nil {
					return cancelResult()
				}
				// 命中缓存或跳过未读部分均计入进度，不计入实际读盘速度。
				if remain := expectedAmt - fileRead; remain > 0 {
					cacheHitBytes += remain
					prog.ProcessedBytes += remain
				}
				prog.FullHashDone++
				if err != nil {
					prog.SkippedFiles++
					updateStage2Metrics()
					emit(false)
					continue
				}
				if normMode == DuplicateModeFull {
					f.FullHash = fHash
				}
				byFull[fHash] = append(byFull[fHash], f)
				foundNew := false
				if !countedGroups[fHash] && len(byFull[fHash]) >= 2 && countDistinctPhysicalCopies(byFull[fHash]) >= 2 {
					countedGroups[fHash] = true
					prog.GroupsFound++
					foundNew = true
				}
				updateStage2Metrics()
				emit(foundNew)
			}
		}
	}

	prog.Stage = "aggregating"
	prog.StageLabel = "正在汇总重复文件分组..."
	prog.ProgressPct = 99.0
	prog.CurrentPath = ""
	prog.SpeedBytesPerSec = 0
	prog.EtaMs = 0
	emit(true)

	report := buildDuplicateReport(scanID, minSize, normMode, false, byFull)
	report.SkippedFiles = prog.SkippedFiles
	return report, nil
}

func buildDuplicateReport(scanID, minSize int64, mode string, partial bool, byFull map[string][]db.FileItem) *DuplicateReport {
	var groups []DuplicateGroup
	var totalReclaim int64
	var totalFiles int

	for fullHash, list := range byFull {
		if len(list) < 2 || allSameInode(list) {
			continue
		}
		distinctInodes := countDistinctPhysicalCopies(list)
		if distinctInodes < 2 {
			continue
		}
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
		Mode:             mode,
		Partial:          partial,
		GroupCount:       len(groups),
		DuplicateFiles:   totalFiles,
		ReclaimableBytes: totalReclaim,
		Groups:           groups,
	}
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

func sampleOffsets(size int64, points int) []int64 {
	if points <= 1 || size <= partialSampleSize {
		return []int64{0}
	}
	maxOff := size - partialSampleSize
	offsets := make([]int64, points)
	for i := 0; i < points; i++ {
		if i == points-1 {
			offsets[i] = maxOff
		} else {
			offsets[i] = (maxOff * int64(i)) / int64(points-1)
		}
	}
	return offsets
}

func computeSampledHash(ctx context.Context, f *os.File, expectedSize int64, points int, prefix string, buf []byte) (string, error) {
	h, _ := blake2b.New256(nil)
	var sizeBuf [8]byte
	binary.LittleEndian.PutUint64(sizeBuf[:], uint64(expectedSize))
	_, _ = h.Write(sizeBuf[:])

	if expectedSize <= int64(points)*partialSampleSize {
		for {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			n, rErr := f.Read(buf)
			if n > 0 {
				_, _ = h.Write(buf[:n])
			}
			if rErr == io.EOF {
				break
			}
			if rErr != nil {
				return "", rErr
			}
		}
		return prefix + hex.EncodeToString(h.Sum(nil)), nil
	}

	offsets := sampleOffsets(expectedSize, points)
	for _, off := range offsets {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if _, err := f.Seek(off, io.SeekStart); err != nil {
			return "", err
		}
		if _, err := io.ReadFull(f, buf); err != nil {
			return "", err
		}
		_, _ = h.Write(buf)
	}
	return prefix + hex.EncodeToString(h.Sum(nil)), nil
}
