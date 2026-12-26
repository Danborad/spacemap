package scanner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"spacemap/internal/db"
)

func BenchmarkFullHash(b *testing.B) {
	f, err := os.CreateTemp(b.TempDir(), "data")
	if err != nil {
		b.Fatal(err)
	}
	const size = 32 << 20
	if err = f.Truncate(size); err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	var r hashReader
	b.ReportAllocs()
	b.SetBytes(size)
	b.ResetTimer()
	for b.Loop() {
		if _, err := f.Seek(0, 0); err != nil {
			b.Fatal(err)
		}
		if _, err := r.fullHash(context.Background(), f, size, nil); err != nil {
			b.Fatal(err)
		}
	}
}

func TestReadChangeInvalidatesCache(t *testing.T) {
	d, err := db.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	p := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(p, make([]byte, fullHashChunkSize+100), 0600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	k, err := fileKey(info)
	if err != nil {
		t.Fatal(err)
	}
	item := db.FileItem{Path: p, InodeKey: k.InodeKey, Size: k.Size, Mtime: k.Mtime}
	reader := hashReader{database: d}
	_, err = reader.hash(context.Background(), item, hashAlgoFullB2T, func(n int64) {
		if n == fullHashChunkSize {
			if err := os.Chtimes(p, time.Now(), info.ModTime().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
		}
	})
	if !errors.Is(err, errFileChanged) {
		t.Fatalf("changed file error: %v", err)
	}
	if h, err := d.GetCachedFileHash(k, hashAlgoFullB2T); err != nil || h != "" {
		t.Fatalf("unexpected cache %q, %v", h, err)
	}
}

func TestFullHashCancelAndReuse(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "data")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	const size = 129 << 20
	if err = f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	var reader hashReader
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err = reader.fullHash(ctx, f, size, func(int64) { cancel() }); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err = f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	h, err := reader.fullHash(context.Background(), f, size, nil)
	// Known v2.5.3 tree digest of this exact zero-filled test file.
	if err != nil || h != "b2t:45dd88a484978dcccd9b1797fccf004cde415182d23e6b45c5f75f0b5821d6d0" {
		t.Fatalf("hash changed: %s %v", h, err)
	}
}
