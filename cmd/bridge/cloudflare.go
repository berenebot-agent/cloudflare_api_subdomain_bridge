package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Cloudflare struct {
	Base   string
	Token  string
	Client *http.Client
}
type cfEnvelope struct {
	Success bool            `json:"success"`
	Result  json.RawMessage `json:"result"`
	Errors  []struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"errors"`
	ResultInfo pageInfo `json:"result_info"`
}

// upstreamError carries the HTTP status and Cloudflare error codes so callers
// can distinguish "the resource does not exist" (404) or an explicit conflict
// from a genuine upstream or network failure. Without it every rejection
// collapses into a generic error and surfaces to the client as 502.
type upstreamError struct {
	Status   int
	Codes    []int
	Msg      string
	NotFound bool
}

func (e upstreamError) Error() string { return e.Msg }

// isUpstream404 reports whether an upstream call answered an explicit 404.
// Delete handlers use it to treat "already deleted in Cloudflare" as success
// and clean up the ledger row instead of stranding it behind a permanent 502.
func isUpstream404(e error) bool {
	var ue upstreamError
	return errors.As(e, &ue) && ue.Status == 404
}

// upstreamConflict reports whether an upstream rejection is an explicit
// duplicate/conflict rather than a generic fault. Cloudflare signals this with
// HTTP 409 or its "record already exists" codes; only those become a client
// 409, so other write failures are not mislabelled as collisions.
func upstreamConflict(e error) bool {
	var ue upstreamError
	if !errors.As(e, &ue) {
		return false
	}
	if ue.Status == 409 {
		return true
	}
	for _, c := range ue.Codes {
		switch c {
		case 81057, 81058:
			return true
		}
	}
	return false
}

func (cf *Cloudflare) call(ctx context.Context, method, path, ct string, body []byte) (json.RawMessage, error) {
	client := cf.Client
	if client == nil {
		client = &http.Client{Timeout: 25 * time.Second}
	}
	if len(body) > 2*1024*1024 {
		return nil, errors.New("request too large")
	}
	req, e := http.NewRequestWithContext(ctx, method, cf.Base+path, bytes.NewReader(body))
	if e != nil {
		return nil, e
	}
	req.Header.Set("Authorization", "Bearer "+cf.Token)
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	resp, e := client.Do(req)
	if e != nil {
		return nil, fmt.Errorf("upstream request failed: %w", e)
	}
	defer resp.Body.Close()
	b, e := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024+1))
	if e != nil {
		return nil, e
	}
	if len(b) > 2*1024*1024 {
		return nil, errors.New("upstream response too large")
	}
	var v cfEnvelope
	if json.Unmarshal(b, &v) != nil {
		return nil, fmt.Errorf("Cloudflare returned invalid JSON (status %d)", resp.StatusCode)
	}
	if resp.StatusCode >= 300 || !v.Success {
		msgs := []string{}
		codes := []int{}
		for _, issue := range v.Errors {
			msgs = append(msgs, fmt.Sprint(issue.Code))
			codes = append(codes, issue.Code)
		}
		notFound := false
		if resp.StatusCode == http.StatusNotFound && len(v.Errors) == 1 {
			message := strings.ToLower(v.Errors[0].Message)
			notFound = (strings.Contains(message, "not found") || strings.Contains(message, "does not exist")) &&
				!strings.Contains(message, "permission") && !strings.Contains(message, "auth")
		}
		return nil, upstreamError{Status: resp.StatusCode, Codes: codes, NotFound: notFound, Msg: fmt.Sprintf("Cloudflare request rejected (status %d): %s", resp.StatusCode, strings.Join(msgs, ", "))}
	}
	return v.Result, nil
}
func (cf *Cloudflare) json(ctx context.Context, method, path string, body any) (json.RawMessage, error) {
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	return cf.call(ctx, method, path, "application/json", b)
}
func (cf *Cloudflare) all(ctx context.Context, path string) ([]json.RawMessage, error) {
	return cf.allWithPageSize(ctx, path, 100)
}

// allWithPageSize paginates an endpoint, requesting perPage items per page.
// Cloudflare caps some endpoints lower than others (for example Email Routing
// rules allow at most 50), so callers must not assume a single global maximum.
type pageInfo struct {
	Page       int    `json:"page"`
	PerPage    int    `json:"per_page"`
	TotalPages int    `json:"total_pages"`
	TotalCount *int   `json:"total_count"`
	Cursor     string `json:"cursor"`
}

type cloudflarePage struct {
	items []json.RawMessage
	info  pageInfo
}

func (cf *Cloudflare) listPage(ctx context.Context, path string, page, perPage int) (cloudflarePage, error) {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	req, err := http.NewRequestWithContext(ctx, "GET", cf.Base+path+sep+fmt.Sprintf("per_page=%d&page=%d", perPage, page), nil)
	if err != nil {
		return cloudflarePage{}, err
	}
	req.Header.Set("Authorization", "Bearer "+cf.Token)
	client := cf.Client
	if client == nil {
		client = &http.Client{Timeout: 25 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return cloudflarePage{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2*1024*1024+1))
	if err != nil {
		return cloudflarePage{}, err
	}
	var envelope cfEnvelope
	if len(body) > 2*1024*1024 || json.Unmarshal(body, &envelope) != nil || resp.StatusCode >= 300 || !envelope.Success {
		return cloudflarePage{}, fmt.Errorf("Cloudflare list request failed (%d)", resp.StatusCode)
	}
	var items []json.RawMessage
	if err := json.Unmarshal(envelope.Result, &items); err != nil || items == nil {
		return cloudflarePage{}, errors.New("Cloudflare returned an invalid resource list")
	}
	return cloudflarePage{items, envelope.ResultInfo}, nil
}

func (cf *Cloudflare) list(ctx context.Context, path string, perPage int) ([]json.RawMessage, bool, error) {
	out := []json.RawMessage{}
	var expectedPages, expectedCount int
	countKnown := false
	for page := 1; page <= 50; page++ {
		p, err := cf.listPage(ctx, path, page, perPage)
		if err != nil {
			return nil, false, err
		}
		if p.info.Cursor != "" || p.info.Page != 0 && p.info.Page != page {
			return nil, false, errors.New("unexpected Cloudflare pagination response")
		}
		if p.info.TotalCount != nil && !strings.Contains(path, "?") {
			if *p.info.TotalCount < 0 || countKnown && expectedCount != *p.info.TotalCount {
				return nil, false, errors.New("Cloudflare changed the result count during pagination")
			}
			expectedCount, countKnown = *p.info.TotalCount, true
		}
		pages := p.info.TotalPages
		if pages == 0 && countKnown && p.info.PerPage > 0 {
			pages = (expectedCount + p.info.PerPage - 1) / p.info.PerPage
		}
		if page == 1 {
			expectedPages = pages
		} else if pages != expectedPages || len(p.items) == 0 || p.info.Page == 0 {
			return nil, false, errors.New("incomplete Cloudflare pagination")
		}
		out = append(out, p.items...)
		if page >= pages {
			if countKnown && len(out) != expectedCount {
				return nil, false, errors.New("incomplete Cloudflare result count")
			}
			return out, countKnown || pages > 0, nil
		}
	}
	return nil, false, errors.New("Cloudflare pagination cap exceeded")
}

func (cf *Cloudflare) allWithPageSize(ctx context.Context, path string, perPage int) ([]json.RawMessage, error) {
	rows, _, err := cf.list(ctx, path, perPage)
	return rows, err
}

func (cf *Cloudflare) uploadWorker(ctx context.Context, path, script string) (json.RawMessage, error) {
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	meta, _ := json.Marshal(map[string]any{"main_module": "main.mjs", "bindings": []any{}, "compatibility_date": "2026-09-01"})
	partHeader := make(map[string][]string)
	partHeader["Content-Disposition"] = []string{`form-data; name="metadata"`}
	partHeader["Content-Type"] = []string{"application/json"}
	p, _ := w.CreatePart(partHeader)
	p.Write(meta)
	header := map[string][]string{"Content-Disposition": {`form-data; name="main.mjs"; filename="main.mjs"`}, "Content-Type": {"application/javascript+module"}}
	p, _ = w.CreatePart(header)
	p.Write([]byte(script))
	w.Close()
	return cf.call(ctx, "PUT", path, w.FormDataContentType(), b.Bytes())
}
func enc(s string) string { return url.PathEscape(s) }
