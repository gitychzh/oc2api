package gateway

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"time"

	wire "opencode2api/internal/protocol"
	"opencode2api/internal/telemetry"
)

// Per-egress-IP usage ledger.
//
// The free tier meters one daily allowance per egress IP, shared by every free
// model, and the allowance — not any per-model counter — is what a burn cycle
// exhausts. Answering "how much did this IP spend, on which models" from the
// request log means re-deriving the physical-IP stretches from rotation events
// after the fact, and that derivation dies with the container that recorded
// them. This ledger keeps the answer live: one record per egress IP, split per
// model, pruned by age so a pool of re-dialled addresses does not grow without
// bound.
//
// It is deliberately an accounting artifact, not a budget: counters never reset
// at a rotation, because a spent IP's history is exactly what explains the next
// one. The rotation budget (rotate.go) meters live spend against a threshold;
// this records what each address actually consumed.
//
// They do reset at the UTC day the allowance is charged against, which is also
// what lets the rotator ask "has this address already been spent today?" about
// an address the ISP just handed back.

// ledgerModelWindow is one model's usage on one egress IP.
type ledgerModelWindow struct {
	Requests int   `json:"requests"`
	In       int64 `json:"in"`
	Out      int64 `json:"out"`
	Cached   int64 `json:"cached"`
	Reason   int64 `json:"reasoning"`
}

// ledgerIPWindow is one egress IP's total usage across every model. FirstSeen
// and LastSeen bound the stretch the IP actually served traffic, which is the
// interval a burn cycle occupies; the rotator's counters reset at each rotation
// and cannot answer it.
type ledgerIPWindow struct {
	Exit string `json:"exit"`
	IP   string `json:"ip"`
	// FirstSeen and LastSeen bound the stretch the address served traffic.
	// FirstSeen never resets at the UTC-day roll; LastSeen is rewritten by
	// every recorded request.
	FirstSeen string `json:"first_seen"`
	LastSeen  string `json:"last_seen"`
	// Created is when this UTC day's counters started. It is what tells the
	// rotator whether Request is a fresh day's spend or yesterday's total.
	Created  string                        `json:"created,omitempty"`
	Requests int                           `json:"requests"`
	In       int64                         `json:"in"`
	Out      int64                         `json:"out"`
	Cached   int64                         `json:"cached"`
	Reason   int64                         `json:"reasoning"`
	Models   map[string]*ledgerModelWindow `json:"models,omitempty"`
}

// ledgerSnapshot is the persisted shape. It carries counters and never message
// content, sessions or credentials.
type ledgerSnapshot struct {
	Version int                       `json:"version"`
	SavedAt string                    `json:"saved_at"`
	Windows map[string]ledgerIPWindow `json:"windows"`
}

// ipLedger records per-IP, per-model usage over a retention window. It is safe
// for concurrent use; Record is one mutex hold with two map lookups, which is
// nothing next to the request it annotates.
type ipLedger struct {
	mu      sync.Mutex
	windows map[string]*ledgerIPWindow
	path    string
	retain  time.Duration
	logger  *slog.Logger
	now     func() time.Time
}

// newIPLedger builds the ledger, restoring the persisted windows when path is
// set and loading succeeds. A stale or corrupt file starts empty: the ledger is
// a cache of recent activity, and refusing to serve over it would cost the
// whole gateway.
func newIPLedger(path string, retain time.Duration, logger *slog.Logger) *ipLedger {
	l := &ipLedger{
		windows: make(map[string]*ledgerIPWindow),
		path:    path,
		retain:  retain,
		logger:  logger,
		now:     time.Now,
	}
	l.load()
	l.mu.Lock()
	l.pruneLocked()
	l.mu.Unlock()
	return l
}

// Record folds one completed request into its egress IP's window, creating the
// window on first sight. Requests that never reached an exit (every leg failed)
// carry no attribution and are skipped: a failed walk consumed no IP's
// allowance, even though the attempts burned request budget.
func (l *ipLedger) Record(exit, ip, model string, usage wire.Usage) {
	if l == nil || ip == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now().UTC()
	window := l.windows[ip]
	if window == nil {
		window = &ledgerIPWindow{
			Exit:      exit,
			IP:        ip,
			FirstSeen: now.Format(time.RFC3339),
			Created:   now.Format(time.RFC3339),
			Models:    make(map[string]*ledgerModelWindow),
		}
		l.windows[ip] = window
	}
	if window.Exit == "" {
		window.Exit = exit
	}
	// A window carried over from a previous UTC day describes an allowance
	// that has already reset upstream, so its counters restart here. Only the
	// counters: first_seen and the exit attribution stay, because "this exit
	// was seen holding this address" is history that outlives the day.
	if last, err := time.Parse(time.RFC3339, window.LastSeen); err == nil && windowStartOf(last.UTC()) != windowStartOf(now) {
		window.Requests = 0
		window.In, window.Out, window.Cached, window.Reason = 0, 0, 0, 0
		window.Models = make(map[string]*ledgerModelWindow)
		window.Created = now.Format(time.RFC3339)
	}
	window.LastSeen = now.Format(time.RFC3339)
	window.Requests++
	window.In += int64(usage.Input)
	window.Out += int64(usage.Output)
	window.Cached += int64(usage.Cached)
	window.Reason += int64(usage.Reasoning)
	if model != "" {
		perModel := window.Models[model]
		if perModel == nil {
			perModel = &ledgerModelWindow{}
			window.Models[model] = perModel
		}
		perModel.Requests++
		perModel.In += int64(usage.Input)
		perModel.Out += int64(usage.Output)
		perModel.Cached += int64(usage.Cached)
		perModel.Reason += int64(usage.Reasoning)
	}
}

// spentToday reports how many calls ip has already answered in the current UTC
// day, and whether the address has been seen at all. An address that served
// yesterday and not today reports zero: the upstream's allowance reset at UTC
// midnight, so yesterday's calls are not evidence against it.
func (l *ipLedger) spentToday(ip string) (requests int, seen bool) {
	if l == nil || ip == "" {
		return 0, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	window := l.windows[ip]
	if window == nil {
		return 0, false
	}
	created, err := time.Parse(time.RFC3339, window.Created)
	if err != nil || windowStartOf(created.UTC()) != windowStartOf(l.now().UTC()) {
		return 0, true
	}
	return window.Requests, true
}

// Snapshot renders every live window, most recently seen first, for the health
// document.
func (l *ipLedger) Snapshot() []map[string]any {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]map[string]any, 0, len(l.windows))
	for _, window := range l.windows {
		models := make(map[string]any, len(window.Models))
		for model, perModel := range window.Models {
			models[model] = map[string]any{
				"requests":  perModel.Requests,
				"in":        perModel.In,
				"out":       perModel.Out,
				"cached":    perModel.Cached,
				"reasoning": perModel.Reason,
			}
		}
		out = append(out, map[string]any{
			"exit":       window.Exit,
			"ip":         window.IP,
			"first_seen": window.FirstSeen,
			"last_seen":  window.LastSeen,
			"requests":   window.Requests,
			"in":         window.In,
			"out":        window.Out,
			"cached":     window.Cached,
			"reasoning":  window.Reason,
			"models":     models,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		a, _ := out[i]["last_seen"].(string)
		b, _ := out[j]["last_seen"].(string)
		return a > b
	})
	return out
}

// Save persists the windows so a restart does not forget what today's IPs have
// already spent. Failures are logged and ignored: losing the snapshot costs at
// most one ledger's history, while refusing to serve over an unwritable state
// file would cost the whole service.
func (l *ipLedger) Save() {
	if l == nil || l.path == "" {
		return
	}
	l.mu.Lock()
	snapshot := ledgerSnapshot{
		Version: 1,
		SavedAt: l.now().UTC().Format(time.RFC3339),
		Windows: make(map[string]ledgerIPWindow, len(l.windows)),
	}
	for ip, window := range l.windows {
		cp := *window
		// Deep copy: the persisted shape must share neither the per-model
		// map nor the per-model structs with the live window. Marshalling
		// happens after the lock is dropped, and a map insert by a
		// concurrent Record during that read is a fatal "concurrent map
		// read and map write", not a torn value.
		cp.Models = make(map[string]*ledgerModelWindow, len(window.Models))
		for model, perModel := range window.Models {
			perModelCopy := *perModel
			cp.Models[model] = &perModelCopy
		}
		snapshot.Windows[ip] = cp
	}
	l.mu.Unlock()
	encoded, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return
	}
	if err := writeFileAtomic(l.path, encoded); err != nil && l.logger != nil {
		l.logger.Warn("ip ledger snapshot could not be written", "component", "ledger", "event", "ip_ledger_save_failed", "error", err)
	}
}

// load restores a snapshot. A window its retention window has already passed is
// dropped here, so a restart cannot resurrect history the live process would
// have pruned.
func (l *ipLedger) load() {
	if l.path == "" {
		return
	}
	raw, err := readFileIfExists(l.path)
	if err != nil || len(raw) == 0 {
		return
	}
	var snapshot ledgerSnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		if l.logger != nil {
			l.logger.Warn("ip ledger snapshot could not be parsed; starting empty", "component", "ledger", "event", "ip_ledger_load_failed", "error", err)
		}
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for ip, window := range snapshot.Windows {
		if window.IP == "" {
			continue
		}
		stored := window
		l.windows[ip] = &stored
	}
}

// pruneLocked drops windows whose LastSeen is older than the retention window.
// A stopped IP stops reporting, so age — not a counter — is what bounds the
// map: an exit that re-dials ten times a day stays ten windows, not ten
// thousand. Callers hold mu.
func (l *ipLedger) pruneLocked() {
	if l.retain <= 0 {
		return
	}
	cutoff := l.now().Add(-l.retain)
	for ip, window := range l.windows {
		last, err := time.Parse(time.RFC3339, window.LastSeen)
		if err != nil || last.Before(cutoff) {
			delete(l.windows, ip)
		}
	}
}

// SaveIPLedger flushes the ledger outside its periodic tick, for a shutdown
// path that must not lose the last minute of usage.
func (g *Gateway) SaveIPLedger() {
	if g == nil || g.ledger == nil {
		return
	}
	g.ledger.Save()
}

// StartIPLedger runs the ledger's periodic prune and flush until ctx is
// canceled. The ledger is an aggregate of the request log, so losing it costs
// the live view only; a flush interval rather than a flush per request keeps
// the state file off the request path.
func (g *Gateway) StartIPLedger(ctx context.Context) {
	if g == nil || g.ledger == nil {
		return
	}
	go func() {
		ticker := time.NewTicker(60 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				g.ledger.Save()
				return
			case <-ticker.C:
				g.ledger.mu.Lock()
				g.ledger.pruneLocked()
				g.ledger.mu.Unlock()
				g.ledger.Save()
			}
		}
	}()
}

// recordIPUsage folds a finished request into the per-IP ledger. It runs after
// the response is written so the usage figures are final, and reads the egress
// attribution the anonymous lane stamped on the request meta rather than
// re-parsing the walk's legs.
func (g *Gateway) recordIPUsage(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
		if g.ledger == nil {
			return
		}
		meta := telemetry.MetaFromRequest(r)
		if meta == nil || meta.EgressIP == "" {
			return
		}
		g.ledger.Record(meta.EgressExit, meta.EgressIP, meta.Model, meta.Usage)
	})
}
