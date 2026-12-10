package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/url"
	"strings"
	"time"
)

type refreshStatus struct {
	Connection  string    `json:"connection"`
	State       string    `json:"state"`
	LastSuccess time.Time `json:"lastSuccess"`
	Error       string    `json:"error,omitempty"`
}

type visibleResource struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Name    string `json:"name"`
	Type    string `json:"type,omitempty"`
	Managed bool   `json:"managed"`
	Status  string `json:"status"`
	host    string
}

type inventory struct {
	status  refreshStatus
	groups  map[string][]visibleResource
	managed map[string]visibleResource
}

type inventorySource struct {
	kind, path, label, permission string
	size                          int
	unpaged                       bool
}

func inventorySources(c connection) []inventorySource {
	zone, account := "/zones/"+enc(c.Zone), "/accounts/"+enc(c.Account)
	return []inventorySource{
		{"dns", zone + "/dns_records", "DNS records", "DNS Edit", 100, false},
		{"worker_route", zone + "/workers/routes", "Worker routes", "Workers Routes Edit", 100, true},
		{"worker", account + "/workers/scripts", "Workers", "Workers Scripts Edit", 100, true},
		{"tunnel", account + "/cfd_tunnel?is_deleted=false", "Tunnels", "Cloudflare Tunnel Edit", 100, false},
		{"email_rule", zone + "/email/routing/rules", "Email Routing rules", "Email Routing Rules Edit", 50, false},
	}
}

type cloudResource struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	Type    string  `json:"type"`
	Pattern string  `json:"pattern"`
	Script  string  `json:"script"`
	Tag     string  `json:"tag"`
	ETag    string  `json:"etag"`
	Deleted *string `json:"deleted_at"`
}

type cloudList struct {
	rows     map[string]json.RawMessage
	complete bool
}

func listInventory(ctx context.Context, cf *Cloudflare, source inventorySource) (cloudList, error) {
	rows, complete, err := cf.list(ctx, source.path, source.size)
	if err != nil {
		return cloudList{}, err
	}
	result := cloudList{rows: make(map[string]json.RawMessage, len(rows)), complete: complete || source.unpaged}
	for _, raw := range rows {
		item, err := parsed[cloudResource](raw)
		if err != nil || validateID(item.ID) != nil || result.rows[item.ID] != nil {
			return cloudList{}, errors.New("ambiguous Cloudflare resource list")
		}
		if source.kind == "tunnel" && item.Deleted != nil && *item.Deleted != "" {
			continue
		}
		result.rows[item.ID] = raw
	}
	return result, nil
}

func resourceNotFound(kind string, err error) bool {
	var upstream upstreamError
	if !errors.As(err, &upstream) || upstream.Status < 400 || upstream.Status >= 500 {
		return false
	}
	for _, code := range upstream.Codes {
		if kind == "dns" && code == 81044 {
			return true
		}
	}
	return false
}

func (s *Server) queueRefresh() {
	if s.admin.inventory.status.State == "Refreshing" || s.admin.inventory.status.State == "Queued" {
		return
	}
	s.admin.inventory.status.State = "Queued"
	select {
	case s.admin.wake <- struct{}{}:
	default:
	}
}

func (s *Server) invalidateInventory() {
	s.admin.revision++
	if s.cf != nil && !s.admin.legacy && s.admin.settings.Interval > 0 {
		s.queueRefresh()
	}
}

func (s *Server) runMaintenance(ctx context.Context) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var lastAttempt, lastPrune time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.admin.wake:
		case <-tick.C:
		}
		now := time.Now()
		s.mu.Lock()
		if now.Sub(lastPrune) >= 24*time.Hour {
			if err := s.store.pruneActivity(s.admin.settings.Retention); err != nil {
				log.Print("could not prune expired activity")
			}
			lastPrune = now
		}
		next := time.Duration(s.admin.settings.Interval) * time.Minute
		due := s.admin.inventory.status.State == "Queued" || next > 0 && now.Sub(lastAttempt) >= next
		s.mu.Unlock()
		if due && s.refreshInventory(ctx) {
			lastAttempt = now
		}
	}
}

func viewFromCloud(kind string, raw json.RawMessage) visibleResource {
	item, _ := parsed[cloudResource](raw)
	view := visibleResource{ID: item.ID, Kind: kind, Name: item.Name, Type: item.Type, Status: "Unmanaged"}
	switch kind {
	case "dns":
		view.host = item.Name
	case "worker_route":
		view.Name = item.Pattern
		pattern := item.Pattern
		if !strings.Contains(pattern, "://") {
			pattern = "https://" + pattern
		}
		route, err := url.Parse(pattern)
		if err == nil && route.User == nil && validHost(route.Host) {
			view.host = route.Host
		}
	case "email_rule":
		view.Name = matcherAddress(raw)
		_, view.host, _ = strings.Cut(view.Name, "@")
	}
	return view
}

func (s *Server) visibleResources(c Client, owned []Resource) ([]visibleResource, error) {
	out := []visibleResource{}
	cached := s.admin.inventory
	for _, row := range owned {
		view := cached.managed[row.ID]
		if view.Status == "" {
			view.Status = "Awaiting refresh"
		}
		view.Kind, view.ID, view.Name, view.Managed = row.Kind, row.ID, row.Name, true
		if row.Kind == "dns" && view.Type == "" {
			view.Type, _, _ = strings.Cut(row.Details, ":")
		}
		out = append(out, view)
	}
	all, err := s.store.ListAll()
	if err != nil {
		return nil, err
	}
	currentOwners := make(map[string]bool, len(all))
	for _, row := range all {
		currentOwners[row.ID] = true
	}
	for _, group := range cached.groups {
		for _, view := range group {
			if view.host != "" && inside(view.host, c) && !currentOwners[view.ID] {
				out = append(out, view)
			}
		}
	}
	return out, nil
}

type inventorySnapshot struct {
	cf         *Cloudflare
	connection connection
	owned      []Resource
	previous   inventory
}

func (s *Server) refreshInventory(ctx context.Context) bool {
	s.mu.Lock()
	if s.cf == nil || s.admin.legacy || s.admin.inventory.status.State == "Refreshing" {
		s.mu.Unlock()
		return false
	}
	revision := s.admin.revision
	owned, err := s.store.ListAll()
	if err != nil {
		s.admin.inventory.status.State = "Failed"
		s.admin.inventory.status.Error = "Could not read the ownership ledger."
		s.mu.Unlock()
		return true
	}
	snapshot := inventorySnapshot{s.cf, s.admin.settings.Cloudflare, owned, s.admin.inventory}
	s.admin.inventory.status.State = "Refreshing"
	s.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	next, stale := snapshot.fetch(ctx)

	s.mu.Lock()
	defer s.mu.Unlock()
	if revision != s.admin.revision {
		if s.admin.inventory.status.State == "Refreshing" {
			s.admin.inventory.status.State = "Idle"
		}
		if s.admin.settings.Interval > 0 {
			s.queueRefresh()
		}
		return true
	}
	for _, row := range stale {
		if err := s.store.removeMissing(row, s.redact(row.Name)); err != nil {
			next.status.State = "Failed"
			next.status.Error = "Could not update the ownership ledger."
			next.status.LastSuccess = s.admin.inventory.status.LastSuccess
			break
		}
		delete(next.managed, row.ID)
	}
	s.admin.inventory = next
	return true
}

func (snapshot inventorySnapshot) fetch(ctx context.Context) (inventory, []Resource) {
	next := inventory{
		status:  snapshot.previous.status,
		groups:  map[string][]visibleResource{},
		managed: map[string]visibleResource{},
	}
	missing := map[string]bool{}
	byKind := map[string]cloudList{}
	byID := map[string]Resource{}
	errs := []string{}
	for _, row := range snapshot.owned {
		byID[row.ID] = row
		if old, ok := snapshot.previous.managed[row.ID]; ok {
			next.managed[row.ID] = old
		}
	}
	for _, source := range inventorySources(snapshot.connection) {
		list, err := listInventory(ctx, snapshot.cf, source)
		if err != nil {
			errs = append(errs, source.label)
			next.groups[source.kind] = snapshot.previous.groups[source.kind]
			continue
		}
		byKind[source.kind] = list
		for id, raw := range list.rows {
			if _, owned := byID[id]; !owned {
				view := viewFromCloud(source.kind, raw)
				if view.host != "" {
					next.groups[source.kind] = append(next.groups[source.kind], view)
				}
			}
		}
	}
	// A tunnel is discoverable only through an in-scope CNAME to its exact ID.
	dns, haveDNS := byKind["dns"]
	tunnels, haveTunnels := byKind["tunnel"]
	if !haveDNS || !haveTunnels {
		next.groups["tunnel"] = snapshot.previous.groups["tunnel"]
	} else {
		seen := map[[2]string]bool{}
		for _, raw := range dns.rows {
			record, err := parsed[DNSRecord](raw)
			id, ok := strings.CutSuffix(record.Content, ".cfargotunnel.com")
			key := [2]string{id, record.Name}
			_, owned := byID[id]
			if err != nil || !ok || record.Type != "CNAME" || !validHost(record.Name) || owned || seen[key] || tunnels.rows[id] == nil {
				continue
			}
			view := viewFromCloud("tunnel", tunnels.rows[id])
			view.host = record.Name
			next.groups["tunnel"] = append(next.groups["tunnel"], view)
			seen[key] = true
		}
	}
	for _, row := range snapshot.owned {
		kind := row.Kind
		if kind == "tunnel_host" {
			continue
		}
		if kind == "tunnel_dns" {
			kind = "dns"
		}
		list, ok := byKind[kind]
		if !ok {
			continue
		}
		raw := list.rows[row.ID]
		status := "Managed"
		view := viewFromCloud(row.Kind, raw)
		if raw == nil {
			status = "Missing"
			missing[row.ID] = snapshot.confirmMissing(ctx, row, list)
		} else if resourceDrift(row, raw) {
			status = "Modified"
		}
		view.Status = status
		next.managed[row.ID] = view
	}
	tunnelErr := snapshot.refreshTunnelHosts(ctx, byKind, next.managed, missing)
	if tunnelErr {
		errs = append(errs, "Tunnel configurations")
	}
	stale := []Resource{}
	// A missing parent must remain tracked while any dependent ownership remains.
	for _, row := range snapshot.owned {
		if missing[row.ID] && cleanupOrder(row.Kind) < 2 {
			stale = append(stale, row)
		}
	}
	for _, row := range snapshot.owned {
		if !missing[row.ID] || cleanupOrder(row.Kind) < 2 {
			continue
		}
		dependent := false
		for _, child := range snapshot.owned {
			if missing[child.ID] {
				continue
			}
			switch row.Kind {
			case "worker":
				dependent = dependent || child.Kind == "worker_route" && child.Details == row.ID || child.Kind == "email_rule" && child.Details == "worker:"+row.ID
			case "tunnel":
				dependent = dependent || child.Kind == "tunnel_host" && strings.HasPrefix(child.ID, row.ID+"|") || child.Kind == "tunnel_dns" && child.Details == row.ID
			}
		}
		if !dependent {
			stale = append(stale, row)
		}
	}
	next.status.Error = ""
	if len(errs) == 0 {
		next.status.Connection, next.status.State = "Connected", "Up to date"
		next.status.LastSuccess = time.Now().UTC()
	} else {
		next.status.Connection, next.status.State = "Limited access", "Refresh incomplete"
		next.status.Error = "Could not refresh " + strings.Join(errs, ", ") + ". Previous results were kept for affected services."
	}
	return next, stale
}

func resourceDrift(row Resource, raw json.RawMessage) bool {
	item, _ := parsed[cloudResource](raw)
	switch row.Kind {
	case "dns", "tunnel_dns":
		dns, err := parsed[DNSRecord](raw)
		return err != nil || dns.Name != row.Name || !dnsMatches(row, dns)
	case "worker_route":
		return item.Pattern != row.Name || item.Script != row.Details
	case "email_rule":
		return matcherAddress(raw) != row.Name || !ruleMatchesDetails(raw, row.Details)
	case "tunnel":
		return row.Details != "" && item.Name != row.Details
	case "worker":
		meta := workerMetadata(row)
		return meta.ID != "" && item.Tag != meta.ID || meta.ETag != "" && item.ETag != meta.ETag
	}
	return false
}

func (snapshot inventorySnapshot) confirmMissing(ctx context.Context, row Resource, list cloudList) bool {
	zone, account := "/zones/"+enc(snapshot.connection.Zone), "/accounts/"+enc(snapshot.connection.Account)
	id := enc(row.ID)
	var path string
	switch row.Kind {
	case "dns", "tunnel_dns":
		path = zone + "/dns_records/" + id
	case "worker_route":
		path = zone + "/workers/routes/" + id
	case "worker":
		path = account + "/workers/workers/" + id
	case "email_rule":
		path = zone + "/email/routing/rules/" + id
	case "tunnel":
		path = account + "/cfd_tunnel/" + id
	default:
		return false
	}
	raw, err := snapshot.cf.json(ctx, "GET", path, nil)
	if row.Kind == "tunnel" && err == nil {
		value, e := parsed[cloudResource](raw)
		return e == nil && value.ID == row.ID && value.Deleted != nil && *value.Deleted != ""
	}
	if row.Kind == "dns" || row.Kind == "tunnel_dns" {
		if resourceNotFound("dns", err) {
			return true
		}
	}
	var upstream upstreamError
	return list.complete && errors.As(err, &upstream) && upstream.NotFound
}

func (snapshot inventorySnapshot) refreshTunnelHosts(ctx context.Context, lists map[string]cloudList, managed map[string]visibleResource, missing map[string]bool) bool {
	failed := false
	byTunnel := map[string][]Resource{}
	for _, row := range snapshot.owned {
		if row.Kind == "tunnel_host" {
			tunnel, _, _ := strings.Cut(row.ID, "|")
			byTunnel[tunnel] = append(byTunnel[tunnel], row)
		}
		if row.Kind == "tunnel" && byTunnel[row.ID] == nil {
			byTunnel[row.ID] = []Resource{}
		}
	}
	tunnels, ok := lists["tunnel"]
	if !ok {
		return false
	}
	for id, rows := range byTunnel {
		if missing[id] {
			for _, row := range rows {
				host, err := parsed[TunnelHost](json.RawMessage(row.Details))
				missing[row.ID] = err == nil && (host.DNSID == "" || missing[host.DNSID])
				managed[row.ID] = visibleResource{Status: "Missing"}
			}
			continue
		}
		if tunnels.rows[id] == nil {
			continue
		}
		raw, err := snapshot.cf.json(ctx, "GET", "/accounts/"+enc(snapshot.connection.Account)+"/cfd_tunnel/"+enc(id)+"/configurations", nil)
		config, decodeErr := parsed[tunnelConfig](raw)
		if err != nil || decodeErr != nil || config.Config.Ingress == nil {
			if old, ok := snapshot.previous.managed[id]; ok && old.Status == "Modified" {
				managed[id] = old
			}
			failed = true
			continue
		}
		expected := []TunnelHost{}
		for _, row := range rows {
			host, err := parsed[TunnelHost](json.RawMessage(row.Details))
			if err != nil {
				failed = true
				continue
			}
			expected = append(expected, host)
			view := visibleResource{Status: "Missing"}
			for _, entry := range config.Config.Ingress {
				if entry.Hostname == host.Hostname {
					view.Status = "Managed"
					if entry.Service != host.Service || entry.Path != "" || set(entry.OriginRequest) || managed[host.DNSID].Status == "Modified" {
						view.Status = "Modified"
					}
					break
				}
			}
			if view.Status == "Missing" {
				// Keep a hostname with surviving DNS until it can be cleaned up.
				missing[row.ID] = host.DNSID == "" || missing[host.DNSID]
			}
			managed[row.ID] = view
		}
		if !tunnelConfigMatches(config, expected) {
			view := managed[id]
			view.Status = "Modified"
			managed[id] = view
		}
	}
	return failed
}
