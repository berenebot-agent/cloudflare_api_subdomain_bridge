package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	// Embedded tzdata lets named zones (the admin timezone setting) resolve
	// on images without system zoneinfo, such as distroless.
	_ "time/tzdata"
)

type Server struct {
	cfg    Config
	cf     *Cloudflare
	store  *Store
	mu     sync.RWMutex
	admin  adminState
	rateMu sync.Mutex
	rates  map[string][]time.Time
}
type apiError struct {
	Status  int
	Message string
}

func bad(status int, msg string) error { return apiError{status, msg} }
func (e apiError) Error() string       { return e.Message }
func send(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func failure(w http.ResponseWriter, e error) {
	var a apiError
	if errors.As(e, &a) {
		send(w, a.Status, map[string]any{"error": a.Message})
		return
	}
	log.Printf("operation failed (%T)", e)
	send(w, 502, map[string]any{"error": "upstream or storage operation failed; see server logs"})
}
func decode(r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(nil, r.Body, 1024*1024)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return bad(400, "invalid JSON body")
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		return bad(400, "expected one JSON object")
	}
	return nil
}
func secureKey(token, expected string) bool {
	a := sha256.Sum256([]byte(token))
	b := sha256.Sum256([]byte(expected))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}
func (s *Server) authenticate(r *http.Request) (Client, error) {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return Client{}, bad(401, "Bearer API key required")
	}
	t := strings.TrimPrefix(h, "Bearer ")
	if len(t) < 24 {
		return Client{}, bad(401, "invalid API key")
	}
	var c Client
	match := 0
	for _, x := range s.cfg.Clients {
		if secureKey(t, x.Key) {
			c = x
			match++
		}
	}
	if match != 1 || c.Disabled {
		return Client{}, bad(401, "invalid API key")
	}
	return c, nil
}
func (s *Server) route(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.URL.Path == "/healthz" {
		if r.Method != "GET" {
			failure(w, bad(405, "method not allowed"))
			return
		}
		send(w, 200, map[string]any{"status": "ok"})
		return
	}
	if r.URL.Path == "/openapi.json" && r.Method == "GET" {
		serveSpec(w)
		return
	}
	if (r.URL.Path == "/docs" || r.URL.Path == "/") && r.Method == "GET" {
		serveDocs(w, s.cfg.AdminListen == "")
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/api/v1/") {
		failure(w, bad(404, "not found"))
		return
	}
	if r.Method == "GET" {
		s.mu.RLock()
		defer s.mu.RUnlock()
	} else {
		s.mu.Lock()
		defer s.mu.Unlock()
	}
	c, e := s.authenticate(r)
	if e != nil {
		failure(w, e)
		return
	}
	if !s.rateAllow(c.ID) {
		s.auditDenied(c.ID, "rate limit exceeded", 429)
		failure(w, bad(429, "rate limit exceeded"))
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/"), "/")
	if len(parts) > 5 {
		s.auditDenied(c.ID, "not found", 404)
		failure(w, bad(404, "not found"))
		return
	}
	permission := strings.TrimPrefix(requestGroup(r.URL.Path), "/api/v1/")
	if permission != "me" && !hasPermission(c, parts[0]) {
		s.auditDenied(c.ID, "capability not granted", 403)
		failure(w, bad(403, "capability not granted"))
		return
	}
	if s.cf == nil || s.cfg.ZoneID == "" || s.admin.legacy {
		failure(w, bad(503, "Cloudflare is not configured"))
		return
	}
	if r.Method != "GET" {
		defer s.invalidateInventory()
	}
	status := 200
	var result any
	switch parts[0] {
	case "me":
		if len(parts) != 1 || r.Method != "GET" {
			e = bad(405, "method not allowed")
		} else {
			result = map[string]any{"client": c.Name, "scope": c.Scope, "descendants": c.Descendants, "permissions": c.Permissions}
		}
	case "dns":
		status, result, e = s.dns(r, c, parts)
	case "tunnels":
		status, result, e = s.tunnels(r, c, parts)
	case "workers":
		status, result, e = s.workers(r, c, parts)
	case "email":
		status, result, e = s.email(r, c, parts)
	default:
		e = bad(404, "not found")
	}
	// The reason is recorded with the row so the admin timeline can explain a
	// failure without replaying it against Cloudflare.
	detail := ""
	if e != nil {
		var a apiError
		if errors.As(e, &a) {
			status = a.Status
		} else {
			status = 502
		}
		detail = e.Error()
		failure(w, e)
	} else {
		send(w, status, result)
	}
	if ae := s.store.Audit(c.ID, requestMethod(r.Method)+" "+permission, s.activityResource(result), s.redact(detail), status); ae != nil {
		log.Printf("audit write failed: %v", ae)
	}
}

// auditDenied records authorization failures attributable to a client.
func (s *Server) auditDenied(client, detail string, status int) {
	if s.store == nil {
		return
	}
	if ae := s.store.Audit(client, "Request denied", "", s.redact(detail), status); ae != nil {
		log.Printf("audit write failed: %v", ae)
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}
func remoteIP(r *http.Request) string {
	host, _, e := net.SplitHostPort(r.RemoteAddr)
	if e != nil {
		return r.RemoteAddr
	}
	return host
}
func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: 200}
		next.ServeHTTP(rec, r)
		host := remoteIP(r)
		if host == "127.0.0.1" || host == "::1" {
			return
		}
		log.Printf("%s %s %s -> %d %s", host, requestMethod(r.Method), requestGroup(r.URL.Path), rec.status, time.Since(start).Round(time.Millisecond))
	})
}
func (s *Server) rateAllow(name string) bool {
	s.rateMu.Lock()
	defer s.rateMu.Unlock()
	if s.rates == nil {
		s.rates = make(map[string][]time.Time)
	}
	now := time.Now()
	cutoff := now.Add(-time.Minute)
	kept := s.rates[name][:0]
	for _, t := range s.rates[name] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	limit := s.cfg.RatePerMin
	if limit == 0 {
		limit = 120
	}
	if len(kept) >= limit {
		s.rates[name] = kept
		return false
	}
	s.rates[name] = append(kept, now)
	return true
}
func (s *Server) scope(host string, c Client) error {
	if !validHost(host) || !inside(host, c) {
		return bad(403, "hostname outside assigned scope")
	}
	return nil
}

// hostFromPattern recovers the hostname from the exact "host/*" Worker route
// pattern the bridge creates.
func hostFromPattern(pattern string) string { return strings.TrimSuffix(pattern, "/*") }

// workerRoutesInScope fails when a Worker is still routed to a hostname outside
// the caller's current scope. It stops a client whose scope changed (or shrank)
// from mutating a Worker that now serves another client's namespace.
func (s *Server) workerRoutesInScope(r *http.Request, c Client, script string) error {
	existing, e := s.cf.all(r.Context(), s.zone("/workers/routes"))
	if e != nil {
		return e
	}
	for _, v := range existing {
		x, err := parsed[cloudResource](v)
		if err != nil || x.Pattern == "" {
			return bad(502, "Cloudflare returned an invalid Worker route")
		}
		if x.Script == script {
			if e := s.scope(hostFromPattern(x.Pattern), c); e != nil {
				return bad(409, "Worker is routed to a hostname outside your current scope; reconcile before changing it")
			}
		}
	}
	return nil
}

var resourceID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

func validateID(id string) error {
	if !resourceID.MatchString(id) {
		return bad(400, "invalid resource identifier")
	}
	return nil
}
func (s *Server) owned(c Client, kind, id string) (Resource, error) {
	if err := validateID(id); err != nil {
		return Resource{}, err
	}
	item, ok, e := s.store.Get(c.ID, kind, id)
	if e != nil {
		return Resource{}, e
	}
	if !ok {
		return Resource{}, bad(404, "resource not owned by client")
	}
	return item, nil
}

func randomID() string {
	b := make([]byte, 10)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return hex.EncodeToString(b)
}
func (s *Server) zone(p string) string    { return "/zones/" + enc(s.cfg.ZoneID) + p }
func (s *Server) account(p string) string { return "/accounts/" + enc(s.cfg.AccountID) + p }
func cfID(raw json.RawMessage) (string, error) {
	var v struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(raw, &v) != nil || v.ID == "" {
		return "", errors.New("missing Cloudflare resource ID")
	}
	return v.ID, nil
}
func parsed[T any](raw json.RawMessage) (T, error) {
	var v T
	e := json.Unmarshal(raw, &v)
	return v, e
}

// adoptDataDir hands the data directory to the unprivileged runtime UID. The
// image starts as root only so a bind mount Docker created as root-owned can
// be claimed; runEntrypoint then drops privileges. Ownership and the owner-only
// mode are the goal, but they are a means, not a requirement: a filesystem that
// rejects the chown or chmod (user-namespace remap, read-only mount) only
// warns, leaving the actionable message from ensureDataDir.
func adoptDataDir(dir string, uid, gid int) error {
	if _, e := os.Stat(dir); os.IsNotExist(e) {
		return nil
	} else if e != nil {
		return e
	}
	if e := os.Chown(dir, uid, gid); e != nil {
		log.Printf("warning: cannot chown %s to %d:%d: %v", dir, uid, gid, e)
	}
	if _, e := os.Stat(dir); e == nil {
		if e := os.Chmod(dir, 0700); e != nil {
			log.Printf("warning: cannot restrict %s to owner-only: %v", dir, e)
		}
	}
	return nil
}

// dropPrivileges switches to uid:gid permanently and verifies the change took
// effect: without CAP_SETUID/SETGID (the common cap_drop: [ALL]) the syscalls
// fail, and a partial drop must never leave the bridge running as root.
func dropPrivileges(uid, gid int) error {
	if os.Geteuid() != 0 || uid == 0 {
		return nil
	}
	e := syscall.Setgroups([]int{gid})
	if e == nil {
		e = syscall.Setgid(gid)
	}
	if e == nil {
		e = syscall.Setuid(uid)
	}
	if e == nil && os.Geteuid() != uid {
		e = fmt.Errorf("setuid(%d) had no effect", uid)
	}
	if e != nil {
		return fmt.Errorf("cannot drop privileges to %d:%d: %v (the container needs CAP_SETUID and CAP_SETGID while it starts)", uid, gid, e)
	}
	return nil
}

// runEntrypoint is the container start path: claim the data directory, drop
// to the runtime user, then exec the bridge as that user. Only the first step
// can need root, so a data directory already owned by the runtime user (docker
// run --user) starts with no privilege at all.
func runEntrypoint() error {
	uid, gid := 10001, 10001
	if v, e := strconv.Atoi(os.Getenv("BRIDGE_UID")); e == nil && v > 0 {
		uid = v
	}
	if v, e := strconv.Atoi(os.Getenv("BRIDGE_GID")); e == nil && v > 0 {
		gid = v
	}
	dir := os.Getenv("BRIDGE_DATA_DIR")
	if dir == "" {
		dir = "/data"
	}
	if e := adoptDataDir(dir, uid, gid); e != nil {
		return fmt.Errorf("cannot prepare data directory %s: %v", dir, e)
	}
	if e := dropPrivileges(uid, gid); e != nil {
		return e
	}
	self, e := os.Executable()
	if e != nil {
		return e
	}
	return syscall.Exec(self, []string{self}, os.Environ())
}

// ensureDataDir creates the data directory if it is missing. Permission
// tightening and the SQLite journal files are applied to what the process
// can own; a directory the operator prepared (bind mount, restore) is used
// as-is, and an existing database is not refused when its parent cannot be
// chmodded.
func ensureDataDir(dir, dbPath string) error {
	created := false
	if _, e := os.Stat(dir); os.IsNotExist(e) {
		if e = os.MkdirAll(dir, 0700); e != nil {
			return e
		}
		created = true
	}
	if e := os.Chmod(dir, 0700); e != nil {
		if created {
			return e
		}
		// A bind mount owned by another user (Docker creates ./data as
		// root) cannot be chmodded, and the ledger cannot be written either.
		// Probe before SQLite produces a bare "unable to open database file".
		probe := filepath.Join(dir, ".bridge-write-test")
		if f, err := os.OpenFile(probe, os.O_CREATE|os.O_WRONLY, 0600); err == nil {
			f.Close()
			os.Remove(probe)
			log.Printf("warning: cannot restrict %s to mode 0700: %v", dir, e)
		} else {
			return fmt.Errorf("cannot write to data directory %s: %v (running as uid %d; the directory must be owned by that user, e.g. sudo chown 10001:10001 data)", dir, err, os.Getuid())
		}
	}
	if _, e := os.Stat(dbPath); e == nil {
		if e = os.Chmod(dbPath, 0600); e != nil {
			log.Printf("warning: cannot restrict %s to mode 0600: %v", dbPath, e)
		}
	}
	return nil
}

// tzLogWriter prepends each log record with a timestamp in the configured
// timezone. The stdlib logger emits one Write per record, so formatting
// here replaces its Ldate|Ltime flags (disabled in main) and lets the
// admin timezone setting drive log times without touching time.Local.
type tzLogWriter struct{ w io.Writer }

func (l tzLogWriter) Write(p []byte) (int, error) {
	stamp := time.Now().In(timezoneLocation()).Format("2006/01/02 15:04:05 ")
	if _, err := io.WriteString(l.w, stamp); err != nil {
		return 0, err
	}
	n, err := l.w.Write(p)
	if err != nil {
		return 0, err
	}
	return n + len(stamp), nil
}

func main() {
	log.SetOutput(tzLogWriter{os.Stderr})
	log.SetFlags(0)
	if len(os.Args) == 2 && os.Args[1] == "--entrypoint" {
		if e := runEntrypoint(); e != nil {
			log.Fatal(e)
		}
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "--healthcheck" {
		port := os.Getenv("BRIDGE_PORT")
		if port == "" {
			port = "8080"
		}
		host := "127.0.0.1"
		if ip := net.ParseIP(os.Getenv("BRIDGE_LISTEN_ADDR")); ip != nil && !ip.IsUnspecified() {
			host = ip.String()
		}
		resp, e := (&http.Client{Timeout: 3 * time.Second}).Get("http://" + net.JoinHostPort(host, port) + "/healthz")
		if e != nil || resp.StatusCode != 200 {
			os.Exit(1)
		}
		resp.Body.Close()
		return
	}
	c, e := LoadConfig()
	if e != nil {
		const bar = "!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!!"
		log.Printf("\n%s\n!! CONFIGURATION ERROR - refusing to start\n!! %v\n%s", bar, e, bar)
		os.Exit(1)
	}
	dbPath := filepath.Join(c.DataDir, "bridge.db")
	if e = ensureDataDir(c.DataDir, dbPath); e != nil {
		log.Fatal(e)
	}
	store, e := OpenStore(dbPath)
	if e != nil {
		log.Fatal(e)
	}
	defer store.Close()
	s := &Server{cfg: c, store: store}
	if e = s.loadAdmin(&Cloudflare{
		Base: "https://api.cloudflare.com/client/v4",
		Client: &http.Client{Timeout: 25 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}); e != nil {
		log.Fatal(e)
	}
	if s.admin.legacy {
		log.Print(legacyLedgerMessage)
	}
	start := func(addr string, handler http.Handler) {
		srv := &http.Server{Addr: addr, Handler: s.logRequests(handler), ReadHeaderTimeout: 8 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 4 * time.Minute, IdleTimeout: 60 * time.Second}
		log.Printf("listening on %s", addr)
		log.Fatal(srv.ListenAndServe())
	}
	go s.runMaintenance(context.Background())
	if c.AdminListen != "" {
		go start(c.AdminListen, http.HandlerFunc(s.adminRoute))
	}
	start(c.Listen, http.HandlerFunc(s.mainRoute))
}

func requestMethod(method string) string {
	switch method {
	case "GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS":
		return method
	default:
		return "OTHER"
	}
}

func requestGroup(path string) string {
	if strings.HasPrefix(path, "/api/v1/") {
		group, _, _ := strings.Cut(strings.TrimPrefix(path, "/api/v1/"), "/")
		switch group {
		case "me", "dns", "email", "workers", "tunnels":
			return "/api/v1/" + group
		}
	}
	return "/"
}
