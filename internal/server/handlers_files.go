package server

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"spacemap/internal/config"
	"spacemap/internal/db"
	"spacemap/internal/scanner"
)

func (s *Server) handleFileDetails(w http.ResponseWriter, r *http.Request) {
	filePath := strings.TrimSpace(r.URL.Query().Get("path"))
	resolved, info, err := s.cfg.ResolveAuthorizedPath(filePath, s.savedPathStrings(), false, true)
	if err != nil {
		writeJSONError(w, http.StatusForbidden, err.Error())
		return
	}

	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(resolved)), ".")
	mimeType := mime.TypeByExtension("." + ext)
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}

	writeJSONOk(w, map[string]any{
		"name":     filepath.Base(resolved),
		"path":     resolved,
		"size":     info.Size(),
		"type":     scanner.ClassifyFile(resolved),
		"ext":      ext,
		"mimeType": mimeType,
		"modified": info.ModTime().Unix(),
		"writable": config.IsPathWritable(resolved),
	})
}

func rejectLeafSymlink(rawPath string) error {
	if strings.TrimSpace(rawPath) == "" {
		return nil
	}
	abs, err := filepath.Abs(rawPath)
	if err != nil {
		return errors.New("路径格式错误")
	}
	if info, err := os.Lstat(abs); err == nil && info.Mode()&os.ModeSymlink != 0 {
		return errors.New("不支持对符号链接执行该操作")
	}
	return nil
}

type deletion struct {
	path   string
	keeper string
	hash   string
}

func (s *Server) handleDeleteFiles(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Paths []string `json:"paths"`
	}
	if err := decodeJSONBody(r, &body); err != nil || len(body.Paths) == 0 {
		writeJSONError(w, http.StatusBadRequest, "请提供要删除的文件路径列表")
		return
	}

	items := make([]deletion, 0, len(body.Paths))
	for _, p := range body.Paths {
		items = append(items, deletion{path: p})
	}
	s.deleteFiles(w, r, 0, items)
}

// 重复文件清理独立于普通删除，先检查整个批次，防止保留文件同时出现在删除清单中。
func (s *Server) handleDeleteDuplicates(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ScanID int64                          `json:"scanId"`
		Groups []scanner.HardlinkGroupRequest `json:"groups"`
	}
	if err := decodeJSONBody(r, &body); err != nil || body.ScanID <= 0 || len(body.Groups) == 0 {
		writeJSONError(w, http.StatusBadRequest, "请提供查重快照和保留副本")
		return
	}
	keepers := make(map[string]bool)
	for _, g := range body.Groups {
		if !filepath.IsAbs(g.Source) || filepath.Clean(g.Source) != g.Source || !scanner.IsValidDuplicateHash(g.Hash) || len(g.Targets) == 0 {
			writeJSONError(w, http.StatusBadRequest, "缺少有效的查重分组或保留副本")
			return
		}
		keepers[g.Source] = true
	}
	var items []deletion
	seen := make(map[string]bool)
	for _, g := range body.Groups {
		for _, path := range g.Targets {
			if !filepath.IsAbs(path) || filepath.Clean(path) != path || keepers[path] || seen[path] {
				writeJSONError(w, http.StatusBadRequest, "删除清单无效，每组至少保留一个副本")
				return
			}
			seen[path] = true
			items = append(items, deletion{path: path, keeper: g.Source, hash: g.Hash})
		}
	}
	s.deleteFiles(w, r, body.ScanID, items)
}

func (s *Server) deleteFiles(w http.ResponseWriter, r *http.Request, scanID int64, items []deletion) {
	s.fileOpMu.Lock()
	defer s.fileOpMu.Unlock()

	saved := s.savedPathStrings()
	type failEntry struct {
		Path  string `json:"path"`
		Error string `json:"error"`
	}
	var deleted []string
	var failed []failEntry

	for _, item := range items {
		if r.Context().Err() != nil {
			break
		}
		rawPath := item.path
		if err := rejectLeafSymlink(rawPath); err != nil {
			failed = append(failed, failEntry{Path: rawPath, Error: err.Error()})
			continue
		}
		resolved, _, err := s.cfg.ResolveAuthorizedPath(rawPath, saved, false, true)
		if err != nil {
			failed = append(failed, failEntry{Path: rawPath, Error: err.Error()})
			continue
		}
		if !config.IsPathWritable(resolved) {
			failed = append(failed, failEntry{Path: rawPath, Error: "目标目录为只读状态或当前用户无写入权限"})
			continue
		}
		if scanID > 0 {
			keeper, _, keepErr := s.cfg.ResolveAuthorizedPath(item.keeper, saved, false, true)
			// 扫描路径已规范化，拒绝路径别名（包括父目录软链接）。
			if keepErr != nil || keeper != item.keeper || resolved != rawPath {
				err = errors.New("保留副本或目标路径已变化或未获授权")
			} else {
				err = scanner.DeleteDuplicate(r.Context(), s.database, scanID, keeper, resolved, item.hash)
			}
		} else {
			err = os.Remove(resolved)
		}
		if err != nil {
			failed = append(failed, failEntry{Path: rawPath, Error: err.Error()})
			continue
		}
		_ = s.database.RemoveDeletedFileFromScans(resolved)
		deleted = append(deleted, resolved)
	}

	if len(deleted) > 0 && s.dupMgr != nil {
		s.dupMgr.ClearReport()
	}

	if deleted == nil {
		deleted = []string{}
	}
	if failed == nil {
		failed = []failEntry{}
	}

	writeJSONOk(w, map[string]any{
		"deleted": deleted,
		"failed":  failed,
	})
}

func (s *Server) handleHardlinkFiles(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ScanID int64                          `json:"scanId"`
		Groups []scanner.HardlinkGroupRequest `json:"groups"`
	}
	if err := decodeJSONBody(r, &body); err != nil || body.ScanID <= 0 || len(body.Groups) == 0 {
		writeJSONError(w, http.StatusBadRequest, "请提供要创建硬链接的重复文件分组")
		return
	}

	if (s.scanMgr != nil && s.scanMgr.IsRunning()) || (s.dupMgr != nil && s.dupMgr.IsRunning()) {
		writeJSONError(w, http.StatusConflict, "当前正在执行扫描或查重任务，请等待完成后再执行硬链接")
		return
	}

	s.fileOpMu.Lock()
	defer s.fileOpMu.Unlock()

	saved := s.savedPathStrings()
	linked := make([]scanner.HardlinkLinkedItem, 0)
	skipped := make([]scanner.HardlinkSkippedItem, 0)
	failed := make([]scanner.HardlinkFailedItem, 0)
	seenTargets := make(map[string]bool)
	usedSources := make(map[string]bool)
	var totalSaved int64

	for _, grp := range body.Groups {
		if r.Context().Err() != nil {
			break
		}
		if len(grp.Targets) == 0 {
			continue
		}
		hashHex := strings.TrimSpace(grp.Hash)
		if !scanner.IsValidDuplicateHash(hashHex) {
			for _, rawTarget := range grp.Targets {
				failed = append(failed, scanner.HardlinkFailedItem{
					Path:  rawTarget,
					Error: "缺少有效的查重指纹，请先完成查重后再硬链接",
				})
			}
			continue
		}
		if err := rejectLeafSymlink(grp.Source); err != nil {
			for _, rawTarget := range grp.Targets {
				failed = append(failed, scanner.HardlinkFailedItem{
					Path:  rawTarget,
					Error: "源路径安全检查未通过: " + err.Error(),
				})
			}
			continue
		}
		resolvedSource, _, err := s.cfg.ResolveAuthorizedPath(grp.Source, saved, false, true)
		if err != nil {
			for _, rawTarget := range grp.Targets {
				failed = append(failed, scanner.HardlinkFailedItem{
					Path:  rawTarget,
					Error: "源文件路径校验失败: " + err.Error(),
				})
			}
			continue
		}
		usedSources[resolvedSource] = true

		for _, rawTarget := range grp.Targets {
			if r.Context().Err() != nil {
				break
			}
			if err := rejectLeafSymlink(rawTarget); err != nil {
				failed = append(failed, scanner.HardlinkFailedItem{
					Path:  rawTarget,
					Error: err.Error(),
				})
				continue
			}
			resolvedTarget, _, err := s.cfg.ResolveAuthorizedPath(rawTarget, saved, false, true)
			if err != nil {
				failed = append(failed, scanner.HardlinkFailedItem{
					Path:  rawTarget,
					Error: err.Error(),
				})
				continue
			}
			if seenTargets[resolvedTarget] {
				skipped = append(skipped, scanner.HardlinkSkippedItem{
					Path:   resolvedTarget,
					Reason: "重复请求已跳过",
				})
				continue
			}
			if usedSources[resolvedTarget] {
				skipped = append(skipped, scanner.HardlinkSkippedItem{
					Path:   resolvedTarget,
					Reason: "该文件在本批操作中被作为保留源文件，已跳过",
				})
				continue
			}
			if !config.IsPathWritable(filepath.Dir(resolvedTarget)) {
				failed = append(failed, scanner.HardlinkFailedItem{
					Path:  resolvedTarget,
					Error: "目标目录为只读状态或当前用户无写入权限",
				})
				continue
			}

			outcome, err := scanner.HardlinkFile(r.Context(), s.database, body.ScanID, resolvedSource, resolvedTarget, hashHex)
			if err != nil {
				failed = append(failed, scanner.HardlinkFailedItem{
					Path:  resolvedTarget,
					Error: err.Error(),
				})
				continue
			}
			seenTargets[resolvedTarget] = true
			if outcome.SkippedReason != "" {
				skipped = append(skipped, scanner.HardlinkSkippedItem{
					Path:   resolvedTarget,
					Reason: outcome.SkippedReason,
				})
				continue
			}

			_ = s.database.UpdateHardlinkedFileInScans(resolvedTarget, outcome.OldInodeKey, outcome.InodeKey)
			linked = append(linked, scanner.HardlinkLinkedItem{
				Source:   resolvedSource,
				Target:   resolvedTarget,
				Size:     outcome.Size,
				InodeKey: outcome.InodeKey,
			})
			totalSaved += outcome.SavedBytes
		}
	}

	if len(linked) > 0 && s.dupMgr != nil {
		s.dupMgr.ClearReport()
	}

	writeJSONOk(w, map[string]any{
		"linked":     linked,
		"skipped":    skipped,
		"failed":     failed,
		"savedBytes": totalSaved,
	})
}

func (s *Server) handleScanExport(w http.ResponseWriter, r *http.Request) {
	scanID, ok := parsePathID(r.PathValue("id"))
	if !ok {
		writeJSONError(w, http.StatusBadRequest, "无效的扫描 ID")
		return
	}
	scan, err := s.database.GetScanByID(scanID)
	if err != nil || scan == nil {
		writeJSONError(w, http.StatusNotFound, "扫描记录不存在")
		return
	}

	format := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("format")))
	if format == "" {
		format = "csv"
	}

	topFolders, _, _ := s.database.GetDirectChildren(scanID, scan.RootPath, 500)
	files, _, _ := s.database.QueryFiles(db.FileQuery{
		ScanID:   scanID,
		SortBy:   "size",
		Order:    "desc",
		Page:     1,
		PageSize: 500,
	})
	typeStats, _ := s.database.GetScanTypeStats(scanID)

	if format == "json" {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="spacemap_scan_%d.json"`, scanID))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"scan":       scan,
			"typeStats":  typeStats,
			"topFolders": topFolders,
			"topFiles":   files,
		})
		return
	}

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="spacemap_scan_%d.csv"`, scanID))
	// 写入 UTF-8 BOM 方便 Excel 直接打开不乱码
	_, _ = w.Write([]byte{0xEF, 0xBB, 0xBF})

	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"Kind", "Name", "Path", "SizeBytes", "Type", "ModifiedUnix"})
	for _, f := range topFolders {
		_ = cw.Write([]string{
			"Folder",
			f.Name,
			f.Path,
			strconv.FormatInt(f.Size, 10),
			"folder",
			"",
		})
	}
	for _, f := range files {
		_ = cw.Write([]string{
			"File",
			f.Name,
			f.Path,
			strconv.FormatInt(f.Size, 10),
			f.FileType,
			strconv.FormatInt(f.Mtime, 10),
		})
	}
	cw.Flush()
}
