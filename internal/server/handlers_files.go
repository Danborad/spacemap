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

// Serialize task starts with mutations so a second request cannot get queued
// behind a long merge and run unexpectedly hours later.
func (s *Server) beginFileOperation(w http.ResponseWriter) bool {
	if s.fileOpMu.TryLock() {
		return true
	}
	writeJSONError(w, http.StatusConflict, "有文件操作正在进行，请稍后再试")
	return false
}

func (s *Server) deleteFiles(w http.ResponseWriter, r *http.Request, scanID int64, items []deletion) {
	if !s.beginFileOperation(w) {
		return
	}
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
