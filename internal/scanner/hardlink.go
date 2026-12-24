package scanner

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/crypto/blake2b"

	"spacemap/internal/db"
)

const fullByteCompareLimit = 128 * 1024 * 1024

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
// 流程：同卷校验 -> 常规文件与权限校验 -> 内容强一致性复核（<=128MB 全量逐字节比对 + SHA-256；超大文件核验 DB inode/size/mtime/hash + 首中尾三段逐字节比对）
// -> 同目录临时硬链接 -> Rename 前 TOCTOU 与真实硬链接复核 -> os.Rename 原子覆盖 -> inode 复检。
func HardlinkFile(ctx context.Context, database *db.DB, scanID int64, sourcePath, targetPath, expectedHash string) (HardlinkOutcome, error) {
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

	if err := verifyHardlinkContent(ctx, database, scanID, srcClean, dstClean, srcInfo, dstInfo, srcInodeKey, dstInodeKey, strings.ToLower(strings.TrimSpace(expectedHash))); err != nil {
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

func verifyHardlinkContent(
	ctx context.Context,
	database *db.DB,
	scanID int64,
	srcPath, dstPath string,
	srcInfo, dstInfo os.FileInfo,
	srcInodeKey, dstInodeKey string,
	expectedHash string,
) error {
	size := srcInfo.Size()

	// <= 128 MiB：无条件进行实时全量逐字节比对并在同一遍中校验 expectedHash（兼容 b2t: 与旧版 SHA-256；fast: 则已由全量逐字节比对完全担保）
	if size <= fullByteCompareLimit {
		shaHex, b2tHash, equal, err := compareFilesByteByByte(ctx, srcPath, dstPath)
		if err != nil {
			return fmt.Errorf("逐字节比对文件内容失败: %w", err)
		}
		if !equal {
			return errors.New("文件内容存在差异，已中止硬链接（原文件未受损）")
		}
		if strings.HasPrefix(expectedHash, hashPrefixFullB2T) {
			if !strings.EqualFold(b2tHash, expectedHash) {
				return errors.New("文件 BLAKE2b 校验值与查重结果不一致，已中止硬链接（原文件未受损）")
			}
		} else if isHex64(expectedHash) {
			if !strings.EqualFold(shaHex, expectedHash) {
				return errors.New("文件 SHA-256 与查重结果不一致，已中止硬链接（原文件未受损）")
			}
		}
		return nil
	}

	// > 128 MiB：如果已有匹配的全量哈希快照（b2t: 或 legacy SHA-256）且 inode/size/mtime 未变，走快速三段复核；
	// 否则（包括来自 fast: 极速 16 点采样模式的条目），自动执行多核 BLAKE2b 全量复核并写入缓存！
	if IsFullContentHash(expectedHash) && database != nil && scanID > 0 {
		srcItem, err1 := database.GetScanFileByPath(scanID, srcPath)
		dstItem, err2 := database.GetScanFileByPath(scanID, dstPath)
		if err1 == nil && err2 == nil && srcItem != nil && dstItem != nil &&
			IsFullContentHash(srcItem.FullHash) && IsFullContentHash(dstItem.FullHash) &&
			strings.EqualFold(srcItem.FullHash, dstItem.FullHash) &&
			strings.EqualFold(srcItem.FullHash, expectedHash) &&
			srcItem.InodeKey == srcInodeKey && dstItem.InodeKey == dstInodeKey &&
			srcItem.Size == size && dstItem.Size == size &&
			srcItem.Mtime == srcInfo.ModTime().Unix() && dstItem.Mtime == dstInfo.ModTime().Unix() {
			if err := compareSampledSegments(srcPath, dstPath, size); err != nil {
				return err
			}
			pSrc, err := computePartialHash(srcPath, size)
			if err != nil {
				return fmt.Errorf("复检源文件指纹失败: %w", err)
			}
			pDst, err := computePartialHash(dstPath, size)
			if err != nil {
				return fmt.Errorf("复检目标文件指纹失败: %w", err)
			}
			if pSrc != pDst ||
				(strings.HasPrefix(srcItem.PartialHash, hashPrefixPartial5) && pSrc != srcItem.PartialHash) ||
				(strings.HasPrefix(dstItem.PartialHash, hashPrefixPartial5) && pDst != dstItem.PartialHash) {
				return errors.New("文件内容已发生变化，已中止硬链接（原文件未受损）")
			}
			return nil
		}
	}

	// 自动升级为全量 BLAKE2b 多核校验（先查跨扫描持久缓存）
	var hSrc, hDst string
	if database != nil {
		hSrc, _ = database.GetCachedFileHash(srcInodeKey, size, srcInfo.ModTime().Unix(), hashAlgoFullB2T)
		hDst, _ = database.GetCachedFileHash(dstInodeKey, size, dstInfo.ModTime().Unix(), hashAlgoFullB2T)
	}
	if !strings.HasPrefix(hSrc, hashPrefixFullB2T) {
		var err error
		hSrc, err = computeFastFullHash(ctx, srcPath, nil)
		if err != nil {
			return fmt.Errorf("全量复核源文件失败: %w", err)
		}
		if database != nil {
			_ = database.SaveCachedFileHash(srcInodeKey, size, srcInfo.ModTime().Unix(), hashAlgoFullB2T, hSrc)
		}
	}
	if !strings.HasPrefix(hDst, hashPrefixFullB2T) {
		var err error
		hDst, err = computeFastFullHash(ctx, dstPath, nil)
		if err != nil {
			return fmt.Errorf("全量复核目标文件失败: %w", err)
		}
		if database != nil {
			_ = database.SaveCachedFileHash(dstInodeKey, size, dstInfo.ModTime().Unix(), hashAlgoFullB2T, hDst)
		}
	}
	if !strings.EqualFold(hSrc, hDst) {
		return errors.New("全量 BLAKE2b 复核发现文件内容不一致，已中止硬链接（原文件未受损）")
	}
	if strings.HasPrefix(expectedHash, hashPrefixFullB2T) && !strings.EqualFold(hSrc, expectedHash) {
		return errors.New("全量 BLAKE2b 复核与查重记录不一致，已中止硬链接（原文件未受损）")
	}
	if database != nil && scanID > 0 {
		if srcItem, _ := database.GetScanFileByPath(scanID, srcPath); srcItem != nil {
			_ = database.UpdateFileHashes(srcItem.ID, srcItem.PartialHash, hSrc)
		}
		if dstItem, _ := database.GetScanFileByPath(scanID, dstPath); dstItem != nil {
			_ = database.UpdateFileHashes(dstItem.ID, dstItem.PartialHash, hDst)
		}
	}
	return nil
}

func compareFilesByteByByte(ctx context.Context, srcPath, dstPath string) (string, string, bool, error) {
	fSrc, err := os.Open(srcPath)
	if err != nil {
		return "", "", false, err
	}
	defer fSrc.Close()

	fDst, err := os.Open(dstPath)
	if err != nil {
		return "", "", false, err
	}
	defer fDst.Close()

	shaH := sha256.New()
	var digests [][32]byte
	chunkBuf := make([]byte, fullHashChunkSize)
	chunkFilled := 0
	var totalRead int64

	bufA := make([]byte, 256*1024)
	bufB := make([]byte, 256*1024)

	for {
		if ctx.Err() != nil {
			return "", "", false, ctx.Err()
		}
		nA, errA := io.ReadFull(fSrc, bufA)
		nB, errB := io.ReadFull(fDst, bufB)
		if errA != nil && errA != io.EOF && errA != io.ErrUnexpectedEOF {
			return "", "", false, errA
		}
		if errB != nil && errB != io.EOF && errB != io.ErrUnexpectedEOF {
			return "", "", false, errB
		}
		if nA != nB || !bytes.Equal(bufA[:nA], bufB[:nB]) {
			return "", "", false, nil
		}
		if nA > 0 {
			_, _ = shaH.Write(bufA[:nA])
			totalRead += int64(nA)
			rem := bufA[:nA]
			for len(rem) > 0 {
				cp := copy(chunkBuf[chunkFilled:], rem)
				chunkFilled += cp
				rem = rem[cp:]
				if chunkFilled == fullHashChunkSize {
					digests = append(digests, blake2b.Sum256(chunkBuf))
					chunkFilled = 0
				}
			}
		}
		if errA == io.EOF || errA == io.ErrUnexpectedEOF {
			if errB == io.EOF || errB == io.ErrUnexpectedEOF {
				if chunkFilled > 0 {
					digests = append(digests, blake2b.Sum256(chunkBuf[:chunkFilled]))
				}
				root, _ := blake2b.New256(nil)
				var sizeBuf [8]byte
				binary.LittleEndian.PutUint64(sizeBuf[:], uint64(totalRead))
				_, _ = root.Write(sizeBuf[:])
				for i := range digests {
					_, _ = root.Write(digests[i][:])
				}
				return hex.EncodeToString(shaH.Sum(nil)), hashPrefixFullB2T + hex.EncodeToString(root.Sum(nil)), true, nil
			}
			return "", "", false, nil
		}
	}
}

func compareSampledSegments(srcPath, dstPath string, size int64) error {
	fSrc, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("打开源文件校验失败: %w", err)
	}
	defer fSrc.Close()

	fDst, err := os.Open(dstPath)
	if err != nil {
		return fmt.Errorf("打开目标文件校验失败: %w", err)
	}
	defer fDst.Close()

	offsets := []int64{0}
	if size > partialSampleSize*3 {
		offsets = append(offsets, (size/2)-(partialSampleSize/2))
	}
	if size > partialSampleSize {
		offsets = append(offsets, size-partialSampleSize)
	}

	bufA := make([]byte, partialSampleSize)
	bufB := make([]byte, partialSampleSize)
	for _, off := range offsets {
		if _, err := fSrc.Seek(off, io.SeekStart); err != nil {
			return fmt.Errorf("定位源文件失败: %w", err)
		}
		if _, err := fDst.Seek(off, io.SeekStart); err != nil {
			return fmt.Errorf("定位目标文件失败: %w", err)
		}
		nA, errA := io.ReadFull(fSrc, bufA)
		nB, errB := io.ReadFull(fDst, bufB)
		if errA != nil && errA != io.ErrUnexpectedEOF {
			return fmt.Errorf("读取源文件校验段失败: %w", errA)
		}
		if errB != nil && errB != io.ErrUnexpectedEOF {
			return fmt.Errorf("读取目标文件校验段失败: %w", errB)
		}
		if nA != nB || !bytes.Equal(bufA[:nA], bufB[:nB]) {
			return errors.New("文件内容采样校验不一致，已中止硬链接（原文件未受损）")
		}
	}
	return nil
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
