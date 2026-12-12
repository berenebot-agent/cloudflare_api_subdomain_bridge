package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"
)

// workerNameAvailable rejects names claimed by an existing bridge Worker or
// by another account-level Cloudflare Worker. It is a preflight: the actual
// reservation uses Cloudflare's POST Create Worker endpoint, not upsert PUT.
func (s *Server) workerNameAvailable(ctx context.Context, name string) error {
	managed, e := s.store.ListAll()
	if e != nil {
		return e // Fail closed if ownership cannot be checked.
	}
	for _, item := range managed {
		// Previous bridge versions used an opaque Worker ID with the chosen
		// label stored in Name. Reserve those labels as well.
		if item.Kind == "worker" && (item.ID == name || item.Name == name) {
			return bad(409, "Worker name is already in use")
		}
	}
	live, e := s.cf.all(ctx, s.account("/workers/scripts"))
	if e != nil {
		return e // Never attempt an upload if account-wide discovery fails.
	}
	for _, raw := range live {
		var script struct {
			ID string `json:"id"`
		}
		if e := json.Unmarshal(raw, &script); e != nil || script.ID == "" {
			return fmt.Errorf("Cloudflare returned an invalid Worker listing")
		}
		if script.ID == name {
			return bad(409, "Worker name is already in use")
		}
	}
	return nil
}

func (s *Server) workers(r *http.Request, c Client, p []string) (int, any, error) {
	base := s.account("/workers/scripts")
	routes := s.zone("/workers/routes")
	if len(p) == 1 {
		switch r.Method {
		case "GET":
			items, e := s.store.List(c.ID, "worker")
			for i := range items {
				items[i].Owner, items[i].Details = c.Name, ""
			}
			return 200, items, e
		case "POST":
			var input struct {
				Label  string `json:"label"`
				Script string `json:"script"`
			}
			if e := decode(r, &input); e != nil {
				return 0, nil, e
			}
			if !idPattern.MatchString(input.Label) || len(input.Script) == 0 || len(input.Script) > 512*1024 {
				return 0, nil, bad(400, "label must be an identifier and script must be 1..524288 bytes")
			}
			if input.Label == "routes" {
				return 0, nil, bad(400, "label 'routes' is reserved")
			}
			// Retain the exact human-readable name the caller picked, but NEVER
			// let POST behave as an upsert: it could replace another client's (or
			// an unrelated account owner's) Worker before SQLite detects it.
			cfName := input.Label
			if e := s.workerNameAvailable(r.Context(), cfName); e != nil {
				return 0, nil, e
			}
			path := base + "/" + enc(cfName)
			// Reserve the exact name atomically with Cloudflare's CREATE API.
			// A Worker script PUT is an upsert and MUST NOT be used to reserve
			// names because it can overwrite an unrelated Worker.
			reservation, e := s.cf.json(r.Context(), "POST", s.account("/workers/workers"),
				map[string]any{"name": cfName, "subdomain": map[string]any{"enabled": false, "previews_enabled": false}})
			if e != nil {
				var ue upstreamError
				if errors.As(e, &ue) && (ue.Status == http.StatusConflict || ue.Status == http.StatusPreconditionFailed) {
					return 0, nil, bad(409, "Worker name is already in use")
				}
				return 0, nil, e // Never delete anything when reservation fails.
			}
			var reserved struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			}
			if json.Unmarshal(reservation, &reserved) != nil || reserved.ID == "" || reserved.Name != cfName {
				return 0, nil, bad(502, "Worker name reserved but Cloudflare returned unexpected identity; reconcile in Cloudflare")
			}
			// Only the Worker created by the successful reservation is eligible
			// for rollback; if upload fails, remove that newly created Worker.
			upload, e := s.cf.uploadWorker(r.Context(), path, input.Script)
			if e != nil {
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
				_, cleanup := s.cf.json(cleanupCtx, "DELETE", path, nil)
				cancel()
				if cleanup != nil {
					log.Print("reserved worker upload failed, rollback failed")
					return 0, nil, bad(502, "Worker reserved but upload and cleanup failed; inspect Cloudflare immediately (Worker "+cfName+")")
				}
				return 0, nil, bad(502, "Worker upload failed and newly reserved Worker was rolled back")
			}
			if _, e := s.cf.json(r.Context(), "POST", path+"/subdomain", map[string]any{"enabled": false, "previews_enabled": false}); e != nil {
				_, cleanup := s.cf.json(r.Context(), "DELETE", path, nil)
				if cleanup != nil {
					return 0, nil, bad(502, "Worker uploaded but public URL disable and cleanup failed; inspect Cloudflare immediately")
				}
				return 0, nil, bad(502, "Worker upload rolled back because disabling public workers.dev URLs failed")
			}
			if e := s.store.Put(Resource{Owner: c.ID, Kind: "worker", ID: input.Label, Name: cfName, Details: workerDetails(reserved.ID, upload)}); e != nil {
				cleanupCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
				_, cleanup := s.cf.json(cleanupCtx, "DELETE", path, nil)
				cancel()
				if cleanup != nil {
					log.Print("worker created but ownership persist failed and rollback failed")
					return 0, nil, bad(502, "Worker uploaded but ownership could not be recorded and cleanup failed; inspect Cloudflare immediately (Worker "+input.Label+")")
				}
				return 0, nil, bad(502, "Worker upload rolled back because ownership could not be recorded")
			}
			return 201, map[string]any{"id": input.Label, "label": input.Label}, nil
		}
		return 0, nil, bad(405, "method not allowed")
	}
	if len(p) >= 2 && p[1] == "routes" {
		if len(p) == 2 && r.Method == "GET" {
			items, e := s.store.List(c.ID, "worker_route")
			for i := range items {
				items[i].Owner = c.Name
			}
			return 200, items, e
		}
		if len(p) == 3 && r.Method == "DELETE" {
			item, e := s.owned(c, "worker_route", p[2])
			if e != nil {
				return 0, nil, e
			}
			raw, e := s.cf.json(r.Context(), "GET", routes+"/"+enc(item.ID), nil)
			if e != nil {
				if s.deletionMissing(r, "worker_route", item.ID, e) {
					// Already deleted in Cloudflare; clean the ledger row so the
					// client is not stranded by a permanent 502.
					if de := s.store.Delete(c.ID, "worker_route", item.ID); de != nil {
						return 0, nil, de
					}
					return 200, map[string]any{"deleted": true}, nil
				}
				return 0, nil, e
			}
			var cfroute struct {
				Pattern string `json:"pattern"`
				Script  string `json:"script"`
			}
			if json.Unmarshal(raw, &cfroute) != nil || cfroute.Pattern != item.Name || cfroute.Script != item.Details {
				return 0, nil, bad(409, "Worker route drift detected")
			}
			if e = s.scope(hostFromPattern(item.Name), c); e != nil {
				return 0, nil, e
			}
			if _, e = s.cf.json(r.Context(), "DELETE", routes+"/"+enc(item.ID), nil); e != nil {
				return 0, nil, e
			}
			if e = s.store.Delete(c.ID, "worker_route", item.ID); e != nil {
				return 0, nil, e
			}
			return 200, map[string]any{"deleted": true}, nil
		}
		return 0, nil, bad(405, "method not allowed")
	}
	if len(p) < 2 {
		return 0, nil, bad(404, "not found")
	}
	worker, e := s.owned(c, "worker", p[1])
	if e != nil {
		return 0, nil, e
	}
	wpath := base + "/" + enc(worker.ID)
	if len(p) == 2 && r.Method == "DELETE" {
		mail, err := s.store.List(c.ID, "email_rule")
		if err != nil {
			return 0, nil, err
		}
		for _, rule := range mail {
			if rule.Details == "worker:"+worker.ID {
				return 0, nil, bad(409, "delete Email Routing rules referencing this Worker first")
			}
		}
		items, e := s.store.List(c.ID, "worker_route")
		if e != nil {
			return 0, nil, e
		}
		for _, item := range items {
			if item.Details == worker.ID {
				return 0, nil, bad(409, "delete Worker routes first")
			}
		}
		existing, e := s.cf.all(r.Context(), routes)
		if e != nil {
			return 0, nil, e
		}
		for _, v := range existing {
			route, err := parsed[cloudResource](v)
			if err != nil || route.Pattern == "" {
				return 0, nil, bad(502, "Cloudflare returned an invalid Worker route")
			}
			if route.Script == worker.ID {
				return 0, nil, bad(409, "Worker has unmanaged routes; refusing deletion")
			}
		}
		meta := workerMetadata(worker)
		if meta.ID != "" {
			missing, err := s.verifyWorker(r, worker, true)
			if err != nil {
				return 0, nil, err
			}
			wpath = s.account("/workers/workers/" + enc(meta.ID))
			if missing {
				wpath = ""
			}
		}
		if wpath != "" {
			if _, e = s.cf.json(r.Context(), "DELETE", wpath, nil); e != nil && !s.deletionMissing(r, "worker", worker.ID, e) {
				return 0, nil, e
			}
		}
		if e = s.store.Delete(c.ID, "worker", worker.ID); e != nil {
			return 0, nil, e
		}
		return 200, map[string]any{"deleted": true}, nil
	}
	if len(p) == 2 && r.Method == "PUT" {
		var input struct {
			Script string `json:"script"`
		}
		if e := decode(r, &input); e != nil {
			return 0, nil, e
		}
		if len(input.Script) == 0 || len(input.Script) > 512*1024 {
			return 0, nil, bad(400, "invalid script length")
		}
		if e = s.workerRoutesInScope(r, c, worker.ID); e != nil {
			return 0, nil, e
		}
		if _, e := s.verifyWorker(r, worker, false); e != nil {
			return 0, nil, e
		}
		upload, e := s.cf.uploadWorker(r.Context(), wpath, input.Script)
		if e != nil {
			return 0, nil, e
		}
		if meta := workerMetadata(worker); meta.ID != "" {
			worker.Details = workerDetails(meta.ID, upload)
			if e := s.store.Put(worker); e != nil {
				return 0, nil, bad(502, "Worker updated but ownership metadata could not be saved")
			}
		}
		if _, e := s.cf.json(r.Context(), "POST", wpath+"/subdomain", map[string]any{"enabled": false, "previews_enabled": false}); e != nil {
			return 0, nil, bad(502, "Worker updated but disabling public workers.dev URLs failed")
		}
		return 200, map[string]any{"id": worker.ID, "updated": true}, nil
	}
	if len(p) == 3 && p[2] == "routes" && r.Method == "POST" {
		var input struct {
			Hostname string `json:"hostname"`
		}
		if e := decode(r, &input); e != nil {
			return 0, nil, e
		}
		if e = s.scope(input.Hostname, c); e != nil {
			return 0, nil, e
		}
		if _, e := s.verifyWorker(r, worker, false); e != nil {
			return 0, nil, e
		}
		pattern := input.Hostname + "/*"
		existing, e := s.cf.all(r.Context(), routes)
		if e != nil {
			return 0, nil, e
		}
		for _, v := range existing {
			var x struct {
				Pattern string `json:"pattern"`
			}
			_ = json.Unmarshal(v, &x)
			if x.Pattern == pattern {
				return 0, nil, bad(409, "Worker route already exists")
			}
		}
		raw, e := s.cf.json(r.Context(), "POST", routes, map[string]string{"pattern": pattern, "script": worker.ID})
		if e != nil {
			return 0, nil, e
		}
		id, e := cfID(raw)
		if e != nil {
			return 0, nil, e
		}
		if e = s.store.Put(Resource{Owner: c.ID, Kind: "worker_route", ID: id, Name: pattern, Details: worker.ID}); e != nil {
			// Roll back the live route so an ownership-persist failure does not
			// orphan a route the bridge can never reconcile.
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
			_, cleanup := s.cf.json(cleanupCtx, "DELETE", routes+"/"+enc(id), nil)
			cancel()
			if cleanup != nil {
				log.Print("worker route created but ownership persist failed and rollback failed")
				return 0, nil, bad(502, "Worker route created but ownership could not be recorded and cleanup failed; inspect Cloudflare immediately (route "+id+")")
			}
			return 0, nil, bad(502, "Worker route creation rolled back because ownership could not be recorded")
		}
		return 201, map[string]any{"id": id, "pattern": pattern, "script": worker.ID}, nil
	}
	return 0, nil, bad(405, "method not allowed")
}

type workerIdentity struct {
	ID   string
	ETag string
}

func workerMetadata(row Resource) workerIdentity {
	meta, _ := parsed[workerIdentity](json.RawMessage(row.Details))
	return meta
}

func workerDetails(id string, upload json.RawMessage) string {
	result, _ := parsed[cloudResource](upload)
	data, _ := json.Marshal(workerIdentity{ID: id, ETag: result.ETag})
	return string(data)
}

func (s *Server) verifyWorker(r *http.Request, worker Resource, deleting bool) (bool, error) {
	meta := workerMetadata(worker)
	if meta.ID == "" {
		return false, nil
	}
	raw, err := s.cf.json(r.Context(), "GET", s.account("/workers/workers/"+enc(worker.ID)), nil)
	if err != nil {
		if deleting && s.deletionMissing(r, "worker", worker.ID, err) {
			// Confirm absence against the account's script list as well.
			rows, e := s.cf.all(r.Context(), s.account("/workers/scripts"))
			if e != nil {
				return false, e
			}
			for _, row := range rows {
				item, e := parsed[cloudResource](row)
				if e != nil || item.ID == "" || item.ID == worker.ID || item.Tag == meta.ID {
					return false, bad(409, "could not confirm Worker absence")
				}
			}
			return true, nil
		}
		return false, err
	}
	var live struct {
		ID, Name   string
		References map[string][]json.RawMessage
	}
	if json.Unmarshal(raw, &live) != nil || live.ID != meta.ID || live.Name != worker.ID {
		return false, bad(409, "Worker identity changed outside the bridge")
	}
	if deleting && meta.ETag != "" {
		rows, err := s.cf.all(r.Context(), s.account("/workers/scripts"))
		if err != nil {
			return false, err
		}
		found := false
		for _, row := range rows {
			item, err := parsed[cloudResource](row)
			if err == nil && item.ID == worker.ID && item.Tag == meta.ID && item.ETag == meta.ETag {
				found = true
				break
			}
		}
		if !found {
			return false, bad(409, "Worker code changed outside the bridge; review it in Cloudflare")
		}
	}
	if deleting {
		if live.References == nil {
			return false, bad(409, "could not verify Worker dependencies")
		}
		for _, references := range live.References {
			if len(references) > 0 {
				return false, bad(409, "Worker has live dependencies; review them in Cloudflare")
			}
		}
		rules, err := s.cf.allWithPageSize(r.Context(), s.zone("/email/routing/rules"), 50)
		if err != nil {
			return false, err
		}
		for _, rule := range rules {
			matches, err := emailReferencesWorker(rule, worker.ID)
			if err != nil {
				return false, err
			}
			if matches {
				return false, bad(409, "Worker has live Email Routing rules; review them in Cloudflare")
			}
		}
	}
	return false, nil
}
