// Copyright 2026 Michal Ajduk
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/majduk/gke-panos-sync/internal/metrics"
	"github.com/majduk/gke-panos-sync/internal/panos"
	"github.com/majduk/gke-panos-sync/internal/tagger"
)

var (
	// ErrSplitBrain is returned when more than one PAN-OS peer reports active simultaneously.
	ErrSplitBrain = errors.New("PAN-OS HA split-brain detected: multiple peers report active")
	// ErrNoActivePeer is returned when no PAN-OS peer reports active.
	ErrNoActivePeer = errors.New("PAN-OS HA no active peer detected")
)

// TokenReviewFunc validates a Kubernetes bearer token and returns the caller's ServiceAccount namespace.
type TokenReviewFunc func(ctx context.Context, token string) (namespace string, authenticated bool, err error)

// HAHealMode defines how the controller remediates Active-vs-Passive HA sync drift.
type HAHealMode string

const (
	// HealPushPassive pushes missing/stale registered-ip entries directly to the Passive peer.
	HealPushPassive HAHealMode = "push-passive"
	// HealRetouchActive re-applies drifted entries on the Active peer to re-trigger HA2 sync.
	HealRetouchActive HAHealMode = "retouch-active"
	// HealDetectOnly records drift metrics and logs without mutating either peer.
	HealDetectOnly HAHealMode = "detect-only"
)

// Config controls the reconciler, debounce batching, TTL, security, and HA sync auditing.
type Config struct {
	Tagger                 *tagger.Tagger
	Peers                  []*panos.Client // 1 (standalone) or 2 (Active/Standby HA pair)
	TagTTLSeconds          int             // PAN-OS member timeout; refreshed at < TTL/2
	DebounceWindow         time.Duration   // Coalesce rapid pod bursts (e.g., 25ms)
	DeltaRetryBase         time.Duration   // Initial exponential backoff after failed delta/initial sync
	DeltaRetryMax          time.Duration   // Maximum exponential backoff cap
	ReconcileInterval      time.Duration   // Periodic full reconcile + TTL refresh
	HAAuditInterval        time.Duration   // Periodic Active vs. Passive HA sync drift diff-audit
	HAAuditMinInterval     time.Duration   // Cooldown throttling on-demand /v1/ready?require_ha_sync=true audits
	HAHealMode             HAHealMode
	NamespaceFilterEnabled bool            // When true, only Pods in watchedNS (label-matched) are tagged
	RequireSourceIPMatch   bool            // When true, /v1/ready requires caller RemoteAddr == query ip
	TokenReviewer          TokenReviewFunc // Optional K8s TokenReview validator for /v1/ready
	EnableDebugState       bool            // Exposes /v1/state on admin handler when true (default false)
	EnableSimEndpoints     bool             // Exposes /_sim/* for local non-K8s demo mode
	Now                    func() time.Time // Optional clock override (defaults to time.Now; used by tests)
	Logger                 *slog.Logger
}

// HAAuditReport summarizes a single Active-vs-Passive registered-ip comparison.
type HAAuditReport struct {
	Timestamp        time.Time          `json:"timestamp"`
	ActivePeer       string             `json:"active_peer"`
	PassivePeer      string             `json:"passive_peer,omitempty"`
	MissingOnPassive []panos.TagMapping `json:"missing_on_passive"`
	StaleOnPassive   []panos.TagMapping `json:"stale_on_passive"`
	Healed           bool               `json:"healed"`
	HealMode         HAHealMode         `json:"heal_mode"`
	Error            string             `json:"error,omitempty"`
}

// ReadyResponse is returned by GET /v1/ready to the wait-for-fw init-container gate.
type ReadyResponse struct {
	Ready         bool     `json:"ready"`
	IP            string   `json:"ip"`
	Namespace     string   `json:"namespace"`
	ExpectedTag   string   `json:"expected_tag"`
	ActiveTags    []string `json:"active_tags"`
	ActivePeer    string   `json:"active_peer"`
	ActiveAcked   bool     `json:"active_acked"`
	PassiveSynced bool     `json:"passive_synced"`
	Reason        string   `json:"reason,omitempty"`
}

// Controller watches Pod snapshots and keeps PAN-OS Dynamic Address Group
// registered-ip mappings synchronized across an Active/Standby HA pair.
type Controller struct {
	cfg     Config
	log     *slog.Logger
	metrics *metrics.Registry

	mu             sync.RWMutex
	pods           map[string]tagger.PodSnapshot  // "ns/name" -> latest snapshot
	watchedNS      map[string]struct{}            // namespaces matching dynamic label selector
	desiredByIP    map[string]map[string]struct{} // ip -> set of managed tags
	ackedActive    map[string]map[string]struct{} // last ACKed state on active peer
	ackedPassive   map[string]map[string]struct{} // last verified/healed state on passive peer
	activeIdx      int                            // index into cfg.Peers currently active
	lastAudit      *HAAuditReport
	isLeader       atomic.Bool
	informerSynced atomic.Bool
	initialSynced  atomic.Bool
	auditRunning   atomic.Bool
	lastAuditNano  atomic.Int64

	syncMu           sync.Mutex                      // serializes PAN-OS writes/reconciles/audits for ordering safety
	lastRegisteredAt map[string]map[string]time.Time // ip -> tag -> last Active registration time (guarded by syncMu)
	now              func() time.Time
	flushCh          chan struct{}
	auditCh          chan struct{}
	reconcileCh      chan struct{}
}

// New constructs a validated Controller.
func New(cfg Config) (*Controller, error) {
	if cfg.Tagger == nil {
		return nil, fmt.Errorf("controller: Tagger is required")
	}
	if len(cfg.Peers) == 0 || len(cfg.Peers) > 2 {
		return nil, fmt.Errorf("controller: expected 1 or 2 PAN-OS peers, got %d", len(cfg.Peers))
	}
	if cfg.TagTTLSeconds <= 0 {
		cfg.TagTTLSeconds = 3600
	}
	if cfg.DebounceWindow <= 0 {
		cfg.DebounceWindow = 25 * time.Millisecond
	}
	if cfg.DeltaRetryBase <= 0 {
		cfg.DeltaRetryBase = 200 * time.Millisecond
	}
	if cfg.DeltaRetryMax <= 0 {
		cfg.DeltaRetryMax = 30 * time.Second
	}
	if cfg.DeltaRetryMax < cfg.DeltaRetryBase {
		cfg.DeltaRetryMax = cfg.DeltaRetryBase
	}
	if cfg.ReconcileInterval <= 0 {
		cfg.ReconcileInterval = 5 * time.Minute
	}
	if cfg.HAAuditInterval <= 0 {
		cfg.HAAuditInterval = 30 * time.Second
	}
	if cfg.HAAuditMinInterval <= 0 {
		cfg.HAAuditMinInterval = 2 * time.Second
	}
	if cfg.HAHealMode == "" {
		cfg.HAHealMode = HealPushPassive
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	c := &Controller{
		cfg:              cfg,
		log:              logger,
		metrics:          metrics.New(),
		pods:             make(map[string]tagger.PodSnapshot),
		watchedNS:        make(map[string]struct{}),
		desiredByIP:      make(map[string]map[string]struct{}),
		ackedActive:      make(map[string]map[string]struct{}),
		ackedPassive:     make(map[string]map[string]struct{}),
		lastRegisteredAt: make(map[string]map[string]time.Time),
		now:              nowFn,
		flushCh:          make(chan struct{}, 1),
		auditCh:          make(chan struct{}, 1),
		reconcileCh:      make(chan struct{}, 1),
	}
	c.isLeader.Store(true)
	c.metrics.IsLeader.Store(1)
	c.metrics.SetActivePeer(cfg.Peers[0].Name())
	return c, nil
}

// Metrics returns the Prometheus metrics registry.
func (c *Controller) Metrics() *metrics.Registry { return c.metrics }

// SetLeader updates whether this replica currently holds the leader-election lease.
func (c *Controller) SetLeader(leader bool) {
	c.isLeader.Store(leader)
	if leader {
		c.metrics.IsLeader.Store(1)
	} else {
		c.metrics.IsLeader.Store(0)
	}
}

// MarkInformerSynced records that Kubernetes informer caches have finished their initial list/watch sync.
// Readiness (/readyz and /v1/ready) remains false until initial PAN-OS reconciliation completes.
func (c *Controller) MarkInformerSynced() {
	c.informerSynced.Store(true)
}

// MarkInitialSynced flags the controller as ready after informer sync and initial PAN-OS reconciliation.
func (c *Controller) MarkInitialSynced() {
	c.informerSynced.Store(true)
	c.initialSynced.Store(true)
	c.metrics.InitialSynced.Store(1)
}

// IsReady reports whether this replica is the active leader and has completed initial sync.
func (c *Controller) IsReady() bool {
	return c.isLeader.Load() && c.initialSynced.Load()
}

// OnNamespaceUpsert updates dynamic label-selector membership for a namespace and triggers a delta sync.
func (c *Controller) OnNamespaceUpsert(name string, matched bool) {
	if name == "" {
		return
	}
	c.mu.Lock()
	_, existed := c.watchedNS[name]
	changed := false
	if matched && !existed {
		c.watchedNS[name] = struct{}{}
		changed = true
	} else if !matched && existed {
		delete(c.watchedNS, name)
		changed = true
	}
	if changed {
		c.metrics.WatchedNamespaces.Store(int64(len(c.watchedNS)))
		c.rebuildDesiredLocked()
	}
	c.mu.Unlock()
	if changed {
		c.triggerFlush()
	}
}

// OnNamespaceDelete removes a deleted namespace from dynamic label-selector membership.
func (c *Controller) OnNamespaceDelete(name string) {
	c.OnNamespaceUpsert(name, false)
}

// ActivePeerName returns the name of the currently recognized active firewall.
func (c *Controller) ActivePeerName() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.cfg.Peers[c.activeIdx].Name()
}

// OnPodUpsert records a Pod add/update event and triggers a debounced PAN-OS delta sync.
func (c *Controller) OnPodUpsert(pod tagger.PodSnapshot) {
	c.mu.Lock()
	if pod.HostNetwork {
		c.metrics.ExcludedHostNetPods.Add(1)
	}
	c.pods[pod.Key()] = pod
	c.rebuildDesiredLocked()
	c.mu.Unlock()
	c.triggerFlush()
}

// OnPodDelete removes a Pod snapshot (matching UID if provided) and triggers a delta sync.
func (c *Controller) OnPodDelete(pod tagger.PodSnapshot) {
	c.mu.Lock()
	if existing, ok := c.pods[pod.Key()]; ok {
		if pod.UID == "" || existing.UID == "" || existing.UID == pod.UID {
			delete(c.pods, pod.Key())
			c.rebuildDesiredLocked()
		}
	}
	c.mu.Unlock()
	c.triggerFlush()
}

func (c *Controller) rebuildDesiredLocked() {
	next := make(map[string]map[string]struct{}, len(c.pods))
	eligibleCount := int64(0)
	var deletingPods []tagger.PodSnapshot

	// Pass 1: register all active (non-deleting) pods across all eligible IPs (dual-stack aware).
	for _, pod := range c.pods {
		if c.cfg.NamespaceFilterEnabled {
			if _, ok := c.watchedNS[pod.Namespace]; !ok {
				continue
			}
		}
		if pod.Deleting {
			deletingPods = append(deletingPods, pod)
			continue
		}
		tag, ips, ok, _ := c.cfg.Tagger.EligibleIPs(pod)
		if !ok {
			continue
		}
		eligibleCount++
		for _, ip := range ips {
			set := next[ip]
			if set == nil {
				set = make(map[string]struct{}, 1)
				next[ip] = set
			}
			set[tag] = struct{}{}
		}
	}

	// Pass 2: keep draining (Deleting=true) pods tagged so graceful shutdown egress is preserved,
	// unless a new non-deleting pod has already claimed the same recycled IP.
	for _, pod := range deletingPods {
		tag, ips, ok, _ := c.cfg.Tagger.EligibleIPs(pod)
		if !ok {
			continue
		}
		added := false
		for _, ip := range ips {
			if _, claimed := next[ip]; claimed {
				continue
			}
			next[ip] = map[string]struct{}{tag: {}}
			added = true
		}
		if added {
			eligibleCount++
		}
	}

	c.desiredByIP = next
	c.metrics.DesiredPods.Store(eligibleCount)
}

func (c *Controller) triggerFlush() {
	select {
	case c.flushCh <- struct{}{}:
	default:
	}
}

func (c *Controller) triggerAudit() {
	if c.auditRunning.Load() {
		c.metrics.HAAuditThrottled.Add(1)
		return
	}
	if last := c.lastAuditNano.Load(); last > 0 && time.Since(time.Unix(0, last)) < c.cfg.HAAuditMinInterval {
		c.metrics.HAAuditThrottled.Add(1)
		return
	}
	select {
	case c.auditCh <- struct{}{}:
	default:
		c.metrics.HAAuditThrottled.Add(1)
	}
}

func jitteredDuration(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	// Apply +/-20% jitter to avoid synchronized retry storms across restarts.
	factor := 0.8 + rand.Float64()*0.4
	return time.Duration(float64(d) * factor)
}

// Run executes the controller event loop until ctx is canceled.
func (c *Controller) Run(ctx context.Context) error {
	// Discover initial HA roles and reconcile baseline state before marking ready.
	_, _ = c.RefreshHARoles(ctx)
	needInitialReconcile := false
	if err := c.ReconcileFull(ctx); err != nil {
		needInitialReconcile = true
		c.log.Warn("initial full reconcile failed; keeping readiness false and scheduling retry", "err", err)
	} else {
		c.MarkInitialSynced()
		// Drain any flush queued while informer cache was populating (already reconciled above).
		select {
		case <-c.flushCh:
		default:
		}
	}
	if len(c.cfg.Peers) == 2 && !needInitialReconcile {
		_, _ = c.AuditHASync(ctx)
	}

	reconcileTicker := time.NewTicker(c.cfg.ReconcileInterval)
	defer reconcileTicker.Stop()

	auditTicker := time.NewTicker(c.cfg.HAAuditInterval)
	defer auditTicker.Stop()

	var (
		retryTimer   *time.Timer
		retryCh      <-chan time.Time
		retryBackoff time.Duration
	)
	stopRetry := func() {
		if retryTimer != nil {
			if !retryTimer.Stop() {
				select {
				case <-retryTimer.C:
				default:
				}
			}
			retryTimer = nil
		}
		retryCh = nil
		retryBackoff = 0
	}
	scheduleRetry := func() {
		if retryBackoff == 0 {
			retryBackoff = c.cfg.DeltaRetryBase
		} else {
			retryBackoff *= 2
			if retryBackoff > c.cfg.DeltaRetryMax {
				retryBackoff = c.cfg.DeltaRetryMax
			}
		}
		wait := jitteredDuration(retryBackoff)
		if retryTimer != nil {
			if !retryTimer.Stop() {
				select {
				case <-retryTimer.C:
				default:
				}
			}
		}
		retryTimer = time.NewTimer(wait)
		retryCh = retryTimer.C
		c.metrics.DeltaRetries.Add(1)
	}
	defer stopRetry()

	if needInitialReconcile {
		scheduleRetry()
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()

		case <-retryCh:
			retryCh = nil
			if needInitialReconcile {
				_, _ = c.RefreshHARoles(ctx)
				if err := c.ReconcileFull(ctx); err != nil {
					c.log.Error("initial reconcile retry failed", "err", err, "next_backoff", retryBackoff)
					scheduleRetry()
					continue
				}
				needInitialReconcile = false
				c.MarkInitialSynced()
				stopRetry()
				if len(c.cfg.Peers) == 2 {
					_, _ = c.AuditHASync(ctx)
				}
				continue
			}
			if err := c.FlushDelta(ctx); err != nil {
				c.log.Error("delta sync retry failed", "err", err, "next_backoff", retryBackoff)
				scheduleRetry()
			} else {
				stopRetry()
			}

		case <-c.flushCh:
			// Brief coalesce window batches rapid burst events without inflating startup gate latency.
			timer := time.NewTimer(c.cfg.DebounceWindow)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			// Drain any extra signal queued during debounce window.
			select {
			case <-c.flushCh:
			default:
			}
			if needInitialReconcile {
				continue
			}
			if err := c.FlushDelta(ctx); err != nil {
				c.log.Error("delta sync failed; scheduling backoff retry", "err", err)
				scheduleRetry()
			} else {
				stopRetry()
			}

		case <-c.reconcileCh:
			if err := c.ReconcileFull(ctx); err != nil {
				c.log.Error("on-demand reconcile failed", "err", err)
			} else {
				needInitialReconcile = false
				c.MarkInitialSynced()
				stopRetry()
			}

		case <-reconcileTicker.C:
			if flipped, err := c.RefreshHARoles(ctx); err == nil && flipped {
				c.log.Warn("HA role failover detected during reconcile tick", "new_active", c.ActivePeerName())
			}
			if err := c.ReconcileFull(ctx); err != nil {
				c.log.Error("periodic reconcile failed", "err", err)
				scheduleRetry()
			} else {
				needInitialReconcile = false
				c.MarkInitialSynced()
				stopRetry()
			}

		case <-c.auditCh:
			if len(c.cfg.Peers) == 2 {
				_, _ = c.AuditHASync(ctx)
			}

		case <-auditTicker.C:
			if len(c.cfg.Peers) == 2 {
				_, _ = c.AuditHASync(ctx)
			}
		}
	}
}

// FlushDelta computes the diff between desired K8s Pod tags and last ACKed Active state,
// pushing unregistrations before registrations to protect against recycled Pod IP races.
// Already-committed batches update ackedActive immediately so partial failures do not cause
// redundant replays, and a write failure on an HA pair triggers an immediate HA role refresh
// and single retry if failover occurred.
func (c *Controller) FlushDelta(ctx context.Context) error {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()

	applyOnce := func() (peerName string, regTotal, unregTotal int, dur time.Duration, err error) {
		c.mu.RLock()
		active := c.cfg.Peers[c.activeIdx]
		desired := cloneTagMap(c.desiredByIP)
		acked := cloneTagMap(c.ackedActive)
		c.mu.RUnlock()

		peerName = active.Name()
		registers, unregisters, reuseCount := diffTagMaps(desired, acked)
		if len(registers) == 0 && len(unregisters) == 0 {
			return peerName, 0, 0, 0, nil
		}

		start := time.Now()
		regTS := c.now()
		if reuseCount > 0 {
			c.metrics.IPReuseEvictions.Add(int64(reuseCount))
			c.log.Info("recycled pod IP detected; unregistering stale namespace tag before registering new tag",
				"evictions", reuseCount, "peer", peerName)
		}

		err = active.ApplyTagDiffWithProgress(ctx, registers, unregisters, c.cfg.TagTTLSeconds, func(appliedReg, appliedUnreg []panos.TagMapping) {
			regTotal += len(appliedReg)
			unregTotal += len(appliedUnreg)
			c.metrics.RegisterOps.Add(int64(len(appliedReg)))
			c.metrics.UnregisterOps.Add(int64(len(appliedUnreg)))
			c.recordRegistrationsLocked(appliedReg, appliedUnreg, regTS)

			c.mu.Lock()
			applyDiffToMap(c.ackedActive, appliedReg, appliedUnreg)
			// Any unregistered IP/tag must be re-verified on Passive before claiming passive_synced=true.
			for _, m := range appliedUnreg {
				if set := c.ackedPassive[m.IP]; set != nil {
					delete(set, m.Tag)
					if len(set) == 0 {
						delete(c.ackedPassive, m.IP)
					}
				}
			}
			c.mu.Unlock()
		})
		dur = time.Since(start)
		if err != nil {
			c.metrics.APIErrors.Add(1)
			return peerName, regTotal, unregTotal, dur, fmt.Errorf("flush delta to %s: %w", peerName, err)
		}
		c.metrics.LastSyncDurationMs.Store(dur.Milliseconds())
		return peerName, regTotal, unregTotal, dur, nil
	}

	peerName, regCount, unregCount, dur, err := applyOnce()
	if err != nil && len(c.cfg.Peers) == 2 {
		if flipped, haErr := c.RefreshHARoles(ctx); haErr == nil && flipped {
			c.log.Warn("detected HA failover during failed delta sync; retrying remaining diff on new active peer",
				"previous_peer", peerName, "new_active", c.ActivePeerName())
			peerName, regCount, unregCount, dur, err = applyOnce()
		}
	}
	if err != nil {
		return err
	}
	if regCount == 0 && unregCount == 0 {
		return nil
	}
	c.log.Info("synced pod tag delta to active PAN-OS peer",
		"peer", peerName,
		"registered", regCount,
		"unregistered", unregCount,
		"duration_ms", dur.Milliseconds(),
	)
	return nil
}

// ReconcileFull queries the live registered-ip table on the Active peer, reconciles all
// managed tags against Kubernetes desired state, and refreshes expiring TTLs (< TTL/2).
// When the PAN-OS XML API omits the per-member timeout attribute (remTTL == 0, observed on
// PAN-OS 11.1), elapsed age is tracked locally via lastRegisteredAt; entries with no local
// timestamp (e.g., after controller restart or leader failover) are refreshed once.
func (c *Controller) ReconcileFull(ctx context.Context) error {
	c.syncMu.Lock()
	defer c.syncMu.Unlock()

	c.mu.RLock()
	active := c.cfg.Peers[c.activeIdx]
	desired := cloneTagMap(c.desiredByIP)
	c.mu.RUnlock()

	liveRaw, err := active.ListRegisteredIPs(ctx)
	if err != nil {
		c.metrics.APIErrors.Add(1)
		return fmt.Errorf("list registered-ip on %s: %w", active.Name(), err)
	}

	now := c.now()
	liveManaged := make(map[string]map[string]struct{})
	var ttlRefreshes []panos.TagMapping
	refreshThreshold := c.cfg.TagTTLSeconds / 2
	refreshWindow := time.Duration(c.cfg.TagTTLSeconds) * time.Second / 2

	for ip, tags := range liveRaw {
		for tag, remTTL := range tags {
			if !c.cfg.Tagger.IsManagedTag(tag) {
				// Never inspect or touch unmanaged static/other-cluster tags.
				continue
			}
			set := liveManaged[ip]
			if set == nil {
				set = make(map[string]struct{})
				liveManaged[ip] = set
			}
			set[tag] = struct{}{}

			wantSet := desired[ip]
			if wantSet == nil {
				continue
			}
			if _, stillWanted := wantSet[tag]; !stillWanted {
				continue
			}
			needsRefresh := false
			if remTTL > 0 {
				needsRefresh = remTTL < refreshThreshold
			} else if c.cfg.TagTTLSeconds > 0 {
				// PAN-OS XML API omits the timeout attribute on <member>; fall back to local clock.
				lastAt, known := c.lastRegisteredTimeLocked(ip, tag)
				needsRefresh = !known || now.Sub(lastAt) >= refreshWindow
			}
			if needsRefresh {
				ttlRefreshes = append(ttlRefreshes, panos.TagMapping{IP: ip, Tag: tag})
			}
		}
	}
	sortMappings(ttlRefreshes)

	registers, unregisters, reuseCount := diffTagMaps(desired, liveManaged)
	registers = append(registers, ttlRefreshes...)

	if len(registers) > 0 || len(unregisters) > 0 {
		start := time.Now()
		regTS := c.now()
		if reuseCount > 0 {
			c.metrics.IPReuseEvictions.Add(int64(reuseCount))
		}
		err := active.ApplyTagDiffWithProgress(ctx, registers, unregisters, c.cfg.TagTTLSeconds, func(appliedReg, appliedUnreg []panos.TagMapping) {
			c.metrics.RegisterOps.Add(int64(len(appliedReg)))
			c.metrics.UnregisterOps.Add(int64(len(appliedUnreg)))
			applyDiffToMap(liveManaged, appliedReg, appliedUnreg)
			c.recordRegistrationsLocked(appliedReg, appliedUnreg, regTS)
		})
		if err != nil {
			c.metrics.APIErrors.Add(1)
			c.pruneRegistrationsLocked(liveManaged)
			c.mu.Lock()
			c.ackedActive = liveManaged
			c.mu.Unlock()
			return fmt.Errorf("reconcile apply on %s: %w", active.Name(), err)
		}
		c.metrics.LastSyncDurationMs.Store(time.Since(start).Milliseconds())
		c.log.Info("full reconcile converged active peer",
			"peer", active.Name(),
			"registered", len(registers),
			"unregistered", len(unregisters),
			"ttl_refreshed", len(ttlRefreshes),
		)
	}

	c.pruneRegistrationsLocked(liveManaged)
	c.mu.Lock()
	c.ackedActive = liveManaged
	c.mu.Unlock()
	c.metrics.ReconcileRuns.Add(1)
	return nil
}

// RefreshHARoles queries `show high-availability state` on ALL peers, detects split-brain
// (multiple active) or no-active conditions, and dynamically switches the controller's primary
// target when an Active/Passive failover occurs.
func (c *Controller) RefreshHARoles(ctx context.Context) (bool, error) {
	if len(c.cfg.Peers) < 2 {
		c.metrics.HASplitBrain.Store(0)
		c.metrics.HANoActive.Store(0)
		return false, nil
	}
	var (
		activeIndices []int
		activeNames   []string
		lastErr       error
	)
	for i, peer := range c.cfg.Peers {
		state, err := peer.GetHAState(ctx)
		if err != nil {
			lastErr = err
			c.metrics.APIErrors.Add(1)
			c.log.Warn("failed to query HA state", "peer", peer.Name(), "err", err)
			continue
		}
		if state.IsActive() {
			activeIndices = append(activeIndices, i)
			activeNames = append(activeNames, peer.Name())
		}
	}
	if len(activeIndices) > 1 {
		c.metrics.HASplitBrain.Store(1)
		c.metrics.HANoActive.Store(0)
		c.log.Error("PAN-OS HA split-brain detected; keeping current primary write target",
			"active_peers", activeNames,
			"current_primary", c.ActivePeerName(),
		)
		return false, fmt.Errorf("%w: %s", ErrSplitBrain, strings.Join(activeNames, ", "))
	}
	if len(activeIndices) == 0 {
		c.metrics.HASplitBrain.Store(0)
		c.metrics.HANoActive.Store(1)
		c.log.Error("PAN-OS HA no active peer detected; keeping current primary write target",
			"current_primary", c.ActivePeerName(),
			"last_err", lastErr,
		)
		if lastErr != nil {
			return false, fmt.Errorf("%w: %v", ErrNoActivePeer, lastErr)
		}
		return false, ErrNoActivePeer
	}

	c.metrics.HASplitBrain.Store(0)
	c.metrics.HANoActive.Store(0)
	newActive := activeIndices[0]

	c.mu.Lock()
	prev := c.activeIdx
	flipped := prev != newActive
	if flipped {
		c.activeIdx = newActive
		// Swap cached ACK mirrors to follow the physical firewalls after failover.
		c.ackedActive, c.ackedPassive = c.ackedPassive, c.ackedActive
	}
	activeName := c.cfg.Peers[c.activeIdx].Name()
	c.mu.Unlock()

	if flipped {
		c.metrics.HAFailoversDetected.Add(1)
		c.metrics.SetActivePeer(activeName)
		c.log.Warn("detected PAN-OS HA failover; switched primary write target",
			"previous_active", c.cfg.Peers[prev].Name(),
			"new_active", activeName,
		)
	}
	return flipped, nil
}

// AuditHASync checks Active vs. Passive registered-ip tables (scoped strictly to managed tags)
// to detect silent HA2 replication drift and optionally auto-heal it.
func (c *Controller) AuditHASync(ctx context.Context) (HAAuditReport, error) {
	c.auditRunning.Store(true)
	defer func() {
		c.lastAuditNano.Store(time.Now().UnixNano())
		c.auditRunning.Store(false)
	}()

	c.syncMu.Lock()
	defer c.syncMu.Unlock()

	report := HAAuditReport{
		Timestamp: time.Now().UTC(),
		HealMode:  c.cfg.HAHealMode,
	}
	if len(c.cfg.Peers) < 2 {
		report.ActivePeer = c.cfg.Peers[0].Name()
		return report, nil
	}

	// Always verify current HA roles before diffing so failover swaps are caught immediately.
	_, _ = c.RefreshHARoles(ctx)

	c.mu.RLock()
	active := c.cfg.Peers[c.activeIdx]
	passive := c.cfg.Peers[1-c.activeIdx]
	c.mu.RUnlock()

	report.ActivePeer = active.Name()
	report.PassivePeer = passive.Name()

	activeRaw, err := active.ListRegisteredIPs(ctx)
	if err != nil {
		c.metrics.APIErrors.Add(1)
		report.Error = fmt.Sprintf("read active %s: %v", active.Name(), err)
		return report, err
	}
	passiveRaw, err := passive.ListRegisteredIPs(ctx)
	if err != nil {
		c.metrics.APIErrors.Add(1)
		report.Error = fmt.Sprintf("read passive %s: %v", passive.Name(), err)
		return report, err
	}

	activeManaged := filterManaged(activeRaw, c.cfg.Tagger)
	passiveManaged := filterManaged(passiveRaw, c.cfg.Tagger)

	missing, stale, _ := diffTagMaps(activeManaged, passiveManaged)
	report.MissingOnPassive = missing
	report.StaleOnPassive = stale
	driftTotal := len(missing) + len(stale)
	c.metrics.HAAuditRuns.Add(1)

	if driftTotal == 0 {
		c.metrics.HADriftRemaining.Store(0)
		c.mu.Lock()
		c.ackedActive = activeManaged
		c.ackedPassive = passiveManaged
		c.lastAudit = &report
		c.mu.Unlock()
		return report, nil
	}

	c.metrics.HADriftDetected.Add(int64(driftTotal))
	c.log.Warn("HA sync drift detected between Active and Passive peers",
		"active_peer", active.Name(),
		"passive_peer", passive.Name(),
		"missing_on_passive", len(missing),
		"stale_on_passive", len(stale),
		"heal_mode", string(c.cfg.HAHealMode),
	)

	switch c.cfg.HAHealMode {
	case HealPushPassive:
		healedCount := 0
		err := passive.ApplyTagDiffWithProgress(ctx, missing, stale, c.cfg.TagTTLSeconds, func(appliedReg, appliedUnreg []panos.TagMapping) {
			applyDiffToMap(passiveManaged, appliedReg, appliedUnreg)
			n := len(appliedReg) + len(appliedUnreg)
			healedCount += n
			c.metrics.HADriftHealed.Add(int64(n))
		})
		if err != nil {
			c.metrics.APIErrors.Add(1)
			c.metrics.HADriftRemaining.Store(int64(driftTotal - healedCount))
			report.Healed = healedCount > 0
			report.Error = fmt.Sprintf("heal passive %s: %v", passive.Name(), err)
			c.log.Error("auto-heal push to passive failed (consider --ha-heal-mode=retouch-active if PAN-OS blocks passive writes)",
				"passive_peer", passive.Name(), "healed_before_err", healedCount, "err", err)
			c.storeAudit(activeManaged, passiveManaged, &report)
			return report, err
		}
		report.Healed = true
		c.metrics.HADriftRemaining.Store(0)
		c.log.Info("auto-healed HA sync drift directly on passive peer",
			"passive_peer", passive.Name(),
			"registered", len(missing),
			"unregistered", len(stale),
		)

	case HealRetouchActive:
		regTS := c.now()
		if err := active.ApplyTagDiff(ctx, missing, stale, c.cfg.TagTTLSeconds); err != nil {
			c.metrics.APIErrors.Add(1)
			c.metrics.HADriftRemaining.Store(int64(driftTotal))
			report.Error = fmt.Sprintf("retouch active %s: %v", active.Name(), err)
			c.storeAudit(activeManaged, passiveManaged, &report)
			return report, err
		}
		c.recordRegistrationsLocked(missing, stale, regTS)
		report.Healed = true
		c.metrics.HADriftHealed.Add(int64(driftTotal))
		c.metrics.HADriftRemaining.Store(int64(driftTotal)) // confirmed on next audit tick
		c.log.Info("re-touched drifted entries on active peer to re-trigger HA2 sync",
			"active_peer", active.Name(),
			"entries", driftTotal,
		)

	case HealDetectOnly:
		c.metrics.HADriftRemaining.Store(int64(driftTotal))
	}

	c.storeAudit(activeManaged, passiveManaged, &report)
	return report, nil
}

func (c *Controller) storeAudit(active, passive map[string]map[string]struct{}, r *HAAuditReport) {
	c.mu.Lock()
	c.ackedActive = active
	c.ackedPassive = passive
	c.lastAudit = r
	c.mu.Unlock()
}

// CheckPodReady returns whether ip is safely registered exclusively to namespace's DAG tag.
func (c *Controller) CheckPodReady(ip, namespace string, requireHASync bool) (ReadyResponse, int) {
	wantTag := c.cfg.Tagger.TagForNamespace(namespace)
	if !c.isLeader.Load() {
		c.metrics.ReadyChecksPending.Add(1)
		return ReadyResponse{
			IP:          ip,
			Namespace:   namespace,
			ExpectedTag: wantTag,
			Reason:      "standby controller replica (not leader)",
		}, http.StatusServiceUnavailable
	}
	if !c.initialSynced.Load() {
		c.metrics.ReadyChecksPending.Add(1)
		return ReadyResponse{
			IP:          ip,
			Namespace:   namespace,
			ExpectedTag: wantTag,
			Reason:      "controller initial reconciliation not complete",
		}, http.StatusServiceUnavailable
	}

	c.mu.RLock()
	activeName := c.cfg.Peers[c.activeIdx].Name()
	activeSet := c.ackedActive[ip]
	passiveSet := c.ackedPassive[ip]
	isHA := len(c.cfg.Peers) == 2

	var activeTags []string
	var foreignManagedTag string
	_, activeAcked := activeSet[wantTag]
	for t := range activeSet {
		activeTags = append(activeTags, t)
		if t != wantTag && c.cfg.Tagger.IsManagedTag(t) {
			foreignManagedTag = t
		}
	}
	_, passiveSynced := passiveSet[wantTag]
	if !isHA {
		passiveSynced = activeAcked
	}
	c.mu.RUnlock()
	sort.Strings(activeTags)

	resp := ReadyResponse{
		IP:            ip,
		Namespace:     namespace,
		ExpectedTag:   wantTag,
		ActiveTags:    activeTags,
		ActivePeer:    activeName,
		ActiveAcked:   activeAcked,
		PassiveSynced: passiveSynced,
	}

	// Refuse readiness if a recycled IP still holds another namespace's managed tag!
	if foreignManagedTag != "" {
		resp.Reason = fmt.Sprintf("stale tag %q from prior namespace still registered on IP", foreignManagedTag)
		c.metrics.ReadyChecksConflict.Add(1)
		c.triggerFlush()
		return resp, http.StatusConflict
	}
	if !activeAcked {
		resp.Reason = "waiting for PAN-OS active peer ACK"
		c.metrics.ReadyChecksPending.Add(1)
		c.triggerFlush()
		return resp, http.StatusServiceUnavailable
	}
	if requireHASync && !passiveSynced {
		resp.Reason = "active peer ACKed; waiting for passive HA peer sync verification"
		c.metrics.ReadyChecksPending.Add(1)
		c.triggerAudit()
		return resp, http.StatusServiceUnavailable
	}

	resp.Ready = true
	c.metrics.ReadyChecksOK.Add(1)
	return resp, http.StatusOK
}

// ReadyHandler returns the HTTP mux for the workload-facing readiness port (/v1/ready,
// plus /_sim/* strictly when EnableSimEndpoints is true).
func (c *Controller) ReadyHandler() http.Handler {
	mux := http.NewServeMux()
	c.registerReadyRoutes(mux)
	return mux
}

// AdminHandler returns the HTTP mux for the internal operations port (/healthz, /readyz,
// /metrics, plus /v1/state strictly when EnableDebugState is true).
func (c *Controller) AdminHandler() http.Handler {
	mux := http.NewServeMux()
	c.registerAdminRoutes(mux)
	return mux
}

// Handler returns a combined HTTP mux serving both ready and admin routes (intended for
// single-port local tests and cmd/demo; production deployments should bind ReadyHandler
// and AdminHandler on separate ports).
func (c *Controller) Handler() http.Handler {
	mux := http.NewServeMux()
	c.registerAdminRoutes(mux)
	c.registerReadyRoutes(mux)
	return mux
}

func (c *Controller) registerAdminRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !c.isLeader.Load() {
			http.Error(w, "standby replica (not leader)", http.StatusServiceUnavailable)
			return
		}
		if !c.initialSynced.Load() {
			http.Error(w, "initial reconciliation not complete", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ready\n"))
	})
	mux.Handle("/metrics", c.metrics)
	if c.cfg.EnableDebugState {
		mux.HandleFunc("/v1/state", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				http.Error(w, "GET required", http.StatusMethodNotAllowed)
				return
			}
			c.mu.RLock()
			watched := make([]string, 0, len(c.watchedNS))
			for ns := range c.watchedNS {
				watched = append(watched, ns)
			}
			sort.Strings(watched)
			snapshot := map[string]any{
				"managed_prefix":           c.cfg.Tagger.ManagedPrefix(),
				"active_peer":              c.cfg.Peers[c.activeIdx].Name(),
				"is_leader":                c.isLeader.Load(),
				"initial_synced":           c.initialSynced.Load(),
				"ha_heal_mode":             c.cfg.HAHealMode,
				"namespace_filter_enabled": c.cfg.NamespaceFilterEnabled,
				"watched_namespaces":       watched,
				"desired_by_ip":            flattenMap(c.desiredByIP),
				"acked_active":             flattenMap(c.ackedActive),
				"acked_passive":            flattenMap(c.ackedPassive),
				"last_ha_audit":            c.lastAudit,
			}
			c.mu.RUnlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(snapshot)
		})
	}
}

func (c *Controller) registerReadyRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/v1/ready", c.handleReady)
	if c.cfg.EnableSimEndpoints {
		mux.HandleFunc("/_sim/pods", func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodPost:
				var pod tagger.PodSnapshot
				if err := json.NewDecoder(r.Body).Decode(&pod); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				if pod.Phase == "" {
					pod.Phase = "Running"
				}
				c.OnPodUpsert(pod)
				w.WriteHeader(http.StatusAccepted)
			case http.MethodDelete:
				ns := r.URL.Query().Get("namespace")
				name := r.URL.Query().Get("name")
				if ns == "" || name == "" {
					http.Error(w, "namespace and name required", http.StatusBadRequest)
					return
				}
				c.OnPodDelete(tagger.PodSnapshot{Namespace: ns, Name: name})
				w.WriteHeader(http.StatusAccepted)
			default:
				http.Error(w, "POST or DELETE required", http.StatusMethodNotAllowed)
			}
		})
		mux.HandleFunc("/_sim/audit-ha", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				http.Error(w, "POST required", http.StatusMethodNotAllowed)
				return
			}
			rep, err := c.AuditHASync(r.Context())
			w.Header().Set("Content-Type", "application/json")
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
			}
			_ = json.NewEncoder(w).Encode(rep)
		})
		mux.HandleFunc("/_sim/reconcile", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				http.Error(w, "POST required", http.StatusMethodNotAllowed)
				return
			}
			if err := c.ReconcileFull(r.Context()); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok\n"))
		})
	}
}

func (c *Controller) handleReady(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET required", http.StatusMethodNotAllowed)
		return
	}
	rawIP := strings.TrimSpace(r.URL.Query().Get("ip"))
	ns := strings.TrimSpace(r.URL.Query().Get("namespace"))
	if rawIP == "" || ns == "" {
		http.Error(w, "ip and namespace query parameters are required", http.StatusBadRequest)
		return
	}
	parsedIP, err := netip.ParseAddr(rawIP)
	if err != nil {
		http.Error(w, "invalid ip query parameter", http.StatusBadRequest)
		return
	}
	ip := parsedIP.Unmap().String()

	if c.cfg.RequireSourceIPMatch {
		callerIP, ok := parseRemoteIP(r.RemoteAddr)
		if !ok || callerIP != ip {
			c.metrics.ReadyChecksDenied.Add(1)
			c.log.Warn("denied /v1/ready: caller IP mismatch",
				"remote_addr", r.RemoteAddr, "queried_ip", ip, "namespace", ns)
			writeReadyError(w, http.StatusForbidden, ip, ns, "caller IP does not match queried pod IP")
			return
		}
	}

	if c.cfg.TokenReviewer != nil {
		token := extractBearerToken(r.Header.Get("Authorization"))
		if token == "" {
			c.metrics.ReadyChecksDenied.Add(1)
			writeReadyError(w, http.StatusUnauthorized, ip, ns, "missing bearer token")
			return
		}
		tokenNS, authed, err := c.cfg.TokenReviewer(r.Context(), token)
		if err != nil {
			c.log.Error("TokenReview failed on /v1/ready", "err", err)
			writeReadyError(w, http.StatusServiceUnavailable, ip, ns, "token verification unavailable")
			return
		}
		if !authed {
			c.metrics.ReadyChecksDenied.Add(1)
			writeReadyError(w, http.StatusUnauthorized, ip, ns, "invalid bearer token")
			return
		}
		if tokenNS != ns {
			c.metrics.ReadyChecksDenied.Add(1)
			c.log.Warn("denied /v1/ready: token namespace mismatch",
				"token_namespace", tokenNS, "queried_namespace", ns, "queried_ip", ip)
			writeReadyError(w, http.StatusForbidden, ip, ns, "service account namespace does not match queried namespace")
			return
		}
	}

	reqHA, _ := strconv.ParseBool(r.URL.Query().Get("require_ha_sync"))
	resp, status := c.CheckPodReady(ip, ns, reqHA)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
}

func parseRemoteIP(remoteAddr string) (string, bool) {
	host := strings.TrimSpace(remoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return "", false
	}
	return addr.Unmap().String(), true
}

func extractBearerToken(authHeader string) string {
	parts := strings.SplitN(strings.TrimSpace(authHeader), " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return ""
	}
	return strings.TrimSpace(parts[1])
}

func writeReadyError(w http.ResponseWriter, status int, ip, ns, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(ReadyResponse{
		Ready:     false,
		IP:        ip,
		Namespace: ns,
		Reason:    reason,
	})
}

func filterManaged(raw map[string]map[string]int, tg *tagger.Tagger) map[string]map[string]struct{} {
	out := make(map[string]map[string]struct{})
	for ip, tags := range raw {
		for t := range tags {
			if !tg.IsManagedTag(t) {
				continue
			}
			set := out[ip]
			if set == nil {
				set = make(map[string]struct{})
				out[ip] = set
			}
			set[t] = struct{}{}
		}
	}
	return out
}

func diffTagMaps(desired, current map[string]map[string]struct{}) (registers, unregisters []panos.TagMapping, reuseCount int) {
	unregIPs := make(map[string]struct{})
	for ip, curTags := range current {
		wantTags := desired[ip]
		for t := range curTags {
			if _, ok := wantTags[t]; !ok {
				unregisters = append(unregisters, panos.TagMapping{IP: ip, Tag: t})
				unregIPs[ip] = struct{}{}
			}
		}
	}
	reused := make(map[string]struct{})
	for ip, wantTags := range desired {
		curTags := current[ip]
		for t := range wantTags {
			if _, ok := curTags[t]; !ok {
				registers = append(registers, panos.TagMapping{IP: ip, Tag: t})
				if _, hadOld := unregIPs[ip]; hadOld {
					reused[ip] = struct{}{}
				}
			}
		}
	}
	sortMappings(unregisters)
	sortMappings(registers)
	return registers, unregisters, len(reused)
}

func sortMappings(m []panos.TagMapping) {
	sort.Slice(m, func(i, j int) bool {
		if m[i].IP != m[j].IP {
			return m[i].IP < m[j].IP
		}
		return m[i].Tag < m[j].Tag
	})
}

func (c *Controller) lastRegisteredTimeLocked(ip, tag string) (time.Time, bool) {
	tags := c.lastRegisteredAt[ip]
	if tags == nil {
		return time.Time{}, false
	}
	ts, ok := tags[tag]
	return ts, ok
}

func (c *Controller) recordRegistrationsLocked(registers, unregisters []panos.TagMapping, ts time.Time) {
	for _, m := range unregisters {
		if tags := c.lastRegisteredAt[m.IP]; tags != nil {
			delete(tags, m.Tag)
			if len(tags) == 0 {
				delete(c.lastRegisteredAt, m.IP)
			}
		}
	}
	for _, m := range registers {
		tags := c.lastRegisteredAt[m.IP]
		if tags == nil {
			tags = make(map[string]time.Time)
			c.lastRegisteredAt[m.IP] = tags
		}
		tags[m.Tag] = ts
	}
}

func (c *Controller) pruneRegistrationsLocked(liveManaged map[string]map[string]struct{}) {
	for ip, tags := range c.lastRegisteredAt {
		liveTags := liveManaged[ip]
		if liveTags == nil {
			delete(c.lastRegisteredAt, ip)
			continue
		}
		for tag := range tags {
			if _, ok := liveTags[tag]; !ok {
				delete(tags, tag)
			}
		}
		if len(tags) == 0 {
			delete(c.lastRegisteredAt, ip)
		}
	}
}

func applyDiffToMap(target map[string]map[string]struct{}, registers, unregisters []panos.TagMapping) {
	for _, m := range unregisters {
		if set := target[m.IP]; set != nil {
			delete(set, m.Tag)
			if len(set) == 0 {
				delete(target, m.IP)
			}
		}
	}
	for _, m := range registers {
		set := target[m.IP]
		if set == nil {
			set = make(map[string]struct{})
			target[m.IP] = set
		}
		set[m.Tag] = struct{}{}
	}
}

func cloneTagMap(src map[string]map[string]struct{}) map[string]map[string]struct{} {
	out := make(map[string]map[string]struct{}, len(src))
	for ip, tags := range src {
		cp := make(map[string]struct{}, len(tags))
		for t := range tags {
			cp[t] = struct{}{}
		}
		out[ip] = cp
	}
	return out
}

func flattenMap(src map[string]map[string]struct{}) map[string][]string {
	out := make(map[string][]string, len(src))
	for ip, tags := range src {
		list := make([]string, 0, len(tags))
		for t := range tags {
			list = append(list, t)
		}
		sort.Strings(list)
		out[ip] = list
	}
	return out
}
