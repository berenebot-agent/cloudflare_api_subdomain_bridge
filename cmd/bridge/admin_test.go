package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const adminPassword = "example-test-only-password"
const upstreamToken = "fixture-cloudflare-token"

type adminTest struct {
	t       *testing.T
	s       *Server
	session *http.Cookie
	csrf    string
}

func newAdminTest(t *testing.T, upstream http.HandlerFunc) *adminTest {
	t.Helper()
	s, up := newServer(t, upstream)
	s.cfg = Config{AdminUsername: "admin", AdminPassword: adminPassword, Listen: "0.0.0.0:8080"}
	if err := s.loadAdmin(&Cloudflare{Base: up.URL, Client: up.Client()}); err != nil {
		t.Fatal(err)
	}
	return &adminTest{t: t, s: s}
}

func (a *adminTest) call(method, path string, body any, status int, dst any) *httptest.ResponseRecorder {
	a.t.Helper()
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	r := httptest.NewRequest(method, "/admin/api"+path, strings.NewReader(string(raw)))
	r.Header.Set("X-Bridge-Admin", a.csrf)
	if a.session != nil {
		r.AddCookie(a.session)
	}
	w := httptest.NewRecorder()
	a.s.adminRoute(w, r)
	if w.Code != status {
		a.t.Fatalf("%s %s: got %d %s, want %d", method, path, w.Code, w.Body.String(), status)
	}
	if dst != nil {
		if err := json.Unmarshal(w.Body.Bytes(), dst); err != nil {
			a.t.Fatal(err)
		}
	}
	return w
}

func (a *adminTest) login() {
	a.t.Helper()
	a.csrf = "login"
	var session struct{ CSRF string }
	w := a.call("POST", "/login", map[string]string{"username": "admin", "password": adminPassword}, 200, &session)
	a.csrf = session.CSRF
	a.session = w.Result().Cookies()[0]
	if !a.session.HttpOnly || a.session.SameSite != http.SameSiteStrictMode || a.session.Path != "/admin" || len(a.csrf) < 32 {
		a.t.Fatal("session cookie is missing protections")
	}
}

func upstreamSetup(w http.ResponseWriter, r *http.Request) bool {
	switch r.URL.Path {
	case "/accounts":
		cfok(w, []any{map[string]any{"id": "account", "name": "Example account"}})
	case "/zones":
		cfok(w, []any{testZone()})
	case "/zones/zone":
		if r.Header.Get("Authorization") == "Bearer invalid-cloudflare-token" {
			w.WriteHeader(403)
			_, _ = w.Write([]byte(`{"success":false}`))
			return true
		}
		cfok(w, testZone())
	default:
		return false
	}
	return true
}

func testZone() any {
	return map[string]any{"id": "zone", "name": "example.com", "account": map[string]string{"id": "account", "name": "Example account"}}
}

func (a *adminTest) configure() {
	a.t.Helper()
	a.call("PUT", "/settings/connection", connection{Token: upstreamToken, Zone: "zone", Domain: "example.com", Account: "account"}, 200, nil)
}

func (a *adminTest) create(name, scope string, permissions []string) Client {
	a.t.Helper()
	var c Client
	a.call("POST", "/clients", clientInput(name, scope, permissions), 200, &c)
	if c.ID == "" || c.Key != "" {
		a.t.Fatal("client identifier missing or key returned by a regular endpoint")
	}
	c.Key = a.key(c.ID)
	if !validClientKey(c.Key) {
		a.t.Fatal("invalid generated key")
	}
	return c
}

func clientInput(name, scope string, permissions []string) map[string]any {
	return map[string]any{"name": name, "scope": scope, "descendants": true, "permissions": permissions}
}

func (a *adminTest) key(id string) string {
	a.t.Helper()
	var secret struct{ Secret string }
	w := a.call("GET", "/clients/"+id+"/key", nil, 200, &secret)
	if w.Header().Get("Cache-Control") != "no-store" {
		a.t.Fatal("key response may be cached")
	}
	return secret.Secret
}

func TestAdministrationAuthenticationAndListenerSeparation(t *testing.T) {
	b := begin(t)
	defer b.end()
	cfg, err := LoadConfigFrom([]string{"BRIDGE_ADMIN_USERNAME=admin", "BRIDGE_ADMIN_PASSWORD=" + adminPassword})
	if err != nil || cfg.Listen != "0.0.0.0:8080" || cfg.AdminListen != "" || cfg.Token != "" {
		t.Fatalf("fresh configuration: %v", err)
	}
	for _, port := range []string{"8080", "65536", "oops"} {
		if _, err := LoadConfigFrom([]string{"BRIDGE_ADMIN_USERNAME=admin", "BRIDGE_ADMIN_PASSWORD=" + adminPassword, "BRIDGE_ADMIN_PORT=" + port}); err == nil {
			t.Fatalf("invalid dedicated port accepted: %s", port)
		}
	}
	if _, err := LoadConfigFrom(nil); err == nil {
		t.Fatal("missing admin credentials accepted")
	}
	a := newAdminTest(t, func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected upstream call") })
	page := func(handler http.HandlerFunc, path string, want int) {
		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest("GET", path, nil))
		if w.Code != want {
			t.Fatalf("%s got %d, want %d", path, w.Code, want)
		}
	}
	page(a.s.mainRoute, "/admin", 200)
	a.s.cfg.AdminListen = "0.0.0.0:8081"
	page(a.s.mainRoute, "/admin", 404)
	page(a.s.mainRoute, "/admin/admin.js", 404)
	page(a.s.mainRoute, "/healthz", 200)
	page(a.s.mainRoute, "/docs", 200)
	page(a.s.adminRoute, "/admin", 200)
	page(a.s.adminRoute, "/healthz", 404)
	page(a.s.adminRoute, "/api/v1/me", 404)
	a.call("GET", "/settings/token", nil, 401, nil)
	a.call("POST", "/login", nil, 403, nil)
	a.login()
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/api/v1/me", nil)
	r.AddCookie(a.session)
	a.s.mainRoute(w, r)
	if w.Code != 401 {
		t.Fatal("admin session accepted by client API")
	}
	csrf := a.csrf
	a.csrf = "wrong"
	a.call("DELETE", "/settings/activity", nil, 403, nil)
	a.csrf = csrf
	a.call("GET", "/settings", nil, 200, nil)
	a.call("POST", "/logout", nil, 200, nil)
	a.call("GET", "/settings", nil, 401, nil)
	for i := 0; i < 5; i++ {
		a.call("POST", "/login", map[string]string{"username": "admin", "password": "incorrect"}, 401, nil)
	}
	a.call("POST", "/login", map[string]string{"username": "admin", "password": adminPassword}, 429, nil)
}

func TestAdminConfigurationClientLifecycleAndRestore(t *testing.T) {
	b := begin(t)
	defer b.end()
	a := newAdminTest(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/zones/zone/dns_records" && r.Header.Get("Authorization") == "Bearer reduced-cloudflare-token" {
			w.WriteHeader(403)
			_, _ = w.Write([]byte(`{"success":false}`))
			return
		}
		if !upstreamSetup(w, r) {
			cfok(w, []any{})
		}
	})
	a.login()
	var found struct{ Accounts, Zones []cloudflareChoice }
	a.call("POST", "/settings/discover", map[string]string{"token": upstreamToken}, 200, &found)
	if len(found.Accounts) != 1 || len(found.Zones) != 1 {
		t.Fatalf("discovery returned %+v", found)
	}
	a.configure()
	c := a.create("Preview", "preview.example.com", nil)
	p := "/clients/" + c.ID
	a.call("POST", "/clients", clientInput("Child", "x.preview.example.com", nil), 409, nil)
	duplicate := clientInput("Other", "other.example.com", nil)
	duplicate["key"] = c.Key
	a.call("POST", "/clients", duplicate, 400, nil)
	duplicate["key"] = strings.Repeat("abcDEF1234", 3)
	a.call("POST", "/clients", duplicate, 400, nil)
	if w := req(a.s, "GET", "/api/v1/dns", c.Key, ""); w.Code != 403 {
		t.Fatalf("default DNS permission got %d", w.Code)
	}
	a.call("PUT", p, clientInput("Renamed", "preview.example.com", []string{"dns"}), 200, nil)
	if w := req(a.s, "GET", "/api/v1/dns", c.Key, ""); w.Code != 200 {
		t.Fatalf("new DNS permission got %d", w.Code)
	}
	a.call("POST", p+"/rotate", nil, 200, nil)
	key := a.key(c.ID)
	if w := req(a.s, "GET", "/api/v1/me", c.Key, ""); w.Code != 401 {
		t.Fatal("old key remained active")
	}
	a.call("POST", p+"/disable", nil, 200, nil)
	if w := req(a.s, "GET", "/api/v1/me", key, ""); w.Code != 401 {
		t.Fatal("disabled client remained active")
	}
	a.call("POST", p+"/enable", nil, 200, nil)
	if w := req(a.s, "GET", "/api/v1/me", key, ""); w.Code != 200 || !strings.Contains(w.Body.String(), "Renamed") {
		t.Fatal("client enable or name change was lost")
	}
	r := httptest.NewRequest("GET", "/admin/api/settings/token", nil)
	r.Header.Set("Authorization", "Bearer "+key)
	w := httptest.NewRecorder()
	a.s.adminRoute(w, r)
	if w.Code != 401 || strings.Contains(w.Body.String(), upstreamToken) {
		t.Fatal("client key could access an administrative token")
	}
	item := Resource{Owner: c.ID, Kind: "worker", ID: "demo", Name: "demo"}
	if err := a.s.store.Put(item); err != nil {
		t.Fatal(err)
	}
	a.call("PUT", p, clientInput("Renamed", "new.example.com", nil), 409, nil)
	a.call("DELETE", p, nil, 409, nil)
	a.call("PUT", "/settings/connection", connection{Token: upstreamToken, Zone: "other", Domain: "other.example.com", Account: "account"}, 409, nil)
	a.call("PUT", "/settings/connection", map[string]string{"token": "invalid-cloudflare-token"}, 422, nil)
	a.call("PUT", "/settings/connection", map[string]string{"token": "reduced-cloudflare-token"}, 422, nil)
	if a.s.cf.Token != upstreamToken {
		t.Fatal("failed token replacement changed the upstream token")
	}
	const newToken = "replacement-cloudflare-token"
	a.call("PUT", "/settings/connection", map[string]string{"token": newToken}, 200, nil)
	if stored, ok, err := a.s.store.Get(c.ID, "worker", "demo"); err != nil || !ok || stored != item {
		t.Fatal("token rotation changed ownership")
	}
	for _, path := range []string{"/settings", "/clients", p + "/activity"} {
		w := a.call("GET", path, nil, 200, nil)
		for _, secret := range []string{adminPassword, key, c.Key, newToken, upstreamToken} {
			if strings.Contains(w.Body.String(), secret) {
				t.Fatalf("secret exposed by %s", path)
			}
		}
	}

	s := a.s
	s.store.Close()
	backup, err := os.ReadFile(s.store.path)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "restored.db")
	if err := os.WriteFile(dest, backup, 0600); err != nil {
		t.Fatal(err)
	}
	store, err := openTestStore(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	restarted := &Server{cfg: Config{AdminUsername: "admin", AdminPassword: adminPassword}, store: store}
	if err := restarted.loadAdmin(&s.admin.template); err != nil {
		t.Fatal(err)
	}
	if restarted.cf.Token != newToken || restarted.cfg.Clients[0].ID != c.ID {
		t.Fatal("restored settings or stable client identity differed")
	}
	if w := req(restarted, "GET", "/api/v1/me", key, ""); w.Code != 200 {
		t.Fatal("restored key rejected")
	}
	a.s = restarted
	a.call("GET", "/session", nil, 401, nil)
	a.login()
	a.call("PUT", "/settings/preferences", map[string]int{"interval": 0, "retention": 1}, 200, nil)
	if err := store.write("INSERT INTO activity(ts,owner,operation,resource,status) VALUES('2000-01-01',?,'old','',200)", c.ID); err != nil {
		t.Fatal(err)
	}
	a.call("PUT", "/settings/preferences", map[string]int{"interval": 0, "retention": 7}, 200, nil)
	if w := a.call("GET", p+"/activity", nil, 200, nil); strings.Contains(w.Body.String(), "2000-01-01") {
		t.Fatal("retention change left expired activity")
	}
	a.call("DELETE", "/settings/activity", nil, 200, nil)
	var activity [][]string
	a.call("GET", p+"/activity", nil, 200, &activity)
	if len(activity) != 0 || a.key(c.ID) != key {
		t.Fatal("clear activity did not isolate activity from credentials")
	}
}

// The admin timeline must explain a failed call without replaying it, so the
// audit row carries the response message as well as the status code.
func TestActivityRowsRecordFailureReason(t *testing.T) {
	b := begin(t)
	defer b.end()
	a := newAdminTest(t, func(w http.ResponseWriter, r *http.Request) {
		if !upstreamSetup(w, r) {
			cfok(w, []any{})
		}
	})
	a.login()
	a.configure()
	c := a.create("Denied", "denied.example.com", []string{"dns"})
	if w := req(a.s, "POST", "/api/v1/dns", c.Key, `{"name":"elsewhere.example.com","type":"A","content":"203.0.113.9"}`); w.Code != 403 {
		t.Fatalf("out-of-scope create got %d", w.Code)
	}
	var rows []activityRow
	a.call("GET", "/clients/"+c.ID+"/activity", nil, 200, &rows)
	if len(rows) != 2 || rows[0].Status != 403 || rows[0].Operation != "POST dns" || !strings.Contains(rows[0].Detail, "outside assigned scope") {
		t.Fatalf("activity row lost its failure reason: %+v", rows)
	}
}

func TestAdminTimezoneSetting(t *testing.T) {
	b := begin(t)
	defer b.end()
	defer setTimezone("UTC")
	a := newAdminTest(t, func(w http.ResponseWriter, r *http.Request) {
		if upstreamSetup(w, r) {
			return
		}
		w.WriteHeader(404)
	})
	a.login()
	var got struct {
		Settings settings `json:"settings"`
	}
	a.call("GET", "/settings", nil, 200, &got)
	if got.Settings.Timezone != "UTC" {
		t.Fatalf("default timezone = %q, want UTC", got.Settings.Timezone)
	}
	// Until an operator chooses a zone the console is free to detect one, so
	// the flag must stay clear and survive only once a choice is saved.
	if got.Settings.TimezoneSet {
		t.Fatal("default timezone reported as chosen")
	}
	for _, name := range []string{"Mars/Olympus", "../etc/passwd", "Local", "not a zone"} {
		a.call("PUT", "/settings/preferences", map[string]any{"interval": 0, "retention": 30, "timezone": name}, 400, nil)
	}
	a.call("PUT", "/settings/preferences", map[string]any{"interval": 0, "retention": 30, "timezone": "Asia/Tokyo"}, 200, nil)
	if timezoneLocation().String() != "Asia/Tokyo" {
		t.Fatalf("configured zone = %q, want Asia/Tokyo", timezoneLocation().String())
	}
	// Omitting timezone (older clients) must preserve the saved zone.
	a.call("PUT", "/settings/preferences", map[string]int{"interval": 0, "retention": 7}, 200, nil)
	a.call("GET", "/settings", nil, 200, &got)
	if got.Settings.Timezone != "Asia/Tokyo" || got.Settings.Retention != 7 {
		t.Fatalf("settings = %+v, want Asia/Tokyo retained with retention 7", got.Settings)
	}
	if !got.Settings.TimezoneSet {
		t.Fatal("saved timezone not reported as chosen")
	}
	// The zone is persisted with the other settings and re-applied on load.
	setTimezone("UTC")
	restarted := &Server{cfg: Config{AdminUsername: "admin", AdminPassword: adminPassword}, store: a.s.store}
	if err := restarted.loadAdmin(&a.s.admin.template); err != nil {
		t.Fatal(err)
	}
	if restarted.admin.settings.Timezone != "Asia/Tokyo" || timezoneLocation().String() != "Asia/Tokyo" {
		t.Fatalf("restored timezone = %q with configured %q, want Asia/Tokyo", restarted.admin.settings.Timezone, timezoneLocation().String())
	}
	if !restarted.admin.settings.TimezoneSet {
		t.Fatal("restored timezone lost its chosen flag")
	}
	// An explicitly empty timezone resets to UTC.
	a.s = restarted
	a.login()
	a.call("PUT", "/settings/preferences", map[string]any{"interval": 0, "retention": 7, "timezone": ""}, 200, nil)
	a.call("GET", "/settings", nil, 200, &got)
	if got.Settings.Timezone != "UTC" || timezoneLocation().String() != "UTC" {
		t.Fatalf("reset timezone = %q with configured %q, want UTC", got.Settings.Timezone, timezoneLocation().String())
	}
	// Log records are stamped in the configured zone.
	setTimezone("Asia/Tokyo")
	var buf strings.Builder
	if _, err := (tzLogWriter{&buf}).Write([]byte("hello\n")); err != nil {
		t.Fatal(err)
	}
	line := buf.String()
	if !strings.HasSuffix(line, "hello\n") {
		t.Fatalf("log line = %q, want configured-zone timestamp prefix plus record", line)
	}
	if _, err := time.ParseInLocation("2006/01/02 15:04:05", strings.TrimSpace(line[:19]), timezoneLocation()); err != nil {
		t.Fatalf("log timestamp %q does not parse in the configured zone: %v", line[:19], err)
	}
}

func TestAdminRefreshAndCleanupRetries(t *testing.T) {
	b := begin(t)
	defer b.end()
	name := "app.preview.example.com"
	dns := DNSRecord{ID: "bridge-record", Name: name, Type: "A", Content: "192.0.2.4", TTL: 1}
	external := DNSRecord{ID: "manual-record", Name: name, Type: "TXT", Content: "outside"}
	dnsExists, failList, failDelete := false, false, false
	a := newAdminTest(t, func(w http.ResponseWriter, r *http.Request) {
		if upstreamSetup(w, r) {
			return
		}
		switch r.URL.Path {
		case "/zones/zone/dns_records":
			if r.Method == "POST" {
				dnsExists = true
				cfok(w, dns)
			} else if failList {
				w.WriteHeader(403)
				_, _ = w.Write([]byte(`{"success":false}`))
			} else {
				items := []DNSRecord{external}
				if dnsExists {
					items = append(items, dns)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "result": items, "result_info": map[string]int{"page": 1, "total_pages": 1, "total_count": len(items)}})
			}
		case "/zones/zone/dns_records/" + dns.ID:
			if r.Method == "DELETE" && failDelete {
				w.WriteHeader(503)
				_, _ = w.Write([]byte(`{"success":false}`))
			} else if !dnsExists {
				w.WriteHeader(404)
				_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":81044}]}`))
			} else {
				if r.Method == "DELETE" {
					dnsExists = false
				}
				cfok(w, dns)
			}
		case "/zones/zone/dns_records/" + external.ID:
			t.Error("admin tried to read or delete unmanaged DNS by ID")
			cf404(w)
		default:
			cfok(w, []any{})
		}
	})
	a.login()
	a.configure()
	c := a.create("Preview", "preview.example.com", []string{"dns"})
	other := a.create("Other", "other.example.com", []string{"dns"})
	p := "/clients/" + c.ID
	post := func() {
		t.Helper()
		if w := req(a.s, "POST", "/api/v1/dns", c.Key, `{"name":"`+name+`","type":"A","content":"192.0.2.4"}`); w.Code != 201 {
			t.Fatalf("DNS create: %d %s", w.Code, w.Body.String())
		}
	}
	post()
	a.call("POST", "/settings/refresh", nil, 200, nil)
	a.s.refreshInventory(context.Background())
	var listing struct {
		Resources []visibleResource
		Manifest  string
	}
	a.call("GET", p+"/resources", nil, 200, &listing)
	if len(listing.Resources) != 2 || !listing.Resources[0].Managed || listing.Resources[1].Managed {
		t.Fatalf("provenance classification %+v", listing)
	}
	if w := a.call("GET", "/clients/"+other.ID+"/resources", nil, 200, nil); strings.Contains(w.Body.String(), name) {
		t.Fatal("resource escaped client namespace")
	}
	a.call("DELETE", p+"/resource", map[string]string{"kind": "dns", "id": external.ID}, 404, nil)
	dns.Content = "192.0.2.88"
	a.s.refreshInventory(context.Background())
	a.call("GET", p+"/resources", nil, 200, &listing)
	if listing.Resources[0].Status != "Modified" {
		t.Fatalf("expected modified status: %+v", listing.Resources[0])
	}
	a.call("DELETE", p+"/resource", map[string]string{"kind": "dns", "id": dns.ID}, 409, nil)
	dns.Content = "192.0.2.4"
	a.call("POST", p+"/disable", nil, 200, nil)
	a.call("PUT", p, clientInput("Preview", "preview.example.com", nil), 200, nil)
	a.call("DELETE", p+"/resource", map[string]string{"kind": "dns", "id": dns.ID}, 200, nil)
	a.call("PUT", p, clientInput("Preview", "preview.example.com", []string{"dns"}), 200, nil)
	a.call("POST", p+"/enable", nil, 200, nil)
	post()
	dnsExists, failList = false, true
	a.s.refreshInventory(context.Background())
	if _, exists, err := a.s.store.Get(c.ID, "dns", dns.ID); err != nil || !exists {
		t.Fatal("upstream collection failure removed ownership")
	}
	failList = false
	a.s.refreshInventory(context.Background())
	if _, exists, _ := a.s.store.Get(c.ID, "dns", dns.ID); exists {
		t.Fatal("confirmed stale DNS kept its ownership record")
	}
	if w := a.call("GET", p+"/activity", nil, 200, nil); !strings.Contains(w.Body.String(), "Removed stale dns") {
		t.Fatal("stale record removal not recorded")
	}
	post()
	a.call("GET", p+"/resources", nil, 200, &listing)
	a.call("POST", p+"/cleanup", map[string]string{"manifest": "outdated"}, 409, nil)
	failDelete = true
	a.call("POST", p+"/cleanup", map[string]string{"manifest": listing.Manifest}, 409, nil)
	if w := req(a.s, "GET", "/api/v1/me", c.Key, ""); w.Code != 401 {
		t.Fatal("partial cleanup kept client enabled")
	}
	if _, exists, _ := a.s.store.Get(c.ID, "dns", dns.ID); !exists {
		t.Fatal("failed cleanup lost ownership")
	}
	failDelete = false
	a.call("POST", p+"/cleanup", map[string]string{"manifest": listing.Manifest}, 200, nil)
	if dnsExists {
		t.Fatal("retry did not delete managed DNS")
	}
	a.call("GET", p+"/key", nil, 404, nil)
}

func TestClientRefreshQueuesInventory(t *testing.T) {
	b := begin(t)
	defer b.end()
	a := newAdminTest(t, func(w http.ResponseWriter, r *http.Request) {
		if !upstreamSetup(w, r) {
			cfok(w, []any{})
		}
	})
	a.login()
	a.configure()
	c := a.create("Preview", "preview.example.com", []string{"dns"})
	a.call("GET", "/clients/unknown/resources", nil, 404, nil)

	var queued struct{ State string }
	a.call("POST", "/clients/"+c.ID+"/refresh", nil, 200, &queued)
	if queued.State != "Queued" || a.s.admin.inventory.status.State != "Queued" {
		t.Fatalf("refresh did not queue: %+v", a.s.admin.inventory.status)
	}
	select {
	case <-a.s.admin.wake:
	default:
		t.Fatal("manual refresh did not wake the maintenance loop")
	}

	// Asking again while one is pending must not queue twice or fail.
	a.call("POST", "/clients/"+c.ID+"/refresh", nil, 200, nil)
	if a.s.admin.inventory.status.State != "Queued" {
		t.Fatalf("second request clobbered the pending state: %+v", a.s.admin.inventory.status)
	}
}

func TestClientRefreshRequiresConnection(t *testing.T) {
	b := begin(t)
	defer b.end()
	a := newAdminTest(t, func(w http.ResponseWriter, r *http.Request) {})
	a.login()
	a.call("POST", "/clients/unknown/refresh", nil, 409, nil)
}

func TestRefreshDiscardsOlderResults(t *testing.T) {
	b := begin(t)
	defer b.end()
	entered, release := make(chan struct{}), make(chan struct{})
	a := newAdminTest(t, func(w http.ResponseWriter, r *http.Request) {
		if upstreamSetup(w, r) {
			return
		}
		if r.URL.Path == "/zones/zone/dns_records" && r.URL.Query().Get("per_page") == "100" {
			close(entered)
			<-release
		}
		cfok(w, []any{})
	})
	a.login()
	a.configure()
	done := make(chan struct{})
	go func() {
		a.s.refreshInventory(context.Background())
		close(done)
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("refresh did not start")
	}
	a.create("Preview", "preview.example.com", nil)
	close(release)
	<-done
	if !a.s.admin.inventory.status.LastSuccess.IsZero() || a.s.admin.inventory.status.State != "Queued" {
		t.Fatal("older refresh committed after a state change")
	}
}

func TestLegacyLedgerIsPreserved(t *testing.T) {
	b := begin(t)
	defer b.end()
	db, err := OpenStore(filepath.Join(t.TempDir(), "bridge.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	row := Resource{Kind: "worker", Owner: "former-env-client", ID: "worker", Name: "worker"}
	if err := db.Put(row); err != nil {
		t.Fatal(err)
	}
	a := &adminTest{t: t, s: &Server{cfg: Config{AdminUsername: "admin", AdminPassword: adminPassword}, store: db}}
	if err := a.s.loadAdmin(&Cloudflare{}); err != nil {
		t.Fatal(err)
	}
	a.login()
	if w := a.call("GET", "/settings", nil, 200, nil); !strings.Contains(w.Body.String(), "ownership ledger needs operator attention") {
		t.Fatal("legacy ledger not flagged")
	}
	a.call("PUT", "/settings/connection", connection{Token: upstreamToken, Zone: "zone", Account: "account", Domain: "example.com"}, 409, nil)
	if _, ok, err := db.Get(row.Owner, row.Kind, row.ID); err != nil || !ok {
		t.Fatal("legacy ownership was not preserved")
	}
}

func TestBulkCleanupDependencyOrderAndPartialProgress(t *testing.T) {
	b := begin(t)
	defer b.end()
	operations := make(chan string, 8)
	failOnce := true
	a := newAdminTest(t, func(w http.ResponseWriter, r *http.Request) {
		if upstreamSetup(w, r) {
			return
		}
		switch r.URL.Path {
		case "/zones/zone/email/routing/rules/mail-rule":
			if r.Method == "DELETE" {
				operations <- "email"
			}
			cfok(w, map[string]any{"id": "mail-rule", "matchers": []any{map[string]string{"type": "literal", "field": "to", "value": "hello@preview.example.com"}}, "actions": []any{map[string]any{"type": "worker", "value": []string{"preview"}}}})
		case "/zones/zone/workers/routes/worker-route":
			if r.Method == "DELETE" {
				operations <- "route"
				if failOnce {
					failOnce = false
					w.WriteHeader(403)
					_, _ = w.Write([]byte(`{"success":false}`))
					return
				}
			}
			cfok(w, map[string]any{"id": "worker-route", "pattern": "preview.example.com/*", "script": "preview"})
		case "/accounts/account/workers/workers/preview":
			cfok(w, map[string]any{"id": "immutable-1", "name": "preview", "references": map[string]any{}})
		case "/accounts/account/workers/workers/immutable-1":
			if r.Method == "DELETE" {
				operations <- "worker"
			}
			cfok(w, map[string]any{})
		default:
			cfok(w, []any{})
		}
	})
	a.login()
	a.configure()
	c := a.create("Preview", "preview.example.com", nil)
	p := "/clients/" + c.ID
	if err := a.s.store.PutAll(
		Resource{Owner: c.ID, Kind: "worker", ID: "preview", Name: "preview", Details: workerDetails("immutable-1", nil)},
		Resource{Owner: c.ID, Kind: "email_rule", ID: "mail-rule", Name: "hello@preview.example.com", Details: "worker:preview"},
		Resource{Owner: c.ID, Kind: "worker_route", ID: "worker-route", Name: "preview.example.com/*", Details: "preview"},
	); err != nil {
		t.Fatal(err)
	}
	var listing struct{ Manifest string }
	a.call("GET", p+"/resources", nil, 200, &listing)
	a.call("POST", p+"/cleanup", map[string]string{"manifest": listing.Manifest}, 409, nil)
	if len(operations) != 2 || <-operations != "email" || <-operations != "route" {
		t.Fatal("bulk deletion did not stop after the dependent route failed")
	}
	rows, err := a.s.store.ListOwner(c.ID)
	if err != nil || len(rows) != 2 {
		t.Fatal("completed and pending deletions were not recorded consistently")
	}
	a.call("GET", p+"/resources", nil, 200, &listing)
	a.call("POST", p+"/cleanup", map[string]string{"manifest": listing.Manifest}, 200, nil)
	if len(operations) != 2 || <-operations != "route" || <-operations != "worker" {
		t.Fatal("retry did not delete the route before the worker")
	}
}

func TestMaintenanceInitialAndManualRefresh(t *testing.T) {
	b := begin(t)
	defer b.end()
	requests := make(chan struct{}, 8)
	a := newAdminTest(t, func(w http.ResponseWriter, r *http.Request) {
		if upstreamSetup(w, r) {
			return
		}
		if r.URL.Path == "/zones/zone/dns_records" && r.URL.Query().Get("per_page") == "100" {
			requests <- struct{}{}
		}
		cfok(w, []any{})
	})
	a.login()
	a.configure()
	// Simulate starting the scheduler with a persisted configuration. The
	// refresh is queued (and wake signalled) before runMaintenance starts, so
	// the scheduler picks it up on its first iteration instead of waiting for
	// the one-second tick. That makes this test event-driven and quick without
	// changing the maintenance interval it exercises.
	a.s.admin.inventory = inventory{}
	a.s.queueRefresh()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		a.s.runMaintenance(ctx)
	}()
	defer func() { cancel(); <-done }()
	// waitRefresh polls until the scheduler has finished a full refresh after
	// Cloudflare has been queried. No fixed sleep: the loop exits the instant
	// the state settles, with a deadline that only fires on a real hang.
	waitRefresh := func() {
		t.Helper()
		select {
		case <-requests:
		case <-time.After(5 * time.Second):
			t.Fatal("refresh did not query Cloudflare")
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			a.s.mu.RLock()
			finished := a.s.admin.inventory.status.State == "Up to date"
			a.s.mu.RUnlock()
			if finished {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("refresh did not complete")
			}
			time.Sleep(time.Millisecond)
		}
	}
	waitRefresh()
	a.call("PUT", "/settings/preferences", map[string]int{"interval": 0, "retention": 30}, 200, nil)
	a.call("POST", "/settings/refresh", nil, 200, nil)
	waitRefresh()
}
