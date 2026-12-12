package main

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"log"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

//go:embed admin/*
var adminFiles embed.FS

const legacyLedgerMessage = "An earlier bridge ownership ledger needs operator attention. Back up the data directory and follow the legacy ledger instructions before configuring this instance."

type connection struct {
	Token   string `json:"token,omitempty"`
	Account string `json:"account"`
	Zone    string `json:"zone"`
	Domain  string `json:"domain"`
}

type settings struct {
	Cloudflare connection `json:"cloudflare"`
	Interval   int        `json:"interval"`
	Retention  int        `json:"retention"`
	Timezone   string     `json:"timezone"`
	// TimezoneSet records that an operator chose the zone, so the console only
	// auto-detects the browser zone while this is false.
	TimezoneSet bool `json:"timezoneSet,omitempty"`
}

type adminSession struct {
	csrf    string
	expires time.Time
}

type adminState struct {
	settings  settings
	template  Cloudflare
	legacy    bool
	sessions  map[string]adminSession
	attempts  map[string][]time.Time
	wake      chan struct{}
	revision  uint64
	inventory inventory
}

func token() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func (s *Server) loadAdmin(base *Cloudflare) error {
	s.admin = adminState{
		settings: settings{Interval: 5, Retention: 30, Timezone: "UTC"},
		template: *base,
		sessions: map[string]adminSession{},
		attempts: map[string][]time.Time{},
		wake:     make(chan struct{}, 1),
	}
	rows, err := s.store.read("SELECT data FROM settings WHERE id=1")
	if err != nil {
		return err
	}
	if len(rows) > 0 {
		if err := json.Unmarshal([]byte(rows[0][0]), &s.admin.settings); err != nil {
			return errors.New("cannot read stored settings")
		}
	}
	if s.admin.settings.Timezone == "" {
		s.admin.settings.Timezone = "UTC"
	} else if !validTimezone(s.admin.settings.Timezone) {
		log.Printf("warning: stored timezone %q is not usable; falling back to UTC", s.admin.settings.Timezone)
		s.admin.settings.Timezone = "UTC"
	}
	rows, err = s.store.read("SELECT data FROM clients ORDER BY rowid")
	if err != nil {
		return err
	}
	for _, row := range rows {
		var c Client
		if err := json.Unmarshal([]byte(row[0]), &c); err != nil || c.ID == "" {
			return errors.New("cannot read stored client")
		}
		s.cfg.Clients = append(s.cfg.Clients, c)
	}
	owners, err := s.store.read("SELECT DISTINCT owner FROM resources")
	if err != nil {
		return err
	}
	for _, row := range owners {
		if s.clientIndex(row[0]) < 0 || s.admin.settings.Cloudflare.Zone == "" {
			s.admin.legacy = true
			break
		}
	}
	s.applyConnection(s.admin.settings.Cloudflare)
	setTimezone(s.admin.settings.Timezone)
	return s.store.pruneActivity(s.admin.settings.Retention)
}

// validTimezone reports whether name is a usable IANA zone name. "Local" is
// rejected: the setting must name an explicit zone so behaviour does not
// silently depend on the container's /etc/localtime (absent on distroless).
func validTimezone(name string) bool {
	if name == "" || len(name) > 64 || strings.EqualFold(name, "Local") {
		return false
	}
	for _, c := range name {
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.ContainsRune("/_-+.", c)) {
			return false
		}
	}
	_, err := time.LoadLocation(name)
	return err == nil
}

// The configured zone lives behind an atomic pointer, never in
// time.Local: server goroutines read time.Now() constantly, so swapping
// the global Local at runtime would race with every reader. Log
// timestamps (see tzLogWriter) and any explicit formatting read this
// instead, which also makes a runtime change take effect immediately.
var configuredLocation atomic.Pointer[time.Location]

func setTimezone(name string) {
	loc, err := time.LoadLocation(name)
	if err != nil {
		loc = time.UTC
	}
	configuredLocation.Store(loc)
}

func timezoneLocation() *time.Location {
	if loc := configuredLocation.Load(); loc != nil {
		return loc
	}
	return time.UTC
}

func (s *Server) cloudflare(token string) *Cloudflare {
	cf := s.admin.template
	cf.Token = token
	return &cf
}

func (s *Server) applyConnection(c connection) {
	s.cfg.AccountID, s.cfg.ZoneID, s.cfg.ZoneName = c.Account, c.Zone, c.Domain
	s.cf = nil
	if c.Token != "" {
		s.cf = s.cloudflare(c.Token)
	}
}

func (s *Server) saveSettings(next settings, prune bool) error {
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := s.store.saveSettings(string(data), next.Retention, prune); err != nil {
		return err
	}
	s.admin.settings = next
	return nil
}

func (s *Server) mainRoute(w http.ResponseWriter, r *http.Request) {
	if s.cfg.AdminListen == "" && (r.URL.Path == "/admin" || strings.HasPrefix(r.URL.Path, "/admin/")) {
		s.adminRoute(w, r)
		return
	}
	s.route(w, r)
}

func (s *Server) adminRoute(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	path := r.URL.Path
	if r.Method == "GET" || r.Method == "HEAD" {
		file := ""
		content := ""
		switch path {
		case "/", "/admin", "/admin/", "/admin/clients", "/admin/settings":
			file, content = "index.html", "text/html; charset=utf-8"
		case "/admin/admin.css":
			file, content = "admin.css", "text/css; charset=utf-8"
		case "/admin/admin.js":
			file, content = "admin.js", "text/javascript; charset=utf-8"
		}
		if file != "" {
			data, err := fs.ReadFile(adminFiles, "admin/"+file)
			if err != nil {
				failure(w, err)
				return
			}
			w.Header().Set("Content-Type", content)
			if r.Method == "GET" {
				_, _ = w.Write(data)
			}
			return
		}
	}
	if !strings.HasPrefix(path, "/admin/api/") {
		failure(w, bad(404, "not found"))
		return
	}
	if s.cfg.AdminPassword == "" {
		failure(w, bad(503, "administrator credentials are required"))
		return
	}
	if r.Method != "GET" && (r.Header.Get("X-Bridge-Admin") == "" || r.Header.Get("Sec-Fetch-Site") == "cross-site") {
		failure(w, bad(403, "administrative request blocked"))
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if path == "/admin/api/login" && r.Method == "POST" {
		s.login(w, r)
		return
	}
	cookie, err := r.Cookie("bridge_admin")
	session, ok := adminSession{}, false
	if err == nil {
		session, ok = s.admin.sessions[cookie.Value]
	}
	if !ok || time.Now().After(session.expires) {
		failure(w, bad(401, "sign in required"))
		return
	}
	if r.Method != "GET" && !secureKey(r.Header.Get("X-Bridge-Admin"), session.csrf) {
		failure(w, bad(403, "invalid request token"))
		return
	}
	var result any
	switch {
	case path == "/admin/api/session" && r.Method == "GET":
		result = s.sessionInfo(session.csrf)
	case path == "/admin/api/logout" && r.Method == "POST":
		delete(s.admin.sessions, cookie.Value)
		s.sessionCookie(w, r, "", -1)
	case strings.HasPrefix(path, "/admin/api/settings"):
		result, err = s.adminSettings(r, strings.TrimPrefix(path, "/admin/api/settings"))
	case path == "/admin/api/clients" || strings.HasPrefix(path, "/admin/api/clients/"):
		result, err = s.adminClients(r, strings.TrimPrefix(path, "/admin/api/clients"))
	default:
		err = bad(404, "not found")
	}
	if err != nil {
		failure(w, err)
		return
	}
	send(w, 200, result)
}

func (s *Server) sessionInfo(csrf string) map[string]any {
	var apiPort string
	if s.cfg.AdminListen != "" {
		_, apiPort, _ = net.SplitHostPort(s.cfg.Listen)
	}
	return map[string]any{"csrf": csrf, "configured": s.cf != nil, "apiPort": apiPort}
}

func (s *Server) sessionCookie(w http.ResponseWriter, r *http.Request, value string, age int) {
	http.SetCookie(w, &http.Cookie{
		Name: "bridge_admin", Value: value, Path: "/admin",
		HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https", MaxAge: age,
	})
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	const duration = 8 * time.Hour
	now := time.Now()
	ip := remoteIP(r)
	for key, attempts := range s.admin.attempts {
		cutoff := now.Add(-time.Minute)
		for len(attempts) > 0 && attempts[0].Before(cutoff) {
			attempts = attempts[1:]
		}
		if len(attempts) == 0 {
			delete(s.admin.attempts, key)
		} else {
			s.admin.attempts[key] = attempts
		}
	}
	if len(s.admin.attempts[ip]) >= 5 || len(s.admin.attempts["global"]) >= 60 {
		w.Header().Set("Retry-After", "60")
		failure(w, bad(429, "too many sign-in attempts; try again in a minute"))
		return
	}
	var input struct{ Username, Password string }
	if err := decode(r, &input); err != nil {
		failure(w, err)
		return
	}
	usernameOK := secureKey(input.Username, s.cfg.AdminUsername)
	passwordOK := secureKey(input.Password, s.cfg.AdminPassword)
	if !usernameOK || !passwordOK {
		s.admin.attempts[ip] = append(s.admin.attempts[ip], now)
		s.admin.attempts["global"] = append(s.admin.attempts["global"], now)
		failure(w, bad(401, "incorrect username or password"))
		return
	}
	delete(s.admin.attempts, ip)
	for key, session := range s.admin.sessions {
		if now.After(session.expires) {
			delete(s.admin.sessions, key)
		}
	}
	if old, err := r.Cookie("bridge_admin"); err == nil {
		delete(s.admin.sessions, old.Value)
	}
	if len(s.admin.sessions) >= 128 {
		failure(w, bad(429, "too many administrator sessions"))
		return
	}
	id, csrf := token(), token()
	s.admin.sessions[id] = adminSession{csrf: csrf, expires: now.Add(duration)}
	s.sessionCookie(w, r, id, int(duration.Seconds()))
	send(w, 200, s.sessionInfo(csrf))
}

type cloudflareChoice struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	Account *cloudflareChoice `json:"account,omitempty"`
}

func discoverChoices(ctx context.Context, cf *Cloudflare, path string) ([]cloudflareChoice, error) {
	rows, err := cf.allWithPageSize(ctx, path, 50)
	if err != nil {
		return nil, err
	}
	choices := make([]cloudflareChoice, 0, len(rows))
	for _, row := range rows {
		choice, err := parsed[cloudflareChoice](row)
		if err != nil || validateID(choice.ID) != nil || choice.Name == "" {
			return nil, errors.New("invalid discovery result")
		}
		choices = append(choices, choice)
	}
	return choices, nil
}

func validToken(value string) bool {
	if len(value) < 16 || len(value) > 512 || isPlaceholder(value) {
		return false
	}
	for _, c := range value {
		if c <= ' ' || c >= 127 {
			return false
		}
	}
	return true
}

func (s *Server) validateConnection(ctx context.Context, c connection) (map[string]string, error) {
	if !validToken(c.Token) || validateID(c.Account) != nil || validateID(c.Zone) != nil || !validHost(c.Domain) {
		return nil, bad(400, "enter an API token, account ID, zone ID and valid zone name")
	}
	cf := s.cloudflare(c.Token)
	raw, err := cf.json(ctx, "GET", "/zones/"+enc(c.Zone), nil)
	if err != nil {
		return nil, bad(422, "Cloudflare could not verify the zone. Check the token, zone ID and Zone Read permission.")
	}
	zone, err := parsed[cloudflareChoice](raw)
	if err != nil || zone.ID != c.Zone || zone.Name != c.Domain || zone.Account == nil || zone.Account.ID != c.Account {
		return nil, bad(422, "the zone ID, zone name and account ID must match Cloudflare")
	}
	warnings := map[string]string{}
	for _, source := range inventorySources(c) {
		if _, err := cf.listPage(ctx, source.path, 1, 1); err != nil {
			warnings[source.kind] = "Could not read " + source.label + "; check the token’s " + source.permission + " permission and service availability."
		}
	}
	if ctx.Err() != nil {
		return nil, bad(422, "Cloudflare validation timed out; try again")
	}
	return warnings, nil
}

func (s *Server) adminSettings(r *http.Request, action string) (any, error) {
	current := s.admin.settings
	switch r.Method + " " + action {
	case "GET ":
		stats, err := s.store.read("SELECT COUNT(*), COALESCE(SUM(32+LENGTH(CAST(owner||operation||resource||detail||ts AS BLOB))),0) FROM activity")
		if err != nil {
			return nil, err
		}
		count, _ := strconv.Atoi(stats[0][0])
		estimate, _ := strconv.ParseInt(stats[0][1], 10, 64)
		legacy := ""
		if s.admin.legacy {
			legacy = legacyLedgerMessage
		}
		current.Cloudflare.Token = ""
		return map[string]any{"settings": current, "configured": s.cf != nil, "refresh": s.admin.inventory.status, "legacy": legacy, "activityCount": count, "activityBytes": estimate, "databaseBytes": s.store.databaseSize()}, nil
	case "GET /status":
		return map[string]any{"configured": s.cf != nil, "refresh": s.admin.inventory.status}, nil
	case "GET /token":
		return map[string]string{"secret": current.Cloudflare.Token}, nil
	case "POST /discover":
		var input struct{ Token string }
		if err := decode(r, &input); err != nil {
			return nil, err
		}
		if !validToken(input.Token) {
			return nil, bad(400, "enter a valid API token")
		}
		cf := s.cloudflare(input.Token)
		ctx, cancel := context.WithTimeout(r.Context(), 35*time.Second)
		defer cancel()
		s.mu.Unlock()
		accounts, accountErr := discoverChoices(ctx, cf, "/accounts")
		zones, zoneErr := discoverChoices(ctx, cf, "/zones")
		s.mu.Lock()
		warnings := []string{}
		if accountErr != nil {
			warnings = append(warnings, "Account discovery unavailable. Check Account Settings Read or enter the account ID manually.")
		}
		if zoneErr != nil {
			warnings = append(warnings, "Zone discovery unavailable. Check Zone Read or enter the zone details manually.")
		}
		for _, zone := range zones {
			if zone.Account != nil && validateID(zone.Account.ID) == nil && !slices.ContainsFunc(accounts, func(a cloudflareChoice) bool { return a.ID == zone.Account.ID }) {
				accounts = append(accounts, *zone.Account)
			}
		}
		return map[string]any{"accounts": accounts, "zones": zones, "warnings": warnings}, nil
	case "PUT /connection", "POST /test":
		next := current.Cloudflare
		if action == "/connection" {
			if s.admin.legacy {
				return nil, bad(409, legacyLedgerMessage)
			}
			if err := decode(r, &next); err != nil {
				return nil, err
			}
			if next.Token == "" {
				next.Token = current.Cloudflare.Token
			}
			next.Domain = strings.ToLower(strings.TrimSpace(next.Domain))
			if err := s.checkConnectionChange(current.Cloudflare, next); err != nil {
				return nil, err
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), 65*time.Second)
		defer cancel()
		s.mu.Unlock()
		unavailable, err := s.validateConnection(ctx, next)
		s.mu.Lock()
		if current.Cloudflare != s.admin.settings.Cloudflare {
			return nil, bad(409, "connection changed while validation was running; try again")
		}
		current = s.admin.settings
		if err != nil {
			if action == "/test" {
				s.admin.inventory.status.Connection = "Connection error"
			}
			return nil, err
		}
		if action == "/connection" {
			if err := s.checkConnectionChange(current.Cloudflare, next); err != nil {
				return nil, err
			}
			changedZone := next.Account != current.Cloudflare.Account || next.Zone != current.Cloudflare.Zone
			current.Cloudflare = next
			if err := s.checkRequiredAccess(unavailable); err != nil {
				return nil, err
			}
			if err := s.saveSettings(current, false); err != nil {
				return nil, err
			}
			s.applyConnection(next)
			if changedZone {
				s.admin.inventory = inventory{}
			}
			s.invalidateInventory()
		}
		warnings := []string{}
		for _, source := range inventorySources(next) {
			if warning, ok := unavailable[source.kind]; ok {
				warnings = append(warnings, warning)
			}
		}
		s.admin.inventory.status.Connection = connectionLabel(warnings)
		return map[string]any{"warnings": warnings}, nil
	case "PUT /preferences":
		var input struct {
			Interval, Retention int
			Timezone            *string
		}
		if err := decode(r, &input); err != nil {
			return nil, err
		}
		if input.Interval < 0 || input.Interval > 10080 || !slices.Contains([]int{0, 1, 7, 30, 90, 365}, input.Retention) {
			return nil, bad(400, "invalid refresh interval or retention period")
		}
		timezone := current.Timezone
		if input.Timezone != nil {
			timezone = strings.TrimSpace(*input.Timezone)
			if timezone == "" {
				timezone = "UTC"
			}
			if !validTimezone(timezone) {
				return nil, bad(400, "invalid timezone")
			}
		}
		current.Interval, current.Retention, current.Timezone = input.Interval, input.Retention, timezone
		if input.Timezone != nil {
			current.TimezoneSet = true
		}
		if err := s.saveSettings(current, true); err != nil {
			return nil, err
		}
		setTimezone(timezone)
		return nil, nil
	case "POST /refresh":
		if s.cf == nil || s.admin.legacy {
			return nil, bad(409, "configure Cloudflare before refreshing")
		}
		s.queueRefresh()
		return nil, nil
	case "DELETE /activity":
		return nil, s.store.write("DELETE FROM activity")
	default:
		return nil, bad(404, "not found")
	}
}

func (s *Server) checkConnectionChange(current, next connection) error {
	if next.Account != current.Account || next.Zone != current.Zone || next.Domain != current.Domain {
		rows, err := s.store.ListAll()
		if err != nil {
			return err
		}
		if len(rows) != 0 || len(s.cfg.Clients) != 0 {
			return bad(409, "remove all clients and managed resources before changing the account or zone")
		}
	}
	return nil
}

func (s *Server) checkRequiredAccess(unavailable map[string]string) error {
	if len(unavailable) == 0 {
		return nil
	}
	required := map[string]bool{}
	for _, c := range s.cfg.Clients {
		for _, permission := range c.Permissions {
			required[permission] = true
		}
	}
	rows, err := s.store.ListAll()
	if err != nil {
		return err
	}
	for _, row := range rows {
		required[resourceService(row.Kind)] = true
		if row.Kind == "tunnel_dns" || row.Kind == "tunnel_host" {
			required["dns"] = true
		}
	}
	for _, source := range inventorySources(s.admin.settings.Cloudflare) {
		if warning, ok := unavailable[source.kind]; ok && (required[resourceService(source.kind)] || source.kind == "dns" && required["tunnels"]) {
			return bad(422, "Clients or managed resources still require this service. "+warning)
		}
	}
	return nil
}

func resourceService(kind string) string {
	switch kind {
	case "worker", "worker_route":
		return "workers"
	case "tunnel", "tunnel_host", "tunnel_dns":
		return "tunnels"
	case "email_rule":
		return "email"
	default:
		return kind
	}
}

func connectionLabel(warnings []string) string {
	if len(warnings) > 0 {
		return "Limited access"
	}
	return "Connected"
}

func (s *Server) redact(value string) string {
	secrets := []string{s.cfg.AdminPassword, s.admin.settings.Cloudflare.Token}
	for _, c := range s.cfg.Clients {
		secrets = append(secrets, c.Key)
	}
	for _, secret := range secrets {
		if secret != "" {
			value = strings.ReplaceAll(value, secret, "[redacted]")
		}
	}
	return value
}

func (s *Server) activityResource(result any) string {
	switch v := result.(type) {
	case json.RawMessage:
		var ref struct{ ID, Name string }
		if json.Unmarshal(v, &ref) == nil && validateID(ref.ID) == nil {
			return s.redact(ref.ID)
		}
	case TunnelHost:
		return s.redact(v.Hostname)
	case map[string]any:
		if id, ok := v["id"].(string); ok && validateID(id) == nil {
			return s.redact(id)
		}
	}
	return ""
}

func (s *Server) activity(c Client, operation, resource string, status int) {
	if err := s.store.Audit(c.ID, operation, s.redact(resource), "", status); err != nil {
		log.Print("could not record client activity")
	}
}
