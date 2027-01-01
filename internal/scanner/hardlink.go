package scanner

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/crypto/blake2b"

	"spacemap/internal/db"
)

// HardlinkGroupRequest 描述一组待合并硬链接的请求（将 Targets 链接至 Source）。
type HardlinkGroupRequest struct {
	Hash    string   `json:"hash,omitempty"`
	Source  string   `json:"source"`
	Targets []string `json:"targets"`
}

// HardlinkLinkedItem 描述成功创建的硬链接记录。
type HardlinkLinkedItem struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	Size     int64  `json:"size"`
	InodeKey string `json:"inodeKey"`
}

// HardlinkSkippedItem 描述跳过的硬链接条目。
type HardlinkSkippedItem struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// HardlinkFailedItem 描述失败的硬链接条目。
type HardlinkFailedItem struct {
	Path  string `json:"path"`
	Error string `json:"error"`
}

// HardlinkOutcome 描述单个文件硬链接操作的结果。
type HardlinkOutcome struct {
	Size          int64
	OldInodeKey   string
	InodeKey      string
	SavedBytes    int64
	SkippedReason string
}

// HardlinkFile 安全且原子地将 targetPath 替换为指向 sourcePath 的硬链接。
// 流程：同卷校验 -> 常规文件与权限校验 -> 实时全量逐字节比对
// -> 同目录临时硬链接 -> Rename 前 TOCTOU 与真实硬链接复核 -> os.Rename 原子覆盖 -> inode 复检。
func HardlinkFile(ctx context.Context, database *db.DB, scanID int64, sourcePath, targetPath, expectedHash string) (HardlinkOutcome, error) {
	return HardlinkFileWithProgress(ctx, database, scanID, sourcePath, targetPath, expectedHash, nil)
}

// HardlinkFileWithProgress reports matching byte counts once per compared block.
// Reaching the file size does not imply the atomic replacement succeeded.
func HardlinkFileWithProgress(ctx context.Context, database *db.DB, scanID int64, sourcePath, targetPath, expectedHash string, onCompared func(int64)) (HardlinkOutcome, error) {
	srcClean := filepath.Clean(sourcePath)
	dstClean := filepath.Clean(targetPath)
	if srcClean == dstClean {
		return HardlinkOutcome{SkippedReason: "源路径与目标路径相同"}, nil
	}

	srcInfo, err := os.Lstat(srcClean)
	if err != nil {
		return HardlinkOutcome{}, fmt.Errorf("无法读取源文件信息: %w", err)
	}
	dstInfo, err := os.Lstat(dstClean)
	if err != nil {
		return HardlinkOutcome{}, fmt.Errorf("无法读取目标文件信息: %w", err)
	}
	if !srcInfo.Mode().IsRegular() || !dstInfo.Mode().IsRegular() {
		return HardlinkOutcome{}, errors.New("仅支持对普通文件创建硬链接（已拒绝目录或符号链接）")
	}

	srcStat, ok1 := srcInfo.Sys().(*syscall.Stat_t)
	dstStat, ok2 := dstInfo.Sys().(*syscall.Stat_t)
	if !ok1 || !ok2 || srcStat == nil || dstStat == nil {
		return HardlinkOutcome{}, errors.New("无法读取文件系统 inode 信息")
	}
	if srcStat.Dev != dstStat.Dev {
		return HardlinkOutcome{}, errors.New("源文件与目标文件不在同一存储卷/文件系统，无法创建硬链接")
	}

	srcInodeKey := fmt.Sprintf("%d:%d", srcStat.Dev, srcStat.Ino)
	dstInodeKey := fmt.Sprintf("%d:%d", dstStat.Dev, dstStat.Ino)
	if srcStat.Ino == dstStat.Ino {
		return HardlinkOutcome{
			Size:          srcInfo.Size(),
			OldInodeKey:   dstInodeKey,
			InodeKey:      srcInodeKey,
			SkippedReason: "已与源文件共享同一硬链接",
		}, nil
	}

	if srcInfo.Size() != dstInfo.Size() {
		return HardlinkOutcome{}, errors.New("文件大小已发生变化，请重新查重后再操作")
	}
	if srcInfo.Size() == 0 {
		return HardlinkOutcome{
			Size:          0,
			OldInodeKey:   dstInodeKey,
			InodeKey:      srcInodeKey,
			SkippedReason: "空文件不占用磁盘空间，无需硬链接",
		}, nil
	}

	if srcStat.Uid != dstStat.Uid && (srcStat.Mode&0o004) == 0 {
		return HardlinkOutcome{}, errors.New("源文件与目标文件属主不同且权限受限，为防止硬链接后无权读取已跳过")
	}

	if err := verifyPair(ctx, database, scanID, srcClean, dstClean, srcInfo, dstInfo, expectedHash, onCompared); err != nil {
		return HardlinkOutcome{}, err
	}

	var randBuf [8]byte
	if _, err := rand.Read(randBuf[:]); err != nil {
		return HardlinkOutcome{}, fmt.Errorf("生成临时文件名失败: %w", err)
	}
	tmpPath := filepath.Join(filepath.Dir(dstClean), fmt.Sprintf(".spacemap-hl-%d-%s", os.Getpid(), hex.EncodeToString(randBuf[:])))

	if err := os.Link(srcClean, tmpPath); err != nil {
		return HardlinkOutcome{}, translateLinkError(err)
	}

	// Rename 前安全屏障：确认 tmpPath 真是与 src 同一 inode 的硬链接，且 src/dst 在校验期间未被其他进程修改
	tmpInfo, err := os.Lstat(tmpPath)
	if err != nil {
		_ = os.Remove(tmpPath)
		return HardlinkOutcome{}, fmt.Errorf("无法验证临时硬链接（原文件未受损）: %w", err)
	}
	tmpStat, ok := tmpInfo.Sys().(*syscall.Stat_t)
	if !ok || tmpStat == nil || tmpStat.Dev != srcStat.Dev || tmpStat.Ino != srcStat.Ino {
		_ = os.Remove(tmpPath)
		return HardlinkOutcome{}, errors.New("当前文件系统未真正创建硬链接（可能为虚拟挂载复制），已安全中止")
	}

	srcNowInfo, err := os.Lstat(srcClean)
	if err != nil {
		_ = os.Remove(tmpPath)
		return HardlinkOutcome{}, errors.New("操作期间源文件状态异常，已安全中止（原文件未受损）")
	}
	dstNowInfo, err := os.Lstat(dstClean)
	if err != nil {
		_ = os.Remove(tmpPath)
		return HardlinkOutcome{}, errors.New("操作期间目标文件状态异常，已安全中止（原文件未受损）")
	}
	srcNowStat, okS := srcNowInfo.Sys().(*syscall.Stat_t)
	dstNowStat, okD := dstNowInfo.Sys().(*syscall.Stat_t)
	if !okS || !okD || srcNowStat == nil || dstNowStat == nil ||
		!srcNowInfo.Mode().IsRegular() || !dstNowInfo.Mode().IsRegular() ||
		srcNowStat.Dev != srcStat.Dev || srcNowStat.Ino != srcStat.Ino ||
		srcNowStat.Size != srcStat.Size || srcNowStat.Mtim != srcStat.Mtim ||
		dstNowStat.Dev != dstStat.Dev || dstNowStat.Ino != dstStat.Ino ||
		dstNowStat.Size != dstStat.Size || dstNowStat.Mtim != dstStat.Mtim || dstNowStat.Ctim != dstStat.Ctim {
		_ = os.Remove(tmpPath)
		return HardlinkOutcome{}, errors.New("操作期间文件被其他进程修改，已安全中止（原文件未受损）")
	}

	if err := ctx.Err(); err != nil {
		_ = os.Remove(tmpPath)
		return HardlinkOutcome{}, err
	}
	if err := os.Rename(tmpPath, dstClean); err != nil {
		_ = os.Remove(tmpPath)
		return HardlinkOutcome{}, fmt.Errorf("原子替换目标文件失败（原文件未受损）: %w", err)
	}

	afterInfo, err := os.Lstat(dstClean)
	if err != nil {
		return HardlinkOutcome{}, fmt.Errorf("硬链接后校验目标文件失败: %w", err)
	}
	afterStat, ok := afterInfo.Sys().(*syscall.Stat_t)
	if !ok || afterStat == nil || afterStat.Dev != srcStat.Dev || afterStat.Ino != srcStat.Ino {
		return HardlinkOutcome{}, errors.New("硬链接后 inode 校验不一致")
	}

	var savedBytes int64
	if dstStat.Nlink <= 1 {
		savedBytes = srcInfo.Size()
	}

	return HardlinkOutcome{
		Size:        srcInfo.Size(),
		OldInodeKey: dstInodeKey,
		InodeKey:    srcInodeKey,
		SavedBytes:  savedBytes,
	}, nil
}

// DeleteDuplicate 要求存在单独的保留路径。调用方负责路径授权并排除本批次所有保留路径。
func DeleteDuplicate(ctx context.Context, database *db.DB, scanID int64, src, dst, expected string) error {
	if src == dst || database == nil || scanID <= 0 || !IsValidDuplicateHash(expected) {
		return errors.New("缺少保留副本或有效查重记录")
	}
	source, err := os.Lstat(src)
	if err != nil {
		return err
	}
	target, err := os.Lstat(dst)
	if err != nil {
		return err
	}
	if err := verifyPair(ctx, database, scanID, src, dst, source, target, expected, nil); err != nil {
		return err
	}
	return os.Remove(dst)
}

// 删除和合并共用实时复核，无论文件大小均不依赖缓存。
func verifyPair(ctx context.Context, database *db.DB, scanID int64, src, dst string, source, target os.FileInfo, expected string, onCompared func(int64)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a, err := fileKey(source)
	if err != nil {
		return err
	}
	b, err := fileKey(target)
	if err != nil || a.Size != b.Size {
		return errFileChanged
	}
	if database != nil && scanID > 0 {
		for path, key := range map[string]db.HashKey{src: a, dst: b} {
			item, err := database.GetScanFileByPath(scanID, path)
			if err != nil {
				return err
			}
			if item == nil || !matchesSnapshot(key, *item) {
				return errFileChanged
			}
		}
	}
	f, err := openChecked(src, a)
	if err != nil {
		return err
	}
	defer f.Close()
	g, err := openChecked(dst, b)
	if err != nil {
		return err
	}
	defer g.Close()
	expected = strings.ToLower(strings.TrimSpace(expected))
	if err := compareContents(ctx, f, g, a.Size, expected, onCompared); err != nil {
		return err
	}
	if !unchanged(src, a) || !unchanged(dst, b) {
		return errFileChanged
	}
	return ctx.Err()
}

// 严格模式在逐字节比对的同时计算原报告摘要。极速模式先核对采样，再比较全部内容。
func compareContents(ctx context.Context, f, g *os.File, size int64, expected string, onCompared func(int64)) error {
	var digest hash.Hash
	var prefix string
	switch {
	case strings.HasPrefix(expected, hashPrefixFullB2T):
		digest, prefix = newTreeRoot(size), hashPrefixFullB2T
	case isHex64(expected):
		digest = sha256.New()
	case strings.HasPrefix(expected, hashPrefixFast16):
		got, err := computeSampledHash(ctx, f, size, fastSamplePoints, hashPrefixFast16, make([]byte, partialSampleSize))
		if err != nil {
			return err
		}
		if got != expected {
			return errFileChanged
		}
		if _, err = f.Seek(0, io.SeekStart); err != nil {
			return err
		}
	case expected != "":
		return errors.New("查重指纹无效")
	}
	bufSize := min(size, 256<<10)
	bufA, bufB := make([]byte, bufSize), make([]byte, bufSize)
	var leaf hash.Hash
	if prefix == hashPrefixFullB2T {
		leaf, _ = blake2b.New256(nil)
	}
	for remaining := size; remaining > 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n := min(remaining, bufSize)
		if _, err := io.ReadFull(f, bufA[:n]); err != nil {
			return err
		}
		if _, err := io.ReadFull(g, bufB[:n]); err != nil {
			return err
		}
		if !bytes.Equal(bufA[:n], bufB[:n]) {
			return errors.New("文件内容存在差异，已跳过操作")
		}
		remaining -= n
		if onCompared != nil {
			onCompared(n)
		}
		if leaf != nil {
			_, _ = leaf.Write(bufA[:n])
			if remaining == 0 || (size-remaining)%fullHashChunkSize == 0 {
				_, _ = digest.Write(leaf.Sum(nil))
				leaf.Reset()
			}
		} else if digest != nil {
			_, _ = digest.Write(bufA[:n])
		}
	}
	if digest != nil && prefix+hex.EncodeToString(digest.Sum(nil)) != expected {
		return errFileChanged
	}
	return ctx.Err()
}

func translateLinkError(err error) error {
	switch {
	case errors.Is(err, syscall.EXDEV):
		return errors.New("跨文件系统不支持硬链接")
	case errors.Is(err, syscall.EMLINK):
		return errors.New("目标文件硬链接数已达文件系统上限")
	case errors.Is(err, syscall.EPERM), errors.Is(err, syscall.ENOTSUP):
		return errors.New("当前文件系统或权限不支持创建硬链接")
	default:
		return fmt.Errorf("创建硬链接失败: %w", err)
	}
}
