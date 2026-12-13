package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

var clients = []Client{
	{ID: "hermes", Name: "hermes", Key: strings.Repeat("a", 32), Scope: "hermes.example.com", Descendants: true, Permissions: []string{"dns", "workers", "tunnels", "email"}},
	{ID: "mail", Name: "mail", Key: strings.Repeat("b", 32), Scope: "mail.example.com", Descendants: true, Permissions: []string{"dns", "workers", "tunnels", "email"}},
}

func newServer(t *testing.T, upstream http.HandlerFunc) (*Server, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	db, e := openTestStore(filepath.Join(dir, "bridge.db"))
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(db.Close)
	up := httptest.NewServer(upstream)
	t.Cleanup(up.Close)
	s := &Server{cfg: Config{ZoneID: "zone", AccountID: "account", ZoneName: "example.com", Clients: clients}, cf: &Cloudflare{Base: up.URL, Token: "fake-upstream"}, store: db}
	return s, up
}

// openTestStore opens a throwaway database in the suite's fast mode. Every
// test gets its own t.TempDir() database, and synchronous=OFF only skips
// fsync on commit; the data is still written and readable in-process exactly
// as production would see it. Production uses OpenStore, which keeps full
// durability. See docs/testing-performance.md.
func openTestStore(path string) (*Store, error) {
	return OpenStoreWith(path, StoreOptions{UnsafeFastWrite: true})
}
func req(s *Server, method, path, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.route(w, r)
	return w
}
func cfok(w http.ResponseWriter, result any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"success": true, "result": result})
}
func TestAuthMinimumKeyLength(t *testing.T) {
	b := begin(t)
	defer b.end()
	short := strings.Repeat("c", 24)
	s, _ := newServer(t, func(w http.ResponseWriter, r *http.Request) { cfok(w, []any{}) })
	s.cfg.Clients = []Client{{ID: "shortkey", Name: "shortkey", Key: short, Scope: "short.example.com", Descendants: true, Permissions: []string{"dns"}}}
	if w := req(s, "GET", "/api/v1/me", short, ""); w.Code != 200 {
		t.Fatalf("24-byte key rejected: %d %s", w.Code, w.Body.String())
	}
	if w := req(s, "GET", "/api/v1/me", strings.Repeat("c", 23), ""); w.Code != 401 {
		t.Fatalf("too-short key accepted: %d", w.Code)
	}
}

func TestScopeRecheckBlocksStaleAuthority(t *testing.T) {
	b := begin(t)
	defer b.end()
	s, _ := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/zones/zone/workers/routes":
			cfok(w, []any{map[string]any{"id": "r1", "pattern": "app.mail.example.com/*", "script": "cfb-hermes-x"}})
		default:
			cfok(w, map[string]any{"id": "ok"})
		}
	})
	if e := s.store.Put(Resource{Owner: "hermes", Kind: "worker", ID: "cfb-hermes-x", Name: "x"}); e != nil {
		t.Fatal(e)
	}
	w := req(s, "PUT", "/api/v1/workers/cfb-hermes-x", clients[0].Key, `{"script":"export default {fetch(){return new Response('hi')}}"}`)
	if w.Code != 409 {
		t.Fatalf("worker with out-of-scope route updated: %d %s", w.Code, w.Body.String())
	}

	if e := s.store.Put(Resource{Owner: "hermes", Kind: "tunnel", ID: "t1", Name: "t"}); e != nil {
		t.Fatal(e)
	}
	if e := s.store.Put(Resource{Owner: "hermes", Kind: "tunnel_host", ID: "t1|app.mail.example.com", Name: "app.mail.example.com", Details: `{"hostname":"app.mail.example.com","service":"http://x"}`}); e != nil {
		t.Fatal(e)
	}
	w = req(s, "GET", "/api/v1/tunnels/t1/token", clients[0].Key, "")
	if w.Code != 409 {
		t.Fatalf("token for out-of-scope tunnel returned: %d %s", w.Code, w.Body.String())
	}
}

func TestTunnelHostnameDeleteResumes(t *testing.T) {
	b := begin(t)
	defer b.end()
	dnsPresent := true
	cf := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/accounts/account/cfd_tunnel/t1/configurations":
			cfok(w, map[string]any{"config": map[string]any{"ingress": []any{map[string]any{"service": "http_status:404"}}, "warp-routing": map[string]any{"enabled": false}}})
			return
		case "/zones/zone/dns_records/d1":
			if r.Method == "GET" && !dnsPresent {
				cf404(w)
				return
			}
			if r.Method == "GET" && dnsPresent {
				cfok(w, map[string]any{"id": "d1", "name": "app.hermes.example.com", "type": "CNAME", "content": "t1.cfargotunnel.com", "proxied": true, "ttl": 1})
				return
			}
		}
		cfok(w, map[string]any{"ok": true})
	}
	s, _ := newServer(t, cf)
	if e := s.store.Put(Resource{Owner: "hermes", Kind: "tunnel", ID: "t1", Name: "t"}); e != nil {
		t.Fatal(e)
	}
	if e := s.store.Put(Resource{Owner: "hermes", Kind: "tunnel_host", ID: "t1|app.hermes.example.com", Name: "app.hermes.example.com", Details: `{"hostname":"app.hermes.example.com","service":"http://x","dns_id":"d1"}`}); e != nil {
		t.Fatal(e)
	}
	if e := s.store.Put(Resource{Owner: "hermes", Kind: "tunnel_dns", ID: "d1", Name: "app.hermes.example.com"}); e != nil {
		t.Fatal(e)
	}
	// Ingress already lacks the hostname and DNS is gone: a retry must succeed.
	dnsPresent = false
	w := req(s, "DELETE", "/api/v1/tunnels/t1/hostnames/app.hermes.example.com", clients[0].Key, "")
	if w.Code != 200 {
		t.Fatalf("resumable delete failed: %d %s", w.Code, w.Body.String())
	}
	if _, ok, _ := s.store.Get("hermes", "tunnel_dns", "d1"); ok {
		t.Fatal("tunnel_dns guard row not cleaned up")
	}
}

func TestDNSPriorityZeroAndProxiedFalseSerialized(t *testing.T) {
	b := begin(t)
	defer b.end()
	var got map[string]any
	cf := func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			cfok(w, []any{})
			return
		}
		json.NewDecoder(r.Body).Decode(&got)
		cfok(w, map[string]any{"id": "d1", "name": "app.hermes.example.com", "type": "MX", "content": "mx.example.com"})
	}
	s, _ := newServer(t, cf)
	w := req(s, "POST", "/api/v1/dns", clients[0].Key, `{"name":"app.hermes.example.com","type":"MX","content":"mx.example.com","priority":0,"proxied":false}`)
	if w.Code != 201 {
		t.Fatalf("mx create failed: %d %s", w.Code, w.Body.String())
	}
	if p, ok := got["priority"]; !ok || p.(float64) != 0 {
		t.Fatalf("priority 0 not serialized: %v", got["priority"])
	}
	if _, ok := got["proxied"]; !ok {
		t.Fatal("proxied false not serialized")
	}
}

func TestStorePutAllAtomic(t *testing.T) {
	b := begin(t)
	defer b.end()
	s, e := openTestStore(filepath.Join(t.TempDir(), "db.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if e = s.Put(Resource{Owner: "a", Kind: "k", ID: "x", Name: "x"}); e != nil {
		t.Fatal(e)
	}
	e = s.PutAll(
		Resource{Owner: "a", Kind: "k", ID: "y", Name: "y"},
		Resource{Owner: "b", Kind: "k", ID: "x", Name: "x"},
	)
	if e == nil {
		t.Fatal("conflicting PutAll succeeded")
	}
	if _, ok, _ := s.Get("a", "k", "y"); ok {
		t.Fatal("PutAll left a partial write after rollback")
	}
}

func TestStoreGetFailsClosedOnError(t *testing.T) {
	b := begin(t)
	defer b.end()
	s, e := openTestStore(filepath.Join(t.TempDir(), "db.sqlite"))
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	if e = s.exec("DROP TABLE resources"); e != nil {
		t.Fatal(e)
	}
	if _, _, e = s.Get("a", "k", "x"); e == nil {
		t.Fatal("Get hid a storage error as not-found")
	}
}

func TestEmailPaginationPageSize(t *testing.T) {
	b := begin(t)
	defer b.end()
	var perPage string
	cf := func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			cfok(w, map[string]any{"id": "rule1"})
			return
		}
		perPage = r.URL.Query().Get("per_page")
		cfok(w, []any{})
	}
	s, _ := newServer(t, cf)
	w := req(s, "POST", "/api/v1/email", clients[0].Key, `{"address":"team@hermes.example.com","action":"drop"}`)
	if w.Code != 201 {
		t.Fatalf("email create failed: %d %s", w.Code, w.Body.String())
	}
	if perPage != "50" {
		t.Fatalf("email list per_page = %q, want 50", perPage)
	}
}

func TestWorkerUploadsUnderItsLabel(t *testing.T) {
	b := begin(t)
	defer b.end()
	// Retain the exact operator-selected name, reserving it before upload.
	var uploadPath, subdomainPath, reservedName string
	cf := func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/accounts/account/workers/scripts":
			cfok(w, []any{})
		case r.Method == http.MethodPost && r.URL.Path == "/accounts/account/workers/workers":
			var v struct {
				Name string `json:"name"`
			}
			_ = json.NewDecoder(r.Body).Decode(&v)
			reservedName = v.Name
			cfok(w, map[string]any{"id": "immutable-new-worker-id", "name": v.Name})
		case strings.HasSuffix(r.URL.Path, "/subdomain"):
			subdomainPath = r.URL.Path
			cfok(w, map[string]any{"enabled": false})
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/workers/scripts/"):
			uploadPath = r.URL.Path
			cfok(w, map[string]any{"id": "email-sonnyxiatnet"})
		default:
			t.Errorf("unexpected Cloudflare call %s %s", r.Method, r.URL.Path)
			cfok(w, map[string]any{"id": "unexpected"})
		}
	}
	s, _ := newServer(t, cf)
	w := req(s, "POST", "/api/v1/workers", clients[0].Key, `{"label":"email-sonnyxiatnet","script":"export default {fetch(){return new Response('ok')}}"}`)
	if w.Code != 201 {
		t.Fatalf("worker create failed: %d %s", w.Code, w.Body.String())
	}
	want := "/accounts/account/workers/scripts/email-sonnyxiatnet"
	if uploadPath != want || reservedName != "email-sonnyxiatnet" {
		t.Errorf("unsafe create: upload=%q reservation=%q", uploadPath, reservedName)
	}
	if subdomainPath != want+"/subdomain" {
		t.Errorf("disabled public URL at %q, want %q", subdomainPath, want+"/subdomain")
	}
	var body struct {
		ID string `json:"id"`
	}
	if e := json.Unmarshal(w.Body.Bytes(), &body); e != nil {
		t.Fatal(e)
	}
	if body.ID != "email-sonnyxiatnet" {
		t.Errorf("created id = %q, want the label", body.ID)
	}
}

// A client cannot overwrite an unmanaged or foreign Cloudflare Worker by
// supplying its name as the label. No mutating request may reach Cloudflare.
func TestWorkerCreateRejectsExistingCloudflareWorker(t *testing.T) {
	b := begin(t)
	defer b.end()
	mutations := 0
	cf := func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/accounts/account/workers/scripts" {
			cfok(w, []any{map[string]any{"id": "existing-production-worker"}})
			return
		}
		mutations++
		cfok(w, map[string]any{"id": "unexpected"})
	}
	s, _ := newServer(t, cf)
	w := req(s, "POST", "/api/v1/workers", clients[0].Key, `{"label":"existing-production-worker","script":"export default {fetch(){return new Response('overwrite')}}"}`)
	if w.Code != 409 || mutations != 0 {
		t.Fatalf("existing account Worker not protected: code=%d mutations=%d", w.Code, mutations)
	}
}

func TestWorkerCreateRejectsStoredNameCollision(t *testing.T) {
	b := begin(t)
	defer b.end()
	upstreamCalls := 0
	s, _ := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls++
		cfok(w, []any{})
	})
	// Another client already owns this script in the ledger.
	if e := s.store.Put(Resource{Owner: "mail", Kind: "worker", ID: "shared-worker", Name: "shared-worker"}); e != nil {
		t.Fatal(e)
	}
	w := req(s, "POST", "/api/v1/workers", clients[0].Key, `{"label":"shared-worker","script":"export default {fetch(){return new Response('overwrite')}}"}`)
	if w.Code != 409 || upstreamCalls != 0 {
		t.Fatalf("owned Worker collision not rejected: code=%d calls=%d", w.Code, upstreamCalls)
	}
}

// A competing Worker created after the list preflight must be rejected by
// Cloudflare's dedicated CREATE endpoint, without uploading or deleting it.
func TestWorkerCreateReservationConflictNeverOverwritesOrDeletes(t *testing.T) {
	b := begin(t)
	defer b.end()
	uploads, deletes, reservations := 0, 0, 0
	cf := func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/accounts/account/workers/scripts":
			cfok(w, []any{})
		case r.Method == http.MethodPost && r.URL.Path == "/accounts/account/workers/workers":
			reservations++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []any{map[string]any{"code": 10020, "message": "Worker name exists"}}})
		case r.Method == http.MethodPut:
			uploads++
			cfok(w, map[string]any{"id": "unexpected"})
		case r.Method == http.MethodDelete:
			deletes++
			cfok(w, map[string]any{"deleted": true})
		default:
			t.Errorf("unexpected Cloudflare request %s %s", r.Method, r.URL.Path)
			cfok(w, map[string]any{})
		}
	}
	s, _ := newServer(t, cf)
	w := req(s, "POST", "/api/v1/workers", clients[0].Key, `{"label":"raced-worker","script":"export default {fetch(){return new Response('hi')}}"}`)
	if w.Code != 409 || reservations != 1 || uploads != 0 || deletes != 0 {
		t.Fatalf("reservation failure unsafe: code=%d reserves=%d uploads=%d deletes=%d", w.Code, reservations, uploads, deletes)
	}
}

func TestWorkerCreateFailedUploadRollsBackReservation(t *testing.T) {
	b := begin(t)
	defer b.end()
	uploads, deletes := 0, 0
	cf := func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/accounts/account/workers/scripts":
			cfok(w, []any{})
		case r.Method == http.MethodPost && r.URL.Path == "/accounts/account/workers/workers":
			cfok(w, map[string]any{"id": "unique-reservation", "name": "chosen-name"})
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/workers/scripts/"):
			uploads++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []any{map[string]any{"code": 1000, "message": "bad upload"}}})
		case r.Method == http.MethodDelete && r.URL.Path == "/accounts/account/workers/scripts/chosen-name":
			deletes++
			cfok(w, map[string]any{"ok": true})
		default:
			t.Errorf("unexpected Cloudflare request %s %s", r.Method, r.URL.Path)
			cfok(w, map[string]any{})
		}
	}
	s, _ := newServer(t, cf)
	w := req(s, "POST", "/api/v1/workers", clients[0].Key, `{"label":"chosen-name","script":"export default {fetch(){return new Response('hi')}}"}`)
	if w.Code != 502 || uploads != 1 || deletes != 1 {
		t.Fatalf("reservation rollback unsafe: code=%d uploads=%d deletes=%d", w.Code, uploads, deletes)
	}
}

func TestWorkerCreateFailsClosedWhenListUnavailable(t *testing.T) {
	b := begin(t)
	defer b.end()
	writes := 0
	cf := func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes++
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": false, "errors": []any{map[string]any{"code": 9109, "message": "no list permission"}},
		})
	}
	s, _ := newServer(t, cf)
	w := req(s, "POST", "/api/v1/workers", clients[0].Key, `{"label":"new-worker","script":"export default {fetch(){return new Response('hi')}}"}`)
	if w.Code != 502 || writes != 0 {
		t.Fatalf("Worker upload attempted without collision check: code=%d writes=%d", w.Code, writes)
	}
}

func TestWorkerMockRejectsUnexpected(t *testing.T) {
	b := begin(t)
	defer b.end()
	s, _ := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/accounts/account/workers/scripts/cfb-hermes-x":
			if r.Method == http.MethodPut {
				cfok(w, map[string]any{"id": "cfb-hermes-x"})
				return
			}
		case "/accounts/account/workers/scripts/cfb-hermes-x/subdomain":
			cfok(w, map[string]any{"enabled": false})
			return
		case "/zones/zone/workers/routes":
			cfok(w, []any{})
			return
		}
		t.Errorf("unexpected upstream request: %s %s", r.Method, r.URL.Path)
		cfok(w, map[string]any{"id": "unexpected"})
	})
	if e := s.store.Put(Resource{Owner: "hermes", Kind: "worker", ID: "cfb-hermes-x", Name: "x"}); e != nil {
		t.Fatal(e)
	}
	w := req(s, "PUT", "/api/v1/workers/cfb-hermes-x", clients[0].Key, `{"script":"export default {fetch(){return new Response('hi')}}"}`)
	if w.Code != 200 {
		t.Fatalf("worker update failed: %d %s", w.Code, w.Body.String())
	}
}

func TestEmailDriftOnActionChange(t *testing.T) {
	b := begin(t)
	defer b.end()
	cf := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/zones/zone/email/routing/rules/rule1":
			// Stored rule was forward; Cloudflare now says drop.
			cfok(w, map[string]any{
				"id":       "rule1",
				"matchers": []any{map[string]any{"type": "literal", "field": "to", "value": "team@hermes.example.com"}},
				"actions":  []any{map[string]any{"type": "drop"}},
			})
		default:
			cfok(w, map[string]any{})
		}
	}
	s, _ := newServer(t, cf)
	if e := s.store.Put(Resource{Owner: "hermes", Kind: "email_rule", ID: "rule1", Name: "team@hermes.example.com", Details: "forward:dest@example.net"}); e != nil {
		t.Fatal(e)
	}
	w := req(s, "DELETE", "/api/v1/email/rule1", clients[0].Key, "")
	if w.Code != 409 {
		t.Fatalf("action change not detected: %d %s", w.Code, w.Body.String())
	}
}

func TestDNSManagedRecordFailClosed(t *testing.T) {
	b := begin(t)
	defer b.end()
	cf := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/zones/zone/dns_records/a1":
			cfok(w, map[string]any{"id": "a1", "name": "app.hermes.example.com", "type": "A", "content": "198.51.100.1"})
		default:
			cfok(w, map[string]any{"ok": true})
		}
	}
	s, _ := newServer(t, cf)
	if e := s.store.exec("DROP TABLE resources"); e != nil {
		t.Fatal(e)
	}
	w := req(s, "DELETE", "/api/v1/dns/a1", clients[0].Key, "")
	if w.Code != 502 {
		t.Fatalf("storage error not surfaced: %d %s", w.Code, w.Body.String())
	}
}

func TestDNSIsolationAndMutations(t *testing.T) {
	b := begin(t)
	defer b.end()
	var mu sync.Mutex
	mutations := 0
	cf := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method != "GET" {
			mutations++
		}
		switch r.URL.Path {
		case "/zones/zone/dns_records":
			cfok(w, []any{map[string]any{"id": "a1", "name": "app.hermes.example.com", "type": "A", "content": "198.51.100.1"}, map[string]any{"id": "b1", "name": "mail.example.com", "type": "A", "content": "198.51.100.2"}})
		case "/zones/zone/dns_records/a1":
			cfok(w, map[string]any{"id": "a1", "name": "app.hermes.example.com", "type": "A", "content": "198.51.100.1"})
		case "/zones/zone/dns_records/b1":
			cfok(w, map[string]any{"id": "b1", "name": "mail.example.com", "type": "A", "content": "198.51.100.2"})
		default:
			cfok(w, map[string]any{"id": "other"})
		}
	}
	s, _ := newServer(t, cf)
	token := clients[0].Key
	w := req(s, "GET", "/api/v1/dns", token, "")
	if w.Code != 200 || strings.Contains(w.Body.String(), "mail.example.com") {
		t.Fatalf("list leaked data: %d %s", w.Code, w.Body.String())
	}
	w = req(s, "PATCH", "/api/v1/dns/b1", token, `{"name":"app.hermes.example.com","type":"A","content":"198.51.100.3"}`)
	if w.Code != 403 {
		t.Fatalf("foreign record patched: %d", w.Code)
	}
	w = req(s, "PATCH", "/api/v1/dns/a1", token, `{"name":"mail.example.com","type":"A","content":"198.51.100.3"}`)
	if w.Code != 403 {
		t.Fatalf("record moved out of scope: %d", w.Code)
	}
	w = req(s, "POST", "/api/v1/dns", token, `{"name":"evilhermes.example.com","type":"A","content":"198.51.100.3"}`)
	if w.Code != 403 {
		t.Fatalf("prefix trick accepted: %d", w.Code)
	}
	w = req(s, "GET", "/api/v1/dns/a1", clients[1].Key, "")
	if w.Code != 403 {
		t.Fatal("client mail accessed hermes record")
	}
	mu.Lock()
	n := mutations
	mu.Unlock()
	if n != 0 {
		t.Errorf("out-of-scope request caused %d upstream mutations", n)
	}
	if e := s.store.Put(Resource{Owner: "hermes", Kind: "tunnel_dns", ID: "a1", Name: "app.hermes.example.com"}); e != nil {
		t.Fatal(e)
	}
	w = req(s, "DELETE", "/api/v1/dns/a1", token, "")
	if w.Code != 409 {
		t.Fatalf("managed tunnel DNS deleted: %d", w.Code)
	}
}

func TestDNSCreateRejectsExistingName(t *testing.T) {
	b := begin(t)
	defer b.end()
	var mu sync.Mutex
	mutations := 0
	existing := []any{map[string]any{"id": "a1", "name": "app.hermes.example.com", "type": "CNAME", "content": "target.example.net"}}
	cf := func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == "GET" {
			cfok(w, existing)
			return
		}
		mutations++
		cfok(w, map[string]any{"id": "new"})
	}
	s, _ := newServer(t, cf)
	w := req(s, "POST", "/api/v1/dns", clients[0].Key, `{"name":"app.hermes.example.com","type":"A","content":"198.51.100.9"}`)
	if w.Code != 409 {
		t.Fatalf("CNAME collision not rejected: %d %s", w.Code, w.Body.String())
	}
	mu.Lock()
	n := mutations
	mu.Unlock()
	if n != 0 {
		t.Fatalf("collision caused %d upstream mutation(s)", n)
	}
}

func TestDNSSameTypeRecordsAllowed(t *testing.T) {
	b := begin(t)
	defer b.end()
	cases := []struct {
		name     string
		existing []any
		body     string
	}{
		{"second A", []any{map[string]any{"id": "a1", "name": "app.hermes.example.com", "type": "A", "content": "198.51.100.1"}}, `{"name":"app.hermes.example.com","type":"A","content":"198.51.100.2"}`},
		{"AAAA beside A", []any{map[string]any{"id": "a1", "name": "app.hermes.example.com", "type": "A", "content": "198.51.100.1"}}, `{"name":"app.hermes.example.com","type":"AAAA","content":"2001:db8::1"}`},
		{"different TXT", []any{map[string]any{"id": "t1", "name": "app.hermes.example.com", "type": "TXT", "content": "v=spf1 -all"}}, `{"name":"app.hermes.example.com","type":"TXT","content":"verify=abc"}`},
		{"second MX", []any{map[string]any{"id": "m1", "name": "app.hermes.example.com", "type": "MX", "content": "mx1.example.net", "priority": 10}}, `{"name":"app.hermes.example.com","type":"MX","content":"mx2.example.net","priority":20}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cf := func(w http.ResponseWriter, r *http.Request) {
				if r.Method == "GET" {
					cfok(w, tc.existing)
					return
				}
				cfok(w, map[string]any{"id": "new"})
			}
			s, _ := newServer(t, cf)
			w := req(s, "POST", "/api/v1/dns", clients[0].Key, tc.body)
			if w.Code != 201 {
				t.Fatalf("legitimate record rejected: %d %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestDNSCreateRejectsExactDuplicate(t *testing.T) {
	b := begin(t)
	defer b.end()
	existing := []any{map[string]any{"id": "m1", "name": "app.hermes.example.com", "type": "MX", "content": "mx1.example.net", "priority": 10}}
	cf := func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			cfok(w, existing)
			return
		}
		cfok(w, map[string]any{"id": "new"})
	}
	s, _ := newServer(t, cf)
	w := req(s, "POST", "/api/v1/dns", clients[0].Key, `{"name":"app.hermes.example.com","type":"MX","content":"mx1.example.net","priority":10}`)
	if w.Code != 409 {
		t.Fatalf("exact duplicate not rejected: %d %s", w.Code, w.Body.String())
	}
	w = req(s, "POST", "/api/v1/dns", clients[0].Key, `{"name":"app.hermes.example.com","type":"CNAME","content":"target.example.net"}`)
	if w.Code != 409 {
		t.Fatalf("CNAME beside MX not rejected: %d %s", w.Code, w.Body.String())
	}
}

func TestDNSCreateMapsUpstreamConflict(t *testing.T) {
	b := begin(t)
	defer b.end()
	cf := func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			cfok(w, []any{})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]any{"success": false, "result": nil, "errors": []any{map[string]any{"code": 81057, "message": "Record already exists"}}})
	}
	s, _ := newServer(t, cf)
	w := req(s, "POST", "/api/v1/dns", clients[0].Key, `{"name":"app.hermes.example.com","type":"A","content":"198.51.100.9"}`)
	if w.Code != 409 {
		t.Fatalf("upstream conflict not mapped: %d %s", w.Code, w.Body.String())
	}
}

func TestDNSNonexistentIDReturns404(t *testing.T) {
	b := begin(t)
	defer b.end()
	cf := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]any{"success": false, "result": nil, "errors": []any{map[string]any{"code": 81044, "message": "Record not found"}}})
	}
	s, _ := newServer(t, cf)
	for _, method := range []string{"GET", "PATCH", "DELETE"} {
		body := ""
		if method == "PATCH" {
			body = `{"name":"app.hermes.example.com","type":"A","content":"198.51.100.3"}`
		}
		w := req(s, method, "/api/v1/dns/00000000000000000000000000000000", clients[0].Key, body)
		if w.Code != 404 {
			t.Fatalf("%s nonexistent id: got %d %s", method, w.Code, w.Body.String())
		}
	}
}
func TestTunnelOwnershipAndToken(t *testing.T) {
	b := begin(t)
	defer b.end()
	calls := 0
	cf := func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch r.URL.Path {
		case "/accounts/account/cfd_tunnel":
			cfok(w, map[string]any{"id": "tunnel-123"})
		case "/accounts/account/cfd_tunnel/tunnel-123/configurations":
			if r.Method == "GET" {
				cfok(w, map[string]any{"config": map[string]any{"ingress": []any{map[string]any{"service": "http_status:404"}}, "warp-routing": map[string]any{"enabled": false}}})
			} else {
				cfok(w, map[string]any{"ok": true})
			}
		case "/accounts/account/cfd_tunnel/tunnel-123/token":
			cfok(w, "secret-connector-token")
		case "/accounts/account/cfd_tunnel/tunnel-123":
			cfok(w, map[string]any{"id": "tunnel-123"})
		default:
			cfok(w, map[string]any{"id": "random"})
		}
	}
	s, _ := newServer(t, cf)
	w := req(s, "POST", "/api/v1/tunnels", clients[0].Key, `{"name":"backend"}`)
	if w.Code != 201 {
		t.Fatalf("create failed: %d %s", w.Code, w.Body.String())
	}
	before := calls
	for _, path := range []string{"/api/v1/tunnels/tunnel-123", "/api/v1/tunnels/tunnel-123/token"} {
		w = req(s, "GET", path, clients[1].Key, "")
		if w.Code != 404 {
			t.Errorf("foreign tunnel visible: %d %s", w.Code, path)
		}
	}
	if calls != before {
		t.Errorf("foreign client triggered upstream Cloudflare calls")
	}
	w = req(s, "GET", "/api/v1/tunnels/tunnel-123/token", clients[0].Key, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "secret-connector-token") {
		t.Fatalf("owner denied token: %d %s", w.Code, w.Body.String())
	}
	w = req(s, "POST", "/api/v1/tunnels/tunnel-123/hostnames", clients[0].Key, `{"hostname":"app.mail.example.com","service":"http://localhost:8080"}`)
	if w.Code != 403 {
		t.Fatalf("out of scope tunnel hostname accepted: %d", w.Code)
	}
	w = req(s, "POST", "/api/v1/tunnels/tunnel-123/hostnames", clients[0].Key, `{"hostname":"app.hermes.example.com","service":"file:///etc/passwd"}`)
	if w.Code != 400 {
		t.Fatalf("unwanted service accepted: %d", w.Code)
	}
}
func TestWorkerAndEmailOwnership(t *testing.T) {
	b := begin(t)
	defer b.end()
	cf := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/zones/zone/workers/routes", "/zones/zone/email/routing/rules", "/accounts/account/workers/scripts":
			cfok(w, []any{})
		case "/accounts/account/workers/workers":
			cfok(w, map[string]any{"id": "immutable-new-worker-id", "name": "hello"})
		case "/accounts/account/workers/scripts/cfb-hermes-123/subdomain":
			cfok(w, map[string]any{"enabled": false})
		default:
			cfok(w, map[string]any{"id": "id123"})
		}
	}
	s, _ := newServer(t, cf)
	w := req(s, "POST", "/api/v1/workers", clients[0].Key, `{"label":"hello","script":"export default {fetch(){return new Response('ok')}}"}`)
	if w.Code != 201 {
		t.Fatalf("Worker creation failed: %d %s", w.Code, w.Body.String())
	}
	var body struct {
		ID string `json:"id"`
	}
	if e := json.Unmarshal(w.Body.Bytes(), &body); e != nil {
		t.Fatal(e)
	}
	w = req(s, "POST", "/api/v1/workers/"+body.ID+"/routes", clients[1].Key, `{"hostname":"app.mail.example.com"}`)
	if w.Code != 404 {
		t.Errorf("client 2 routed client 1 Worker: %d", w.Code)
	}
	w = req(s, "POST", "/api/v1/workers/"+body.ID+"/routes", clients[0].Key, `{"hostname":"app.mail.example.com"}`)
	if w.Code != 403 {
		t.Errorf("own Worker routed out of scope: %d", w.Code)
	}
	w = req(s, "POST", "/api/v1/email", clients[0].Key, `{"address":"team@mail.example.com","action":"drop"}`)
	if w.Code != 403 {
		t.Errorf("client 1 captured client 2 mail: %d", w.Code)
	}
	w = req(s, "POST", "/api/v1/email", clients[0].Key, `{"address":"team@hermes.example.com","action":"worker","destination":"someone-elses-worker"}`)
	if w.Code != 403 {
		t.Errorf("unowned Email Worker accepted: %d", w.Code)
	}
}
func TestDocsAndAuth(t *testing.T) {
	b := begin(t)
	defer b.end()
	s, _ := newServer(t, func(w http.ResponseWriter, r *http.Request) { cfok(w, []any{}) })
	for _, p := range []string{"/docs", "/openapi.json", "/healthz"} {
		w := req(s, "GET", p, "", "")
		if w.Code != 200 {
			t.Errorf("doc endpoint %s not available: %d", p, w.Code)
		}
	}
	// A bare / is the documentation entry point, not the admin UI.
	if w := req(s, "GET", "/", "", ""); w.Code != http.StatusOK {
		t.Fatalf("GET / not served: %d", w.Code)
	}
	// The admin link is only live when /admin is on this same listener; with a
	// dedicated admin port the API listener would link to a 404.
	if body := req(s, "GET", "/", "", "").Body.String(); !strings.Contains(body, `id="admin-link" href="/admin">`) {
		t.Fatal("admin sign-in link missing from docs")
	}
	s.cfg.AdminListen = "0.0.0.0:8081"
	if body := req(s, "GET", "/", "", "").Body.String(); !strings.Contains(body, `id="admin-link" href="/admin" hidden`) {
		t.Fatal("docs link to /admin on a listener that rejects it")
	}
	s.cfg.AdminListen = ""
	w := req(s, "GET", "/api/v1/me", "", "")
	if w.Code != 401 {
		t.Fatal("unauthenticated API access")
	}
	w = req(s, "GET", "/api/v1/me", clients[0].Key, "")
	if w.Code != 200 {
		t.Fatal("authenticated me failed")
	}
}
func TestStorePersistentOwnership(t *testing.T) {
	b := begin(t)
	defer b.end()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	s, e := openTestStore(path)
	if e != nil {
		t.Fatal(e)
	}
	if e = s.Put(Resource{Owner: "hermes", Kind: "tunnel", ID: "xx", Name: "t"}); e != nil {
		t.Fatal(e)
	}
	s.Close()
	s, e = openTestStore(path)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	_, ok, e := s.Get("hermes", "tunnel", "xx")
	if e != nil || !ok {
		t.Fatal("missing persisted ownership record")
	}
	_, ok, e = s.Get("mail", "tunnel", "xx")
	if e != nil || ok {
		t.Fatal("foreign ownership permitted")
	}

}

func TestTunnelTokenRefusesConfigDrift(t *testing.T) {
	b := begin(t)
	defer b.end()
	tokenCalled := false
	cf := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/accounts/account/cfd_tunnel/t1/configurations":
			// Live tunnel has no published ingress, but the bridge has a stored
			// hostname: the configuration has drifted.
			cfok(w, map[string]any{"config": map[string]any{"ingress": []any{map[string]any{"service": "http_status:404"}}, "warp-routing": map[string]any{"enabled": false}}})
		case "/accounts/account/cfd_tunnel/t1/token":
			tokenCalled = true
			cfok(w, "secret-connector-token")
		default:
			cfok(w, map[string]any{"ok": true})
		}
	}
	s, _ := newServer(t, cf)
	if e := s.store.Put(Resource{Owner: "hermes", Kind: "tunnel", ID: "t1", Name: "t"}); e != nil {
		t.Fatal(e)
	}
	if e := s.store.Put(Resource{Owner: "hermes", Kind: "tunnel_host", ID: "t1|app.hermes.example.com", Name: "app.hermes.example.com", Details: `{"hostname":"app.hermes.example.com","service":"http://x"}`}); e != nil {
		t.Fatal(e)
	}
	w := req(s, "GET", "/api/v1/tunnels/t1/token", clients[0].Key, "")
	if w.Code != 409 {
		t.Fatalf("token issued despite drift: %d %s", w.Code, w.Body.String())
	}
	if tokenCalled {
		t.Fatal("token endpoint reached despite drift")
	}
}

func TestRuleMatchesWorkerDestination(t *testing.T) {
	b := begin(t)
	defer b.end()
	mk := func(action string, values ...string) json.RawMessage {
		b, _ := json.Marshal(map[string]any{
			"matchers": []any{map[string]any{"type": "literal", "field": "to", "value": "team@hermes.example.com"}},
			"actions":  []any{map[string]any{"type": action, "value": values}},
		})
		return b
	}
	cases := []struct {
		name    string
		raw     json.RawMessage
		details string
		want    bool
	}{
		{"worker match", mk("worker", "w1"), "worker:w1", true},
		{"worker changed", mk("worker", "w2"), "worker:w1", false},
		{"worker extra destination", mk("worker", "w1", "w2"), "worker:w1", false},
		{"worker missing destination", mk("worker"), "worker:w1", false},
		{"worker action change", mk("forward", "d@example.net"), "worker:w1", false},
		{"forward match", mk("forward", "d@example.net"), "forward:d@example.net", true},
		{"forward case-insensitive", mk("forward", "D@Example.net"), "forward:d@example.net", true},
		{"forward extra destination", mk("forward", "d@example.net", "e@example.net"), "forward:d@example.net", false},
		{"drop", mk("drop"), "drop:", true},
		{"drop with destination", mk("drop", "d@example.net"), "drop:", false},
	}
	for _, tc := range cases {
		if got := ruleMatchesDetails(tc.raw, tc.details); got != tc.want {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

func TestEmailWorkerDestinationDrift(t *testing.T) {
	b := begin(t)
	defer b.end()
	cf := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/zones/zone/email/routing/rules/rule1":
			cfok(w, map[string]any{
				"id":       "rule1",
				"matchers": []any{map[string]any{"type": "literal", "field": "to", "value": "team@hermes.example.com"}},
				"actions":  []any{map[string]any{"type": "worker", "value": []string{"some-other-worker"}}},
			})
		default:
			cfok(w, map[string]any{})
		}
	}
	s, _ := newServer(t, cf)
	if e := s.store.Put(Resource{Owner: "hermes", Kind: "email_rule", ID: "rule1", Name: "team@hermes.example.com", Details: "worker:w1"}); e != nil {
		t.Fatal(e)
	}
	w := req(s, "DELETE", "/api/v1/email/rule1", clients[0].Key, "")
	if w.Code != 409 {
		t.Fatalf("worker destination change not detected: %d %s", w.Code, w.Body.String())
	}
}

func TestWorkerCreateRollsBackOnPersistFailure(t *testing.T) {
	b := begin(t)
	defer b.end()
	deleted := false
	var s *Server
	cf := func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/accounts/account/workers/scripts":
			cfok(w, []any{})
		case r.Method == http.MethodPost && r.URL.Path == "/accounts/account/workers/workers":
			cfok(w, map[string]any{"id": "immutable-new-worker-id", "name": "x"})
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/workers/scripts/"):
			deleted = true
			cfok(w, map[string]any{"ok": true})
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/workers/scripts/"):
			// Simulate SQLite failing after preflight, before ownership persistence.
			if e := s.store.exec("DROP TABLE resources"); e != nil {
				t.Error(e)
			}
			cfok(w, map[string]any{"id": "x"})
		case strings.HasSuffix(r.URL.Path, "/subdomain"):
			cfok(w, map[string]any{"enabled": false})
		default:
			t.Errorf("unexpected Cloudflare call %s %s", r.Method, r.URL.Path)
			cfok(w, map[string]any{"id": "unexpected"})
		}
	}
	s, _ = newServer(t, cf)
	w := req(s, "POST", "/api/v1/workers", clients[0].Key, `{"label":"x","script":"export default {fetch(){return new Response('hi')}}"}`)
	if w.Code != 502 {
		t.Fatalf("persist failure not surfaced: %d %s", w.Code, w.Body.String())
	}
	if !deleted {
		t.Fatal("orphaned newly created Worker was not rolled back")
	}
}

// TestTunnelDisabledWarpRoutingDoesNotBlock reproduces the live Cloudflare
// response shape: every remotely-managed tunnel returns a "warp-routing" object
// even when the feature is off. Treating the mere presence of that key as drift
// made publish, token and delete fail with 409 for every tunnel the bridge
// created itself.
func TestTunnelDisabledWarpRoutingDoesNotBlock(t *testing.T) {
	b := begin(t)
	defer b.end()
	// Track the live ingress so a publish is reflected on the next config read,
	// as Cloudflare would.
	ingress := []any{map[string]any{"service": "http_status:404"}}
	cf := func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/accounts/account/cfd_tunnel":
			if r.Method == "POST" {
				cfok(w, map[string]any{"id": "t1"})
				return
			}
			cfok(w, []any{})
		case strings.HasSuffix(r.URL.Path, "/configurations"):
			if r.Method == "GET" {
				// Exactly what Cloudflare returns: the warp-routing object is
				// present even though the feature is off.
				cfok(w, map[string]any{"config": map[string]any{
					"ingress":      ingress,
					"warp-routing": map[string]any{"enabled": false},
				}})
				return
			}
			var body struct {
				Config struct {
					Ingress []any `json:"ingress"`
				} `json:"config"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if len(body.Config.Ingress) > 0 {
				ingress = body.Config.Ingress
			}
			cfok(w, map[string]any{"ok": true})
		case strings.HasSuffix(r.URL.Path, "/token"):
			cfok(w, "secret-connector-token")
		case r.URL.Path == "/zones/zone/dns_records/d1":
			// Check the live CNAME when removing the published hostname.
			cfok(w, map[string]any{"id": "d1", "name": "app.hermes.example.com", "type": "CNAME", "content": "t1.cfargotunnel.com", "proxied": true, "ttl": 1})
		case strings.Contains(r.URL.Path, "/dns_records"):
			if r.Method == "GET" {
				cfok(w, []any{})
				return
			}
			cfok(w, map[string]any{"id": "d1", "name": "app.hermes.example.com", "type": "CNAME", "content": "t1.cfargotunnel.com", "proxied": true, "ttl": 1})
		default:
			cfok(w, map[string]any{"id": "t1"})
		}
	}
	s, _ := newServer(t, cf)
	w := req(s, "POST", "/api/v1/tunnels", clients[0].Key, `{"name":"backend"}`)
	if w.Code != 201 {
		t.Fatalf("tunnel create failed: %d %s", w.Code, w.Body.String())
	}

	// Publish a hostname: the disabled warp-routing field must not read as drift.
	w = req(s, "POST", "/api/v1/tunnels/t1/hostnames", clients[0].Key, `{"hostname":"app.hermes.example.com","service":"http://127.0.0.1:8080"}`)
	if w.Code != 201 {
		t.Fatalf("publish blocked by disabled warp-routing: %d %s", w.Code, w.Body.String())
	}

	// Fetch a connector token: same guard, same requirement.
	w = req(s, "GET", "/api/v1/tunnels/t1/token", clients[0].Key, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "secret-connector-token") {
		t.Fatalf("token blocked by disabled warp-routing: %d %s", w.Code, w.Body.String())
	}

	// A tunnel with disabled WARP routing must also support its complete cleanup.
	w = req(s, "DELETE", "/api/v1/tunnels/t1/hostnames/app.hermes.example.com", clients[0].Key, "")
	if w.Code != 200 {
		t.Fatalf("unpublish blocked by disabled warp-routing: %d %s", w.Code, w.Body.String())
	}
	w = req(s, "DELETE", "/api/v1/tunnels/t1", clients[0].Key, "")
	if w.Code != 200 {
		t.Fatalf("delete blocked by disabled warp-routing: %d %s", w.Code, w.Body.String())
	}
}

// TestTunnelEnabledWarpRoutingStillBlocks pins the guard's real purpose: an
// actual enabled warp-routing configuration must still refuse the operation.
func TestTunnelEnabledWarpRoutingStillBlocks(t *testing.T) {
	b := begin(t)
	defer b.end()
	cf := func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/configurations"):
			cfok(w, map[string]any{"config": map[string]any{
				"ingress":      []any{map[string]any{"service": "http_status:404"}},
				"warp-routing": map[string]any{"enabled": true},
			}})
		default:
			cfok(w, map[string]any{"id": "t1"})
		}
	}
	s, _ := newServer(t, cf)
	if e := s.store.Put(Resource{Owner: "hermes", Kind: "tunnel", ID: "t1", Name: "t"}); e != nil {
		t.Fatal(e)
	}
	w := req(s, "DELETE", "/api/v1/tunnels/t1", clients[0].Key, "")
	if w.Code != 409 {
		t.Fatalf("enabled warp-routing did not block delete: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "warp-routing") {
		t.Fatalf("wrong refusal reason: %s", w.Body.String())
	}
}

// TestWarpRoutingEnabledShapes pins the decoder directly, including the
// fail-closed path for a shape the bridge does not recognise.
func TestWarpRoutingEnabledShapes(t *testing.T) {
	b := begin(t)
	defer b.end()
	cases := []struct {
		raw  string
		want bool
	}{
		{``, false},
		{`null`, false},
		{`{}`, false},
		{`[]`, false},
		{`{"enabled":false}`, false},
		{`{"enabled":true}`, true},
		{`{"enabled":false,"unknown":1}`, false},
		{`{"enabled":true,"unknown":1}`, true},
		{`{"unexpected_setting":true}`, true}, // enabled field missing: fail closed
		{`{"enabled":null}`, true},            // null is not disabled
		{`{"enabled":"false"}`, true},         // malformed boolean: fail closed
		{`"unexpected"`, true},                // unrecognised shape fails closed
	}
	for _, c := range cases {
		if got := warpRoutingEnabled(json.RawMessage(c.raw)); got != c.want {
			t.Errorf("warpRoutingEnabled(%s) = %v, want %v", c.raw, got, c.want)
		}
	}
}

func cf404(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusNotFound)
	_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []any{map[string]any{"code": 10001, "message": "not found"}}})
}

// TestHostnameScopeBattery pins the hostname rules the permission boundary
// relies on: lowercase ASCII/punycode only, label-aware suffix matching,
// no zone-apex or sibling access, and exact-only clients.
func TestHostnameScopeBattery(t *testing.T) {
	b := begin(t)
	defer b.end()
	hermes := clients[0]
	exact := Client{Name: "exact", Scope: "hermes.example.com", Descendants: false}
	invalid := []string{
		"APP.hermes.example.com", "app.hermes.example.com.", "m\u00fcnchen.hermes.example.com",
		"*.hermes.example.com", "app..hermes.example.com", "-app.hermes.example.com",
		"app-.hermes.example.com", "app_hermes.example.com", "app.hermes.example.com:443",
		"app/hermes.example.com", "app hermes.example.com", strings.Repeat("a", 250) + ".com",
	}
	for _, h := range invalid {
		if validHost(h) {
			t.Errorf("validHost accepted %q", h)
		}
	}
	for _, h := range []string{"xn--mnchen-3ya.hermes.example.com", "a.b.example.com", "hermes.example.com"} {
		if !validHost(h) {
			t.Errorf("validHost rejected %q", h)
		}
	}
	insideCases := []struct {
		host string
		want bool
	}{
		{"hermes.example.com", true}, {"app.hermes.example.com", true},
		{"deep.app.hermes.example.com", true}, {"example.com", false},
		{"not-hermes.example.com", false}, {"evilhermes.example.com", false},
		{"hermes.example.com.evil.com", false}, {"mail.example.com", false},
	}
	for _, tc := range insideCases {
		if got := inside(tc.host, hermes); got != tc.want {
			t.Errorf("inside(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
	if inside("app.hermes.example.com", exact) || !inside("hermes.example.com", exact) {
		t.Error("exact-only client scope semantics broken")
	}
	// Underscore labels are legitimate DNS names but not general hostnames.
	if e := (&Server{}).scopeDNS("_acme-challenge.hermes.example.com", hermes); e != nil {
		t.Errorf("_acme-challenge DNS name rejected: %v", e)
	}
	if e := (&Server{}).scopeDNS("APP.hermes.example.com", hermes); e == nil {
		t.Error("uppercase DNS name accepted")
	}
}

func FuzzValidHostScopeBoundary(f *testing.F) {
	for _, seed := range []string{
		"app.hermes.example.com", "hermes.example.com", "*.hermes.example.com",
		"APP.HERMES.EXAMPLE.COM", "app.hermes.example.com.", "xn--mnchen-3ya.hermes.example.com",
		"_dmarc.hermes.example.com", "evil.example.com", "hermes.example.com.evil.com", "a..b", "",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		c := clients[0]
		if validHost(s) && inside(s, c) {
			if s != c.Scope && !strings.HasSuffix(s, "."+c.Scope) {
				t.Fatalf("validHost+inside without label boundary: %q", s)
			}
			if strings.ContainsAny(s, "*@/:_ \t\r\n") || strings.Contains(s, "..") {
				t.Fatalf("invalid characters in accepted host %q", s)
			}
			for _, label := range strings.Split(s, ".") {
				if !labelPattern.MatchString(label) {
					t.Fatalf("invalid label %q in accepted host %q", label, s)
				}
			}
		}
		if validDNSName(s) && inside(s, c) {
			if s != c.Scope && !strings.HasSuffix(s, "."+c.Scope) {
				t.Fatalf("validDNSName+inside without label boundary: %q", s)
			}
			if strings.ContainsAny(s, "*@/: \t\r\n") || strings.Contains(s, "..") {
				t.Fatalf("invalid characters in accepted DNS name %q", s)
			}
		}
	})
}

func TestDNSListExcludesMalformedNames(t *testing.T) {
	b := begin(t)
	defer b.end()
	cf := func(w http.ResponseWriter, r *http.Request) {
		cfok(w, []any{
			map[string]any{"id": "w1", "name": "*.hermes.example.com", "type": "A", "content": "198.51.100.1"},
			map[string]any{"id": "u1", "name": "APP.hermes.example.com", "type": "A", "content": "198.51.100.2"},
			map[string]any{"id": "a1", "name": "app.hermes.example.com", "type": "A", "content": "198.51.100.3"},
		})
	}
	s, _ := newServer(t, cf)
	w := req(s, "GET", "/api/v1/dns", clients[0].Key, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "app.hermes.example.com") ||
		strings.Contains(w.Body.String(), "*.hermes") || strings.Contains(w.Body.String(), "APP.hermes") {
		t.Fatalf("malformed live DNS names leaked into list: %d %s", w.Code, w.Body.String())
	}
}

// A tunnel DNS record owned by one client must stay read-only through the DNS
// API even if a scope change later puts its hostname in another client's
// scope: tunnel-managed state is never DNS-API editable by anyone.
func TestDNSOtherOwnersTunnelRecordBlocked(t *testing.T) {
	b := begin(t)
	defer b.end()
	mutations := 0
	cf := func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			mutations++
		}
		switch r.URL.Path {
		case "/zones/zone/dns_records/d1":
			cfok(w, map[string]any{"id": "d1", "name": "app.hermes.example.com", "type": "A", "content": "198.51.100.1"})
		case "/zones/zone/dns_records/d2":
			cfok(w, map[string]any{"id": "d2", "name": "other.hermes.example.com", "type": "A", "content": "198.51.100.2"})
		case "/zones/zone/dns_records":
			cfok(w, []any{})
		default:
			cfok(w, map[string]any{"id": "x"})
		}
	}
	s, _ := newServer(t, cf)
	if e := s.store.Put(Resource{Owner: "mail", Kind: "tunnel_dns", ID: "d1", Name: "app.hermes.example.com"}); e != nil {
		t.Fatal(e)
	}
	if e := s.store.Put(Resource{Owner: "mail", Kind: "tunnel_host", ID: "t9|app.hermes.example.com", Name: "app.hermes.example.com", Details: `{"hostname":"app.hermes.example.com","service":"http://x","dns_id":"d1"}`}); e != nil {
		t.Fatal(e)
	}
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/api/v1/dns/d1", ""},
		{"DELETE", "/api/v1/dns/d1", ""},
		{"PATCH", "/api/v1/dns/d1", `{"name":"app.hermes.example.com","type":"A","content":"198.51.100.9"}`},
		{"PATCH", "/api/v1/dns/d2", `{"name":"app.hermes.example.com","type":"A","content":"198.51.100.9"}`},
		{"POST", "/api/v1/dns", `{"name":"app.hermes.example.com","type":"A","content":"198.51.100.9"}`},
	} {
		w := req(s, tc.method, tc.path, clients[0].Key, tc.body)
		if w.Code != 409 {
			t.Errorf("%s %s: got %d %s, want 409", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
	if mutations != 0 {
		t.Fatalf("tunnel-managed DNS caused %d upstream mutations", mutations)
	}
}

func TestWorkerLabelRoutesReserved(t *testing.T) {
	b := begin(t)
	defer b.end()
	calls := 0
	s, _ := newServer(t, func(w http.ResponseWriter, r *http.Request) { calls++; cfok(w, []any{}) })
	w := req(s, "POST", "/api/v1/workers", clients[0].Key, `{"label":"routes","script":"export default {}"}`)
	if w.Code != 400 || calls != 0 {
		t.Fatalf("reserved label routes: code=%d upstream=%d", w.Code, calls)
	}
}

func TestWorkerRouteCreateRollsBackOnPersistFailure(t *testing.T) {
	b := begin(t)
	defer b.end()
	deleted := false
	var s *Server
	cf := func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/zones/zone/workers/routes":
			cfok(w, []any{})
		case r.Method == "POST" && r.URL.Path == "/zones/zone/workers/routes":
			if e := s.store.exec("DROP TABLE resources"); e != nil {
				t.Error(e)
			}
			cfok(w, map[string]any{"id": "route1"})
		case r.Method == "DELETE" && r.URL.Path == "/zones/zone/workers/routes/route1":
			deleted = true
			cfok(w, map[string]any{"ok": true})
		default:
			cfok(w, map[string]any{"id": "unexpected"})
		}
	}
	s, _ = newServer(t, cf)
	if e := s.store.Put(Resource{Owner: "hermes", Kind: "worker", ID: "w1", Name: "w1"}); e != nil {
		t.Fatal(e)
	}
	w := req(s, "POST", "/api/v1/workers/w1/routes", clients[0].Key, `{"hostname":"app.hermes.example.com"}`)
	if w.Code != 502 || !deleted {
		t.Fatalf("route persist failure: code=%d deleted=%v %s", w.Code, deleted, w.Body.String())
	}
}

func TestEmailCreateRollsBackOnPersistFailure(t *testing.T) {
	b := begin(t)
	defer b.end()
	deleted := false
	var s *Server
	cf := func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && r.URL.Path == "/zones/zone/email/routing/rules":
			cfok(w, []any{})
		case r.Method == "POST" && r.URL.Path == "/zones/zone/email/routing/rules":
			if e := s.store.exec("DROP TABLE resources"); e != nil {
				t.Error(e)
			}
			cfok(w, map[string]any{"id": "rule1"})
		case r.Method == "DELETE" && r.URL.Path == "/zones/zone/email/routing/rules/rule1":
			deleted = true
			cfok(w, map[string]any{"ok": true})
		default:
			cfok(w, map[string]any{"id": "unexpected"})
		}
	}
	s, _ = newServer(t, cf)
	w := req(s, "POST", "/api/v1/email", clients[0].Key, `{"address":"team@hermes.example.com","action":"drop"}`)
	if w.Code != 502 || !deleted {
		t.Fatalf("email persist failure: code=%d deleted=%v %s", w.Code, deleted, w.Body.String())
	}
}

func TestTunnelCreateRollsBackOnFailure(t *testing.T) {
	b := begin(t)
	defer b.end()
	t.Run("config failure", func(t *testing.T) {
		deleted := false
		cf := func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == "POST" && r.URL.Path == "/accounts/account/cfd_tunnel":
				cfok(w, map[string]any{"id": "t1"})
			case strings.HasSuffix(r.URL.Path, "/configurations"):
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []any{map[string]any{"code": 1000, "message": "config failed"}}})
			case r.Method == "DELETE" && r.URL.Path == "/accounts/account/cfd_tunnel/t1":
				deleted = true
				cfok(w, map[string]any{"ok": true})
			default:
				cfok(w, map[string]any{"id": "unexpected"})
			}
		}
		s, _ := newServer(t, cf)
		w := req(s, "POST", "/api/v1/tunnels", clients[0].Key, `{"name":"backend"}`)
		if w.Code != 502 || !deleted {
			t.Fatalf("config failure: code=%d deleted=%v %s", w.Code, deleted, w.Body.String())
		}
		items, e := s.store.List("hermes", "tunnel")
		if e != nil || len(items) != 0 {
			t.Fatalf("orphaned tunnel in ledger: %v %v", items, e)
		}
	})
	t.Run("persist failure", func(t *testing.T) {
		deleted := false
		var s *Server
		cf := func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == "POST" && r.URL.Path == "/accounts/account/cfd_tunnel":
				cfok(w, map[string]any{"id": "t1"})
			case strings.HasSuffix(r.URL.Path, "/configurations"):
				if e := s.store.exec("DROP TABLE resources"); e != nil {
					t.Error(e)
				}
				cfok(w, map[string]any{"ok": true})
			case r.Method == "DELETE" && r.URL.Path == "/accounts/account/cfd_tunnel/t1":
				deleted = true
				cfok(w, map[string]any{"ok": true})
			default:
				cfok(w, map[string]any{"id": "unexpected"})
			}
		}
		s, _ = newServer(t, cf)
		w := req(s, "POST", "/api/v1/tunnels", clients[0].Key, `{"name":"backend"}`)
		if w.Code != 502 || !deleted {
			t.Fatalf("persist failure: code=%d deleted=%v %s", w.Code, deleted, w.Body.String())
		}
	})
}

func TestTunnelHostnamePublishRollsBackOnPersistFailure(t *testing.T) {
	b := begin(t)
	defer b.end()
	puts, lastIngress := 0, -1
	dnsDeleted := false
	var s *Server
	cf := func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/configurations") && r.Method == "GET":
			cfok(w, map[string]any{"config": map[string]any{"ingress": []any{map[string]any{"service": "http_status:404"}}, "warp-routing": map[string]any{"enabled": false}}})
		case strings.HasSuffix(r.URL.Path, "/configurations") && r.Method == "PUT":
			puts++
			var body struct {
				Config struct {
					Ingress []any `json:"ingress"`
				} `json:"config"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			lastIngress = len(body.Config.Ingress)
			if puts == 1 {
				if e := s.store.exec("DROP TABLE resources"); e != nil {
					t.Error(e)
				}
			}
			cfok(w, map[string]any{"ok": true})
		case r.Method == "GET" && r.URL.Path == "/zones/zone/dns_records":
			cfok(w, []any{})
		case r.Method == "POST" && r.URL.Path == "/zones/zone/dns_records":
			cfok(w, map[string]any{"id": "d1"})
		case r.Method == "DELETE" && r.URL.Path == "/zones/zone/dns_records/d1":
			dnsDeleted = true
			cfok(w, map[string]any{"ok": true})
		default:
			cfok(w, map[string]any{"id": "unexpected"})
		}
	}
	s, _ = newServer(t, cf)
	if e := s.store.Put(Resource{Owner: "hermes", Kind: "tunnel", ID: "t1", Name: "t"}); e != nil {
		t.Fatal(e)
	}
	w := req(s, "POST", "/api/v1/tunnels/t1/hostnames", clients[0].Key, `{"hostname":"app.hermes.example.com","service":"http://127.0.0.1:8080"}`)
	if w.Code != 502 || puts != 2 || lastIngress != 1 || !dnsDeleted {
		t.Fatalf("hostname rollback: code=%d puts=%d lastIngress=%d dnsDeleted=%v %s", w.Code, puts, lastIngress, dnsDeleted, w.Body.String())
	}
}

func TestIdempotentDeletesAfterUpstream404(t *testing.T) {
	b := begin(t)
	defer b.end()
	t.Run("worker", func(t *testing.T) {
		cf := func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "DELETE" {
				cf404(w)
				return
			}
			cfok(w, []any{})
		}
		s, _ := newServer(t, cf)
		if e := s.store.Put(Resource{Owner: "hermes", Kind: "worker", ID: "w1", Name: "w1"}); e != nil {
			t.Fatal(e)
		}
		w := req(s, "DELETE", "/api/v1/workers/w1", clients[0].Key, "")
		if w.Code != 200 {
			t.Fatalf("worker delete after upstream 404: %d %s", w.Code, w.Body.String())
		}
		if _, ok, _ := s.store.Get("hermes", "worker", "w1"); ok {
			t.Fatal("worker ledger row stranded")
		}
	})
	t.Run("worker route", func(t *testing.T) {
		s, _ := newServer(t, func(w http.ResponseWriter, r *http.Request) { cf404(w) })
		if e := s.store.Put(Resource{Owner: "hermes", Kind: "worker_route", ID: "r1", Name: "app.hermes.example.com/*", Details: "w1"}); e != nil {
			t.Fatal(e)
		}
		w := req(s, "DELETE", "/api/v1/workers/routes/r1", clients[0].Key, "")
		if w.Code != 200 {
			t.Fatalf("route delete after upstream 404: %d %s", w.Code, w.Body.String())
		}
		if _, ok, _ := s.store.Get("hermes", "worker_route", "r1"); ok {
			t.Fatal("route ledger row stranded")
		}
	})
	t.Run("email rule", func(t *testing.T) {
		s, _ := newServer(t, func(w http.ResponseWriter, r *http.Request) { cf404(w) })
		if e := s.store.Put(Resource{Owner: "hermes", Kind: "email_rule", ID: "rule1", Name: "team@hermes.example.com", Details: "drop:"}); e != nil {
			t.Fatal(e)
		}
		w := req(s, "DELETE", "/api/v1/email/rule1", clients[0].Key, "")
		if w.Code != 200 {
			t.Fatalf("email delete after upstream 404: %d %s", w.Code, w.Body.String())
		}
		if _, ok, _ := s.store.Get("hermes", "email_rule", "rule1"); ok {
			t.Fatal("email ledger row stranded")
		}
	})
	t.Run("tunnel", func(t *testing.T) {
		s, _ := newServer(t, func(w http.ResponseWriter, r *http.Request) { cf404(w) })
		if e := s.store.Put(Resource{Owner: "hermes", Kind: "tunnel", ID: "t1", Name: "t"}); e != nil {
			t.Fatal(e)
		}
		w := req(s, "DELETE", "/api/v1/tunnels/t1", clients[0].Key, "")
		if w.Code != 200 {
			t.Fatalf("tunnel delete after upstream 404: %d %s", w.Code, w.Body.String())
		}
		if _, ok, _ := s.store.Get("hermes", "tunnel", "t1"); ok {
			t.Fatal("tunnel ledger row stranded")
		}
	})
}

func TestEmailValidationAndScopeRecheck(t *testing.T) {
	b := begin(t)
	defer b.end()
	cf := func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			cfok(w, []any{})
			return
		}
		cfok(w, map[string]any{"id": "rule1"})
	}
	s, _ := newServer(t, cf)
	bad := []string{
		`{"address":"*@hermes.example.com","action":"drop"}`,
		`{"address":"a..b@hermes.example.com","action":"drop"}`,
		`{"address":".a@hermes.example.com","action":"drop"}`,
		`{"address":"a.@hermes.example.com","action":"drop"}`,
		`{"address":"team@hermes.example.com","action":"forward","destination":"bad@@example.net"}`,
		`{"address":"team@hermes.example.com","action":"forward","destination":"x@nodot"}`,
		`{"address":"team@hermes.example.com","action":"forward","destination":"*@example.net"}`,
	}
	for _, body := range bad {
		if w := req(s, "POST", "/api/v1/email", clients[0].Key, body); w.Code != 400 {
			t.Errorf("%s: got %d, want 400", body, w.Code)
		}
	}
	w := req(s, "POST", "/api/v1/email", clients[0].Key, `{"address":"team@hermes.example.com","action":"forward","destination":"Verified@Example.net"}`)
	if w.Code != 201 {
		t.Fatalf("valid forward rejected: %d %s", w.Code, w.Body.String())
	}
	// A rule whose address fell outside the client's current scope must fail
	// closed on list, exactly as it does on delete.
	s2, _ := newServer(t, func(w http.ResponseWriter, r *http.Request) {
		cfok(w, map[string]any{"id": "rule9", "matchers": []any{map[string]any{"type": "literal", "field": "to", "value": "team@mail.example.com"}}, "actions": []any{map[string]any{"type": "drop"}}})
	})
	if e := s2.store.Put(Resource{Owner: "hermes", Kind: "email_rule", ID: "rule9", Name: "team@mail.example.com", Details: "drop:"}); e != nil {
		t.Fatal(e)
	}
	if w := req(s2, "GET", "/api/v1/email", clients[0].Key, ""); w.Code != 409 {
		t.Fatalf("out-of-scope email rule listed: %d %s", w.Code, w.Body.String())
	}
}

func TestValidServiceRules(t *testing.T) {
	b := begin(t)
	defer b.end()
	cases := []struct {
		v    string
		want bool
	}{
		{"http://localhost:8080", true}, {"https://127.0.0.1:8443", true},
		{"http://localhost:99999", false}, {"http://localhost:0", false},
		{"http://localhost:8080?", false}, {"http://localhost:8080?x=1", false},
		{"http://user@localhost:8080", false}, {"http://localhost:8080/", false},
		{"http://localhost:8080/path", false}, {"file:///etc/passwd", false},
		{"unix:///var/run/docker.sock", false}, {"http://", false},
	}
	for _, tc := range cases {
		if got := validService(tc.v); got != tc.want {
			t.Errorf("validService(%q) = %v, want %v", tc.v, got, tc.want)
		}
	}
}

func TestStoreFilePermissions(t *testing.T) {
	b := begin(t)
	defer b.end()
	path := filepath.Join(t.TempDir(), "db.sqlite")
	s, e := OpenStore(path)
	if e != nil {
		t.Fatal(e)
	}
	defer s.Close()
	info, e := os.Stat(path)
	if e != nil {
		t.Fatal(e)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("database mode = %o, want 600", info.Mode().Perm())
	}
}

// A data directory the process cannot chmod (bind mount owned by another
// user) must still start when the operator already supplied it, and a
// missing one is created owner-only.
func TestEnsureDataDir(t *testing.T) {
	b := begin(t)
	defer b.end()
	root := t.TempDir()
	missing := filepath.Join(root, "nested", "data")
	if e := ensureDataDir(missing, filepath.Join(missing, "bridge.db")); e != nil {
		t.Fatal(e)
	}
	if info, e := os.Stat(missing); e != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("missing directory not created with mode 0700: %v %v", info, e)
	}

	existing := filepath.Join(root, "existing")
	if e := os.Mkdir(existing, 0755); e != nil {
		t.Fatal(e)
	}
	if e := os.Chmod(existing, 0755); e != nil {
		t.Fatal(e)
	}
	db := filepath.Join(existing, "bridge.db")
	if e := os.WriteFile(db, []byte("x"), 0644); e != nil {
		t.Fatal(e)
	}
	if e := os.Chmod(db, 0644); e != nil {
		t.Fatal(e)
	}
	if e := ensureDataDir(existing, db); e != nil {
		t.Fatal(e)
	}
	if info, e := os.Stat(db); e != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("database not tightened to 0600: %v %v", info, e)
	}

	if os.Getuid() != 0 {
		locked := filepath.Join(root, "locked")
		if e := os.Mkdir(locked, 0500); e != nil {
			t.Fatal(e)
		}
		if e := ensureDataDir(locked, filepath.Join(locked, "bridge.db")); e == nil {
			t.Fatal("unwritable data directory accepted")
		}
	}
}

// The container entrypoint claims the data directory before dropping to the
// unprivileged runtime user, so a bind mount Docker created root-owned still
// starts. A chown or chmod the filesystem rejects is a warning, not a refusal
// to boot: the process may lack CHOWN/FOWNER, or a user-namespace remap may
// make even root unable to change ownership.
func TestAdoptDataDir(t *testing.T) {
	b := begin(t)
	defer b.end()
	root := t.TempDir()
	missing := filepath.Join(root, "absent")
	if e := adoptDataDir(missing, 10001, 10001); e != nil {
		t.Fatalf("absent directory: %v", e)
	}
	if _, e := os.Stat(missing); !os.IsNotExist(e) {
		t.Fatal("entrypoint created the data directory; startup owns that")
	}

	// The entrypoint's own user stands in for 10001: under rootless or
	// user-namespaced Docker root cannot chown to an unmapped UID, and the
	// point here is that the mode is tightened, not that chown succeeds.
	dir := filepath.Join(root, "data")
	if e := os.Mkdir(dir, 0755); e != nil {
		t.Fatal(e)
	}
	if e := os.Chmod(dir, 0755); e != nil {
		t.Fatal(e)
	}
	if e := adoptDataDir(dir, os.Getuid(), os.Getgid()); e != nil {
		t.Fatalf("denied chown must only warn: %v", e)
	}
	info, e := os.Stat(dir)
	if e != nil {
		t.Fatal(e)
	}
	if perm := info.Mode().Perm(); perm != 0700 {
		t.Fatalf("mode = %o, want 700", perm)
	}
	// Already owner-only: nothing to tighten, and no error.
	if e := adoptDataDir(dir, os.Getuid(), os.Getgid()); e != nil {
		t.Fatal(e)
	}
	if info, e := os.Stat(dir); e != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("second pass changed mode: %v %v", info, e)
	}
	if e := dropPrivileges(os.Getuid(), os.Getgid()); e != nil {
		t.Fatalf("dropPrivileges to the current user must be a no-op: %v", e)
	}
}

// The README quick start shows a copy-pasteable compose file. Startup rejects
// short and placeholder-looking passwords, so the documented example must
// actually boot the bridge.
func TestReadmeQuickStartPasswordAccepted(t *testing.T) {
	b := begin(t)
	defer b.end()
	readme, e := os.ReadFile("../../README.md")
	if e != nil {
		t.Fatal(e)
	}
	const marker = "BRIDGE_ADMIN_PASSWORD:"
	for _, line := range strings.Split(string(readme), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, marker) {
			continue
		}
		password := strings.TrimSpace(strings.TrimPrefix(line, marker))
		cfg, e := LoadConfigFrom([]string{"BRIDGE_ADMIN_USERNAME=admin", "BRIDGE_ADMIN_PASSWORD=" + password})
		if e != nil || cfg.AdminPassword != password {
			t.Fatalf("README quick start password %q is rejected: %v", password, e)
		}
		return
	}
	t.Fatal("README quick start has no BRIDGE_ADMIN_PASSWORD")
}
