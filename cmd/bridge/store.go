package main

/*
#cgo LDFLAGS: -lsqlite3
#include <stdlib.h>
#include <sqlite3.h>
*/
import "C"
import (
	"errors"
	"fmt"
	"os"
	"sync"
	"unsafe"
)

// Store persists configuration, credentials, ownership and activity.
type Store struct {
	mu   sync.Mutex
	db   *C.sqlite3
	path string
}
type Resource struct {
	Owner   string `json:"owner"`
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Name    string `json:"name"`
	Details string `json:"details,omitempty"`
}

// StoreOptions tunes how the SQLite handle is opened. The zero value is the
// production behaviour: full durability (synchronous=FULL via WAL).
//
// UnsafeFastWrite exists only for the test suite. Every test builds a fresh
// database in a t.TempDir(), and each schema creation fsyncs — over an
// overlay filesystem that costs ~60 ms per test, which dominated the suite's
// wall clock. Setting it drops `synchronous` to OFF so no fsync is issued on
// commit. It is never set by the running bridge: a crash could lose the
// ownership ledger, which is the same reason it is spelled "Unsafe".
type StoreOptions struct {
	UnsafeFastWrite bool
}

func OpenStore(path string) (*Store, error) {
	return OpenStoreWith(path, StoreOptions{})
}

func OpenStoreWith(path string, opts StoreOptions) (*Store, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0600)
	if err != nil {
		return nil, err
	}
	err = file.Chmod(0600)
	file.Close()
	if err != nil && !errors.Is(err, os.ErrPermission) {
		return nil, err
	}
	// WAL/SHM sidecars are created by the process itself, so these only fail
	// for a database restored over a pre-existing sidecar.
	for _, suffix := range []string{"-wal", "-shm"} {
		if err = os.Chmod(path+suffix, 0600); err != nil && !os.IsNotExist(err) && !errors.Is(err, os.ErrPermission) {
			return nil, err
		}
	}
	cpath := C.CString(path)
	defer C.free(unsafe.Pointer(cpath))
	var db *C.sqlite3
	if C.sqlite3_open_v2(cpath, &db, C.SQLITE_OPEN_READWRITE|C.SQLITE_OPEN_CREATE|C.SQLITE_OPEN_FULLMUTEX, nil) != C.SQLITE_OK {
		msg := "sqlite open failed"
		if db != nil {
			msg = C.GoString(C.sqlite3_errmsg(db))
			C.sqlite3_close(db)
		}
		return nil, errors.New(msg)
	}
	s := &Store{db: db, path: path}
	pragma := `PRAGMA busy_timeout=5000;
		PRAGMA journal_mode=WAL;`
	if opts.UnsafeFastWrite {
		pragma += `
		PRAGMA synchronous=OFF;`
	}
	if err := s.exec(pragma + `
		CREATE TABLE IF NOT EXISTS resources(owner TEXT NOT NULL,kind TEXT NOT NULL,id TEXT PRIMARY KEY,name TEXT NOT NULL,details TEXT NOT NULL DEFAULT '');
		CREATE INDEX IF NOT EXISTS resources_owner_kind ON resources(owner,kind);
		CREATE TABLE IF NOT EXISTS activity(id INTEGER PRIMARY KEY,ts TEXT NOT NULL DEFAULT (datetime('now')),owner TEXT NOT NULL,operation TEXT NOT NULL,resource TEXT NOT NULL,status INTEGER NOT NULL);
		CREATE INDEX IF NOT EXISTS activity_owner_id ON activity(owner,id DESC);
		CREATE TABLE IF NOT EXISTS settings(id INTEGER PRIMARY KEY CHECK(id=1), data TEXT NOT NULL);
		CREATE TABLE IF NOT EXISTS clients(id TEXT PRIMARY KEY, data TEXT NOT NULL);
	`); err != nil {
		s.Close()
		return nil, err
	}
	// activity.detail was added after the first release; earlier databases
	// gain it here with an empty value for every existing row.
	if exists, err := s.columnExists("activity", "detail"); err != nil {
		s.Close()
		return nil, err
	} else if !exists {
		if err := s.exec(`ALTER TABLE activity ADD COLUMN detail TEXT NOT NULL DEFAULT ''`); err != nil {
			s.Close()
			return nil, err
		}
	}
	return s, nil
}

func (s *Store) columnExists(table, column string) (bool, error) {
	rows, err := s.read(`SELECT 1 FROM pragma_table_info(?) WHERE name=?`, table, column)
	return len(rows) != 0, err
}

type activityRow struct {
	Timestamp string `json:"timestamp"`
	Operation string `json:"operation"`
	Resource  string `json:"resource,omitempty"`
	Status    int    `json:"status"`
	Detail    string `json:"detail,omitempty"`
}

func (s *Store) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.db != nil {
		C.sqlite3_close(s.db)
		s.db = nil
	}
}
func (s *Store) exec(q string) error {
	c := C.CString(q)
	defer C.free(unsafe.Pointer(c))
	var errmsg *C.char
	rc := C.sqlite3_exec(s.db, c, nil, nil, &errmsg)
	if rc != C.SQLITE_OK {
		msg := C.GoString(errmsg)
		C.sqlite3_free(unsafe.Pointer(errmsg))
		return errors.New(msg)
	}
	return nil
}
func (s *Store) prepare(q string, values ...string) (*C.sqlite3_stmt, error) {
	c := C.CString(q)
	defer C.free(unsafe.Pointer(c))
	var stmt *C.sqlite3_stmt
	if C.sqlite3_prepare_v2(s.db, c, -1, &stmt, nil) != C.SQLITE_OK {
		return nil, errors.New(C.GoString(C.sqlite3_errmsg(s.db)))
	}
	for i, v := range values {
		p := C.CString(v)
		rc := C.sqlite3_bind_text(stmt, C.int(i+1), p, C.int(len(v)), C.SQLITE_TRANSIENT)
		C.free(unsafe.Pointer(p))
		if rc != C.SQLITE_OK {
			C.sqlite3_finalize(stmt)
			return nil, errors.New(C.GoString(C.sqlite3_errmsg(s.db)))
		}
	}
	return stmt, nil
}
func (s *Store) Put(r Resource) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, e := s.prepare(`INSERT INTO resources(owner,kind,id,name,details) VALUES(?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET name=excluded.name,details=excluded.details WHERE resources.owner=excluded.owner AND resources.kind=excluded.kind`, r.Owner, r.Kind, r.ID, r.Name, r.Details)
	if e != nil {
		return e
	}
	defer C.sqlite3_finalize(st)
	if C.sqlite3_step(st) != C.SQLITE_DONE {
		return errors.New(C.GoString(C.sqlite3_errmsg(s.db)))
	}
	if C.sqlite3_changes(s.db) != 1 {
		return errors.New("resource identifier already belongs to another owner or resource type")
	}
	return nil
}
func (s *Store) Get(owner, kind, id string) (Resource, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, e := s.prepare(`SELECT owner,kind,id,name,details FROM resources WHERE owner=? AND kind=? AND id=?`, owner, kind, id)
	if e != nil {
		return Resource{}, false, e
	}
	defer C.sqlite3_finalize(st)
	switch rc := C.sqlite3_step(st); rc {
	case C.SQLITE_ROW:
		return resourceRow(st), true, nil
	case C.SQLITE_DONE:
		return Resource{}, false, nil
	default:
		return Resource{}, false, fmt.Errorf("sqlite read failed: %s", C.GoString(C.sqlite3_errmsg(s.db)))
	}
}

// PutAll writes several ownership rows atomically. Either every row is stored
// or none are, so related records (for example a tunnel hostname and its DNS
// guard row) can never be left half-written by a partial failure.
func (s *Store) PutAll(rows ...Resource) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.exec("BEGIN IMMEDIATE") != nil {
		return errors.New("begin transaction failed")
	}
	for _, r := range rows {
		st, e := s.prepare(`INSERT INTO resources(owner,kind,id,name,details) VALUES(?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET name=excluded.name,details=excluded.details WHERE resources.owner=excluded.owner AND resources.kind=excluded.kind`, r.Owner, r.Kind, r.ID, r.Name, r.Details)
		if e != nil {
			_ = s.exec("ROLLBACK")
			return e
		}
		rc := C.sqlite3_step(st)
		changes := C.sqlite3_changes(s.db)
		C.sqlite3_finalize(st)
		if rc != C.SQLITE_DONE {
			_ = s.exec("ROLLBACK")
			return errors.New(C.GoString(C.sqlite3_errmsg(s.db)))
		}
		if changes != 1 {
			_ = s.exec("ROLLBACK")
			return errors.New("resource identifier already belongs to another owner or resource type")
		}
	}
	if err := s.exec("COMMIT"); err != nil {
		_ = s.exec("ROLLBACK")
		return err
	}
	return nil
}
func resourceRow(st *C.sqlite3_stmt) Resource {
	return Resource{Owner: C.GoString((*C.char)(unsafe.Pointer(C.sqlite3_column_text(st, 0)))), Kind: C.GoString((*C.char)(unsafe.Pointer(C.sqlite3_column_text(st, 1)))), ID: C.GoString((*C.char)(unsafe.Pointer(C.sqlite3_column_text(st, 2)))), Name: C.GoString((*C.char)(unsafe.Pointer(C.sqlite3_column_text(st, 3)))), Details: C.GoString((*C.char)(unsafe.Pointer(C.sqlite3_column_text(st, 4))))}
}
func (s *Store) List(owner, kind string) ([]Resource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, e := s.prepare(`SELECT owner,kind,id,name,details FROM resources WHERE owner=? AND kind=? ORDER BY name`, owner, kind)
	if e != nil {
		return nil, e
	}
	defer C.sqlite3_finalize(st)
	out := []Resource{}
	for {
		rc := C.sqlite3_step(st)
		if rc == C.SQLITE_DONE {
			break
		}
		if rc != C.SQLITE_ROW {
			return nil, fmt.Errorf("sqlite query failed: %s", C.GoString(C.sqlite3_errmsg(s.db)))
		}
		out = append(out, resourceRow(st))
	}
	return out, nil
}

// ListAll returns every ownership record; used for the startup scope advisory.
func (s *Store) ListAll() ([]Resource, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, e := s.prepare(`SELECT owner,kind,id,name,details FROM resources`)
	if e != nil {
		return nil, e
	}
	defer C.sqlite3_finalize(st)
	out := []Resource{}
	for {
		rc := C.sqlite3_step(st)
		if rc == C.SQLITE_DONE {
			break
		}
		if rc != C.SQLITE_ROW {
			return nil, fmt.Errorf("sqlite query failed: %s", C.GoString(C.sqlite3_errmsg(s.db)))
		}
		out = append(out, resourceRow(st))
	}
	return out, nil
}

func (s *Store) Delete(owner, kind, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, e := s.prepare(`DELETE FROM resources WHERE owner=? AND kind=? AND id=?`, owner, kind, id)
	if e != nil {
		return e
	}
	defer C.sqlite3_finalize(st)
	if C.sqlite3_step(st) != C.SQLITE_DONE {
		return errors.New(C.GoString(C.sqlite3_errmsg(s.db)))
	}
	return nil
}

func (s *Store) write(query string, args ...string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.step(query, args...)
}

func (s *Store) step(query string, args ...string) error {
	st, err := s.prepare(query, args...)
	if err != nil {
		return err
	}
	defer C.sqlite3_finalize(st)
	if C.sqlite3_step(st) != C.SQLITE_DONE {
		return errors.New(C.GoString(C.sqlite3_errmsg(s.db)))
	}
	return nil
}

func (s *Store) read(query string, args ...string) ([][]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, err := s.prepare(query, args...)
	if err != nil {
		return nil, err
	}
	defer C.sqlite3_finalize(st)
	rows := [][]string{}
	for {
		switch C.sqlite3_step(st) {
		case C.SQLITE_DONE:
			return rows, nil
		case C.SQLITE_ROW:
			row := make([]string, int(C.sqlite3_column_count(st)))
			for i := range row {
				row[i] = C.GoString((*C.char)(unsafe.Pointer(C.sqlite3_column_text(st, C.int(i)))))
			}
			rows = append(rows, row)
		default:
			return nil, errors.New(C.GoString(C.sqlite3_errmsg(s.db)))
		}
	}
}

func (s *Store) Audit(owner, operation, resource, detail string, status int) error {
	return s.write(`INSERT INTO activity(owner,operation,resource,detail,status) VALUES(?,?,?,?,?)`, owner, operation, resource, detail, fmt.Sprint(status))
}

func (s *Store) removeMissing(r Resource, resource string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.exec("BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer s.exec("ROLLBACK")
	if err := s.step(`DELETE FROM resources WHERE owner=? AND kind=? AND id=?`, r.Owner, r.Kind, r.ID); err != nil {
		return err
	}
	if err := s.step(`INSERT INTO activity(owner,operation,resource,status) VALUES(?,'Removed stale '||?, ?, 200)`, r.Owner, r.Kind, resource); err != nil {
		return err
	}
	return s.exec("COMMIT")
}

const pruneActivitySQL = `DELETE FROM activity WHERE ts < datetime('now', ?)`

func (s *Store) pruneActivity(days int) error {
	if days == 0 {
		return nil
	}
	return s.write(pruneActivitySQL, fmt.Sprintf("-%d days", days))
}

func (s *Store) databaseSize() int64 {
	var size int64
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if info, err := os.Stat(s.path + suffix); err == nil {
			size += info.Size()
		}
	}
	return size
}

func (s *Store) ListOwner(owner string) ([]Resource, error) {
	rows, err := s.read("SELECT owner,kind,id,name,details FROM resources WHERE owner=? ORDER BY kind,name,id", owner)
	if err != nil {
		return nil, err
	}
	out := make([]Resource, 0, len(rows))
	for _, row := range rows {
		out = append(out, Resource{Owner: row[0], Kind: row[1], ID: row[2], Name: row[3], Details: row[4]})
	}
	return out, nil
}

func (s *Store) deleteTunnelHost(owner, hostID, dnsID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.exec("BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer s.exec("ROLLBACK")
	if err := s.step("DELETE FROM resources WHERE owner=? AND ((kind='tunnel_host' AND id=?) OR (kind='tunnel_dns' AND id=?))", owner, hostID, dnsID); err != nil {
		return err
	}
	return s.exec("COMMIT")
}

func (s *Store) InsertResource(r Resource) error {
	return s.write("INSERT INTO resources(owner,kind,id,name,details) VALUES(?,?,?,?,?)", r.Owner, r.Kind, r.ID, r.Name, r.Details)
}

func (s *Store) saveSettings(data string, retention int, prune bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.exec("BEGIN IMMEDIATE"); err != nil {
		return err
	}
	defer s.exec("ROLLBACK")
	if err := s.step("INSERT INTO settings(id,data) VALUES(1,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data", data); err != nil {
		return err
	}
	if prune && retention > 0 {
		if err := s.step(pruneActivitySQL, fmt.Sprintf("-%d days", retention)); err != nil {
			return err
		}
	}
	return s.exec("COMMIT")
}
