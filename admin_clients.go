package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

func (s *Server) clientIndex(id string) int {
	return slices.IndexFunc(s.cfg.Clients, func(c Client) bool { return c.ID == id })
}

func (s *Server) saveClient(c Client, index int) error {
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if err := s.store.write("INSERT INTO clients(id,data) VALUES(?,?) ON CONFLICT(id) DO UPDATE SET data=excluded.data", c.ID, string(data)); err != nil {
		return err
	}
	if index < 0 {
		s.cfg.Clients = append(s.cfg.Clients, c)
	} else {
		s.cfg.Clients[index] = c
	}
	return nil
}

func publicClient(c Client) Client {
	c.Key = ""
	return c
}

func validClientKey(key string) bool {
	if len(key) < 24 || len(key) > 512 || !validToken(key) {
		return false
	}
	var chars [127]bool
	var unique int
	for i := range key {
		if !chars[key[i]] {
			chars[key[i]] = true
			unique++
		}
	}
	if unique < 10 {
		return false
	}
	for repeat := 1; repeat <= len(key)/2; repeat++ {
		if key[repeat:] == key[:len(key)-repeat] {
			return false
		}
	}
	return true
}

func (s *Server) checkClient(c Client, index int, keyChanged bool) error {
	if c.Name == "" || len(c.Name) > 100 || strings.ContainsAny(c.Name, "\r\n\x00") {
		return bad(400, "enter a client name of up to 100 bytes")
	}
	if !validHost(c.Scope) || !strings.HasSuffix(c.Scope, "."+s.cfg.ZoneName) {
		return bad(400, "enter a valid subdomain of "+s.cfg.ZoneName)
	}
	seen := map[string]bool{}
	for _, permission := range c.Permissions {
		if seen[permission] || !slices.Contains([]string{"dns", "workers", "tunnels", "email"}, permission) {
			return bad(400, "invalid permissions")
		}
		seen[permission] = true
	}
	if keyChanged && (!validClientKey(c.Key) || secureKey(c.Key, s.cfg.AdminPassword) || secureKey(c.Key, s.admin.settings.Cloudflare.Token)) {
		return bad(400, "use a unique random key of at least 24 characters")
	}
	for i, other := range s.cfg.Clients {
		if i == index {
			continue
		}
		if secureKey(other.Key, c.Key) {
			return bad(409, "API key is already in use")
		}
		if conflicts(other, c) {
			return bad(409, "the scope overlaps another client")
		}
	}
	return nil
}

func (s *Server) editClient(r *http.Request, c Client, index int, resources []Resource) (any, error) {
	var input struct {
		Name, Scope, Key string
		Descendants      bool
		Permissions      []string
	}
	if err := decode(r, &input); err != nil {
		return nil, err
	}
	next := c
	next.Scope = strings.ToLower(strings.TrimSpace(input.Scope))
	next.Name = strings.TrimSpace(input.Name)
	next.Descendants = input.Descendants
	next.Permissions = input.Permissions
	if next.Permissions == nil {
		next.Permissions = []string{}
	}
	if len(resources) != 0 && (next.Scope != c.Scope || next.Descendants != c.Descendants) {
		return nil, bad(409, "remove all managed resources before changing the scope")
	}
	if index < 0 {
		next.ID = randomID()
		next.Key = token()
	}
	if input.Key != "" {
		next.Key = input.Key
	}
	if err := s.checkClient(next, index, next.Key != c.Key); err != nil {
		return nil, err
	}
	if err := s.saveClient(next, index); err != nil {
		return nil, err
	}
	operation := "Edited client"
	if index < 0 {
		operation = "Created client"
	}
	s.activity(next, operation, "", 200)
	if index >= 0 && next.Key != c.Key {
		s.activity(next, "Replaced API key", "", 200)
	}
	s.invalidateInventory()
	return publicClient(next), nil
}

func cleanupManifest(rows []Resource) string {
	slices.SortFunc(rows, func(a, b Resource) int { return strings.Compare(a.ID, b.ID) })
	h := sha256.New()
	_ = json.NewEncoder(h).Encode(rows)
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Server) adminClients(r *http.Request, path string) (any, error) {
	if path == "" && r.Method == "GET" {
		type summary struct {
			Client
			ManagedCount int `json:"managedCount"`
		}
		rows, err := s.store.read("SELECT owner,COUNT(*) FROM resources GROUP BY owner")
		if err != nil {
			return nil, err
		}
		counts := map[string]int{}
		for _, row := range rows {
			counts[row[0]], _ = strconv.Atoi(row[1])
		}
		out := make([]summary, 0, len(s.cfg.Clients))
		for _, c := range s.cfg.Clients {
			out = append(out, summary{publicClient(c), counts[c.ID]})
		}
		return map[string]any{"clients": out, "domain": s.cfg.ZoneName, "configured": s.cf != nil && !s.admin.legacy}, nil
	}
	if s.cf == nil || s.admin.legacy {
		return nil, bad(409, "configure Cloudflare before managing clients")
	}
	if path == "" && r.Method == "POST" {
		return s.editClient(r, Client{}, -1, nil)
	}
	id, action, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	index := s.clientIndex(id)
	if index < 0 {
		return nil, bad(404, "client not found")
	}
	c := s.cfg.Clients[index]
	resources, err := s.store.ListOwner(c.ID)
	if err != nil {
		return nil, err
	}
	switch r.Method + " " + action {
	case "PUT ":
		return s.editClient(r, c, index, resources)
	case "GET key":
		return map[string]string{"secret": c.Key}, nil
	case "GET resources":
		visible, err := s.visibleResources(c, resources)
		return map[string]any{"resources": visible, "manifest": cleanupManifest(resources)}, err
	case "GET activity":
		rows, err := s.store.read("SELECT ts,operation,resource,status FROM activity WHERE owner=? ORDER BY id DESC LIMIT 50", c.ID)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			row[2] = s.redact(row[2])
		}
		return rows, nil
	case "POST enable", "POST disable", "POST rotate":
		switch action {
		case "enable":
			c.Disabled = false
		case "disable":
			c.Disabled = true
		case "rotate":
			c.Key = token()
			if err := s.checkClient(c, index, true); err != nil {
				return nil, err
			}
		}
		if err := s.saveClient(c, index); err != nil {
			return nil, err
		}
		events := map[string]string{"enable": "Enabled client", "disable": "Disabled client", "rotate": "Rotated API key"}
		s.activity(c, events[action], "", 200)
		return publicClient(c), nil
	case "DELETE resource":
		var input struct{ Kind, ID string }
		if err := decode(r, &input); err != nil {
			return nil, err
		}
		for _, row := range resources {
			if row.Kind == input.Kind && row.ID == input.ID {
				defer s.invalidateInventory()
				return nil, s.cleanupResource(r, c, row)
			}
		}
		return nil, bad(404, "managed resource not found")
	case "DELETE ", "POST cleanup":
		if action == "cleanup" {
			ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
			defer cancel()
			r = r.WithContext(ctx)
			var input struct{ Manifest string }
			if err := decode(r, &input); err != nil {
				return nil, err
			}
			if input.Manifest != cleanupManifest(resources) {
				return nil, bad(409, "managed resources changed; review the list and confirm again")
			}
			c.Disabled = true
			if err := s.saveClient(c, index); err != nil {
				return nil, err
			}
			s.activity(c, "Disabled client for cleanup", "", 200)
			defer s.invalidateInventory()
			sort.SliceStable(resources, func(i, j int) bool {
				return cleanupOrder(resources[i].Kind) < cleanupOrder(resources[j].Kind)
			})
			for _, row := range resources {
				if ctx.Err() != nil {
					return nil, bad(409, "cleanup timed out; the client is disabled and cleanup can be retried")
				}
				_, exists, err := s.store.Get(c.ID, row.Kind, row.ID)
				if err != nil {
					return nil, err
				}
				if exists {
					if err := s.cleanupResource(r, c, row); err != nil {
						return nil, bad(409, "Cleanup stopped at "+row.Kind+" "+s.redact(row.Name)+". Client remains disabled. "+s.redact(cleanupError(err)))
					}
				}
			}
			resources, err = s.store.ListOwner(c.ID)
			if err != nil {
				return nil, err
			}
		}
		if len(resources) != 0 {
			return nil, bad(409, "client still has managed resources")
		}
		if err := s.store.write("DELETE FROM clients WHERE id=?", c.ID); err != nil {
			return nil, err
		}
		s.activity(c, "Deleted client", "", 200)
		s.cfg.Clients = slices.Delete(s.cfg.Clients, index, index+1)
		s.rateMu.Lock()
		delete(s.rates, c.ID)
		s.rateMu.Unlock()
		return nil, nil
	default:
		return nil, bad(404, "not found")
	}
}

func cleanupOrder(kind string) int {
	switch kind {
	case "email_rule", "worker_route", "tunnel_host":
		return 0
	case "dns", "tunnel_dns":
		return 1
	default:
		return 2
	}
}

func cleanupError(err error) string {
	if api, ok := err.(apiError); ok {
		return api.Message
	}
	return "Check Cloudflare access and retry."
}

func (s *Server) cleanupResource(r *http.Request, c Client, item Resource) error {
	r = r.Clone(context.WithValue(r.Context(), adminDeletion{}, true))
	r.Method = "DELETE"
	status := 0
	var err error
	switch item.Kind {
	case "dns":
		err = s.deleteOwnedDNS(r, c, item)
	case "email_rule":
		status, _, err = s.email(r, c, []string{"email", item.ID})
	case "worker_route":
		status, _, err = s.workers(r, c, []string{"workers", "routes", item.ID})
	case "worker":
		status, _, err = s.workers(r, c, []string{"workers", item.ID})
	case "tunnel_host":
		tunnel, host, found := strings.Cut(item.ID, "|")
		if !found || host != item.Name {
			err = bad(409, "invalid tunnel hostname ownership record")
			break
		}
		status, _, err = s.tunnels(r, c, []string{"tunnels", tunnel, "hostnames", host})
		if isUpstream404(err) {
			err = s.cleanupMissingTunnelHost(r, c, item, tunnel)
		}
	case "tunnel":
		if item.Details != "" {
			raw, readErr := s.cf.json(r.Context(), "GET", s.account("/cfd_tunnel/"+enc(item.ID)), nil)
			if readErr != nil && !s.deletionMissing(r, "tunnel", item.ID, readErr) {
				err = readErr
				break
			}
			if readErr == nil {
				actual, parseErr := parsed[cloudResource](raw)
				if parseErr != nil || actual.ID != item.ID || actual.Name != item.Details {
					err = bad(409, "tunnel identity changed outside the bridge; review it in Cloudflare")
					break
				}
			}
		}
		status, _, err = s.tunnels(r, c, []string{"tunnels", item.ID})
	case "tunnel_dns":
		rows, readErr := s.store.List(c.ID, "tunnel_host")
		if readErr != nil {
			err = readErr
			break
		}
		for _, row := range rows {
			host, parseErr := parsed[TunnelHost](json.RawMessage(row.Details))
			if parseErr == nil && host.DNSID == item.ID {
				return s.cleanupResource(r, c, row)
			}
		}
		err = s.deleteOwnedDNS(r, c, item)
	default:
		err = bad(409, "unknown ownership record")
	}
	if status == 0 {
		status = 200
		if err != nil {
			status = 502
			if api, ok := err.(apiError); ok {
				status = api.Status
			}
		}
	}
	s.activity(c, "Cleanup "+item.Kind, item.Name, status)
	return err
}

func (s *Server) cleanupMissingTunnelHost(r *http.Request, c Client, item Resource, tunnel string) error {
	snapshot := inventorySnapshot{cf: s.cf, connection: s.admin.settings.Cloudflare}
	parent := Resource{Kind: "tunnel", ID: tunnel}
	source := inventorySource{kind: "tunnel", path: s.account("/cfd_tunnel"), size: 100}
	tunnels, err := listInventory(r.Context(), s.cf, source)
	if err != nil {
		return err
	}
	if tunnels.rows[tunnel] != nil || !snapshot.confirmMissing(r.Context(), parent, tunnels) {
		return bad(409, "could not confirm tunnel absence")
	}
	host, err := parsed[TunnelHost](json.RawMessage(item.Details))
	if err != nil || host.Hostname != item.Name || s.scope(host.Hostname, c) != nil {
		return bad(409, "invalid tunnel hostname ownership record")
	}
	if host.DNSID != "" {
		dns, owned, err := s.store.Get(c.ID, "tunnel_dns", host.DNSID)
		if err != nil {
			return err
		}
		if owned {
			if dns.Name != host.Hostname || dns.Details != tunnel {
				return bad(409, "tunnel DNS ownership does not match")
			}
			if err := s.deleteOwnedDNS(r, c, dns); err != nil {
				return err
			}
		}
	}
	return s.store.deleteTunnelHost(c.ID, item.ID, host.DNSID)
}

type adminDeletion struct{}

func (s *Server) deletionMissing(r *http.Request, kind, id string, err error) bool {
	if r.Context().Value(adminDeletion{}) == nil {
		return isUpstream404(err)
	}
	if resourceNotFound(kind, err) {
		return true
	}
	var upstream upstreamError
	if !errors.As(err, &upstream) || !upstream.NotFound {
		return false
	}
	snapshot := inventorySnapshot{cf: s.cf, connection: s.admin.settings.Cloudflare}
	for _, source := range inventorySources(snapshot.connection) {
		if source.kind != kind {
			continue
		}
		list, listErr := listInventory(r.Context(), s.cf, source)
		return listErr == nil && list.complete && list.rows[id] == nil
	}
	return false
}
