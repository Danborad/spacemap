package server

import (
	"context"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"spacemap/internal/config"
	"spacemap/internal/scanner"
)

type linkResult struct {
	Linked     []scanner.HardlinkLinkedItem  `json:"linked"`
	Failed     []scanner.HardlinkFailedItem  `json:"failed"`
	Skipped    []scanner.HardlinkSkippedItem `json:"skipped"`
	SavedBytes int64                         `json:"savedBytes"`
}

type linkProgress struct {
	ID            string `json:"id"`
	ScanID        int64  `json:"scanId"`
	Running       bool   `json:"running"`
	Stopping      bool   `json:"stopping"`
	Cancelled     bool   `json:"cancelled"`
	Total         int    `json:"total"`
	Linked        int    `json:"linked"`
	Failed        int    `json:"failed"`
	Skipped       int    `json:"skipped"`
	SavedBytes    int64  `json:"savedBytes"`
	Current       string `json:"current"`
	TotalBytes    int64  `json:"totalBytes"`
	VerifiedBytes int64  `json:"verifiedBytes"`
	// Includes the unverified remainder of skipped/failed targets for ETA only.
	ProcessedBytes int64       `json:"processedBytes"`
	ElapsedMs      int64       `json:"elapsedMs"`
	Result         *linkResult `json:"result,omitempty"`
}

type linkTracker struct {
	mu       sync.Mutex
	progress linkProgress
	started  time.Time
	cancel   context.CancelFunc
	done     chan struct{}
}

func (t *linkTracker) snapshot(id string) linkProgress {
	t.mu.Lock()
	defer t.mu.Unlock()
	p := t.progress
	if p.Running {
		p.ElapsedMs = time.Since(t.started).Milliseconds()
	}
	// Only return the potentially large, immutable result to a matching poll.
	if id != p.ID {
		p.Result = nil
	}
	return p
}

func (s *Server) handleLinkStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSONOk(w, s.links.snapshot(r.URL.Query().Get("id")))
}

func (s *Server) handleLinkCancel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID string `json:"id"`
	}
	if decodeJSONBody(r, &req) != nil || req.ID == "" {
		writeJSONError(w, 400, "缺少任务 ID")
		return
	}
	t := &s.links
	t.mu.Lock()
	ok := t.progress.Running && req.ID == t.progress.ID
	if ok {
		t.progress.Stopping = true
		t.cancel()
	}
	t.mu.Unlock()
	if !ok {
		writeJSONError(w, 409, "该硬链接任务已结束")
		return
	}
	writeJSONOk(w, map[string]bool{"stopping": true})
}

// StopHardlinks waits for an in-flight atomic replacement and its DB update.
func (s *Server) StopHardlinks(ctx context.Context) {
	t := &s.links
	t.mu.Lock()
	if !t.progress.Running {
		t.mu.Unlock()
		return
	}
	t.cancel()
	done := t.done
	t.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (s *Server) handleHardlinkFiles(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ScanID int64                          `json:"scanId"`
		Groups []scanner.HardlinkGroupRequest `json:"groups"`
	}
	err := decodeJSONBody(r, &body)
	total := 0
	for _, g := range body.Groups {
		total += len(g.Targets)
	}
	if err != nil || body.ScanID <= 0 || total == 0 {
		writeJSONError(w, 400, "请提供要创建硬链接的重复文件分组")
		return
	}
	if !s.beginFileOperation(w) {
		return
	}
	if (s.scanMgr != nil && s.scanMgr.IsRunning()) || (s.dupMgr != nil && s.dupMgr.IsRunning()) {
		s.fileOpMu.Unlock()
		writeJSONError(w, 409, "当前正在执行扫描或查重任务，请等待完成后再执行硬链接")
		return
	}
	// Preserve request cancellation for legacy synchronous clients. Background
	// jobs survive reloads and are cancelled explicitly by their own ID.
	async := strings.HasSuffix(r.URL.Path, "/start")
	parent := r.Context()
	if async {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	now := time.Now()
	p := linkProgress{ID: strconv.FormatInt(now.UnixNano(), 10), ScanID: body.ScanID, Total: total, Running: true}
	t := &s.links
	t.mu.Lock()
	t.progress, t.started, t.cancel, t.done = p, now, cancel, make(chan struct{})
	t.mu.Unlock()
	run := func() *linkResult {
		defer s.fileOpMu.Unlock()
		defer cancel()
		return s.runHardlinks(ctx, body.ScanID, body.Groups)
	}
	if async {
		go run()
		writeJSONOk(w, p)
		return
	}
	writeJSONOk(w, run())
}

func (s *Server) runHardlinks(ctx context.Context, scanID int64, groups []scanner.HardlinkGroupRequest) *linkResult {
	t := &s.links
	saved := s.savedPathStrings()
	result := &linkResult{Linked: []scanner.HardlinkLinkedItem{}, Skipped: []scanner.HardlinkSkippedItem{}, Failed: []scanner.HardlinkFailedItem{}}
	sources := make(map[string]bool)
	seen := make(map[string]bool)
	type sourceInfo struct {
		path, problem string
		size          int64
	}
	sourcesByGroup := make([]sourceInfo, len(groups))
	var totalBytes int64
	for i, g := range groups {
		if ctx.Err() != nil {
			break
		}
		src := &sourcesByGroup[i]
		if !scanner.IsValidDuplicateHash(strings.TrimSpace(g.Hash)) {
			src.problem = "缺少有效的查重指纹，请先完成查重后再硬链接"
		} else if err := rejectLeafSymlink(g.Source); err != nil {
			src.problem = "源路径安全检查未通过: " + err.Error()
		} else if path, info, err := s.cfg.ResolveAuthorizedPath(g.Source, saved, false, true); err != nil {
			src.problem = "源文件路径校验失败: " + err.Error()
		} else {
			src.path, src.size = path, info.Size()
			sources[path] = true
			totalBytes += src.size * int64(len(g.Targets))
		}
	}
	t.mu.Lock()
	t.progress.TotalBytes = totalBytes
	t.mu.Unlock()
	compared := func(n int64) {
		t.mu.Lock()
		t.progress.VerifiedBytes += n
		t.progress.ProcessedBytes += n
		t.mu.Unlock()
	}
	var finishedBytes int64
	for i, g := range groups {
		src := sourcesByGroup[i]
		for _, raw := range g.Targets {
			if ctx.Err() != nil {
				break
			}
			fail := func(msg string) {
				result.Failed = append(result.Failed, scanner.HardlinkFailedItem{Path: raw, Error: msg})
			}
			skip := func(msg string) {
				result.Skipped = append(result.Skipped, scanner.HardlinkSkippedItem{Path: raw, Reason: msg})
			}
			if src.problem != "" {
				fail(src.problem)
			} else if err := rejectLeafSymlink(raw); err != nil {
				fail(err.Error())
			} else if target, _, err := s.cfg.ResolveAuthorizedPath(raw, saved, false, true); err != nil {
				fail(err.Error())
			} else if seen[target] {
				skip("重复请求已跳过")
			} else if sources[target] {
				skip("该文件在本批操作中被作为保留源文件，已跳过")
			} else if !config.IsPathWritable(filepath.Dir(target)) {
				fail("目标目录为只读状态或当前用户无写入权限")
			} else {
				// A large batch can span hours. Re-check the source at the point of use.
				path, info, err := s.cfg.ResolveAuthorizedPath(g.Source, saved, false, true)
				if err != nil || path != src.path || info.Size() != src.size || rejectLeafSymlink(g.Source) != nil {
					fail("保留文件已变化或不可访问，请重新查重")
				} else {
					t.mu.Lock()
					t.progress.Current = target
					t.mu.Unlock()
					outcome, err := scanner.HardlinkFileWithProgress(ctx, s.database, scanID, src.path, target, strings.TrimSpace(g.Hash), compared)
					if err != nil {
						if ctx.Err() != nil {
							break
						}
						fail(err.Error())
					} else {
						seen[target] = true
						if outcome.SkippedReason != "" {
							skip(outcome.SkippedReason)
						} else {
							_ = s.database.UpdateHardlinkedFileInScans(target, outcome.OldInodeKey, outcome.InodeKey)
							result.Linked = append(result.Linked, scanner.HardlinkLinkedItem{Source: src.path, Target: target, Size: outcome.Size, InodeKey: outcome.InodeKey})
							result.SavedBytes += outcome.SavedBytes
						}
					}
				}
			}
			finishedBytes += src.size
			t.mu.Lock()
			p := &t.progress
			p.Current = ""
			p.ProcessedBytes = finishedBytes
			p.Linked, p.Failed, p.Skipped, p.SavedBytes = len(result.Linked), len(result.Failed), len(result.Skipped), result.SavedBytes
			t.mu.Unlock()
		}
	}
	if len(result.Linked) > 0 && s.dupMgr != nil {
		s.dupMgr.ClearReport()
	}
	t.mu.Lock()
	p := &t.progress
	p.Cancelled = ctx.Err() != nil && p.Linked+p.Failed+p.Skipped < p.Total
	p.Running, p.Stopping, p.Current = false, false, ""
	p.ElapsedMs = time.Since(t.started).Milliseconds()
	p.Result = result
	close(t.done)
	t.mu.Unlock()
	return result
}
