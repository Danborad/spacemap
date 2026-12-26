package scanner

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/crypto/blake2b"

	"spacemap/internal/db"
)

var errFileChanged = errors.New("文件已变化，请重新扫描并查重")

func fileKey(info os.FileInfo) (db.HashKey, error) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() {
		return db.HashKey{}, errFileChanged
	}
	return db.HashKey{
		InodeKey: fmt.Sprintf("%d:%d", st.Dev, st.Ino), Size: info.Size(),
		Mtime: info.ModTime().Unix(), MtimeNS: info.ModTime().UnixNano(), CtimeNS: st.Ctim.Nano(),
	}, nil
}

func matchesSnapshot(key db.HashKey, item db.FileItem) bool {
	return key.Size == item.Size && key.Mtime == item.Mtime && key.InodeKey == item.InodeKey
}

func openChecked(path string, key db.HashKey) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err == nil {
		if actual, e := fileKey(info); e == nil && actual == key {
			return f, nil
		}
	}
	f.Close()
	return nil, errFileChanged
}

func unchanged(path string, key db.HashKey) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	current, err := fileKey(info)
	return err == nil && current == key
}

// 同一次查重任务内依次处理文件，复用采样和全量读取缓冲区。
type hashReader struct {
	database *db.DB
	sample   [partialSampleSize]byte
	buffers  [][]byte
}

func (r *hashReader) hash(ctx context.Context, item db.FileItem, algo string, onChunk func(int64)) (string, error) {
	info, err := os.Lstat(item.Path)
	if err != nil {
		return "", err
	}
	key, err := fileKey(info)
	if err != nil || !matchesSnapshot(key, item) {
		return "", errFileChanged
	}
	points, prefix := partialSamplePoints, hashPrefixPartial5
	switch algo {
	case hashAlgoFast16:
		points, prefix = fastSamplePoints, hashPrefixFast16
	case hashAlgoFullB2T:
		prefix = hashPrefixFullB2T
	}
	if cached, _ := r.database.GetCachedFileHash(key, algo); strings.HasPrefix(cached, prefix) && isHex64(cached[len(prefix):]) {
		if !unchanged(item.Path, key) {
			return "", errFileChanged
		}
		return cached, nil
	}
	f, err := openChecked(item.Path, key)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var h string
	if algo == hashAlgoFullB2T {
		h, err = r.fullHash(ctx, f, key.Size, onChunk)
	} else {
		h, err = computeSampledHash(ctx, f, key.Size, points, prefix, r.sample[:])
		if err == nil && onChunk != nil {
			onChunk(min(key.Size, int64(points*partialSampleSize)))
		}
	}
	if err != nil {
		return "", err
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if !unchanged(item.Path, key) {
		return "", errFileChanged
	}
	// 写缓存失败仅影响下次复用。
	_ = r.database.SaveCachedFileHash(key, algo, h)
	return h, nil
}

func newTreeRoot(size int64) hash.Hash {
	root, _ := blake2b.New256(nil)
	var sizeBuf [8]byte
	binary.LittleEndian.PutUint64(sizeBuf[:], uint64(size))
	_, _ = root.Write(sizeBuf[:])
	return root
}

// 顺序读盘，多个工作协程分别写入独立的摘要槽位。
// 每 1024 块按序汇入根摘要，即使是 TB 级文件也只需 32 KiB 的分块摘要空间。
func (r *hashReader) fullHash(ctx context.Context, f *os.File, size int64, onChunk func(int64)) (string, error) {
	root := newTreeRoot(size)
	const window = 1024
	count := (size-1)/fullHashChunkSize + 1
	slots := make([][32]byte, min(count, window))
	workers := min(runtime.GOMAXPROCS(0), 4, len(slots))
	poolSize := min(workers+2, len(slots))
	for len(r.buffers) < poolSize {
		r.buffers = append(r.buffers, make([]byte, fullHashChunkSize))
	}
	if count == 1 {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if size > 0 {
			buf := r.buffers[0][:size]
			if _, err := io.ReadFull(f, buf); err != nil {
				return "", err
			}
			sum := blake2b.Sum256(buf)
			_, _ = root.Write(sum[:])
			if onChunk != nil {
				onChunk(size)
			}
		}
		return hashPrefixFullB2T + hex.EncodeToString(root.Sum(nil)), ctx.Err()
	}
	free := make(chan []byte, poolSize)
	for _, buf := range r.buffers[:poolSize] {
		free <- buf
	}
	type job struct {
		buf []byte
		dst *[32]byte
	}
	jobs := make(chan job, poolSize)
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for j := range jobs {
				*j.dst = blake2b.Sum256(j.buf)
				free <- j.buf[:fullHashChunkSize]
			}
		})
	}
	defer func() { close(jobs); wg.Wait() }()
	for left := size; left > 0; {
		n := 0
		for n < len(slots) && left > 0 {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			buf := (<-free)[:min(left, fullHashChunkSize)]
			if _, err := io.ReadFull(f, buf); err != nil {
				return "", err
			}
			jobs <- job{buf, &slots[n]}
			left -= int64(len(buf))
			n++
			if onChunk != nil {
				onChunk(int64(len(buf)))
			}
		}
		// 收齐缓冲区时，本批所有摘要均已写完，后续可安全读取并复用槽位。
		for range poolSize {
			<-free
		}
		for _, buf := range r.buffers[:poolSize] {
			free <- buf
		}
		for _, d := range slots[:n] {
			_, _ = root.Write(d[:])
		}
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	return hashPrefixFullB2T + hex.EncodeToString(root.Sum(nil)), nil
}
