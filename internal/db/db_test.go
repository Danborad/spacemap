package db

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// Simulate an existing installation with seconds-only cache rows and the old
// indexes. Opening twice covers upgrades interrupted between schema steps.
func TestUpgradeHashCacheAndFileIndexes(t *testing.T) {
	dir := t.TempDir()
	conn, err := sql.Open("sqlite", filepath.Join(dir, "spacemap.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.Exec(`
 CREATE TABLE file_hash_cache (inode_key TEXT NOT NULL,size INTEGER NOT NULL,mtime INTEGER NOT NULL,algo TEXT NOT NULL,hash TEXT NOT NULL,updated_at INTEGER NOT NULL,PRIMARY KEY(inode_key,size,mtime,algo));
 INSERT INTO file_hash_cache VALUES ('1:2',3,4,'p5','legacy',1);
 CREATE TABLE scan_files (id INTEGER PRIMARY KEY AUTOINCREMENT,scan_id INTEGER,path TEXT,parent_path TEXT,name TEXT,ext TEXT,file_type TEXT,size INTEGER,mtime INTEGER,inode_key TEXT,partial_hash TEXT,full_hash TEXT);
 INSERT INTO scan_files VALUES (1,1,'/a','/','a','','other',3,4,'1:2','stale','stale');
 CREATE INDEX idx_files_scan_parent ON scan_files(scan_id,parent_path);
 CREATE INDEX idx_files_scan_path ON scan_files(scan_id,path);`)
	conn.Close()
	if err != nil {
		t.Fatal(err)
	}
	key := HashKey{InodeKey: "1:2", Size: 3, Mtime: 4, MtimeNS: 4000000001, CtimeNS: 4000000002}
	for i := 0; i < 2; i++ {
		d, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		want := ""
		if i > 0 {
			want = "fresh"
		}
		if h, err := d.GetCachedFileHash(key, "p5"); err != nil || h != want {
			t.Fatalf("cache = %q, want %q, %v", h, want, err)
		}
		if err := d.SaveCachedFileHash(key, "p5", "fresh"); err != nil {
			t.Fatal(err)
		}
		changed := key
		changed.MtimeNS++
		if h, err := d.GetCachedFileHash(changed, "p5"); err != nil || h != "" {
			t.Fatalf("stale mtime: %q %v", h, err)
		}
		item, err := d.GetScanFileByPath(1, "/a")
		if err != nil || item == nil || item.Size != 3 {
			t.Fatalf("lost old scan: %+v %v", item, err)
		}
		for query, index := range map[string]string{
			"SELECT id,scan_id FROM scan_files WHERE path='/a'":                                         "idx_files_path_scan",
			"SELECT COUNT(*) FROM scan_files WHERE scan_id=1 AND inode_key='1:2' AND id!=2":             "idx_files_scan_inode",
			"SELECT id FROM scan_files WHERE scan_id=1 AND parent_path='/' ORDER BY size DESC LIMIT 20": "idx_files_scan_parent_size",
		} {
			var a, b, c int
			var plan string
			if err := d.Conn().QueryRow("EXPLAIN QUERY PLAN "+query).Scan(&a, &b, &c, &plan); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(plan, "SEARCH") || !strings.Contains(plan, index) {
				t.Errorf("query %s: %s", query, plan)
			}
		}
		if err := d.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A failed index rebuild must not prevent the current version from opening
// old snapshots. Simulate SQLITE_FULL without filling the host filesystem.
func TestIndexUpgradeOutOfSpace(t *testing.T) {
	conn, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	conn.SetMaxOpenConns(1)
	defer conn.Close()
	d := &DB{conn: conn}
	if err := d.migrateSchema(); err != nil {
		t.Fatal(err)
	}
	_, err = conn.Exec(`
        DROP INDEX idx_files_path_scan;
        DROP INDEX idx_files_scan_inode;
        CREATE INDEX idx_files_scan_path ON scan_files(scan_id,path);
        CREATE INDEX idx_files_scan_parent ON scan_files(scan_id,parent_path);
        DROP TABLE file_hash_cache;
        CREATE TABLE file_hash_cache (inode_key TEXT,size INTEGER,mtime INTEGER,algo TEXT,hash TEXT,updated_at INTEGER,PRIMARY KEY(inode_key,size,mtime,algo));
        INSERT INTO scans (root_path,started_at,status) VALUES ('/',1,'completed');
        WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<500)
        INSERT INTO scan_files(scan_id,path,parent_path,name,inode_key)
        SELECT 1,'/'||i,'/',i,printf('%0500d',i) FROM n;
        VACUUM;
        PRAGMA max_page_count=1;`)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.migrateSchema(); err != nil {
		t.Fatal(err)
	}
	check := func(index string, n int) {
		t.Helper()
		var got int
		if err := conn.QueryRow("SELECT count(*) FROM sqlite_master WHERE type='index' AND name=?", index).Scan(&got); err != nil || got != n {
			t.Fatalf("index %s: got %d want %d (%v)", index, got, n, err)
		}
	}
	check("idx_files_scan_path", 1)
	check("idx_files_scan_parent", 1)
	check("idx_files_path_scan", 0)
	check("idx_files_scan_inode", 0)
	if _, err := conn.Exec("SELECT mtime_ns, ctime_ns FROM file_hash_cache"); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec("PRAGMA max_page_count=100000"); err != nil {
		t.Fatal(err)
	}
	if err := d.migrateSchema(); err != nil {
		t.Fatal(err)
	}
	check("idx_files_scan_path", 0)
	check("idx_files_scan_inode", 1)
	var count int
	if err := conn.QueryRow("SELECT count(*) FROM scan_files").Scan(&count); err != nil || count != 500 {
		t.Fatalf("count %d: %v", count, err)
	}
}
