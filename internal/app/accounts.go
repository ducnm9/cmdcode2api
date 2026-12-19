package app

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// defaultRateLimitCooldown is applied when a 429 carries no usable Retry-After.
const defaultRateLimitCooldown = time.Minute

// Account is one upstream Command Code credential plus its ephemeral health
// state. Durable request/token counters live in the UsageTracker keyed by ID;
// everything here resets on restart.
type Account struct {
	ID      string
	Name    string
	APIKey  string
	Enabled bool
	Errors  atomic.Int64

	mu               sync.Mutex
	lastError        string
	lastErrorAt      time.Time
	lastUsedAt       time.Time
	rateLimitedUntil time.Time
	authFailures     atomic.Int64
	pauseBelow       float64
	paused           bool
	lastRemaining    *float64
	zdr              string
}

func newAccount(name, apiKey string, enabled bool, pauseBelow float64) *Account {
	return &Account{
		ID:         accountID(apiKey),
		Name:       name,
		APIKey:     apiKey,
		Enabled:    enabled,
		pauseBelow: pauseBelow,
	}
}

// accountID derives a stable identifier from the key so stats survive renames
// and the raw key never has to appear in persisted data or URLs.
func accountID(apiKey string) string {
	sum := sha256.Sum256([]byte(apiKey))
	return "a" + hex.EncodeToString(sum[:4])
}

func (a *Account) MaskedKey() string {
	if len(a.APIKey) > 12 {
		return a.APIKey[:6] + "…" + a.APIKey[len(a.APIKey)-4:]
	}
	return strings.Repeat("*", len(a.APIKey))
}

func (a *Account) RateLimited(now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return now.Before(a.rateLimitedUntil)
}

// Paused reports whether the credit threshold currently parks this account.
// A paused account is skipped by the pool but keeps its configuration and
// history; it resumes automatically once the balance recovers.
func (a *Account) Paused() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.paused
}

// ZDRMode returns the per-account ZDR override: "inherit", "on", or "off".
func (a *Account) ZDRMode() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.zdr == "" {
		return ZDRInherit
	}
	return a.zdr
}

// SetZDRMode updates the per-account ZDR override ("inherit", "on", or "off").
func (a *Account) SetZDRMode(mode string) {
	norm, ok := normalizeZDRMode(mode)
	if !ok {
		norm = ZDRInherit
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if norm == ZDRInherit {
		a.zdr = ""
	} else {
		a.zdr = norm
	}
}

// PauseThreshold returns the configured remaining-credit floor, 0 when unset.
func (a *Account) PauseThreshold() float64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pauseBelow
}

// SetPauseThreshold changes the floor and re-evaluates the pause state against
// the last observed balance, so lowering it takes effect immediately.
func (a *Account) SetPauseThreshold(v float64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pauseBelow = v
	a.applyPauseLocked()
}

// ApplyQuotaThreshold re-evaluates the pause state from the latest remaining
// monthly balance. A nil balance means the value is unknown (no quota data
// yet) and leaves the current state untouched.
func (a *Account) ApplyQuotaThreshold(remaining *float64) {
	if remaining == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	value := *remaining
	a.lastRemaining = &value
	a.applyPauseLocked()
}

// applyPauseLocked parks the account when the balance is at or below the
// configured floor. The caller holds a.mu.
func (a *Account) applyPauseLocked() {
	if a.pauseBelow <= 0 || a.lastRemaining == nil {
		a.paused = false
		return
	}
	a.paused = *a.lastRemaining <= a.pauseBelow
}

func (a *Account) RecordSuccess() {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastUsedAt = now
	a.lastError = ""
	a.lastErrorAt = time.Time{}
	a.authFailures.Store(0)
}

func (a *Account) RecordFailure(err error) {
	now := time.Now()
	a.Errors.Add(1)

	a.mu.Lock()
	defer a.mu.Unlock()
	a.lastError = err.Error()
	a.lastErrorAt = now

	var upstreamErr *upstreamAPIError
	if errors.As(err, &upstreamErr) {
		switch {
		case upstreamErr.Status == http.StatusTooManyRequests:
			a.rateLimitedUntil = now.Add(parseRetryAfterCooldown(upstreamErr.RetryAfter, now))
		case upstreamErr.Status == http.StatusUnauthorized || upstreamErr.Status == http.StatusForbidden:
			a.authFailures.Add(1)
		}
	}
}

func parseRetryAfterCooldown(raw string, now time.Time) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return defaultRateLimitCooldown
	}
	if seconds, err := strconv.Atoi(raw); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	if retryAt, err := http.ParseTime(raw); err == nil && retryAt.After(now) {
		return retryAt.Sub(now)
	}
	return defaultRateLimitCooldown
}

// authErrorThreshold marks an account as suspect once this many consecutive
// 401/403 failures accumulate. The account stays enabled; the UI surfaces it.
const authErrorThreshold = 3

// AccountView is the JSON projection of an account for the admin API. It never
// contains the raw key.
type AccountView struct {
	ID                string     `json:"id"`
	Name              string     `json:"name"`
	KeyMasked         string     `json:"key_masked"`
	Enabled           bool       `json:"enabled"`
	RateLimited       bool       `json:"rate_limited"`
	Paused            bool       `json:"paused"`
	PauseBelowCredits float64    `json:"pause_below_credits"`
	ZDR               string     `json:"zdr"`
	Status            string     `json:"status"`
	Errors            int64      `json:"errors"`
	AuthFailures      int        `json:"auth_failures"`
	LastError         string     `json:"last_error,omitempty"`
	LastErrorAt       *time.Time `json:"last_error_at,omitempty"`
	LastUsedAt        *time.Time `json:"last_used_at,omitempty"`
	RateLimitedUntil  *time.Time `json:"rate_limited_until,omitempty"`
}

func (a *Account) View() AccountView {
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()

	view := AccountView{
		ID:                a.ID,
		Name:              a.Name,
		KeyMasked:         a.MaskedKey(),
		Enabled:           a.Enabled,
		Paused:            a.paused,
		PauseBelowCredits: a.pauseBelow,
		ZDR:               ZDRInherit,
		Errors:            a.Errors.Load(),
		AuthFailures:      int(a.authFailures.Load()),
	}
	if a.zdr != "" {
		view.ZDR = a.zdr
	}
	if a.lastError != "" {
		view.LastError = a.lastError
		lastErrorAt := a.lastErrorAt
		view.LastErrorAt = &lastErrorAt
	}
	if !a.lastUsedAt.IsZero() {
		lastUsedAt := a.lastUsedAt
		view.LastUsedAt = &lastUsedAt
	}
	if now.Before(a.rateLimitedUntil) {
		rateLimitedUntil := a.rateLimitedUntil
		view.RateLimitedUntil = &rateLimitedUntil
		view.RateLimited = true
	}
	switch {
	case !a.Enabled:
		view.Status = "disabled"
	case now.Before(a.rateLimitedUntil):
		view.Status = "rate_limited"
	case a.authFailures.Load() >= authErrorThreshold:
		view.Status = "auth_error"
	case a.paused:
		view.Status = "paused"
	default:
		view.Status = "ok"
	}
	return view
}

// AccountPool holds the configured upstream accounts and rotates between them.
type AccountPool struct {
	mu       sync.RWMutex
	accounts []*Account
	cursor   atomic.Uint64

	pinMu sync.Mutex
	pins  map[string]sessionPin // sessionID -> serving account; see Bind
}

func NewAccountPool(list []AccountConfig) *AccountPool {
	pool := &AccountPool{}
	for _, ac := range list {
		if strings.TrimSpace(ac.APIKey) == "" {
			continue
		}
		acct := newAccount(ac.Name, ac.APIKey, ac.IsEnabled(), ac.PauseBelowCredits)
		acct.SetZDRMode(ac.ZDR)
		pool.accounts = append(pool.accounts, acct)
	}
	return pool
}

// Acquire picks the next eligible account in round-robin order. Disabled,
// rate-limited and credit-paused accounts are skipped; nil means every enabled
// account is currently cooling down or parked below its threshold (or the pool
// is empty).
func (p *AccountPool) Acquire() *Account {
	now := time.Now()
	p.mu.RLock()
	defer p.mu.RUnlock()

	n := len(p.accounts)
	if n == 0 {
		return nil
	}
	start := int((p.cursor.Add(1) - 1) % uint64(n))
	for i := 0; i < n; i++ {
		a := p.accounts[(start+i)%n]
		if !a.Enabled || a.RateLimited(now) || a.Paused() || a.authFailures.Load() >= authErrorThreshold {
			continue
		}
		return a
	}
	return nil
}

// Session affinity keeps every turn of a conversation on the account that
// served it, so the account-scoped upstream prompt cache stays warm. Pins live
// in memory only: after a restart a conversation is placed again like a new
// one, which costs at most one cold cache.
const (
	sessionAffinityTTL = 6 * time.Hour
	sessionAffinityMax = 20000
	// loadBucket groups accounts whose quota use differs by less than this
	// fraction, so near-equal accounts share new conversations round-robin
	// instead of the marginally lighter one taking all of them until the
	// next quota refresh.
	loadBucket = 0.10
)

type sessionPin struct {
	accountID string
	seen      time.Time
}

// AcquireOrder returns all currently eligible accounts ordered for one request.
// A session pinned by Bind starts on its pinned account while that account is
// eligible. Otherwise (a new conversation, or its account is unavailable) the
// accounts are ordered by load, the fraction of quota already spent, lightest
// first, with equal loads rotating round-robin; a nil load orders purely
// round-robin. The remaining entries are the failover order.
func (p *AccountPool) AcquireOrder(sessionID string, load func(*Account) float64) []*Account {
	now := time.Now()
	p.mu.RLock()
	n := len(p.accounts)
	if n == 0 {
		p.mu.RUnlock()
		return nil
	}
	start := int((p.cursor.Add(1) - 1) % uint64(n))
	out := make([]*Account, 0, n)
	for i := 0; i < n; i++ {
		a := p.accounts[(start+i)%n]
		if !a.Enabled || a.RateLimited(now) || a.Paused() || a.authFailures.Load() >= authErrorThreshold {
			continue
		}
		out = append(out, a)
	}
	p.mu.RUnlock()

	if load != nil && len(out) > 1 {
		buckets := make(map[*Account]int, len(out))
		for _, a := range out {
			buckets[a] = int(load(a) / loadBucket)
		}
		sort.SliceStable(out, func(i, j int) bool { return buckets[out[i]] < buckets[out[j]] })
	}
	if pinned := p.pinnedAccount(sessionID, now); pinned != "" {
		for i, a := range out {
			if a.ID == pinned {
				copy(out[1:i+1], out[:i])
				out[0] = a
				break
			}
		}
	}
	return out
}

func (p *AccountPool) pinnedAccount(sessionID string, now time.Time) string {
	if sessionID == "" {
		return ""
	}
	p.pinMu.Lock()
	defer p.pinMu.Unlock()
	pin, ok := p.pins[sessionID]
	if !ok || now.Sub(pin.seen) > sessionAffinityTTL {
		return ""
	}
	return pin.accountID
}

// Bind pins sessionID to the account that just served it. Called after every
// successful request, so it also refreshes the pin's TTL and moves the pin
// when failover served the conversation from another account.
func (p *AccountPool) Bind(sessionID string, acct *Account) {
	if sessionID == "" || acct == nil {
		return
	}
	now := time.Now()
	p.pinMu.Lock()
	defer p.pinMu.Unlock()
	if p.pins == nil {
		p.pins = make(map[string]sessionPin)
	}
	if _, ok := p.pins[sessionID]; !ok && len(p.pins) >= sessionAffinityMax {
		p.prunePinsLocked(now)
	}
	p.pins[sessionID] = sessionPin{accountID: acct.ID, seen: now}
}

// prunePinsLocked drops expired pins, and the oldest half if that is not
// enough, so the table stays bounded under many short conversations.
func (p *AccountPool) prunePinsLocked(now time.Time) {
	for id, pin := range p.pins {
		if now.Sub(pin.seen) > sessionAffinityTTL {
			delete(p.pins, id)
		}
	}
	if len(p.pins) < sessionAffinityMax {
		return
	}
	seen := make([]time.Time, 0, len(p.pins))
	for _, pin := range p.pins {
		seen = append(seen, pin.seen)
	}
	sort.Slice(seen, func(i, j int) bool { return seen[i].Before(seen[j]) })
	cutoff := seen[len(seen)/2]
	for id, pin := range p.pins {
		if !pin.seen.After(cutoff) {
			delete(p.pins, id)
		}
	}
}

func (p *AccountPool) Len() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.accounts)
}

// List returns a snapshot of the pool's accounts for background jobs that
// iterate without holding the pool lock.
func (p *AccountPool) List() []*Account {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return append([]*Account(nil), p.accounts...)
}

func (p *AccountPool) EnabledCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	n := 0
	for _, a := range p.accounts {
		if a.Enabled {
			n++
		}
	}
	return n
}

// Primary returns the first enabled account, for callers that need a single
// representative key (e.g. the model catalog fetch).
func (p *AccountPool) Primary() *Account {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, a := range p.accounts {
		if a.Enabled {
			return a
		}
	}
	if len(p.accounts) > 0 {
		return p.accounts[0]
	}
	return nil
}

func (p *AccountPool) Get(id string) *Account {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, a := range p.accounts {
		if a.ID == id {
			return a
		}
	}
	return nil
}

var errDuplicateAccount = errors.New("an account with this key already exists")

func (p *AccountPool) Add(name, apiKey string, enabled bool) (*Account, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, fmt.Errorf("api_key is required")
	}
	if id := accountID(apiKey); p.Get(id) != nil {
		return nil, errDuplicateAccount
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	account := newAccount(name, apiKey, enabled, 0)
	p.accounts = append(p.accounts, account)
	return account, nil
}

func (p *AccountPool) Remove(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for i, a := range p.accounts {
		if a.ID == id {
			p.accounts = append(p.accounts[:i], p.accounts[i+1:]...)
			return true
		}
	}
	return false
}

func (p *AccountPool) SetEnabled(id string, enabled bool) bool {
	a := p.Get(id)
	if a == nil {
		return false
	}
	a.Enabled = enabled
	return true
}

// SetPauseBelowCredits updates one account's remaining-credit floor. Zero
// clears the guard and resumes the account immediately.
func (p *AccountPool) SetPauseBelowCredits(id string, v float64) bool {
	a := p.Get(id)
	if a == nil {
		return false
	}
	a.SetPauseThreshold(v)
	return true
}

// SetZDR updates one account's ZDR override ("inherit", "on", or "off").
func (p *AccountPool) SetZDR(id, mode string) bool {
	a := p.Get(id)
	if a == nil {
		return false
	}
	a.SetZDRMode(mode)
	return true
}

// PausedCount reports how many enabled accounts are parked below their
// credit threshold.
func (p *AccountPool) PausedCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	n := 0
	for _, a := range p.accounts {
		if a.Enabled && a.Paused() {
			n++
		}
	}
	return n
}

func (p *AccountPool) Rename(id, name string) bool {
	a := p.Get(id)
	if a == nil {
		return false
	}
	a.Name = name
	return true
}

// SetKey replaces an account's credential. Because IDs derive from the key,
// the account's ID changes too; the caller is responsible for migrating usage
// counters (UsageTracker.MoveAccount).
func (p *AccountPool) SetKey(id, newKey string) (string, error) {
	newKey = strings.TrimSpace(newKey)
	if newKey == "" {
		return "", fmt.Errorf("api_key cannot be empty")
	}
	newID := accountID(newKey)

	p.mu.Lock()
	defer p.mu.Unlock()
	var a *Account
	for _, cand := range p.accounts {
		if cand.ID == id {
			a = cand
			break
		}
	}
	if a == nil {
		return "", fmt.Errorf("account not found")
	}
	for _, other := range p.accounts {
		if other != a && other.ID == newID {
			return "", errDuplicateAccount
		}
	}
	a.mu.Lock()
	a.APIKey = newKey
	a.ID = newID
	a.authFailures.Store(0)
	a.rateLimitedUntil = time.Time{}
	a.paused = false
	a.lastRemaining = nil
	a.lastError = ""
	a.lastErrorAt = time.Time{}
	a.mu.Unlock()
	return newID, nil
}

// EarliestRateLimitWait reports how long until the first rate-limited account
// recovers, for the 429 response sent when every enabled account is cooling
// down.
func (p *AccountPool) EarliestRateLimitWait(now time.Time) time.Duration {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var earliest time.Time
	for _, a := range p.accounts {
		if !a.Enabled {
			continue
		}
		a.mu.Lock()
		until := a.rateLimitedUntil
		a.mu.Unlock()
		if until.After(now) && (earliest.IsZero() || until.Before(earliest)) {
			earliest = until
		}
	}
	if earliest.IsZero() {
		return 0
	}
	return earliest.Sub(now)
}

func (p *AccountPool) Views() []AccountView {
	p.mu.RLock()
	defer p.mu.RUnlock()
	views := make([]AccountView, 0, len(p.accounts))
	for _, a := range p.accounts {
		views = append(views, a.View())
	}
	return views
}

// Stats returns total, enabled, and currently-rate-limited account counts.
func (p *AccountPool) Stats() (total, enabled, rateLimited int) {
	now := time.Now()
	p.mu.RLock()
	defer p.mu.RUnlock()
	total = len(p.accounts)
	for _, a := range p.accounts {
		if a.Enabled {
			enabled++
			if a.RateLimited(now) {
				rateLimited++
			}
		}
	}
	return total, enabled, rateLimited
}

// Config projects the pool back into its YAML representation for persistence.
func (p *AccountPool) Config() []AccountConfig {
	p.mu.RLock()
	defer p.mu.RUnlock()
	list := make([]AccountConfig, 0, len(p.accounts))
	for _, a := range p.accounts {
		enabled := a.Enabled
		zdr := a.ZDRMode()
		if zdr == ZDRInherit {
			zdr = ""
		}
		list = append(list, AccountConfig{
			Name:              a.Name,
			APIKey:            a.APIKey,
			Enabled:           &enabled,
			PauseBelowCredits: a.PauseThreshold(),
			ZDR:               zdr,
		})
	}
	return list
}

// SyncToConfig copies the pool state into cfg so a subsequent saveConfig
// persists it. The legacy single-key field is cleared whenever accounts exist
// so a deleted account cannot resurrect from the stale field.
func (p *AccountPool) SyncToConfig(cfg *Config) {
	cfg.CommandCode.Accounts = p.Config()
	if len(cfg.CommandCode.Accounts) > 0 {
		cfg.CommandCode.APIKey = ""
	}
}
