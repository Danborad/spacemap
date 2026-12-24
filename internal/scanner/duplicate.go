package scanner

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"runtime"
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
				final.Message = "已停止查重，已展示停止前确认的重复文件（已完成文件的哈希缓存已保留，下次查重自动跳过）"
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

	candidates, err := database.GetDuplicateSizeCandidates(scanID, minSize)
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// 按文件大小分桶，排除单桶不足 2 个或全部指向同一 inode 的桶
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
			Mode:    normMode,
			Groups:  []DuplicateGroup{},
		}, nil
	}

	// 第一阶段：5 点 320KB 局部指纹预筛（优先复用缓存与同 inode 结果）
	prog.Stage = "partial_hash"
	prog.StageLabel = "阶段 1/2：5 点 320KB 指纹预筛"
	emit(true)

	inodePartial := make(map[string]string)
	byPartial := make(map[string][]db.FileItem)

	for _, b := range buckets {
		for _, f := range b.files {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			prog.CurrentPath = f.Path
			emit(false)

			pHash := ""
			if strings.HasPrefix(f.PartialHash, hashPrefixPartial5) {
				pHash = f.PartialHash
			}
			if pHash == "" && f.InodeKey != "" {
				if cached, ok := inodePartial[f.InodeKey]; ok {
					pHash = cached
				} else if dbCached, _ := database.GetCachedFileHash(f.InodeKey, f.Size, f.Mtime, hashAlgoPartial5); dbCached != "" {
					pHash = dbCached
					inodePartial[f.InodeKey] = dbCached
				}
			}
			if pHash == "" {
				h, err := computePartialHash(f.Path, b.size)
				if err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					prog.PartialDone++
					prog.ProgressPct = 20.0 * float64(prog.PartialDone) / float64(candidateFiles)
					emit(false)
					continue
				}
				pHash = h
				if f.InodeKey != "" {
					inodePartial[f.InodeKey] = pHash
					_ = database.SaveCachedFileHash(f.InodeKey, f.Size, f.Mtime, hashAlgoPartial5, pHash)
				}
				if pHash != f.PartialHash {
					f.PartialHash = pHash
					_ = database.UpdateFileHashes(f.ID, f.PartialHash, f.FullHash)
				}
			} else if pHash != f.PartialHash {
				f.PartialHash = pHash
				_ = database.UpdateFileHashes(f.ID, f.PartialHash, f.FullHash)
			}

			byPartial[pHash] = append(byPartial[pHash], f)
			prog.PartialDone++
			prog.ProgressPct = 20.0 * float64(prog.PartialDone) / float64(candidateFiles)
			emit(false)
		}
	}

	// 汇总需要进入第二阶段的文件桶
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
			if normMode == DuplicateModeFast {
				sampleAmt := f.Size
				if sampleAmt > fastSamplePoints*partialSampleSize {
					sampleAmt = fastSamplePoints * partialSampleSize
				}
				totalBytes += sampleAmt
			} else {
				totalBytes += f.Size
			}
		}
	}
	sort.Slice(fullBuckets, func(i, j int) bool {
		return fullBuckets[i].size > fullBuckets[j].size
	})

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
	inodeFull := make(map[string]string)

	cancelResult := func() (*DuplicateReport, error) {
		if prog.GroupsFound > 0 {
			return buildDuplicateReport(scanID, minSize, normMode, true, byFull), ctx.Err()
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

		for _, b := range fullBuckets {
			for _, f := range b.files {
				if ctx.Err() != nil {
					return cancelResult()
				}
				prog.CurrentPath = f.Path
				emit(false)

				expectedAmt := f.Size
				if normMode == DuplicateModeFast && expectedAmt > fastSamplePoints*partialSampleSize {
					expectedAmt = fastSamplePoints * partialSampleSize
				}

				fHash := ""
				if normMode == DuplicateModeFull {
					if strings.HasPrefix(f.FullHash, hashPrefixFullB2T) && IsFullContentHash(f.FullHash) {
						fHash = f.FullHash
					}
					if fHash == "" && f.InodeKey != "" {
						if cached, ok := inodeFull[f.InodeKey]; ok {
							fHash = cached
						} else if dbCached, _ := database.GetCachedFileHash(f.InodeKey, f.Size, f.Mtime, hashAlgoFullB2T); IsFullContentHash(dbCached) {
							fHash = dbCached
							inodeFull[f.InodeKey] = dbCached
						}
					}
				} else {
					if f.InodeKey != "" {
						if cached, ok := inodeFull[f.InodeKey]; ok {
							fHash = cached
						} else if dbCached, _ := database.GetCachedFileHash(f.InodeKey, f.Size, f.Mtime, hashAlgoFast16); strings.HasPrefix(dbCached, hashPrefixFast16) {
							fHash = dbCached
							inodeFull[f.InodeKey] = dbCached
						}
					}
				}

				if fHash != "" {
					cacheHitBytes += expectedAmt
					prog.ProcessedBytes += expectedAmt
					prog.FullHashDone++
					if normMode == DuplicateModeFull && fHash != f.FullHash {
						f.FullHash = fHash
						_ = database.UpdateFileHashes(f.ID, f.PartialHash, f.FullHash)
					}
				} else {
					var fileRead int64
					var h string
					var hashErr error
					if normMode == DuplicateModeFast {
						h, hashErr = computeFastSampleHash(ctx, f.Path, f.Size)
						if hashErr == nil {
							fileRead = expectedAmt
							diskReadBytes += expectedAmt
							prog.ProcessedBytes += expectedAmt
						}
					} else {
						h, hashErr = computeFastFullHash(ctx, f.Path, func(delta int64) {
							fileRead += delta
							diskReadBytes += delta
							prog.ProcessedBytes += delta
							updateStage2Metrics()
							emit(false)
						})
					}
					if hashErr != nil {
						if ctx.Err() != nil {
							return cancelResult()
						}
						if remain := expectedAmt - fileRead; remain > 0 {
							cacheHitBytes += remain
							prog.ProcessedBytes += remain
						}
						prog.FullHashDone++
						updateStage2Metrics()
						emit(false)
						continue
					}
					if remain := expectedAmt - fileRead; remain > 0 {
						cacheHitBytes += remain
						prog.ProcessedBytes += remain
					}
					fHash = h
					if normMode == DuplicateModeFast {
						if f.InodeKey != "" {
							inodeFull[f.InodeKey] = fHash
							_ = database.SaveCachedFileHash(f.InodeKey, f.Size, f.Mtime, hashAlgoFast16, fHash)
						}
					} else {
						if f.InodeKey != "" {
							inodeFull[f.InodeKey] = fHash
							_ = database.SaveCachedFileHash(f.InodeKey, f.Size, f.Mtime, hashAlgoFullB2T, fHash)
						}
						f.FullHash = fHash
						_ = database.UpdateFileHashes(f.ID, f.PartialHash, f.FullHash)
					}
					prog.FullHashDone++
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

	return buildDuplicateReport(scanID, minSize, normMode, false, byFull), nil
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

func computeSampledHash(ctx context.Context, filePath string, expectedSize int64, points int, prefix string) (string, error) {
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

	h, _ := blake2b.New256(nil)
	var sizeBuf [8]byte
	binary.LittleEndian.PutUint64(sizeBuf[:], uint64(expectedSize))
	_, _ = h.Write(sizeBuf[:])

	buf := make([]byte, partialSampleSize)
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

func computePartialHash(filePath string, expectedSize int64) (string, error) {
	return computeSampledHash(context.Background(), filePath, expectedSize, partialSamplePoints, hashPrefixPartial5)
}

func computeFastSampleHash(ctx context.Context, filePath string, expectedSize int64) (string, error) {
	return computeSampledHash(ctx, filePath, expectedSize, fastSamplePoints, hashPrefixFast16)
}

// computeFastFullHash 使用 4 MiB 顺序大块读取 + 最多 4 核并行 BLAKE2b-256 树哈希计算全文件唯一摘要。
// 顺序单流读盘避免机械硬盘寻道抖动，多核流水线重叠哈希计算与磁盘 I/O，有界缓冲池内存上限 ~24 MiB。
func computeFastFullHash(ctx context.Context, filePath string, onChunk func(delta int64)) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	workers := runtime.NumCPU()
	if workers > 4 {
		workers = 4
	}
	if workers < 1 {
		workers = 1
	}

	type hashJob struct {
		seq  int
		data []byte
		n    int
	}
	type hashRes struct {
		seq    int
		digest [32]byte
	}

	poolSize := workers + 2
	freeBufs := make(chan []byte, poolSize)
	for i := 0; i < poolSize; i++ {
		freeBufs <- make([]byte, fullHashChunkSize)
	}

	jobs := make(chan hashJob, poolSize)
	results := make(chan hashRes, poolSize)

	workerCtx, cancelWorkers := context.WithCancel(ctx)
	defer cancelWorkers()

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobs {
				sum := blake2b.Sum256(job.data[:job.n])
				freeBufs <- job.data
				select {
				case results <- hashRes{seq: job.seq, digest: sum}:
				case <-workerCtx.Done():
					return
				}
			}
		}()
	}

	// 单独协程按序收集 worker 输出，防止结果通道满死锁
	var digests [][32]byte
	var resMu sync.Mutex
	resDone := make(chan struct{})
	go func() {
		defer close(resDone)
		for r := range results {
			resMu.Lock()
			if r.seq >= len(digests) {
				grown := make([][32]byte, r.seq+1)
				copy(grown, digests)
				digests = grown
			}
			digests[r.seq] = r.digest
			resMu.Unlock()
		}
	}()

	var totalRead int64
	var seq int
	var readErr error

	for {
		if ctx.Err() != nil {
			readErr = ctx.Err()
			break
		}
		var buf []byte
		select {
		case buf = <-freeBufs:
		case <-ctx.Done():
			readErr = ctx.Err()
		}
		if readErr != nil {
			break
		}

		n, err := io.ReadFull(f, buf)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			freeBufs <- buf
			readErr = err
			break
		}
		if n > 0 {
			totalRead += int64(n)
			if onChunk != nil {
				onChunk(int64(n))
			}
			select {
			case jobs <- hashJob{seq: seq, data: buf, n: n}:
				seq++
			case <-ctx.Done():
				freeBufs <- buf
				readErr = ctx.Err()
			}
			if readErr != nil {
				break
			}
		} else {
			freeBufs <- buf
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			break
		}
	}

	close(jobs)
	if readErr != nil {
		cancelWorkers()
	}
	wg.Wait()
	close(results)
	<-resDone

	if readErr != nil {
		return "", readErr
	}

	root, _ := blake2b.New256(nil)
	var sizeBuf [8]byte
	binary.LittleEndian.PutUint64(sizeBuf[:], uint64(totalRead))
	_, _ = root.Write(sizeBuf[:])
	for i := 0; i < seq; i++ {
		_, _ = root.Write(digests[i][:])
	}
	return hashPrefixFullB2T + hex.EncodeToString(root.Sum(nil)), nil
}
