package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"time"
)

type MailRule struct {
	ID          string `json:"id,omitempty"`
	Address     string `json:"address"`
	Action      string `json:"action"`
	Destination string `json:"destination,omitempty"`
}
type cfMailRule struct {
	ID       string `json:"id"`
	Matchers []struct {
		Type  string `json:"type"`
		Field string `json:"field"`
		Value string `json:"value"`
	} `json:"matchers"`
	Actions []struct {
		Type  string   `json:"type"`
		Value []string `json:"value"`
	} `json:"actions"`
}

func matcherAddress(raw json.RawMessage) string {
	var rule cfMailRule
	if json.Unmarshal(raw, &rule) != nil || len(rule.Matchers) != 1 {
		return ""
	}
	m := rule.Matchers[0]
	if m.Type != "literal" || m.Field != "to" {
		return ""
	}
	return strings.ToLower(m.Value)
}

// ruleMatchesDetails reports whether a live rule still matches the stored
// "<action>:<destination>" fingerprint. The action type is always compared.
// Forward destinations are compared case-insensitively; Worker destinations are
// compared exactly against the stored Worker ID. Any rule must have exactly one
// action value for forward/worker (or none for drop), so an extra destination
// added outside the bridge is treated as drift.
func ruleMatchesDetails(raw json.RawMessage, details string) bool {
	if details == "" {
		return true
	}
	var rule struct {
		cfMailRule
		Enabled *bool
	}
	if json.Unmarshal(raw, &rule) != nil || len(rule.Actions) != 1 || rule.Enabled != nil && !*rule.Enabled {
		return false
	}
	a := rule.Actions[0]
	stored := strings.SplitN(details, ":", 2)
	if !strings.EqualFold(a.Type, stored[0]) {
		return false
	}
	storedDest := ""
	if len(stored) > 1 {
		storedDest = stored[1]
	}
	switch strings.ToLower(a.Type) {
	case "drop":
		return len(a.Value) == 0
	case "forward":
		return len(a.Value) == 1 && strings.EqualFold(a.Value[0], storedDest)
	case "worker":
		return len(a.Value) == 1 && a.Value[0] == storedDest
	default:
		return false
	}
}

// validEmailLocalPart applies the bridge's local-part rules: no wildcards
// (a literal `*` local part must never be confused with a catch-all), no
// leading/trailing or consecutive dots, and no separators or whitespace.
func validEmailLocalPart(v string) bool {
	if len(v) < 1 || len(v) > 64 || strings.HasPrefix(v, ".") || strings.HasSuffix(v, ".") || strings.Contains(v, "..") {
		return false
	}
	return !strings.ContainsAny(v, "\t\r\n <>\"\\/(),:;*@")
}
func (s *Server) mailAddress(address string, c Client) error {
	if len(address) > 90 || strings.Count(address, "@") != 1 {
		return bad(400, "invalid email address")
	}
	v := strings.Split(address, "@")
	if !validEmailLocalPart(v[0]) {
		return bad(400, "invalid email local part")
	}
	return s.scope(strings.ToLower(v[1]), c)
}
func (s *Server) email(r *http.Request, c Client, p []string) (int, any, error) {
	base := s.zone("/email/routing/rules")
	if len(p) == 1 {
		switch r.Method {
		case "GET":
			owned, e := s.store.List(c.ID, "email_rule")
			if e != nil {
				return 0, nil, e
			}
			out := []any{}
			for _, item := range owned {
				if e := s.mailAddress(item.Name, c); e != nil {
					return 0, nil, bad(409, "Email rule is outside the client's current scope; reconcile before listing")
				}
				raw, e := s.cf.json(r.Context(), "GET", base+"/"+enc(item.ID), nil)
				if e != nil {
					return 0, nil, e
				}
				if matcherAddress(raw) != item.Name {
					return 0, nil, bad(409, "Email rule drift detected")
				}
				if !ruleMatchesDetails(raw, item.Details) {
					return 0, nil, bad(409, "Email rule drift detected")
				}
				out = append(out, json.RawMessage(raw))
			}
			return 200, out, nil
		case "POST":
			var in MailRule
			if e := decode(r, &in); e != nil {
				return 0, nil, e
			}
			if in.ID != "" {
				return 0, nil, bad(400, "id must be omitted")
			}
			in.Address = strings.ToLower(in.Address)
			if e := s.mailAddress(in.Address, c); e != nil {
				return 0, nil, e
			}
			var action map[string]any
			switch in.Action {
			case "drop":
				if in.Destination != "" {
					return 0, nil, bad(400, "drop does not take a destination")
				}
				action = map[string]any{"type": "drop"}
			case "forward":
				dest := strings.Split(in.Destination, "@")
				if len(in.Destination) > 254 || len(dest) != 2 || !validEmailLocalPart(dest[0]) || !validHost(strings.TrimSuffix(strings.ToLower(dest[1]), ".")) {
					return 0, nil, bad(400, "invalid forwarding destination")
				}
				action = map[string]any{"type": "forward", "value": []string{in.Destination}}
			case "worker":
				if in.Destination == "" {
					return 0, nil, bad(400, "worker ID required")
				}
				worker, e := s.owned(c, "worker", in.Destination)
				if e != nil {
					return 0, nil, bad(403, "destination Worker not owned by client")
				}
				if _, e := s.verifyWorker(r, worker, false); e != nil {
					return 0, nil, e
				}
				action = map[string]any{"type": "worker", "value": []string{in.Destination}}
			default:
				return 0, nil, bad(400, "action must be drop, forward or worker")
			}
			existing, e := s.cf.allWithPageSize(r.Context(), base, 50)
			if e != nil {
				return 0, nil, e
			}
			for _, v := range existing {
				if matcherAddress(v) == in.Address {
					return 0, nil, bad(409, "mailbox already has a rule")
				}
			}
			body := map[string]any{"name": "cfb-" + c.ID + "-" + randomID(), "enabled": true, "matchers": []any{map[string]any{"type": "literal", "field": "to", "value": in.Address}}, "actions": []any{action}}
			raw, e := s.cf.json(r.Context(), "POST", base, body)
			if e != nil {
				return 0, nil, e
			}
			id, e := cfID(raw)
			if e != nil {
				return 0, nil, e
			}
			if e = s.store.Put(Resource{Owner: c.ID, Kind: "email_rule", ID: id, Name: in.Address, Details: in.Action + ":" + in.Destination}); e != nil {
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
				_, cleanup := s.cf.json(cleanupCtx, "DELETE", base+"/"+enc(id), nil)
				cancel()
				if cleanup != nil {
					log.Print("email rule created but ownership persist failed and rollback failed")
					return 0, nil, bad(502, "Email rule created but ownership could not be recorded and cleanup failed; inspect Cloudflare immediately (rule "+id+")")
				}
				return 0, nil, bad(502, "Email rule creation rolled back because ownership could not be recorded")
			}
			return 201, json.RawMessage(raw), nil
		}
		return 0, nil, bad(405, "method not allowed")
	}
	if len(p) == 2 && r.Method == "DELETE" {
		item, e := s.owned(c, "email_rule", p[1])
		if e != nil {
			return 0, nil, e
		}
		raw, e := s.cf.json(r.Context(), "GET", base+"/"+enc(item.ID), nil)
		if e != nil {
			if s.deletionMissing(r, "email_rule", item.ID, e) {
				if de := s.store.Delete(c.ID, "email_rule", item.ID); de != nil {
					return 0, nil, de
				}
				return 200, map[string]any{"deleted": true}, nil
			}
			return 0, nil, e
		}
		if matcherAddress(raw) != item.Name {
			return 0, nil, bad(409, "Email rule has changed outside bridge; refusing deletion")
		}
		if !ruleMatchesDetails(raw, item.Details) {
			return 0, nil, bad(409, "Email rule has changed outside bridge; refusing deletion")
		}
		if e = s.mailAddress(item.Name, c); e != nil {
			return 0, nil, e
		}
		if _, e = s.cf.json(r.Context(), "DELETE", base+"/"+enc(item.ID), nil); e != nil {
			return 0, nil, e
		}
		if e = s.store.Delete(c.ID, "email_rule", item.ID); e != nil {
			return 0, nil, e
		}
		return 200, map[string]any{"deleted": true}, nil
	}
	return 0, nil, bad(405, "method not allowed")
}

func emailReferencesWorker(raw json.RawMessage, name string) (bool, error) {
	var rule struct {
		Actions []struct {
			Type  string
			Value []string
		}
	}
	if json.Unmarshal(raw, &rule) != nil || rule.Actions == nil {
		return false, bad(502, "Cloudflare returned an invalid Email Routing rule")
	}
	for _, action := range rule.Actions {
		if action.Type == "worker" {
			for _, value := range action.Value {
				if value == name {
					return true, nil
				}
			}
		}
	}
	return false, nil
}
