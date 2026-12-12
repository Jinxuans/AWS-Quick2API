package server

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"quick2api/internal/netproxy"
	"quick2api/internal/quick"
)

const (
	bulkMaxIDs          = 1000
	bulkMaxRefresh      = 100
	bulkRefreshWorkers  = 8
	bulkRefreshTimeout  = 15 * time.Second
	bulkIdentityTimeout = 6 * time.Second
	bulkMaxFailures     = 50
)

type bulkRequest struct {
	Action   string         `json:"action"`
	IDs      []string       `json:"ids"`
	Filter   *accountFilter `json:"filter"`
	ProxyURL *string        `json:"proxy_url"`
}

type bulkFailure struct {
	ID    string `json:"id"`
	Error string `json:"error"`
}

type bulkResult struct {
	Status      string        `json:"status"`
	Action      string        `json:"action"`
	Requested   int           `json:"requested"`
	Succeeded   int           `json:"succeeded"`
	Changed     int           `json:"changed"`
	Skipped     int           `json:"skipped"`
	Failed      []bulkFailure `json:"failed"`
	FailedTotal int           `json:"failed_total,omitempty"`
	// Busy and Unusable say why accounts were skipped by clean-outposts:
	// their device records were in use, or they are disabled or signed out.
	Busy     int `json:"busy,omitempty"`
	Unusable int `json:"unusable,omitempty"`
}

// bulkOutcome is what one account's action did.
type bulkOutcome struct {
	changed bool
	skipped bool
	err     error
}

// resolveBulkTargets turns the request's ids or filter into account ids. The
// filter selects on the same rows the list shows, so "select all N matches"
// in the console acts on exactly those N.
func (s *Server) resolveBulkTargets(req bulkRequest) ([]string, error) {
	switch {
	case len(req.IDs) > 0 && req.Filter != nil:
		return nil, badRequest("give either ids or filter, not both")
	case len(req.IDs) == 0 && req.Filter == nil:
		return nil, badRequest("ids or filter is required")
	case len(req.IDs) > 0:
		if len(req.IDs) > bulkMaxIDs {
			return nil, badRequest(fmt.Sprintf("at most %d ids per request", bulkMaxIDs))
		}
		ids := make([]string, 0, len(req.IDs))
		seen := make(map[string]bool, len(req.IDs))
		for _, id := range req.IDs {
			if id = strings.TrimSpace(id); id != "" && !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			return nil, badRequest("ids is empty")
		}
		return ids, nil
	}
	rows, err := s.selectRows(s.store.Statuses(), *req.Filter, "", false, true)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(rows))
	for i, row := range rows {
		ids[i] = row.ID
	}
	return ids, nil
}

func (s *Server) handleAdminAccountsBulk(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "invalid_request_error", "Only POST is allowed.")
		return
	}
	var req bulkRequest
	if err := decodeStrictJSON(r, 256<<10, &req); err != nil {
		writeBadRequest(w, err)
		return
	}
	if !slices.Contains([]string{"enable", "disable", "delete", "reset-cooldown", "set-proxy", "refresh-usage", "clean-outposts"}, req.Action) {
		writeBadRequest(w, badRequest("unknown action "+req.Action))
		return
	}
	// A filter that selects everything must not be able to delete everything.
	if req.Action == "delete" && req.Filter != nil && req.Filter.empty() {
		writeOpenAIError(w, http.StatusBadRequest, "filter_required", "invalid_request_error",
			"Deleting by filter needs at least one of q, state or region.")
		return
	}
	if req.Action == "set-proxy" {
		if req.ProxyURL == nil {
			writeBadRequest(w, badRequest("proxy_url is required for set-proxy (empty clears, \"direct\" bypasses the global proxy)"))
			return
		}
		if err := netproxy.Validate(strings.TrimSpace(*req.ProxyURL)); err != nil {
			writeOpenAIError(w, http.StatusBadRequest, "invalid_proxy", "invalid_request_error", err.Error())
			return
		}
	}
	ids, err := s.resolveBulkTargets(req)
	if err != nil {
		writeBadRequest(w, err)
		return
	}
	if req.Action == "refresh-usage" && len(ids) > bulkMaxRefresh {
		writeOpenAIError(w, http.StatusBadRequest, "too_many", "invalid_request_error",
			fmt.Sprintf("refresh-usage takes at most %d accounts per call.", bulkMaxRefresh))
		return
	}
	// Cleaning device records takes minutes per account, so it starts in the
	// background and answers at once; the console follows it in the accounts'
	// status (`outposts_busy` and the shrinking `outposts` reading).
	if req.Action == "clean-outposts" {
		start := s.manager.StartOutpostCleanups(ids)
		log.Printf("[admin] bulk clean-outposts requested=%d started=%d busy=%d unusable=%d",
			len(ids), start.Started, start.Busy, start.Unusable)
		writeJSON(w, http.StatusAccepted, bulkResult{
			Status: "started", Action: req.Action, Requested: len(ids),
			Succeeded: start.Started, Changed: start.Started, Skipped: start.Busy + start.Unusable,
			Busy: start.Busy, Unusable: start.Unusable, Failed: []bulkFailure{},
		})
		return
	}

	outcomes := make([]bulkOutcome, len(ids))
	if req.Action == "refresh-usage" {
		s.bulkRefreshUsage(r.Context(), ids, outcomes)
	} else {
		for i, id := range ids {
			outcomes[i] = s.bulkApply(req, id)
		}
	}

	res := bulkResult{Status: "ok", Action: req.Action, Requested: len(ids), Failed: []bulkFailure{}}
	for i, o := range outcomes {
		switch {
		case o.err != nil:
			res.FailedTotal++
			if len(res.Failed) < bulkMaxFailures {
				res.Failed = append(res.Failed, bulkFailure{ID: ids[i], Error: o.err.Error()})
			}
		case o.skipped:
			res.Skipped++
		default:
			res.Succeeded++
			if o.changed {
				res.Changed++
			}
		}
	}
	if res.FailedTotal == len(res.Failed) {
		res.FailedTotal = 0
	}
	log.Printf("[admin] bulk %s requested=%d succeeded=%d changed=%d skipped=%d failed=%d",
		req.Action, res.Requested, res.Succeeded, res.Changed, res.Skipped, max(res.FailedTotal, len(res.Failed)))
	writeJSON(w, http.StatusOK, res)
}

// bulkApply runs one non-network action on one account with the same side
// effects as the single-account endpoints.
func (s *Server) bulkApply(req bulkRequest, id string) bulkOutcome {
	switch req.Action {
	case "enable", "disable":
		disabled := req.Action == "disable"
		changed, _, err := s.store.SetAccountDisabled(id, disabled)
		if err != nil {
			return bulkOutcome{err: err}
		}
		if changed && disabled {
			s.manager.InvalidateConn(id)
		}
		if changed && !disabled {
			s.queueCloudSkills(id)
		}
		return bulkOutcome{changed: changed}
	case "delete":
		if _, err := s.store.DeleteAccount(id); err != nil {
			return bulkOutcome{err: err}
		}
		s.manager.InvalidateConn(id)
		return bulkOutcome{changed: true}
	case "reset-cooldown":
		if _, ok := s.store.GetAccount(id); !ok {
			return bulkOutcome{err: fmt.Errorf("account %q not found", id)}
		}
		return bulkOutcome{changed: s.store.ResetCooldown(id) > 0}
	case "set-proxy":
		changed, _, err := s.store.SetAccountProxy(id, *req.ProxyURL)
		if err != nil {
			return bulkOutcome{err: err}
		}
		if changed {
			s.manager.InvalidateConn(id)
		}
		return bulkOutcome{changed: changed}
	}
	return bulkOutcome{err: fmt.Errorf("unsupported action %q", req.Action)}
}

// bulkRefreshUsage re-reads quota for the accounts the way /admin/status?usage=1
// does, a few at a time so a hundred accounts do not open a hundred sockets.
func (s *Server) bulkRefreshUsage(ctx context.Context, ids []string, outcomes []bulkOutcome) {
	var wg sync.WaitGroup
	sem := make(chan struct{}, bulkRefreshWorkers)
	for i, id := range ids {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			outcomes[i] = s.refreshOneUsage(ctx, id)
		}()
	}
	wg.Wait()
}

func (s *Server) refreshOneUsage(ctx context.Context, id string) bulkOutcome {
	cur, ok := s.store.GetAccount(id)
	if !ok {
		return bulkOutcome{err: fmt.Errorf("account %q not found", id)}
	}
	if cur.Disabled {
		return bulkOutcome{skipped: true}
	}
	uctx, cancel := context.WithTimeout(ctx, bulkRefreshTimeout)
	defer cancel()
	acct, err := s.store.EnsureFresh(uctx, id, false)
	if err != nil {
		return bulkOutcome{err: err}
	}
	raw, err := s.manager.FetchUsage(uctx, acct)
	if err != nil {
		return bulkOutcome{err: err}
	}
	if q := quick.ParseQuota(raw); q != nil {
		s.store.UpdateQuota(id, q)
	}
	if acct.Email == "" {
		idCtx, idCancel := context.WithTimeout(uctx, bulkIdentityTimeout)
		_ = s.manager.FetchIdentity(idCtx, acct)
		idCancel()
	}
	return bulkOutcome{changed: true}
}
