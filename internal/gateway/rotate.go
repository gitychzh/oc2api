package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"opencode2api/internal/config"
	"opencode2api/internal/telemetry"
)

// Egress IP rotation.
//
// The free tier meters a daily allowance per egress IP, and the allowance is
// small enough that a few dozen agent turns exhaust it. The cure is a new IP:
// the bucket the upstream charges is the source address, so a redial gives the
// exit a fresh allowance without touching anything else.
//
// This file is the controller half. Each configured exit may name an
// egress-agent (see AGENTS.md), a small daemon sitting next to the uplink that
// owns two duties: it is the CONNECT proxy this gateway dials through, and it
// exposes /healthz (the IP it currently leaves from) and /rotate (reboot the
// ONT to get a new one). The agent is what talks to the router, so no router
// credential ever reaches this process — that is why the split exists.
//
// Three rules shape everything below, and each came from a live incident
// recorded in the sibling project:
//
//  1. A 429 is not proof of exhaustion. Four independent gates answer 429 with
//     an identical body and only one of them (the real per-IP allowance) is
//     cured by a new IP. Rotating on every 429 rebooted three buckets 32/20/13
//     times in one day while every request kept failing, and each reboot tore
//     down the very tunnel being measured. So rotation is driven by a call
//     budget and by the hard-429 shape, never by a bare 429.
//  2. A transport failure never rotates. A flaky uplink looks nothing like a
//     burned allowance, and demotion (pool.go) already handles it.
//  3. A rotation that comes back with the same IP is a failure, not a
//     success. The ISP sometimes re-issues the address it just dropped, and
//     recording that as success leaves the bucket cordoned for the rest of the
//     day with nobody looking at it.

// rotateTimeoutDefault bounds one rotation when the configuration is silent:
// a router reboot is ~80s and the ISP's redial another ~40s, so anything
// shorter declares failures on rotations that were about to succeed.
const rotateTimeoutDefault = 180 * time.Second

// rotateMinIntervalDefault is the floor between two rotations of the same
// exit. A real daily allowance only needs one reset, so half an hour is
// generous; the incident that set it rotated three exits 32/20/13 times in a
// day while every request kept failing.
const rotateMinIntervalDefault = 30 * time.Minute

// rotationTarget is one exit that can be told to renew its IP.
type rotationTarget struct {
	// name is the exit's name, taken from the proxy URL's userinfo when it
	// carries one and otherwise from the agent URL's host. It only has to be
	// stable within one process.
	name string
	// proxy is the transport this target renews. Rotation marks the matching
	// transport, so the pool and the controller always agree on which exit
	// changed.
	proxy *proxyTransport
	// agentURL is the egress-agent's base URL (no trailing slash).
	agentURL string
	// agentAuth is the pre-encoded Basic credential for the agent's control
	// endpoints, or empty when the agent has no shared secret.
	agentAuth string
	// requestBudget is how many calls this exit may answer in a UTC day before
	// a rotation starts. It is the primary trigger.
	requestBudget int64
	// tokenBudget is the legacy token-spend trigger. Zero disables it.
	tokenBudget int64
}

// burstWindow is how close two hard 429s from different exits must be to count
// as one event. Ten seconds: a shared-pool burst answers every concurrent leg
// inside one request round, while two independent per-IP allowances running dry
// on different carriers cannot align that closely by chance.
const burstWindow = 10 * time.Second

// burstGrace is the pause between deciding to rotate an exit and actually
// telling its agent to reboot, so a second exit has time to report the same
// verdict.
//
// Without it the first exit of a burst always reboots: the exits are tried one
// after another inside a single request, so by the time the second leg is
// answered the first reboot is already on its way. Four seconds is long enough
// for the rest of one walk (the observed burst answered every leg inside a
// handful of seconds) and short enough that a real exhaustion loses nothing.
const burstGrace = 4 * time.Second

// recycledRetryMax bounds the immediate redials allowed after a rotation lands
// on an address already spent today. Three gives the ISP three more chances to
// hand back a fresh one; beyond that the ordinary floor applies and the exit
// waits like any other failed rotation.
const recycledRetryMax = 3

// burstDeferMax bounds how many times in a row one exit may stand down for a
// suspected shared-pool burst.
//
// The burst hypothesis is usually right, but it is also unfalsifiable: two
// exits that are both genuinely out of allowance, and that happen to be tried
// within ten seconds of each other every time, see each other as a burst for
// ever and neither ever redials. That failure mode is a total outage, so the
// deference must run out. After three stand-downs with no successful request
// in between, the next hard verdict rotates regardless.
const burstDeferMax = 3

// rotationState is the per-exit bookkeeping that must survive across requests.
type rotationState struct {
	// windowStart is the UTC-day window these counters belong to, as a Unix
	// timestamp at the window's start.
	windowStart int64
	tokens      int64
	requests    int64
	// triggered is set when a rotation was requested in this window, so the
	// budget cannot fire repeatedly while one is in flight or after it failed
	// in a way that should wait for the next window.
	triggered bool
	// rotating is true while a rotation is running, so two requests cannot
	// reboot the same router.
	rotating bool
	// recycledStreak counts consecutive rotations that came back on an address
	// already spent today. It is what lets the min-interval floor be waived for
	// a bounded number of redials (see reserve).
	recycledStreak int
	// burstDeferrals counts consecutive hard verdicts this exit stood down for
	// on suspicion of a shared-pool burst, with no success in between. It
	// bounds that deference so two genuinely exhausted exits cannot deadlock
	// into never rotating (see burstDeferMax).
	burstDeferrals int
	// lastBurstDeferAt is when that counter last moved, so a single burst —
	// which answers many concurrent requests on one exit — advances the
	// counter once rather than once per request.
	lastBurstDeferAt time.Time
	// lastHardAt is when this exit last reported a hard 429 that justified a
	// rotation. Two exits stamping it inside burstWindow is the shared-pool
	// burst, which must not reboot routers.
	lastHardAt time.Time
	// lastResult and lastAt record the outcome for the admin view.
	lastResult string
	lastAt     time.Time
	lastIP     string
	rotations  int
}

// rotator renews egress IPs. It is safe for concurrent use; each exit rotates
// at most once at a time.
type rotator struct {
	targets map[string]*rotationTarget
	// mu guards state and the snapshot write.
	mu    sync.Mutex
	state map[string]*rotationState
	// http is the control-plane client. It never goes through the proxy pool:
	// the agent lives on the tailnet, and routing its own control call through
	// a bucket that is mid-reboot is how a rotation gets stuck.
	http *http.Client
	// now is swappable so the window logic can be exercised deterministically.
	now func() time.Time
	// snapshotPath, when set, persists the counters so a restart does not
	// forget that today's budget is already spent.
	snapshotPath string
	// ledger is the per-IP usage ledger, consulted after a rotation to tell
	// whether the address the ISP handed back has already been spent today.
	// Nil when the ledger is disabled, which only costs the post-rotation
	// check, never the rotation itself.
	ledger *ipLedger
	logf   func(event string, args ...any)
}

// newRotator builds the rotator for the targets the configuration named.
// Returns nil when nothing is rotatable, which callers treat as "rotation is
// off" rather than as an error.
func newRotator(targets []*rotationTarget, snapshotPath string, logf func(string, ...any)) *rotator {
	if len(targets) == 0 {
		return nil
	}
	r := &rotator{
		targets:      make(map[string]*rotationTarget, len(targets)),
		state:        make(map[string]*rotationState, len(targets)),
		http:         &http.Client{Timeout: 30 * time.Second},
		now:          time.Now,
		snapshotPath: snapshotPath,
		logf:         logf,
	}
	for _, target := range targets {
		if target == nil || target.agentURL == "" {
			continue
		}
		r.targets[target.name] = target
		r.state[target.name] = &rotationState{}
	}
	if len(r.targets) == 0 {
		return nil
	}
	r.load()
	return r
}

// windowStartOf returns the start of the UTC day containing t. The upstream
// resets its allowance at UTC midnight, so this is the only window that
// matters; using local midnight would split a quota day in half.
func windowStartOf(t time.Time) int64 {
	utc := t.UTC()
	return time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC).Unix()
}

// roll advances the state to the window containing now, clearing the counters
// when the window moved. Callers must hold mu.
func (r *rotator) roll(name string, now time.Time) *rotationState {
	st := r.state[name]
	if st == nil {
		st = &rotationState{}
		r.state[name] = st
	}
	if start := windowStartOf(now); st.windowStart != start {
		st.windowStart = start
		st.tokens = 0
		st.requests = 0
		st.triggered = false
		// A streak counts redials against addresses spent TODAY, so the day
		// boundary retires it too.
		st.recycledStreak = 0
		// lastResult, lastAt and rotations deliberately survive the roll: they
		// are history, not budget.
	}
	return st
}

// noteOutcome folds one completed request into the exit's counters and reports
// whether that completion crossed the budget.
//
// The budget is counted in CALLS, not in tokens. Measured over the 24 hours of
// 2026-11-30, every one of 23 burned exits answered between 36 and 54 calls
// before the wall — a spread far narrower than their billed token totals, which
// differed by 23.5x over the same span. Calls are what the upstream is counting.
//
// The original trigger was a token budget, and it never fired once in that day:
// the gateway's estimate is roughly a quarter of what the vendor bills, so a
// 4M-token budget needed ~176 calls on an exit that dies at ~40. The result was
// that every rotation was reactive — the allowance was already gone, and the
// traffic that discovered it had already failed. Firing at 80% of the measured
// floor (see config.DefaultEgressRequestBudget) is the only version that
// retires an exit while it can still answer.
func (r *rotator) noteOutcome(name string, tokens int64) (trigger bool, budget int64, spent int64, requests int64) {
	if r == nil {
		return false, 0, 0, 0
	}
	target := r.targets[name]
	if target == nil || (target.requestBudget <= 0 && target.tokenBudget <= 0) {
		return false, 0, 0, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	st := r.roll(name, now)
	st.requests++
	if tokens > 0 {
		st.tokens += tokens
	}
	// budget is reported in the unit that fired, so the log line says which
	// threshold was crossed rather than a number in the wrong unit.
	budget = target.requestBudget
	spent = st.tokens
	// A success is the proof a burst was over, so the deference resets here and
	// only here — not on finish(), which also runs for failed rotations.
	st.burstDeferrals = 0
	if st.triggered || st.rotating {
		return false, budget, spent, st.requests
	}
	if target.requestBudget > 0 && st.requests >= target.requestBudget {
		st.triggered = true
		return true, target.requestBudget, spent, st.requests
	}
	if target.tokenBudget > 0 && st.tokens >= target.tokenBudget {
		st.triggered = true
		return true, target.tokenBudget, spent, st.requests
	}
	return false, budget, spent, st.requests
}

// noteHardQuota classifies one exit's 429 and reports whether it should rotate.
//
// The discriminator is the Retry-After shape. A missing header or one pointing
// more than an hour out is the per-IP daily verdict; anything shorter is a
// burst throttle that clears on its own, and rebooting for it only makes the
// outage longer. That classification is the whole reason this function exists
// instead of rotating on any 429.
//
// Simultaneity decides the rest. When a second exit answers a hard 429 inside
// burstWindow, the two "per-IP" verdicts are one shared-pool event: independent
// allowances on different carriers do not run dry in the same ten seconds, and
// a router reboot is the one response that costs minutes and cures nothing.
// docs/PROTOCOL_FACTS.md §8.3 states the rule; this is where it is enforced.
// The verdict is reported for the later exit and the caller goes quiet on it.
func (r *rotator) noteHardQuota(name string, retryAfter time.Duration, hasRetryAfter bool) (trigger bool, reason string, spent int64, requests int64) {
	if r == nil {
		return false, "", 0, 0
	}
	if r.targets[name] == nil {
		return false, "", 0, 0
	}
	hard := !hasRetryAfter || retryAfter > time.Hour
	if !hard {
		return false, "", 0, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	st := r.roll(name, now)
	if st.triggered || st.rotating {
		return false, "", 0, 0
	}
	// The spend at the verdict is the allowance that IP actually burned: a
	// wall event that reports it makes the next one's estimate a comparison
	// instead of a guess.
	spent = st.tokens
	requests = st.requests

	// Stamp before deciding: an exit that defers to a burst is still evidence
	// of the burst for whichever exit has not rebooted yet.
	peer := r.concurrentVerdictLocked(name, now)
	st.lastHardAt = now

	if peer != "" && r.deferBurstLocked(st, now) {
		return false, fmt.Sprintf("shared-pool burst: %s hit the hard 429 verdict within %s (%d/%d stand-downs)", peer, burstWindow, st.burstDeferrals, burstDeferMax), spent, requests
	}
	st.triggered = true
	if hasRetryAfter {
		return true, fmt.Sprintf("hard 429 (Retry-After %s)", retryAfter.Round(time.Second)), spent, requests
	}
	return true, "hard 429 (no Retry-After)", spent, requests
}

// deferBurstLocked records one stand-down for a suspected shared-pool burst and
// reports whether this verdict should still be deferred. Callers hold mu.
//
// Do not rotate, and do not cordon: a burst clears on its own, so the exit
// stays available and its next success resumes the budget. But the deference is
// bounded — two exits that are really out of allowance and always happen to be
// tried inside the same ten seconds would read each other as a burst for ever:
// every request failing and no router ever redialled. burstDeferMax is what
// turns that mutual stand-off back into a rotation. A success resets the count
// (noteOutcome), because it is the proof the burst was over.
//
// The counter moves at most once per window, not once per request: a burst
// answers many concurrent requests on one exit, and counting each of them would
// spend the whole allowance inside a single burst and reboot exactly the routers
// the rule exists to protect.
func (r *rotator) deferBurstLocked(st *rotationState, now time.Time) bool {
	if st.burstDeferrals >= burstDeferMax {
		return false
	}
	if st.lastBurstDeferAt.IsZero() || now.Sub(st.lastBurstDeferAt) >= burstWindow {
		st.burstDeferrals++
		st.lastBurstDeferAt = now
	}
	return true
}

// abandonForBurst re-checks for a concurrent verdict after burstGrace. It is
// the point where §8.3 can still save the reboot: the request that triggered
// this rotation has moved on to the next exit, and if that exit also hit the
// verdict, what is being measured is the shared pool, not this exit's
// allowance.
//
// A peer's verdict counts whether it is rotating or not: the second exit of a
// burst declines to rotate (noteHardQuota reports the burst instead), so its
// only trace is the stamp — and that stamp is precisely what must stop the
// first exit's reboot as well, or the burst reboots one router per walk.
//
// The check is deliberately conservative. A genuine exhaustion on one exit and
// an unrelated verdict on another inside ten seconds is read as a burst, which
// costs one rotation cycle; the cost of the opposite error is a router reboot
// that cures nothing and tears down the tunnels the burst has to clear through.
func (r *rotator) abandonForBurst(name string) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.state[name] == nil {
		return false
	}
	cutoff := r.now().Add(-burstWindow)
	for other, target := range r.targets {
		if other == name || target == nil {
			continue
		}
		peer := r.state[other]
		if peer == nil || peer.lastHardAt.IsZero() || peer.lastHardAt.Before(cutoff) {
			continue
		}
		return true
	}
	return false
}

// concurrentVerdictLocked returns the name of another exit that reported a hard
// 429 within burstWindow, or "" when this is the only one. Callers hold mu.
//
// Every hard verdict stamps lastHardAt, including one that defers to a burst —
// that is what makes the third and fourth carrier of a burst see the first two,
// instead of each one comparing against an empty field.
func (r *rotator) concurrentVerdictLocked(name string, now time.Time) string {
	for other, target := range r.targets {
		if other == name || target == nil {
			continue
		}
		st := r.state[other]
		if st == nil || st.lastHardAt.IsZero() {
			continue
		}
		if now.Sub(st.lastHardAt) < burstWindow {
			return other
		}
	}
	return ""
}

// clearTrigger releases the trigger flag left behind when startRotation's
// min-interval floor vetoes a rotation.
//
// noteHardQuota and noteOutcome set triggered before startRotation runs, but
// reserve() can veto the rotation because the exit rotated less than
// rotateMinInterval ago. Without this release the flag stays set with no
// rotation in flight: noteHardQuota early-returns on triggered, the budget
// path is gated on it too, and only finish() (which requires a rotation to
// have run) or the UTC-day roll can clear it. The exit is then cordoned for
// the rest of the window — every later 429 on a rotatable IP is silently
// dropped and the router never reboots again until midnight.
func (r *rotator) clearTrigger(name string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.roll(name, r.now())
	st.triggered = false
}

// begin marks a rotation as running. Returns false when one already is.
func (r *rotator) begin(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.roll(name, r.now())
	if st.rotating {
		return false
	}
	st.rotating = true
	return true
}

// finish records a rotation's outcome and clears the running flag.
func (r *rotator) finish(name, detail, newIP string, ok bool) {
	r.mu.Lock()
	st := r.roll(name, r.now())
	st.rotating = false
	st.lastResult = detail
	st.lastAt = r.now()
	st.lastIP = newIP
	if ok {
		st.rotations++
		// A successful rotation means the exit now holds a fresh allowance, so
		// the budget restarts rather than staying spent for the rest of the day.
		st.tokens = 0
		st.requests = 0
		st.recycledStreak = 0
	}
	// Whether the rotation succeeded or failed, clear the triggered flag so the
	// exit can attempt rotation again on the next budget crossing or hard 429.
	// A failed rotation (unchanged IP, timeout, agent refusal) must not leave
	// the exit permanently cordoned — the rotateMinInterval floor in
	// startRotation already prevents a retry storm.
	st.triggered = false
	r.mu.Unlock()
	r.save()
}

// rotate reboots one exit's uplink and waits for the IP to actually change.
//
// It blocks for up to the configured timeout: the ONT takes ~80s to come back
// and the ISP another ~40s to redial. Callers run it in a goroutine so no
// client request waits on it.
func (r *rotator) rotate(name, trigger string, timeout time.Duration) {
	target := r.targets[name]
	if target == nil {
		return
	}
	if !r.begin(name) {
		return
	}
	defer func() {
		// Every path above ends in finish() or abort(), both of which clear the
		// flag; this is the backstop for an early return, since a stuck
		// `rotating` blocks the exit until the process restarts.
		r.mu.Lock()
		if r.state[name] != nil {
			r.state[name].rotating = false
		}
		r.mu.Unlock()
	}()
	started := time.Now()
	from, _ := r.probeIP(target)
	r.logf("exit_rotation_started", "exit", name, "trigger", trigger, "ip_from", from)

	// Give a burst the chance to identify itself before this reboot goes out
	// (§8.3). The reboot is what cannot be undone; the wait costs four
	// seconds on a path that was going to take minutes anyway.
	time.Sleep(burstGrace)
	if r.abandonForBurst(name) {
		// Counted as a stand-down too, or this entry point would be the way
		// two genuinely exhausted exits defer to each other for ever.
		r.mu.Lock()
		st := r.roll(name, r.now())
		standDown := r.deferBurstLocked(st, r.now())
		r.mu.Unlock()
		if standDown {
			r.abort(name, "cancelled: another exit hit the hard 429 verdict within seconds (shared-pool burst)")
			r.logf("exit_rotation_burst_cancelled", "exit", name, "trigger", trigger, "elapsed_s", time.Since(started).Seconds())
			return
		}
		// The deference ran out: rotate, and let §8.3's advice lose to the
		// evidence of a real outage.
	}

	ok, detail := r.requestRotate(target)
	if !ok && detail != "unreachable" {
		// A definite refusal is final. An unreachable agent is not: the reset
		// may already have gone out (the agent is often the first thing a
		// router reboot takes down), so fall through to polling either way.
		r.finish(name, "agent refused: "+detail, from, false)
		r.logf("exit_rotation_failed", "exit", name, "trigger", trigger, "detail", detail, "elapsed_s", time.Since(started).Seconds())
		return
	}

	to, changed := r.waitForIPChange(target, from, timeout)
	elapsed := time.Since(started)
	switch {
	case changed:
		// A changed address is necessary but not sufficient. The ISP hands
		// back addresses out of a small pool, so a rotation can land on one
		// this gateway already burned today — measured 19:09-21:28 on
		// 2026-11-30, 1 of 29 rotations did exactly that, and 17 of the 29
		// produced no successful request at all in the following half hour.
		// Judging success on "the string changed" cordons a dead exit as
		// fresh and stops looking at it.
		if spent, seen := r.recycledAddress(name, target, to); seen {
			// Recorded before finish() so reserve() can see the streak and
			// waive the floor for the next redial.
			r.noteRecycled(name)
			r.finish(name, fmt.Sprintf("exit ip %s -> %s, but that address already answered %d calls today", orUnknown(from), to, spent), to, false)
			r.logf("exit_rotation_recycled", "exit", name, "trigger", trigger, "ip_from", from, "ip_to", to, "requests_on_ip", spent, "elapsed_s", elapsed.Seconds())
			return
		}
		r.finish(name, fmt.Sprintf("exit ip %s -> %s", orUnknown(from), to), to, true)
		r.liftCordon(target.proxy)
		r.logf("exit_rotation_succeeded", "exit", name, "trigger", trigger, "ip_from", from, "ip_to", to, "elapsed_s", elapsed.Seconds())
	case to != "":
		// The uplink came back on the same address. That is a failed rotation:
		// the allowance did not reset, so the exit must stay cordoned.
		r.finish(name, fmt.Sprintf("exit ip unchanged (%s)", to), to, false)
		r.logf("exit_rotation_unchanged", "exit", name, "trigger", trigger, "ip", to, "elapsed_s", elapsed.Seconds())
	default:
		r.finish(name, fmt.Sprintf("exit did not come back within %s", timeout), from, false)
		r.logf("exit_rotation_timeout", "exit", name, "trigger", trigger, "ip_from", from, "elapsed_s", elapsed.Seconds())
	}
}

// abort releases a rotation that was decided against, without recording it as
// an attempt: the router was never touched, so it must not spend the exit's
// min-interval floor (lastAt drives reserve) nor add to its rotation count.
// lastResult still explains the state to whoever reads the admin view.
func (r *rotator) abort(name, detail string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	st := r.roll(name, r.now())
	st.rotating = false
	st.triggered = false
	st.lastResult = detail
	r.mu.Unlock()
}

// noteRecycled records one rotation that landed on an already-spent address.
func (r *rotator) noteRecycled(name string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if st := r.roll(name, r.now()); st != nil {
		st.recycledStreak++
	}
}

// recycledAddress reports how many calls the address a rotation just landed on
// has already answered today, and whether that is enough to call it spent.
//
// "Enough" is the same budget that retires an exit, because the upstream
// charges the address, not the exit: an address holding 30 calls has the same
// handful left as the exit that just left it, no matter which router is behind
// it now. The ledger is the only thing that knows this — the rotator's own
// counters were just reset by the rotation.
func (r *rotator) recycledAddress(name string, target *rotationTarget, ip string) (int, bool) {
	if r == nil || r.ledger == nil || ip == "" {
		return 0, false
	}
	spent, seen := r.ledger.spentToday(ip)
	if !seen {
		return 0, false
	}
	budget := target.requestBudget
	if budget <= 0 {
		budget = int64(config.DefaultEgressRequestBudget)
	}
	if int64(spent) < budget {
		return spent, false
	}
	return spent, true
}

// liftCordon clears the free-tier IP verdict on a transport whose address has
// just changed. The verdict was about the old address, so it cannot still hold
// — that is the one thing besides expiry that may lift a cordon.
func (r *rotator) liftCordon(proxy *proxyTransport) {
	if proxy == nil {
		return
	}
	proxy.blockedUntil.Store(0)
	proxy.clearDemotion()
}

// requestRotate asks the agent to reboot. detail is "unreachable" for a
// transport-level failure, which the caller treats as "keep polling" rather
// than as a refusal.
func (r *rotator) requestRotate(target *rotationTarget) (bool, string) {
	body := strings.NewReader(`{"wait":false}`)
	req, err := http.NewRequest(http.MethodPost, target.agentURL+"/rotate", body)
	if err != nil {
		return false, err.Error()
	}
	req.Header.Set("Content-Type", "application/json")
	if target.agentAuth != "" {
		req.Header.Set("Authorization", target.agentAuth)
	}
	resp, err := r.http.Do(req)
	if err != nil {
		return false, "unreachable"
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var payload struct {
		OK      bool   `json:"ok"`
		Detail  string `json:"detail"`
		Results []struct {
			OK     bool   `json:"ok"`
			Detail string `json:"detail"`
		} `json:"results"`
	}
	_ = json.Unmarshal(raw, &payload)
	detail := payload.Detail
	if detail == "" && len(payload.Results) > 0 {
		detail = payload.Results[0].Detail
	}
	if detail == "" {
		detail = fmt.Sprintf("status %d", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK || !payload.OK {
		return false, detail
	}
	return true, detail
}

// waitForIPChange polls the agent until it reports an address different from
// from, or the deadline passes. It returns the last address seen and whether
// it differs.
func (r *rotator) waitForIPChange(target *rotationTarget, from string, timeout time.Duration) (string, bool) {
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		time.Sleep(5 * time.Second)
		ip, ready := r.probeIP(target)
		if !ready || ip == "" {
			// Mid-reboot the agent has no egress IP yet. Keep waiting.
			continue
		}
		last = ip
		if ip != from {
			return ip, true
		}
	}
	return last, false
}

// probeIP reads the agent's current egress IP. ready is false when the agent
// reports it has no working uplink right now.
func (r *rotator) probeIP(target *rotationTarget) (string, bool) {
	req, err := http.NewRequest(http.MethodGet, target.agentURL+"/healthz", nil)
	if err != nil {
		return "", false
	}
	if target.agentAuth != "" {
		req.Header.Set("Authorization", target.agentAuth)
	}
	resp, err := r.http.Do(req)
	if err != nil {
		return "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", false
	}
	var payload struct {
		Ready    bool   `json:"ready"`
		EgressIP string `json:"egress_ip"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<10)).Decode(&payload); err != nil {
		return "", false
	}
	return payload.EgressIP, payload.Ready
}

// snapshot is the admin/telemetry view of every rotatable exit.
func (r *rotator) snapshot() []map[string]any {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	names := make([]string, 0, len(r.targets))
	for name := range r.targets {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]map[string]any, 0, len(names))
	for _, name := range names {
		st := r.roll(name, now)
		target := r.targets[name]
		out = append(out, map[string]any{
			"exit":           name,
			"agent":          configRedactURL(target.agentURL),
			"request_budget": target.requestBudget,
			"requests":       st.requests,
			"token_budget":   target.tokenBudget,
			"tokens_used":    st.tokens,
			"triggered":      st.triggered,
			"rotating":       st.rotating,
			"rotations":      st.rotations,
			"last_result":    st.lastResult,
			"last_ip":        st.lastIP,
			"last_at":        formatMaybeTime(st.lastAt),
			"window_start":   time.Unix(st.windowStart, 0).UTC().Format(time.RFC3339),
		})
	}
	return out
}

// rotationSnapshot is the persisted shape. It carries counters and outcomes,
// never message content or credentials.
type rotationSnapshot struct {
	Version int                        `json:"version"`
	SavedAt string                     `json:"saved_at"`
	Buckets map[string]rotationPersist `json:"buckets"`
}

type rotationPersist struct {
	WindowStart int64 `json:"window_start"`
	Tokens      int64 `json:"tokens"`
	Requests    int64 `json:"requests"`
	Triggered   bool  `json:"triggered"`
	Rotations   int   `json:"rotations"`
	// RecycledStreak lets a restart mid-streak still redial a spent address
	// promptly instead of waiting out the half-hour floor for a rotation that
	// never actually happened.
	RecycledStreak int    `json:"recycled_streak,omitempty"`
	LastResult     string `json:"last_result"`
	LastIP         string `json:"last_ip"`
	LastAt         string `json:"last_at"`
}

// save persists the counters so a restart does not re-spend a budget that is
// already gone. Failures are logged and ignored: losing the snapshot costs at
// most one extra rotation, while refusing to serve because a state file is
// unwritable would cost the whole service.
func (r *rotator) save() {
	if r == nil || r.snapshotPath == "" {
		return
	}
	r.mu.Lock()
	snapshot := rotationSnapshot{
		Version: 1,
		SavedAt: r.now().UTC().Format(time.RFC3339),
		Buckets: make(map[string]rotationPersist, len(r.state)),
	}
	for name, st := range r.state {
		snapshot.Buckets[name] = rotationPersist{
			WindowStart:    st.windowStart,
			Tokens:         st.tokens,
			Requests:       st.requests,
			Triggered:      st.triggered,
			Rotations:      st.rotations,
			RecycledStreak: st.recycledStreak,
			LastResult:     st.lastResult,
			LastIP:         st.lastIP,
			LastAt:         formatMaybeTime(st.lastAt),
		}
	}
	r.mu.Unlock()
	encoded, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return
	}
	// Rotation state failing to persist costs one exit a re-derived day —
	// never the request path — so the error is intentionally dropped and
	// the running rotation continues.
	_ = writeFileAtomic(r.snapshotPath, encoded)
}

// load restores a snapshot. A stale window is ignored wholesale, because its
// budget belonged to a day that has already reset upstream.
func (r *rotator) load() {
	if r.snapshotPath == "" {
		return
	}
	raw, err := readFileIfExists(r.snapshotPath)
	if err != nil || len(raw) == 0 {
		return
	}
	var snapshot rotationSnapshot
	if err := json.Unmarshal(bytes.TrimSpace(raw), &snapshot); err != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	start := windowStartOf(now)
	for name, persisted := range snapshot.Buckets {
		st := r.state[name]
		if st == nil {
			continue
		}
		*st = rotationState{
			windowStart:    persisted.WindowStart,
			rotations:      persisted.Rotations,
			recycledStreak: persisted.RecycledStreak,
			lastResult:     persisted.LastResult,
			lastIP:         persisted.LastIP,
		}
		if at, err := time.Parse(time.RFC3339, persisted.LastAt); err == nil {
			st.lastAt = at
		}
		if persisted.WindowStart != start {
			// Yesterday's budget: keep only the history.
			st.tokens = 0
			st.requests = 0
			st.triggered = false
			st.windowStart = start
			continue
		}
		st.tokens = persisted.Tokens
		st.requests = persisted.Requests
		// A trigger is a REQUEST to rotate, not state. It is set by
		// noteHardQuota/noteOutcome and cleared by finish() once the rotation
		// it asked for has run — or by the UTC-day roll. Restoring it across a
		// restart cordons the exit with no rotation in flight: noteHardQuota
		// early-returns on triggered, the budget path is gated on it too, and
		// finish() (the only other clearer) needs a rotation that can no
		// longer start because triggered blocks it. The exit then silently
		// drops every 429 until midnight, and the only trace is a missing
		// log line. A snapshot written while a rotation was mid-flight
		// (the process was killed between trigger and finish) reproduces this
		// exactly, and a deploy makes it routine. Clearing here costs
		// nothing: the next 429 on the exit re-raises the trigger within one
		// request, now against a live process that can act on it.
		st.triggered = false
	}
}

// telemetryMetaFromContext is telemetry.MetaFromContext under a shorter name,
// so the rotation policy reads without a package qualifier on every line.
func telemetryMetaFromContext(ctx context.Context) *telemetry.RequestMeta {
	return telemetry.MetaFromContext(ctx)
}

// nameForTransport returns the rotation name of the exit that uses proxy, or
// "" when that exit is not rotatable.
func (r *rotator) nameForTransport(proxy *proxyTransport) string {
	if r == nil || proxy == nil {
		return ""
	}
	for name, target := range r.targets {
		if target.proxy == proxy {
			return name
		}
	}
	return ""
}

// reserve claims the right to rotate name now, enforcing the floor between
// two rotations of the same exit.
//
// The floor is not politeness. A 429 arrives on many concurrent requests at
// once, and without it each one reboots the router: three exits rotated
// 32/20/13 times in a single day in the sibling project while every request
// kept failing, and each reboot tore down the tunnel being measured. A real
// daily allowance needs one reset, so a floor of half an hour costs nothing
// and prevents the storm.
func (r *rotator) reserve(name string, minInterval time.Duration) bool {
	if r == nil || r.targets[name] == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := r.roll(name, r.now())
	if st.rotating {
		return false
	}
	if minInterval > 0 && !st.lastAt.IsZero() && r.now().Sub(st.lastAt) < minInterval {
		// Landing on an address this gateway already burned today is not a
		// rotation that needs a cooling-off period — it is a rotation that
		// did not happen, and waiting half an hour to try again means half an
		// hour of one fewer exit. A small bounded streak of immediate retries
		// is what lets the controller keep redialling until the ISP hands
		// back an address with allowance left; the bound is what keeps a pool
		// with no fresh address from becoming a reboot storm.
		if st.recycledStreak > 0 && st.recycledStreak < recycledRetryMax {
			return true
		}
		return false
	}
	return true
}

// IPForExit returns the egress IP the exit last reported, or "" when the
// rotator does not track it: no rotation has happened yet, or rotation is off
// for that exit (a direct lane). It is the attribution source for the request
// log and the per-IP ledger, which must not parse the walk's legs to learn
// where a request left from.
func (r *rotator) IPForExit(name string) string {
	if r == nil || name == "" {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if st := r.state[name]; st != nil {
		return st.lastIP
	}
	return ""
}

// noteEgressSpend folds a completed anonymous request into its exit's counters
// and rotates when the call budget is crossed.
//
// The token figure is carried along for the log line and for the legacy token
// trigger only. It is an estimate (see estimatePromptTokens): the free tier
// returns no usage on streams, and the allowance is not metered in tokens at
// all, so it is never the reason a rotation starts on its own.
func (g *Gateway) noteEgressSpend(ctx context.Context, node *anonymousNode, resp *http.Response) {
	if g == nil || g.rotator == nil || node == nil || node.proxy == nil {
		return
	}
	name := g.rotator.nameForTransport(node.proxy)
	if name == "" {
		return
	}
	meta := telemetryMetaFromContext(ctx)
	tokens := int64(0)
	if meta != nil {
		tokens = int64(meta.EstimatedPromptTokens)
	}
	trigger, budget, spent, requests := g.rotator.noteOutcome(name, tokens)
	if !trigger {
		return
	}
	g.logger.Info("egress call budget crossed; rotating this exit before the allowance runs out",
		"component", "rotation", "event", "exit_rotation_budget",
		"exit", name, "requests", requests, "budget", budget, "tokens_estimated", spent)
	g.startRotation(name, fmt.Sprintf("call budget (%d/%d)", requests, budget))
}

// noteEgressAttribution stamps on the request meta which exit served it and the
// egress IP that exit currently leaves from. The daily allowance is charged to
// the source address, so this pair — recorded once, at the attempt that actually
// answered — is what the request log's egress fields and the per-IP ledger
// read, instead of re-deriving an attribution from the walk's legs.
func (g *Gateway) noteEgressAttribution(ctx context.Context, node *anonymousNode) {
	if g == nil || node == nil || node.proxy == nil {
		return
	}
	name := g.rotator.nameForTransport(node.proxy)
	if name == "" {
		return
	}
	meta := telemetryMetaFromContext(ctx)
	if meta == nil {
		return
	}
	meta.EgressExit = name
	meta.EgressIP = g.rotator.IPForExit(name)
}

// noteEgressQuota rotates an exit when a 429 carries the per-IP daily verdict.
//
// The classification is the point: a 429 with a short Retry-After is a burst
// throttle that clears on its own, and rebooting the router for it only makes
// the outage longer. Only a missing header or one pointing more than an hour
// out is the daily verdict a new IP actually cures.
func (g *Gateway) noteEgressQuota(node *anonymousNode, resp *http.Response, err error) {
	if g == nil || g.rotator == nil || node == nil || node.proxy == nil {
		return
	}
	if err != nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		return
	}
	name := g.rotator.nameForTransport(node.proxy)
	if name == "" {
		return
	}
	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"))
	hasRetryAfter := strings.TrimSpace(resp.Header.Get("Retry-After")) != ""
	trigger, reason, spent, requests := g.rotator.noteHardQuota(name, retryAfter, hasRetryAfter)
	if !trigger {
		if strings.HasPrefix(reason, "shared-pool burst") {
			// §8.3: two carriers exhausting an independent per-IP allowance in
			// the same ten seconds is not two allowances; it is one shared
			// pool throttling. Rebooting would tear down the tunnels that have
			// to be up for the burst to clear, so the exits stay as they are
			// and the pool's own cooldown rides it out.
			g.logger.Warn("429 on two exits within seconds; treating as a shared-pool burst, not rotating",
				"component", "rotation", "event", "exit_rotation_burst",
				"exit", name, "reason", reason, "requests", requests)
		}
		return
	}
	g.logger.Warn("egress hit the per-IP daily verdict; rotating this exit",
		"component", "rotation", "event", "exit_rotation_quota",
		"exit", name, "reason", reason, "tokens_used", spent, "requests", requests)
	g.startRotation(name, reason)
}

// startRotation runs one rotation in the background. A client request must
// never wait on a router reboot: the reboot takes minutes, and the request
// that discovered the burned allowance can be answered by another exit.
func (g *Gateway) startRotation(name, trigger string) {
	if g == nil || g.rotator == nil || name == "" {
		return
	}
	// The floor between rotations is checked here rather than inside the
	// goroutine so a burst of 429s from concurrent requests starts one reboot.
	if !g.rotator.reserve(name, g.rotateMinInterval) {
		// The floor vetoed this rotation, but the caller already set the
		// trigger flag (noteHardQuota / noteOutcome). Release it, or the exit
		// stays cordoned until the UTC window rolls: no later 429 or budget
		// crossing can rotate it again even after the floor expires. The
		// rotation itself stays floored — reserve is still the only path to
		// begin() — so this cannot become a reboot storm.
		g.rotator.clearTrigger(name)
		return
	}
	timeout := g.rotateTimeout
	if timeout <= 0 {
		timeout = rotateTimeoutDefault
	}
	go g.rotator.rotate(name, trigger, timeout)
}

// rotationTargetsFromTransports pairs each transport with the agent that owns
// it. The mapping lives in the proxy URL itself: an exit that can be rotated
// is written as
//
//	http://user:pass@100.109.109.108:10002
//
// and the controller finds the agent by looking the exit's address up in
// cfg.EgressAgents. Keeping the mapping in the proxy entry rather than in a
// parallel list means a typo in either half shows up as "this exit has no
// agent" instead of as a rotation that reboots the wrong router.
func rotationTargetsFromTransports(transports *proxyTransports, agents map[string]egressAgentSpec) []*rotationTarget {
	if transports == nil || len(agents) == 0 {
		return nil
	}
	targets := make([]*rotationTarget, 0, len(transports.items))
	for _, transport := range transports.items {
		clean, _ := configParseProxyEntry(transport.name)
		if clean == "direct" || clean == "" {
			continue
		}
		parsed, err := url.Parse(clean)
		if err != nil || parsed.Host == "" {
			continue
		}
		spec, ok := agents[parsed.Host]
		if !ok {
			// Also allow matching on the whole URL, which is what a person
			// reading config.json is most likely to write.
			spec, ok = agents[clean]
			if !ok {
				continue
			}
		}
		name := spec.Name
		if name == "" {
			name = parsed.Host
		}
		requestBudget := int64(spec.RequestBudget)
		if requestBudget <= 0 {
			requestBudget = config.DefaultEgressRequestBudget
		}
		targets = append(targets, &rotationTarget{
			name:          name,
			proxy:         transport,
			agentURL:      strings.TrimRight(spec.AgentURL, "/"),
			agentAuth:     basicAuthHeader(spec.Secret),
			requestBudget: requestBudget,
			tokenBudget:   spec.TokenBudget,
		})
	}
	return targets
}

// egressAgentSpec is one agent's address and shared secret, as configured.
type egressAgentSpec struct {
	Name          string
	AgentURL      string
	Secret        string
	RequestBudget int
	TokenBudget   int64
}

// basicAuthHeader encodes a shared secret the way the agent's control
// endpoints expect it: Basic with the secret as both user and password.
func basicAuthHeader(secret string) string {
	if secret == "" {
		return ""
	}
	return "Basic " + base64Encode(secret+":"+secret)
}

func orUnknown(ip string) string {
	if ip == "" {
		return "unknown"
	}
	return ip
}

func formatMaybeTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
