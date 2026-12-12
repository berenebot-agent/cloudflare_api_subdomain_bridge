package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

type DNSRecord struct {
	ID       string `json:"id,omitempty"`
	Name     string `json:"name"`
	Type     string `json:"type"`
	Content  string `json:"content"`
	TTL      int    `json:"ttl,omitempty"`
	Priority int    `json:"priority,omitempty"`
	Proxied  bool   `json:"proxied,omitempty"`
}

// dnsWrite is the request body sent upstream. Pointers let the bridge transmit
// meaningful zero values (MX priority 0, proxied false) that omitempty would
// otherwise drop.
type dnsWrite struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Content  string `json:"content"`
	TTL      int    `json:"ttl"`
	Priority *int   `json:"priority,omitempty"`
	Proxied  *bool  `json:"proxied,omitempty"`
}

func (d DNSRecord) writeBody() dnsWrite {
	w := dnsWrite{Name: d.Name, Type: d.Type, Content: d.Content, TTL: d.TTL}
	if d.Type == "MX" {
		p := d.Priority
		w.Priority = &p
	}
	p := d.Proxied
	w.Proxied = &p
	return w
}

var dnsLabelPattern = regexp.MustCompile(`^[a-z0-9_](?:[a-z0-9_-]{0,61}[a-z0-9_])?$`)

func validDNSName(s string) bool {
	if len(s) < 4 || len(s) > 253 || strings.TrimSpace(s) != s || s != strings.ToLower(s) || strings.HasSuffix(s, ".") {
		return false
	}
	parts := strings.Split(s, ".")
	if len(parts) < 2 {
		return false
	}
	for _, label := range parts {
		if !dnsLabelPattern.MatchString(label) {
			return false
		}
	}
	return true
}
func (s *Server) scopeDNS(name string, c Client) error {
	if !validDNSName(name) || !inside(name, c) {
		return bad(403, "DNS hostname outside assigned scope")
	}
	return nil
}

// tunnelManaged reports whether a DNS record ID or hostname belongs to a
// tunnel published through the bridge, whoever owns it. The check is
// deliberately owner-agnostic: after a client scope change, a hostname that
// moved into another client's scope must not make the tunnel's DNS record
// editable through the DNS API. Storage errors fail closed.
func (s *Server) tunnelManaged(id, name string) (bool, error) {
	rows, err := s.store.read(`SELECT 1 FROM resources WHERE
		(kind='tunnel_dns' AND (id=? OR name=?)) OR (kind='tunnel_host' AND name=?) LIMIT 1`, id, name, name)
	return len(rows) != 0, err
}
func dnsInputValid(d DNSRecord, c Client) error {
	if err := (&Server{}).scopeDNS(d.Name, c); err != nil {
		return err
	}
	switch d.Type {
	case "A":
		if p := net.ParseIP(d.Content); p == nil || p.To4() == nil {
			return bad(400, "invalid IPv4 address")
		}
	case "AAAA":
		if p := net.ParseIP(d.Content); p == nil || p.To4() != nil {
			return bad(400, "invalid IPv6 address")
		}
	case "CNAME":
		if !validHost(strings.TrimSuffix(strings.ToLower(d.Content), ".")) {
			return bad(400, "invalid CNAME target")
		}
	case "MX":
		if !validHost(strings.TrimSuffix(strings.ToLower(d.Content), ".")) || d.Priority < 0 || d.Priority > 65535 {
			return bad(400, "invalid MX target or priority")
		}
	case "TXT":
		if d.Content == "" || len(d.Content) > 4096 {
			return bad(400, "invalid TXT content")
		}
	default:
		return bad(400, "V1 DNS supports A, AAAA, CNAME, MX and TXT only")
	}
	if d.TTL != 0 && d.TTL != 1 && (d.TTL < 60 || d.TTL > 86400) {
		return bad(400, "TTL must be 1 or 60..86400")
	}
	if (d.Type == "TXT" || d.Type == "MX") && d.Proxied {
		return bad(400, "TXT and MX records cannot be proxied")
	}
	if d.Type != "MX" && d.Priority != 0 {
		return bad(400, "priority only applies to MX records")
	}
	return nil
}

// dnsConflict reports whether creating candidate would clash with a record that
// already exists at the same hostname. A CNAME may not coexist with any other
// record, and an exact duplicate (same type, content and MX priority) is
// rejected. Other combinations are allowed: multiple A/AAAA addresses, several
// MX priorities, and multiple TXT records are all legitimate.
func dnsConflict(candidate DNSRecord, existing []DNSRecord) bool {
	for _, e := range existing {
		if e.Name != candidate.Name {
			continue
		}
		if e.Type == "CNAME" || candidate.Type == "CNAME" {
			return true
		}
		if e.Type == candidate.Type && e.Content == candidate.Content && e.Priority == candidate.Priority {
			return true
		}
	}
	return false
}
func (s *Server) dns(r *http.Request, c Client, p []string) (int, any, error) {
	base := s.zone("/dns_records")
	if len(p) == 1 {
		switch r.Method {
		case "GET":
			items, e := s.cf.all(r.Context(), base)
			if e != nil {
				return 0, nil, e
			}
			out := []DNSRecord{}
			tracked, e := s.store.read("SELECT id,owner FROM resources WHERE kind='dns'")
			if e != nil {
				return 0, nil, e
			}
			owners := map[string]string{}
			for _, row := range tracked {
				owners[row[0]] = row[1]
			}
			for _, v := range items {
				var d DNSRecord
				if json.Unmarshal(v, &d) == nil && validDNSName(d.Name) && inside(d.Name, c) && (owners[d.ID] == "" || owners[d.ID] == c.ID) {
					out = append(out, d)
				}
			}
			return 200, out, nil
		case "POST":
			var d DNSRecord
			if e := decode(r, &d); e != nil {
				return 0, nil, e
			}
			if d.ID != "" {
				return 0, nil, bad(400, "id cannot be set")
			}
			if e := dnsInputValid(d, c); e != nil {
				return 0, nil, e
			}
			managed, e := s.tunnelManaged("", d.Name)
			if e != nil {
				return 0, nil, e
			}
			if managed {
				return 0, nil, bad(409, "hostname is managed by a tunnel; use tunnel hostname operations")
			}
			existing, e := s.cf.all(r.Context(), base+"?name="+url.QueryEscape(d.Name))
			if e != nil {
				return 0, nil, e
			}
			records := []DNSRecord{}
			for _, record := range existing {
				var x DNSRecord
				if json.Unmarshal(record, &x) == nil {
					records = append(records, x)
				}
			}
			if dnsConflict(d, records) {
				return 0, nil, bad(409, "conflicting DNS record already exists at this hostname")
			}
			if d.TTL == 0 {
				d.TTL = 1
			}
			raw, e := s.cf.json(r.Context(), "POST", base, d.writeBody())
			if e != nil {
				if upstreamConflict(e) {
					return 0, nil, bad(409, "conflicting DNS record already exists at this hostname")
				}
				return 0, nil, e
			}
			id, e := cfID(raw)
			if e != nil || validateID(id) != nil {
				return 0, nil, bad(502, "Cloudflare created a DNS record but did not return a usable identifier")
			}
			for _, old := range records {
				if old.ID == id {
					return 0, nil, bad(409, "Cloudflare returned an existing DNS record identifier")
				}
			}
			if e = s.store.InsertResource(dnsOwnership(c, id, raw, d)); e != nil {
				// The create response proves provenance. Never roll back an ID
				// already tracked under any owner or kind.
				rows, readErr := s.store.ListAll()
				if readErr == nil {
					found := false
					for _, row := range rows {
						found = found || row.ID == id
					}
					if !found {
						_, _ = s.cf.json(r.Context(), "DELETE", base+"/"+enc(id), nil)
					}
				}
				return 0, nil, bad(502, "could not record DNS ownership; inspect Cloudflare before retrying")
			}
			return 201, json.RawMessage(raw), nil
		}
		return 0, nil, bad(405, "method not allowed")
	}
	if len(p) != 2 {
		return 0, nil, bad(404, "not found")
	}
	if e := validateID(p[1]); e != nil {
		return 0, nil, e
	}
	recPath := base + "/" + enc(p[1])
	raw, e := s.cf.json(r.Context(), "GET", recPath, nil)
	if e != nil {
		var ue upstreamError
		if errors.As(e, &ue) && ue.Status == 404 {
			return 0, nil, bad(404, "DNS record not found")
		}
		return 0, nil, e
	}
	var current DNSRecord
	if e = json.Unmarshal(raw, &current); e != nil {
		return 0, nil, e
	}
	owner, e := s.dnsOwner(p[1])
	if e != nil {
		return 0, nil, e
	}
	if owner != "" && owner != c.ID {
		return 0, nil, bad(403, "DNS record belongs to another client")
	}
	if e = s.scopeDNS(current.Name, c); e != nil {
		return 0, nil, e
	}
	managed, me := s.tunnelManaged(p[1], current.Name)
	if me != nil {
		return 0, nil, me
	}
	if managed {
		return 0, nil, bad(409, "DNS record is managed by a tunnel; use tunnel hostname operations")
	}
	switch r.Method {
	case "GET":
		return 200, json.RawMessage(raw), nil
	case "PATCH":
		var patch DNSRecord
		if e = decode(r, &patch); e != nil {
			return 0, nil, e
		}
		if patch.ID != "" {
			return 0, nil, bad(400, "id cannot be changed")
		}
		if e = dnsInputValid(patch, c); e != nil {
			return 0, nil, e
		}
		if patch.Name != current.Name {
			targetManaged, e := s.tunnelManaged("", patch.Name)
			if e != nil {
				return 0, nil, e
			}
			if targetManaged {
				return 0, nil, bad(409, "hostname is managed by a tunnel; use tunnel hostname operations")
			}
		}
		if patch.TTL == 0 {
			patch.TTL = 1
		}
		raw, e = s.cf.json(r.Context(), "PUT", recPath, patch.writeBody())
		if e != nil {
			return 0, nil, e
		}
		if owner != "" {
			if e = s.store.Put(dnsOwnership(c, p[1], raw, patch)); e != nil {
				return 0, nil, bad(502, "DNS changed but ownership metadata could not be updated")
			}
		}
		return 200, json.RawMessage(raw), nil
	case "DELETE":
		_, e = s.cf.json(r.Context(), "DELETE", recPath, nil)
		if e != nil {
			return 0, nil, e
		}
		if owner != "" {
			if e = s.store.Delete(owner, "dns", p[1]); e != nil {
				return 0, nil, e
			}
		}
		return 200, map[string]any{"deleted": true, "id": p[1]}, nil
	}
	return 0, nil, bad(405, "method not allowed")
}

func dnsFingerprint(d DNSRecord) string {
	if d.TTL == 0 {
		d.TTL = 1
	}
	if d.Type == "CNAME" || d.Type == "MX" {
		d.Content = strings.TrimSuffix(strings.ToLower(d.Content), ".")
	}
	if d.Type == "A" || d.Type == "AAAA" {
		if ip := net.ParseIP(d.Content); ip != nil {
			d.Content = ip.String()
		}
	}
	d.ID = ""
	raw, _ := json.Marshal(d)
	digest := sha256.Sum256(raw)
	return d.Type + ":" + hex.EncodeToString(digest[:])
}

func dnsOwnership(c Client, id string, raw json.RawMessage, input DNSRecord) Resource {
	var returned DNSRecord
	if json.Unmarshal(raw, &returned) == nil && returned.ID == id && returned.Name == input.Name && returned.Type == input.Type && returned.Content != "" {
		input = returned
	}
	return Resource{Owner: c.ID, Kind: "dns", ID: id, Name: input.Name, Details: dnsFingerprint(input)}
}

func (s *Server) dnsOwner(id string) (string, error) {
	rows, err := s.store.read("SELECT owner FROM resources WHERE kind='dns' AND id=?", id)
	if err != nil || len(rows) == 0 {
		return "", err
	}
	return rows[0][0], nil
}

func (s *Server) deleteOwnedDNS(r *http.Request, c Client, item Resource) error {
	if err := validateID(item.ID); err != nil {
		return err
	}
	path := s.zone("/dns_records/" + enc(item.ID))
	raw, err := s.cf.json(r.Context(), "GET", path, nil)
	if err != nil {
		if !s.deletionMissing(r, "dns", item.ID, err) {
			return err
		}
		return s.store.Delete(c.ID, item.Kind, item.ID)
	}
	d, err := parsed[DNSRecord](raw)
	if err != nil || d.ID != item.ID || d.Name != item.Name || s.scopeDNS(d.Name, c) != nil || !dnsMatches(item, d) {
		return bad(409, "DNS record changed outside the bridge; review it in Cloudflare")
	}
	if _, err := s.cf.json(r.Context(), "DELETE", path, nil); err != nil && !s.deletionMissing(r, "dns", item.ID, err) {
		return err
	}
	return s.store.Delete(c.ID, item.Kind, item.ID)
}

func dnsMatches(item Resource, d DNSRecord) bool {
	if item.Kind == "tunnel_dns" {
		return item.Details != "" && d.Type == "CNAME" && d.Content == item.Details+".cfargotunnel.com" && d.Proxied && d.TTL == 1
	}
	return dnsFingerprint(d) == item.Details
}
