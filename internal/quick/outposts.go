package quick

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"quick2api/internal/auth"
	"quick2api/internal/netproxy"
)

// Every conversation, with or without tools, leaves a device record in its
// Quick account, and Quick keeps it after the session ends. Accounts that
// carry thousands of these fail to load the client-tool skill far more often
// (docs/preload-miss-investigation.md, sections 16-18). The janitor removes
// the records that are certainly dead.

const (
	// outpostFirstRun delays the first sweep after start, so it does not
	// compete with the requests that arrive first.
	outpostFirstRun = 5 * time.Minute
	outpostTick     = time.Minute
	// outpostIdleAfter is how long a record must have been offline before it
	// may go: a session another client holds, or one that is still being
	// reattached, is seen more recently than that.
	outpostIdleAfter = time.Hour
	outpostPageSize  = 100
	outpostMaxPages  = 300
	// outpostBudget bounds one account's sweep; a larger backlog is worked
	// off over several sweeps.
	outpostBudget      = 10 * time.Minute
	outpostCallTimeout = 45 * time.Second
	// outpostMaxThrottled consecutive throttled calls end a sweep.
	outpostMaxThrottled = 12
	// outpostMaxFailed consecutive failed removals end a sweep.
	outpostMaxFailed = 10

	gatewayDevicePrefix = "Quick2API "
)

// The device API throttles per account. One removal a second, backing off
// from 30 seconds on a 429, ran 3800 removals without a single throttle.
// Variables so tests need not wait.
var (
	outpostGap          = time.Second
	outpostBackoffFirst = 30 * time.Second
	outpostBackoffMax   = 5 * time.Minute
)

// outpostRecord is one device in listOutposts' answer.
type outpostRecord struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Status       string          `json:"status"`
	LastSeenAt   float64         `json:"lastSeenAt"` // Unix milliseconds
	Capabilities json.RawMessage `json:"capabilities"`
}

func hasCapabilities(raw json.RawMessage) bool {
	switch strings.TrimSpace(string(raw)) {
	case "", "null", "[]", "{}":
		return false
	}
	return true
}

// outpostKind says what a device record is: "gateway" (one a conversation
// registered, named "Quick2API ..."), "official" (Quick's own clients,
// named "device"), "empty" (named after its own id and without tools: what
// a conversation without tools leaves) or "other".
func outpostKind(o outpostRecord) string {
	switch {
	case strings.HasPrefix(o.Name, gatewayDevicePrefix):
		return "gateway"
	case o.Name == "device":
		return "official"
	case o.Name == o.ID && !hasCapabilities(o.Capabilities):
		return "empty"
	}
	return "other"
}

// removableOutpost names why a device record may be removed, or "" when it
// must stay. Only records that are offline for over an hour and are either
// a gateway's own device or an empty one qualify: Quick's own clients, every
// online device and anything unrecognized stay.
func removableOutpost(o outpostRecord, now time.Time) string {
	if o.ID == "" || o.Status != "OFFLINE" || o.LastSeenAt <= 0 {
		return ""
	}
	if now.UnixMilli()-int64(o.LastSeenAt) <= outpostIdleAfter.Milliseconds() {
		return ""
	}
	if kind := outpostKind(o); kind == "gateway" || kind == "empty" {
		return kind
	}
	return ""
}

// qbsEvent calls one Quick operation over the REST event gateway.
func (m *Manager) qbsEvent(ctx context.Context, acct auth.Account, kind string, body any) (json.RawMessage, error) {
	proxy := m.effectiveProxy(acct)
	client, err := m.httpClientForProxy(proxy)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(map[string]any{
		"eventType": kind,
		"eventBody": map[string]any{kind: body},
	})
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(acct.TenantURL, "/") + "/integration/quick-work/qbs-event"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(string(encoded)))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+acct.AccessToken)
	request.Header.Set("x-amzn-qs-internal-trace-id", NewUUID())
	response, err := client.Do(request)
	if err != nil {
		return nil, networkFailure(netproxy.SanitizeError(err, proxy))
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		err := httpFailure(response.StatusCode, "qbs-event "+kind+" failed")
		var refused *refusedError
		if errors.As(err, &refused) {
			// What Quick answered is the only clue to why it refused.
			body, _ := io.ReadAll(io.LimitReader(response.Body, maxRefusalText))
			refused.body = string(body)
		}
		return nil, err
	}
	var outer map[string]any
	if err := decodeResponse(ctx, io.LimitReader(response.Body, maxAPIResponseBytes), proxy, "qbs-event "+kind, &outer); err != nil {
		return nil, err
	}
	if message, _ := outer["errorMessage"].(string); message != "" {
		return nil, errors.New(message)
	}
	responseBody, ok := outer["eventResponse"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("qbs-event %s returned no response", kind)
	}
	inner, ok := responseBody[kind+"Response"]
	if !ok || inner == nil {
		return nil, fmt.Errorf("qbs-event %s returned no result", kind)
	}
	if value, ok := inner.(string); ok {
		return json.RawMessage(value), nil
	}
	encoded, err = json.Marshal(inner)
	return json.RawMessage(encoded), err
}

// SetOutpostCleanupInterval sets how often every account's dead device
// records are removed; <= 0 pauses the janitor.
func (m *Manager) SetOutpostCleanupInterval(interval time.Duration) {
	m.outpostEvery.Store(int64(interval))
}

// SetOutpostCleanupDryRun makes the janitor only log what it would remove.
func (m *Manager) SetOutpostCleanupDryRun(on bool) { m.outpostDry.Store(on) }

// SetOutpostCleanupWorkers sets how many accounts are cleaned at the same
// time, in the periodic sweep and in a bulk cleanup; < 1 means one.
func (m *Manager) SetOutpostCleanupWorkers(n int) { m.outpostPar.Store(int64(max(n, 1))) }

func (m *Manager) outpostWorkers() int { return max(int(m.outpostPar.Load()), 1) }

// StartOutpostJanitor removes dead device records from every usable account,
// outpost_cleanup_parallel accounts at a time, every interval (see
// SetOutpostCleanupInterval).
func (m *Manager) StartOutpostJanitor(ctx context.Context, interval time.Duration, dryRun bool) {
	m.SetOutpostCleanupInterval(interval)
	m.SetOutpostCleanupDryRun(dryRun)
	go func() {
		next := time.Now().Add(outpostFirstRun)
		timer := time.NewTimer(outpostTick)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			if every := time.Duration(m.outpostEvery.Load()); every > 0 && !time.Now().Before(next) {
				m.sweepOutposts(ctx)
				next = time.Now().Add(every)
			}
			timer.Reset(outpostTick)
		}
	}()
}

// sweepOutposts cleans every usable account once, outpost_cleanup_parallel
// accounts at a time: the device API limits each account on its own, so the
// accounts do not wait for each other, only an account's own records are
// worked off one by one.
func (m *Manager) sweepOutposts(ctx context.Context) {
	var ids []string
	for _, acct := range m.store.AccountsSnapshot() {
		if !acct.Disabled && acct.AuthState == "" {
			ids = append(ids, acct.ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	dry := m.outpostDry.Load()
	verb := "removed"
	if dry {
		verb = "would remove"
	}
	began := time.Now()
	var cleaned, removable, removed, failed atomic.Int64
	runOutpostPool(m.outpostWorkers(), len(ids), func(i int) {
		if ctx.Err() != nil {
			return
		}
		report, err := m.cleanOutposts(ctx, ids[i])
		if errors.Is(err, ErrOutpostsBusy) {
			return
		}
		if err != nil {
			log.Printf("[outposts] account=%s: %v", ids[i], err)
			return
		}
		if report.Removable == 0 && report.Failed == 0 {
			return
		}
		cleaned.Add(1)
		removable.Add(int64(report.Removable))
		removed.Add(int64(report.Removed))
		failed.Add(int64(report.Failed))
		logOutpostReport(ids[i], "", verb, report)
	})
	if cleaned.Load() > 0 {
		done := removed.Load()
		if dry {
			done = removable.Load()
		}
		log.Printf("[outposts] sweep of %d accounts done in %s, %d at a time: %d had dead records, %s %d, %d failed",
			len(ids), time.Since(began).Round(time.Second), m.outpostWorkers(), cleaned.Load(), verb, done, failed.Load())
	}
}

// outpostReport is what one account's sweep did.
type outpostReport struct {
	Listed, Removable, Gateway, Empty, Removed, Failed int
	// Stopped is why the sweep ended before removing everything: "budget",
	// "throttled", "failing", "auth" or "cancelled".
	Stopped string
}

func (r outpostReport) stoppedNote() string {
	if r.Stopped == "" {
		return ""
	}
	return ", stopped early: " + r.Stopped
}

// logOutpostReport writes what one account's cleanup did; how says who ran it.
func logOutpostReport(accountID, how, verb string, r outpostReport) {
	log.Printf("[outposts] account=%s%s %s %d of %d removable (%d gateway, %d empty), %d failed, %d records in all%s",
		accountID, how, verb, r.Removed, r.Removable, r.Gateway, r.Empty, r.Failed, r.Listed, r.stoppedNote())
}

// ErrOutpostsBusy is the answer while another read or cleanup of the same
// account's device records is running.
var ErrOutpostsBusy = errors.New("the account's device records are being read or cleaned already")

// lockOutposts claims an account's device records for one reader or cleaner
// at a time; release gives them back. The account's status says so while
// it holds them. The status flag changes under outpostMu, so a release
// never clears the flag of the claim that follows it.
func (m *Manager) lockOutposts(accountID string) (release func(), ok bool) {
	m.outpostMu.Lock()
	defer m.outpostMu.Unlock()
	if m.outpostBusy[accountID] {
		return nil, false
	}
	if m.outpostBusy == nil {
		m.outpostBusy = make(map[string]bool)
	}
	m.outpostBusy[accountID] = true
	m.store.SetOutpostsBusy(accountID, true)
	return func() {
		m.outpostMu.Lock()
		delete(m.outpostBusy, accountID)
		m.store.SetOutpostsBusy(accountID, false)
		m.outpostMu.Unlock()
	}, true
}

// outpostTarget is a record the cleanup may remove.
type outpostTarget struct{ id, kind string }

// outpostCensus is one reading of an account's records: what the console
// shows, and the records the cleanup may remove.
type outpostCensus struct {
	info auth.OutpostInfo
	todo []outpostTarget
}

// takeOutpostCensus counts records by kind. A record this gateway still
// holds is counted but never removable.
func takeOutpostCensus(records []outpostRecord, held map[string]bool, now time.Time) outpostCensus {
	census := outpostCensus{info: auth.OutpostInfo{CheckedAt: now.Unix(), Total: len(records)}}
	for _, record := range records {
		if record.Status == "ONLINE" {
			census.info.Online++
		}
		kind := outpostKind(record)
		switch kind {
		case "gateway":
			census.info.Gateway++
		case "empty":
			census.info.Empty++
		case "official":
			census.info.Official++
		default:
			census.info.Other++
		}
		if !held[record.ID] && removableOutpost(record, now) != "" {
			census.todo = append(census.todo, outpostTarget{id: record.ID, kind: kind})
		}
	}
	census.info.Removable = len(census.todo)
	return census
}

// removed forgets a record of the given kind that the cleanup removed.
func (c *outpostCensus) removed(kind string) {
	c.info.Total--
	c.info.Removable--
	switch kind {
	case "gateway":
		c.info.Gateway--
	case "empty":
		c.info.Empty--
	}
}

// noteOutposts puts a reading into the account's status, which is what the
// console shows, and returns the reading as the status holds it.
func (m *Manager) noteOutposts(accountID string, info auth.OutpostInfo, removed int) auth.OutpostInfo {
	status, err := m.store.SetOutposts(accountID, info, removed)
	if err != nil || status.Outposts == nil {
		return info
	}
	return *status.Outposts
}

// ScanOutposts reads an account's device records for the console. It removes
// nothing, whatever the cleanup's own setting.
func (m *Manager) ScanOutposts(ctx context.Context, accountID string) (auth.OutpostInfo, error) {
	release, ok := m.lockOutposts(accountID)
	if !ok {
		return auth.OutpostInfo{}, ErrOutpostsBusy
	}
	defer release()
	records, err := m.listOutposts(ctx, accountID)
	if err != nil {
		return auth.OutpostInfo{}, fmt.Errorf("list devices: %w", err)
	}
	census := takeOutpostCensus(records, m.heldOutposts(), time.Now())
	census.info.DryRun = m.outpostDry.Load()
	return m.noteOutposts(accountID, census.info, 0), nil
}

// cleanOutposts removes one account's dead device records and leaves the
// reading of what is left in the account's status. In dry-run mode it only
// counts them.
func (m *Manager) cleanOutposts(ctx context.Context, accountID string) (outpostReport, error) {
	release, ok := m.lockOutposts(accountID)
	if !ok {
		return outpostReport{}, ErrOutpostsBusy
	}
	defer release()
	return m.cleanLocked(ctx, accountID, m.outpostDry.Load(), outpostBudget)
}

// outpostManualBudget bounds a cleanup an admin started: nothing else waits
// for its turn, and a backlog of thousands takes about an hour.
const outpostManualBudget = 2 * time.Hour

// outpostNoteEvery is how often a running cleanup updates the reading in
// the account's status. A variable so tests need not wait.
var outpostNoteEvery = 2 * time.Second

// OutpostCleanupStart says what StartOutpostCleanups did with the accounts
// it was given.
type OutpostCleanupStart struct {
	// Started accounts are queued: each one's cleanup begins as soon as one
	// of the workers is free.
	Started int
	// Busy accounts had their device records read or cleaned already.
	Busy int
	// Unusable accounts do not exist, are disabled or need to sign in again.
	Unusable int
}

// StartOutpostCleanup removes one account's dead device records now, in the
// background, and returns at once: a backlog takes minutes, a removal about
// two seconds. Progress shows in the account's status (the reading, and
// OutpostsBusy until the work ends). The same records qualify as in the
// periodic cleanup, but this one removes even while outpost_cleanup_dry_run
// is on: an admin asked for it by name. It ends early when the manager
// closes. ErrOutpostsBusy when the account's records are being read or
// cleaned already.
func (m *Manager) StartOutpostCleanup(accountID string) error {
	release, ok := m.lockOutposts(accountID)
	if !ok {
		return ErrOutpostsBusy
	}
	m.runClaimed([]outpostClaim{{id: accountID, release: release}})
	return nil
}

// StartOutpostCleanups starts the same cleanup for many accounts at once,
// outpost_cleanup_parallel of them at a time, and returns at once. Every
// started account is marked busy right away, so a second request for it is
// refused while it waits for its turn. Accounts that cannot be cleaned are
// counted, not failed.
func (m *Manager) StartOutpostCleanups(ids []string) OutpostCleanupStart {
	var res OutpostCleanupStart
	claims := make([]outpostClaim, 0, len(ids))
	for _, id := range ids {
		acct, ok := m.store.GetAccount(id)
		if !ok || acct.Disabled || acct.AuthState != "" {
			res.Unusable++
			continue
		}
		release, ok := m.lockOutposts(id)
		if !ok {
			res.Busy++
			continue
		}
		claims = append(claims, outpostClaim{id: id, release: release})
	}
	res.Started = len(claims)
	if len(claims) > 0 {
		m.runClaimed(claims)
	}
	return res
}

// outpostClaim is an account whose device records the caller holds.
type outpostClaim struct {
	id      string
	release func()
}

// runClaimed cleans the claimed accounts in the background, a few at a time,
// and releases each claim when its account is done, or at once when the
// manager has closed.
func (m *Manager) runClaimed(claims []outpostClaim) {
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		select {
		case <-m.janitorStop:
			cancel()
		case <-ctx.Done():
		}
	}()
	go func() {
		defer cancel()
		began := time.Now()
		var removed, failed atomic.Int64
		runOutpostPool(m.outpostWorkers(), len(claims), func(i int) {
			claim := claims[i]
			defer claim.release()
			if ctx.Err() != nil {
				return
			}
			report, err := m.cleanLocked(ctx, claim.id, false, outpostManualBudget)
			if err != nil {
				failed.Add(1)
				log.Printf("[outposts] account=%s manual cleanup: %v", claim.id, err)
				return
			}
			removed.Add(int64(report.Removed))
			failed.Add(int64(report.Failed))
			logOutpostReport(claim.id, " (manual)", "removed", report)
		})
		if len(claims) > 1 {
			log.Printf("[outposts] manual cleanup of %d accounts done in %s: %d records removed, %d failed",
				len(claims), time.Since(began).Round(time.Second), removed.Load(), failed.Load())
		}
	}()
}

// runOutpostPool calls work(0..n-1) from at most workers goroutines and
// returns when all calls have. Every index is handed out even when the
// caller has given up: work decides to return at once.
func runOutpostPool(workers, n int, work func(i int)) {
	if n <= 0 {
		return
	}
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range min(max(workers, 1), n) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				work(i)
			}
		}()
	}
	for i := range n {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
}

// cleanLocked cleans one account whose device records the caller holds with
// lockOutposts. dry only counts; budget bounds the time spent removing.
func (m *Manager) cleanLocked(ctx context.Context, accountID string, dry bool, budget time.Duration) (outpostReport, error) {
	var report outpostReport
	records, err := m.listOutposts(ctx, accountID)
	if err != nil {
		return report, fmt.Errorf("list devices: %w", err)
	}
	report.Listed = len(records)
	census := takeOutpostCensus(records, m.heldOutposts(), time.Now())
	for _, target := range census.todo {
		if target.kind == "gateway" {
			report.Gateway++
		} else {
			report.Empty++
		}
	}
	report.Removable = len(census.todo)
	census.info.DryRun = dry
	m.noteOutposts(accountID, census.info, 0)
	if dry {
		return report, nil
	}

	deadline := time.Now().Add(budget)
	backoff := outpostBackoffFirst
	throttled, failed := 0, 0
	// The reading in the account's status follows the removals, so the
	// console shows a long cleanup shrinking.
	noted, lastNote := 0, time.Now()
	note := func() {
		m.noteOutposts(accountID, census.info, report.Removed-noted)
		noted, lastNote = report.Removed, time.Now()
	}
removal:
	for i := 0; i < len(census.todo); {
		switch {
		case ctx.Err() != nil:
			report.Stopped = "cancelled"
			break removal
		case time.Now().After(deadline):
			report.Stopped = "budget"
			break removal
		}
		err := m.unregisterOutpost(ctx, accountID, census.todo[i].id)
		var authErr *AuthError
		switch {
		case err == nil:
			report.Removed++
			census.removed(census.todo[i].kind)
			i++
			throttled, failed, backoff = 0, 0, outpostBackoffFirst
			if time.Since(lastNote) >= outpostNoteEvery {
				note()
			}
			outpostSleep(ctx, outpostGap)
		case errors.As(err, &authErr):
			report.Stopped = "auth"
			break removal
		case isThrottled(err):
			if throttled++; throttled >= outpostMaxThrottled {
				report.Stopped = "throttled"
				break removal
			}
			outpostSleep(ctx, backoff)
			backoff = min(backoff*2, outpostBackoffMax)
		default:
			report.Failed++
			i++
			if failed++; failed >= outpostMaxFailed {
				report.Stopped = "failing"
				break removal
			}
			outpostSleep(ctx, outpostGap)
		}
	}
	note()
	return report, nil
}

// heldOutposts is every device this gateway still uses or may reattach.
func (m *Manager) heldOutposts() map[string]bool {
	held := make(map[string]bool)
	m.liveMu.Lock()
	for c := range m.live {
		held[c.outpost] = true
	}
	m.liveMu.Unlock()
	m.sessionsMu.Lock()
	for _, entry := range m.sessions {
		if entry.conv != nil {
			held[entry.conv.outpost] = true
		}
	}
	m.sessionsMu.Unlock()
	m.dormantMu.Lock()
	for _, rec := range m.dormant {
		held[rec.outpost] = true
	}
	m.dormantMu.Unlock()
	m.warm.mu.Lock()
	for _, spare := range m.warm.spares {
		held[spare.conv.outpost] = true
	}
	m.warm.mu.Unlock()
	for _, id := range m.poolDeviceIDs() {
		held[id] = true
	}
	return held
}

// outpostCall refreshes the account's token if needed, then calls kind.
func (m *Manager) outpostCall(ctx context.Context, accountID, kind string, body any) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, outpostCallTimeout)
	defer cancel()
	acct, err := m.store.EnsureFresh(ctx, accountID, false)
	if err != nil {
		return nil, err
	}
	return m.qbsEvent(ctx, acct, kind, body)
}

// listOutposts reads every device record of an account.
func (m *Manager) listOutposts(ctx context.Context, accountID string) ([]outpostRecord, error) {
	var records []outpostRecord
	seen := make(map[string]bool)
	token := ""
	for range outpostMaxPages {
		body := map[string]any{"maxResults": outpostPageSize}
		if token != "" {
			body["nextToken"] = token
		}
		raw, err := m.outpostCall(ctx, accountID, "listOutposts", body)
		if err != nil {
			return nil, err
		}
		var page struct {
			Items     []outpostRecord `json:"items"`
			NextToken string          `json:"nextToken"`
		}
		if err := json.Unmarshal(unquoteJSON(raw), &page); err != nil {
			return nil, fmt.Errorf("unreadable device list: %w", err)
		}
		fresh := 0
		for _, item := range page.Items {
			if !seen[item.ID] {
				seen[item.ID] = true
				records = append(records, item)
				fresh++
			}
		}
		if fresh == 0 || page.NextToken == "" {
			return records, nil
		}
		token = page.NextToken
		if !outpostSleep(ctx, outpostGap) {
			return nil, ctx.Err()
		}
	}
	return records, nil
}

// unregisterOutpost removes one device record.
func (m *Manager) unregisterOutpost(ctx context.Context, accountID, outpostID string) error {
	raw, err := m.outpostCall(ctx, accountID, "unregisterOutpost", map[string]any{"outpostId": outpostID})
	if err != nil {
		return err
	}
	var answer map[string]any
	if json.Unmarshal(unquoteJSON(raw), &answer) == nil {
		if status, ok := answer["status"].(string); ok && status != "ok" {
			return fmt.Errorf("unregisterOutpost answered %q", status)
		}
	}
	return nil
}

func isThrottled(err error) bool {
	var upstream *UpstreamError
	if errors.As(err, &upstream) && upstream.Code == "rate_limited" {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "throttl")
}

// outpostSleep waits d; false when ctx ended first.
func outpostSleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
