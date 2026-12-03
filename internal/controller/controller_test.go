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

package controller_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/majduk/gke-panos-sync/internal/controller"
	"github.com/majduk/gke-panos-sync/internal/gate"
	"github.com/majduk/gke-panos-sync/internal/mockpanos"
	"github.com/majduk/gke-panos-sync/internal/panos"
	"github.com/majduk/gke-panos-sync/internal/tagger"
)

func setupStack(t *testing.T, latency time.Duration, healMode controller.HAHealMode) (*mockpanos.HAPair, *controller.Controller) {
	t.Helper()
	const apiKey = "test-pan-key"
	const cluster = "gke-prod-app-01"
	prefix := "k8s.cl_" + cluster + ".ns_"

	pair, err := mockpanos.Start(mockpanos.SimConfig{
		APIKey:     apiKey,
		APILatency: latency,
		Rules: []mockpanos.EgressRule{
			{Name: "gke-billing-egress", RequiredTag: prefix + "billing", AllowedFQDNs: []string{"api.stripe.com"}},
			{Name: "gke-erp-egress", RequiredTag: prefix + "erp", AllowedFQDNs: []string{"erp.example.com"}},
			{Name: "gke-payments-egress", RequiredTag: prefix + "payments", AllowedFQDNs: []string{"gateway.adyen.com"}},
		},
	})
	if err != nil {
		t.Fatalf("mockpanos.Start: %v", err)
	}
	pair.SeedStaticTag("10.192.17.99", "manual.ops.jumphost")

	tg, err := tagger.New(tagger.Config{
		ClusterName:       cluster,
		ExcludeNamespaces: tagger.ParseNamespaceList("kube-system"),
	})
	if err != nil {
		t.Fatalf("tagger.New: %v", err)
	}
	cA, _ := panos.NewClient(panos.PeerConfig{Name: pair.NameA(), Endpoint: pair.URLA(), APIKey: apiKey})
	cB, _ := panos.NewClient(panos.PeerConfig{Name: pair.NameB(), Endpoint: pair.URLB(), APIKey: apiKey})

	ctrl, err := controller.New(controller.Config{
		Tagger:            tg,
		Peers:             []*panos.Client{cA, cB},
		TagTTLSeconds:     300,
		DebounceWindow:    10 * time.Millisecond,
		ReconcileInterval: time.Hour,
		HAAuditInterval:   time.Hour,
		HAHealMode:        healMode,
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("controller.New: %v", err)
	}
	ctrl.MarkInitialSynced()

	t.Cleanup(func() {
		_ = pair.Close(context.Background())
	})
	return pair, ctrl
}

func TestLifecycleHostNetworkAndUnmanagedTagPreserved(t *testing.T) {
	pair, ctrl := setupStack(t, 0, controller.HealPushPassive)
	ctx := context.Background()

	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "u1", Name: "bill-1", Namespace: "billing", PodIP: "10.196.0.15", Phase: "Running"})
	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "u2", Name: "node-ds", Namespace: "billing", PodIP: "10.193.3.4", HostNetwork: true, Phase: "Running"})
	if err := ctrl.FlushDelta(ctx); err != nil {
		t.Fatalf("FlushDelta: %v", err)
	}

	if d := pair.CheckEgress("10.196.0.15", "api.stripe.com"); !d.Allowed {
		t.Fatalf("expected billing pod allowed to api.stripe.com, got %+v", d)
	}
	if d := pair.CheckEgress("10.196.0.15", "evil.example.com"); d.Allowed {
		t.Fatalf("expected billing pod denied to evil.example.com, got %+v", d)
	}
	if d := pair.CheckEgress("10.193.3.4", "api.stripe.com"); d.Allowed {
		t.Fatalf("hostNetwork pod IP must NEVER be tagged, got %+v", d)
	}

	if err := ctrl.ReconcileFull(ctx); err != nil {
		t.Fatalf("ReconcileFull: %v", err)
	}
	tagsA := pair.SnapshotTags(pair.NameA())
	if len(tagsA["10.192.17.99"]) != 1 || tagsA["10.192.17.99"][0] != "manual.ops.jumphost" {
		t.Fatalf("unmanaged static tag was altered: %+v", tagsA["10.192.17.99"])
	}
}

func TestRecycledPodIPEvictsStaleNamespaceTag(t *testing.T) {
	pair, ctrl := setupStack(t, 0, controller.HealPushPassive)
	ctx := context.Background()

	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "old", Name: "bill-job", Namespace: "billing", PodIP: "10.196.0.15", Phase: "Running"})
	if err := ctrl.FlushDelta(ctx); err != nil {
		t.Fatalf("FlushDelta 1: %v", err)
	}

	// Before flush, asking if 10.196.0.15 is ready for "erp" must return 409 Conflict!
	if resp, code := ctrl.CheckPodReady("10.196.0.15", "erp", false); code != http.StatusConflict || resp.Ready {
		t.Fatalf("expected 409 Conflict for recycled IP still tagged billing, got %d %+v", code, resp)
	}

	// Delete billing pod and assign same IP to erp pod.
	ctrl.OnPodDelete(tagger.PodSnapshot{UID: "old", Name: "bill-job", Namespace: "billing"})
	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "new", Name: "erp-job", Namespace: "erp", PodIP: "10.196.0.15", Phase: "Running"})
	if err := ctrl.FlushDelta(ctx); err != nil {
		t.Fatalf("FlushDelta 2: %v", err)
	}

	if ctrl.Metrics().IPReuseEvictions.Load() != 1 {
		t.Fatalf("expected 1 IP reuse eviction, got %d", ctrl.Metrics().IPReuseEvictions.Load())
	}
	if d := pair.CheckEgress("10.196.0.15", "api.stripe.com"); d.Allowed {
		t.Fatalf("recycled IP leaked prior billing tag! decision=%+v", d)
	}
	if d := pair.CheckEgress("10.196.0.15", "erp.example.com"); !d.Allowed {
		t.Fatalf("recycled IP should now be allowed for erp, got %+v", d)
	}
}

func TestHASyncDriftDetectHealAndFailover(t *testing.T) {
	pair, ctrl := setupStack(t, 0, controller.HealPushPassive)
	ctx := context.Background()

	// Inject HA sync drift: HA2 silently stops replicating registered-ip entries to Passive.
	pair.SetDropHASync(true)

	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "p1", Name: "pay-1", Namespace: "payments", PodIP: "10.196.0.42", Phase: "Running"})
	if err := ctrl.FlushDelta(ctx); err != nil {
		t.Fatalf("FlushDelta: %v", err)
	}

	// Verify Active has tag, Passive is missing it!
	if len(pair.SnapshotTags(pair.NameA())["10.196.0.42"]) != 1 {
		t.Fatalf("expected tag on Active %s", pair.NameA())
	}
	if len(pair.SnapshotTags(pair.NameB())["10.196.0.42"]) != 0 {
		t.Fatalf("expected Passive %s to be missing tag due to simulated HA sync drift fault", pair.NameB())
	}

	// Gate with require_ha_sync=true must reject until Passive is healed.
	if resp, code := ctrl.CheckPodReady("10.196.0.42", "payments", true); code != http.StatusServiceUnavailable || !resp.ActiveAcked || resp.PassiveSynced {
		t.Fatalf("expected 503 waiting for passive sync, got %d %+v", code, resp)
	}

	// Run HA sync audit -> detects drift and heals Passive directly.
	rep, err := ctrl.AuditHASync(ctx)
	if err != nil {
		t.Fatalf("AuditHASync: %v", err)
	}
	if len(rep.MissingOnPassive) != 1 || !rep.Healed {
		t.Fatalf("expected 1 missing entry healed, got %+v", rep)
	}
	if ctrl.Metrics().HADriftDetected.Load() != 1 || ctrl.Metrics().HADriftHealed.Load() != 1 {
		t.Fatalf("unexpected drift metrics: detected=%d healed=%d",
			ctrl.Metrics().HADriftDetected.Load(), ctrl.Metrics().HADriftHealed.Load())
	}

	// Gate with require_ha_sync=true now returns 200 OK.
	if resp, code := ctrl.CheckPodReady("10.196.0.42", "payments", true); code != http.StatusOK || !resp.Ready || !resp.PassiveSynced {
		t.Fatalf("expected 200 OK after heal, got %d %+v", code, resp)
	}

	// Trigger live Active/Passive failover: pa-01b becomes Active.
	newActive := pair.Failover()
	if newActive != pair.NameB() {
		t.Fatalf("expected %s to become active, got %s", pair.NameB(), newActive)
	}
	// Existing pod passes immediately on newly active pa-01b because drift was healed!
	if d := pair.CheckEgress("10.196.0.42", "gateway.adyen.com"); !d.Allowed || d.ActivePeer != pair.NameB() {
		t.Fatalf("expected post-failover egress allowed on %s, got %+v", pair.NameB(), d)
	}

	// Controller detects failover and directs new writes to pa-01b.
	flipped, err := ctrl.RefreshHARoles(ctx)
	if err != nil || !flipped || ctrl.ActivePeerName() != pair.NameB() {
		t.Fatalf("expected controller failover to %s, flipped=%v active=%s err=%v", pair.NameB(), flipped, ctrl.ActivePeerName(), err)
	}
	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "p2", Name: "pay-2", Namespace: "payments", PodIP: "10.196.0.99", Phase: "Running"})
	if err := ctrl.FlushDelta(ctx); err != nil {
		t.Fatalf("FlushDelta post-failover: %v", err)
	}
	if d := pair.CheckEgress("10.196.0.99", "gateway.adyen.com"); !d.Allowed || d.ActivePeer != pair.NameB() {
		t.Fatalf("expected new pod allowed on new active %s, got %+v", pair.NameB(), d)
	}
}

func TestStartupReadinessGatedUntilInitialReconcile(t *testing.T) {
	const apiKey = "k"
	var allowReconcile atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowReconcile.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`<response status="success"><result/></response>`))
	}))
	defer srv.Close()

	tg, _ := tagger.New(tagger.Config{ClusterName: "prod"})
	cA, _ := panos.NewClient(panos.PeerConfig{Name: "pa-a", Endpoint: srv.URL, APIKey: apiKey})
	ctrl, err := controller.New(controller.Config{
		Tagger:            tg,
		Peers:             []*panos.Client{cA},
		DeltaRetryBase:    25 * time.Millisecond,
		DeltaRetryMax:     50 * time.Millisecond,
		ReconcileInterval: time.Hour,
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("controller.New: %v", err)
	}

	// Informer sync alone must NOT mark controller ready.
	ctrl.MarkInformerSynced()
	rec := httptest.NewRecorder()
	ctrl.AdminHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 before initial reconcile, got %d", rec.Code)
	}
	if _, code := ctrl.CheckPodReady("10.196.0.10", "billing", false); code != http.StatusServiceUnavailable {
		t.Fatalf("expected CheckPodReady 503 before initial reconcile, got %d", code)
	}

	// Wait until the initial reconcile fails (after client retries) and schedules a controller backoff retry.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = ctrl.Run(ctx) }()
	retryDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(retryDeadline) && ctrl.Metrics().DeltaRetries.Load() == 0 {
		time.Sleep(15 * time.Millisecond)
	}
	if ctrl.Metrics().DeltaRetries.Load() < 1 {
		t.Fatalf("expected controller to schedule a backoff retry after initial reconcile failed")
	}
	if ctrl.IsReady() {
		t.Fatalf("expected IsReady=false while initial reconcile is failing")
	}

	// Allow PAN-OS to respond -> backoff retry converges and flips IsReady=true.
	allowReconcile.Store(true)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if ctrl.IsReady() {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !ctrl.IsReady() {
		t.Fatalf("expected controller to become ready via backoff retry after PAN-OS recovered")
	}

	// Dropping leadership immediately makes /readyz return 503.
	ctrl.SetLeader(false)
	rec2 := httptest.NewRecorder()
	ctrl.AdminHandler().ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec2.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 for standby replica, got %d", rec2.Code)
	}
}

func TestDrainingPodRetainsTagAndYieldsOnIPReuse(t *testing.T) {
	pair, ctrl := setupStack(t, 0, controller.HealPushPassive)
	ctx := context.Background()

	// Pod enters Terminating (Deleting=true) while still draining.
	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "old", Name: "bill-0", Namespace: "billing", PodIP: "10.196.0.30", Phase: "Running", Deleting: true})
	if err := ctrl.FlushDelta(ctx); err != nil {
		t.Fatalf("FlushDelta draining: %v", err)
	}
	if d := pair.CheckEgress("10.196.0.30", "api.stripe.com"); !d.Allowed {
		t.Fatalf("draining pod must retain egress tag until terminal/deleted, got %+v", d)
	}

	// If a new non-deleting pod claims the same IP before the old deleting snapshot is removed,
	// the new pod's namespace wins and the stale billing tag is evicted.
	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "new", Name: "erp-0", Namespace: "erp", PodIP: "10.196.0.30", Phase: "Running", Deleting: false})
	if err := ctrl.FlushDelta(ctx); err != nil {
		t.Fatalf("FlushDelta reuse: %v", err)
	}
	if d := pair.CheckEgress("10.196.0.30", "api.stripe.com"); d.Allowed {
		t.Fatalf("expected stale deleting billing tag to be evicted on IP reuse, got %+v", d)
	}
	if d := pair.CheckEgress("10.196.0.30", "erp.example.com"); !d.Allowed {
		t.Fatalf("expected new erp pod tag to be active, got %+v", d)
	}
}

func TestDynamicNamespaceLabelFilter(t *testing.T) {
	const apiKey = "k"
	const cluster = "prod"
	pair, err := mockpanos.Start(mockpanos.SimConfig{
		APIKey: apiKey,
		Rules: []mockpanos.EgressRule{
			{Name: "billing", RequiredTag: "k8s.cl_prod.ns_billing", AllowedFQDNs: []string{"api.stripe.com"}},
		},
	})
	if err != nil {
		t.Fatalf("mockpanos.Start: %v", err)
	}
	defer pair.Close(context.Background())

	tg, _ := tagger.New(tagger.Config{ClusterName: cluster})
	cA, _ := panos.NewClient(panos.PeerConfig{Name: pair.NameA(), Endpoint: pair.URLA(), APIKey: apiKey})
	ctrl, _ := controller.New(controller.Config{
		Tagger:                 tg,
		Peers:                  []*panos.Client{cA},
		NamespaceFilterEnabled: true,
		Logger:                 slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	ctrl.MarkInitialSynced()

	ctx := context.Background()
	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "u1", Name: "bill-0", Namespace: "billing", PodIP: "10.196.0.50", Phase: "Running"})
	_ = ctrl.FlushDelta(ctx)
	if d := pair.CheckEgress("10.196.0.50", "api.stripe.com"); d.Allowed {
		t.Fatalf("unlabeled namespace must not be tagged")
	}

	// Opt-in label added -> pod immediately tagged on flush.
	ctrl.OnNamespaceUpsert("billing", true)
	_ = ctrl.FlushDelta(ctx)
	if d := pair.CheckEgress("10.196.0.50", "api.stripe.com"); !d.Allowed {
		t.Fatalf("expected labeled namespace pod to be tagged, got %+v", d)
	}
	if ctrl.Metrics().WatchedNamespaces.Load() != 1 {
		t.Fatalf("expected watched_namespaces=1, got %d", ctrl.Metrics().WatchedNamespaces.Load())
	}

	// Opt-in label removed -> pod immediately unregistered on flush.
	ctrl.OnNamespaceUpsert("billing", false)
	_ = ctrl.FlushDelta(ctx)
	if d := pair.CheckEgress("10.196.0.50", "api.stripe.com"); d.Allowed {
		t.Fatalf("expected unlabeled namespace pod to be unregistered, got %+v", d)
	}
}

func TestSplitBrainAndNoActiveDetection(t *testing.T) {
	var stateA, stateB atomic.Value
	stateA.Store("active")
	stateB.Store("active")

	mkPeer := func(st *atomic.Value) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s := st.Load().(string)
			_, _ = w.Write([]byte(`<response status="success"><result><enabled>yes</enabled><group><mode>active-passive</mode><local-info><state>` + s + `</state></local-info></group></result></response>`))
		}))
	}
	srvA := mkPeer(&stateA)
	defer srvA.Close()
	srvB := mkPeer(&stateB)
	defer srvB.Close()

	tg, _ := tagger.New(tagger.Config{ClusterName: "prod"})
	cA, _ := panos.NewClient(panos.PeerConfig{Name: "pa-a", Endpoint: srvA.URL, APIKey: "k"})
	cB, _ := panos.NewClient(panos.PeerConfig{Name: "pa-b", Endpoint: srvB.URL, APIKey: "k"})
	ctrl, _ := controller.New(controller.Config{
		Tagger: tg,
		Peers:  []*panos.Client{cA, cB},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	flipped, err := ctrl.RefreshHARoles(context.Background())
	if !errors.Is(err, controller.ErrSplitBrain) || flipped {
		t.Fatalf("expected ErrSplitBrain without flip, got flipped=%v err=%v", flipped, err)
	}
	if ctrl.Metrics().HASplitBrain.Load() != 1 || ctrl.Metrics().HANoActive.Load() != 0 {
		t.Fatalf("unexpected gauges: split=%d noActive=%d", ctrl.Metrics().HASplitBrain.Load(), ctrl.Metrics().HANoActive.Load())
	}

	stateA.Store("passive")
	stateB.Store("passive")
	flipped, err = ctrl.RefreshHARoles(context.Background())
	if !errors.Is(err, controller.ErrNoActivePeer) || flipped {
		t.Fatalf("expected ErrNoActivePeer without flip, got flipped=%v err=%v", flipped, err)
	}
	if ctrl.Metrics().HASplitBrain.Load() != 0 || ctrl.Metrics().HANoActive.Load() != 1 {
		t.Fatalf("unexpected gauges: split=%d noActive=%d", ctrl.Metrics().HASplitBrain.Load(), ctrl.Metrics().HANoActive.Load())
	}

	stateB.Store("active")
	flipped, err = ctrl.RefreshHARoles(context.Background())
	if err != nil || !flipped || ctrl.ActivePeerName() != "pa-b" {
		t.Fatalf("expected clean flip to pa-b, got flipped=%v active=%s err=%v", flipped, ctrl.ActivePeerName(), err)
	}
	if ctrl.Metrics().HASplitBrain.Load() != 0 || ctrl.Metrics().HANoActive.Load() != 0 {
		t.Fatalf("expected alert gauges cleared after clean HA state")
	}
}

func TestFlushDeltaFailoverAutoRetryAndPartialBatchProgress(t *testing.T) {
	var writesB atomic.Int32
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.FormValue("type") == "op" {
			_, _ = w.Write([]byte(`<response status="success"><result><enabled>yes</enabled><group><local-info><state>passive</state></local-info></group></result></response>`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`<response status="error" code="17"><msg><line>not active</line></msg></response>`))
	}))
	defer srvA.Close()

	var failSecondBatch atomic.Bool
	failSecondBatch.Store(true)
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.FormValue("type") == "op" {
			_, _ = w.Write([]byte(`<response status="success"><result><enabled>yes</enabled><group><local-info><state>active</state></local-info></group></result></response>`))
			return
		}
		n := writesB.Add(1)
		if n == 2 && failSecondBatch.Load() {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`<response status="error" code="17"><msg><line>transient batch 2</line></msg></response>`))
			return
		}
		_, _ = w.Write([]byte(`<response status="success"><result/></response>`))
	}))
	defer srvB.Close()

	tg, _ := tagger.New(tagger.Config{ClusterName: "prod"})
	cA, _ := panos.NewClient(panos.PeerConfig{Name: "pa-a", Endpoint: srvA.URL, APIKey: "k", MaxBatchSize: 1})
	cB, _ := panos.NewClient(panos.PeerConfig{Name: "pa-b", Endpoint: srvB.URL, APIKey: "k", MaxBatchSize: 1})
	ctrl, _ := controller.New(controller.Config{
		Tagger: tg,
		Peers:  []*panos.Client{cA, cB},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	ctrl.MarkInitialSynced()

	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "1", Name: "p1", Namespace: "billing", PodIP: "10.196.0.1", Phase: "Running"})
	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "2", Name: "p2", Namespace: "billing", PodIP: "10.196.0.2", Phase: "Running"})

	// Peer A fails -> FlushDelta discovers failover to B -> batch 1 commits on B, batch 2 fails.
	if err := ctrl.FlushDelta(context.Background()); err == nil {
		t.Fatalf("expected error from batch 2 on pa-b")
	}
	if ctrl.ActivePeerName() != "pa-b" {
		t.Fatalf("expected automatic failover to pa-b, got %s", ctrl.ActivePeerName())
	}
	// Batch 1 (10.196.0.1) must already be ACKed in memory despite batch 2 failing!
	if _, code := ctrl.CheckPodReady("10.196.0.1", "billing", false); code != http.StatusOK {
		t.Fatalf("expected committed batch 1 IP to be ready (200), got %d", code)
	}
	if _, code := ctrl.CheckPodReady("10.196.0.2", "billing", false); code != http.StatusServiceUnavailable {
		t.Fatalf("expected failed batch 2 IP to remain pending (503), got %d", code)
	}

	// Next flush must only send the single remaining IP (1 write, not 2).
	failSecondBatch.Store(false)
	before := writesB.Load()
	if err := ctrl.FlushDelta(context.Background()); err != nil {
		t.Fatalf("second FlushDelta: %v", err)
	}
	if delta := writesB.Load() - before; delta != 1 {
		t.Fatalf("expected only 1 remaining batch write, got %d", delta)
	}
}

func TestHAAuditThrottling(t *testing.T) {
	pair, ctrl := setupStack(t, 0, controller.HealPushPassive)
	pair.SetDropHASync(true)
	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "p1", Name: "pay-1", Namespace: "payments", PodIP: "10.196.0.42", Phase: "Running"})
	_ = ctrl.FlushDelta(context.Background())

	// Fire 5 rapid require_ha_sync=true polls without draining auditCh -> at least 4 throttled.
	for i := 0; i < 5; i++ {
		_, code := ctrl.CheckPodReady("10.196.0.42", "payments", true)
		if code != http.StatusServiceUnavailable {
			t.Fatalf("expected 503, got %d", code)
		}
	}
	if got := ctrl.Metrics().HAAuditThrottled.Load(); got < 4 {
		t.Fatalf("expected >=4 throttled on-demand HA audit triggers, got %d", got)
	}
}

func TestReadyHandlerSecurityAndSplitPorts(t *testing.T) {
	pair, err := mockpanos.Start(mockpanos.SimConfig{APIKey: "k"})
	if err != nil {
		t.Fatalf("mockpanos.Start: %v", err)
	}
	defer pair.Close(context.Background())

	tg, _ := tagger.New(tagger.Config{ClusterName: "prod"})
	cA, _ := panos.NewClient(panos.PeerConfig{Name: pair.NameA(), Endpoint: pair.URLA(), APIKey: "k"})
	ctrl, _ := controller.New(controller.Config{
		Tagger:               tg,
		Peers:                []*panos.Client{cA},
		RequireSourceIPMatch: true,
		EnableDebugState:     false,
		TokenReviewer: func(_ context.Context, token string) (string, bool, error) {
			switch token {
			case "tok-billing":
				return "billing", true, nil
			case "tok-erp":
				return "erp", true, nil
			default:
				return "", false, nil
			}
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	ctrl.MarkInitialSynced()
	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "1", Name: "b0", Namespace: "billing", PodIP: "10.196.0.15", Phase: "Running"})
	_ = ctrl.FlushDelta(context.Background())

	readyH := ctrl.ReadyHandler()
	adminH := ctrl.AdminHandler()

	// Split ports: /metrics, /readyz, /v1/state must be 404 on ready port; /v1/state 404 on admin port.
	for _, path := range []string{"/metrics", "/readyz", "/v1/state"} {
		rec := httptest.NewRecorder()
		readyH.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("ready port %s: got %d, want 404", path, rec.Code)
		}
	}
	recState := httptest.NewRecorder()
	adminH.ServeHTTP(recState, httptest.NewRequest(http.MethodGet, "/v1/state", nil))
	if recState.Code != http.StatusNotFound {
		t.Fatalf("admin port /v1/state with EnableDebugState=false: got %d, want 404", recState.Code)
	}

	// Source IP mismatch -> 403.
	req := httptest.NewRequest(http.MethodGet, "/v1/ready?ip=10.196.0.15&namespace=billing", nil)
	req.RemoteAddr = "10.196.0.99:54321"
	req.Header.Set("Authorization", "Bearer tok-billing")
	rec := httptest.NewRecorder()
	readyH.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("source IP mismatch: got %d, want 403", rec.Code)
	}

	// Missing bearer token -> 401.
	req = httptest.NewRequest(http.MethodGet, "/v1/ready?ip=10.196.0.15&namespace=billing", nil)
	req.RemoteAddr = "10.196.0.15:54321"
	rec = httptest.NewRecorder()
	readyH.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token: got %d, want 401", rec.Code)
	}

	// Wrong namespace token -> 403.
	req = httptest.NewRequest(http.MethodGet, "/v1/ready?ip=10.196.0.15&namespace=billing", nil)
	req.RemoteAddr = "10.196.0.15:54321"
	req.Header.Set("Authorization", "Bearer tok-erp")
	rec = httptest.NewRecorder()
	readyH.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-namespace token: got %d, want 403", rec.Code)
	}

	// Matching IP + matching namespace token -> 200.
	req = httptest.NewRequest(http.MethodGet, "/v1/ready?ip=10.196.0.15&namespace=billing", nil)
	req.RemoteAddr = "[::ffff:10.196.0.15]:54321"
	req.Header.Set("Authorization", "Bearer tok-billing")
	rec = httptest.NewRecorder()
	readyH.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid caller: got %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if ctrl.Metrics().ReadyChecksDenied.Load() != 3 {
		t.Fatalf("expected 3 denied checks recorded, got %d", ctrl.Metrics().ReadyChecksDenied.Load())
	}
}

func TestCertReloaderAndGateTLSWithToken(t *testing.T) {
	dir := t.TempDir()
	certFile := filepath.Join(dir, "tls.crt")
	keyFile := filepath.Join(dir, "tls.key")
	tokFile := filepath.Join(dir, "token")
	writeSelfSignedCert(t, certFile, keyFile, 1)
	if err := os.WriteFile(tokFile, []byte("valid-tok\n"), 0o600); err != nil {
		t.Fatalf("write token: %v", err)
	}

	reloader, err := controller.NewCertReloader(certFile, keyFile)
	if err != nil {
		t.Fatalf("NewCertReloader: %v", err)
	}

	pair, _ := mockpanos.Start(mockpanos.SimConfig{APIKey: "k"})
	defer pair.Close(context.Background())
	tg, _ := tagger.New(tagger.Config{ClusterName: "prod"})
	cA, _ := panos.NewClient(panos.PeerConfig{Name: pair.NameA(), Endpoint: pair.URLA(), APIKey: "k"})
	ctrl, _ := controller.New(controller.Config{
		Tagger: tg,
		Peers:  []*panos.Client{cA},
		TokenReviewer: func(_ context.Context, token string) (string, bool, error) {
			return "billing", token == "valid-tok", nil
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	ctrl.MarkInitialSynced()
	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "1", Name: "b0", Namespace: "billing", PodIP: "10.196.0.15", Phase: "Running"})
	_ = ctrl.FlushDelta(context.Background())

	ln, err := tls.Listen("tcp", "127.0.0.1:0", reloader.TLSConfig())
	if err != nil {
		t.Fatalf("tls.Listen: %v", err)
	}
	srv := &http.Server{Handler: ctrl.ReadyHandler()}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	baseURL := "https://" + ln.Addr().String()

	res, err := gate.WaitForTag(context.Background(), gate.Options{
		ControllerURL:   baseURL,
		PodIP:           "10.196.0.15",
		Namespace:       "billing",
		TLSCAFile:       certFile,
		BearerTokenFile: tokFile,
		PollInterval:    10 * time.Millisecond,
		Timeout:         2 * time.Second,
	})
	if err != nil || !res.Ready {
		t.Fatalf("WaitForTag over TLS failed: res=%+v err=%v", res, err)
	}

	// Wrong namespace must fail fast in 1 attempt (HTTP 403), not spin until timeout.
	failRes, err := gate.WaitForTag(context.Background(), gate.Options{
		ControllerURL:   baseURL,
		PodIP:           "10.196.0.15",
		Namespace:       "erp",
		TLSCAFile:       certFile,
		BearerTokenFile: tokFile,
		PollInterval:    10 * time.Millisecond,
		Timeout:         2 * time.Second,
	})
	if err == nil || failRes.LastHTTPCode != http.StatusForbidden || failRes.Attempts != 1 {
		t.Fatalf("expected immediate 403 fail-fast in 1 attempt, got attempts=%d code=%d err=%v", failRes.Attempts, failRes.LastHTTPCode, err)
	}

	// Rotate certificate on disk and verify CertReloader serves serial=2.
	writeSelfSignedCert(t, certFile, keyFile, 2)
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(certFile, future, future)
	_ = os.Chtimes(keyFile, future, future)
	tlsCert, err := reloader.GetCertificate(nil)
	if err != nil {
		t.Fatalf("GetCertificate after reload: %v", err)
	}
	leaf, err := x509.ParseCertificate(tlsCert.Certificate[0])
	if err != nil || leaf.SerialNumber.Int64() != 2 {
		t.Fatalf("expected reloaded cert serial=2, got leaf=%v err=%v", leaf, err)
	}
}

func writeSelfSignedCert(t *testing.T, certFile, keyFile string, serial int64) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(serial),
		Subject:               pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("MarshalECPrivateKey: %v", err)
	}
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write cert: %v", err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
}

func TestProactiveTTLRefreshWhenPANOSOmitsTimeout(t *testing.T) {
	var (
		mu             sync.Mutex
		registeredIPs  = map[string]string{"10.196.0.10": "k8s.cl_prod.ns_billing", "10.192.17.99": "manual.ops.jumphost"}
		registerCmds   []string
		unregisterCmds []string
	)

	// Mimic real PAN-OS 11.1 XML API: show object registered-ip all omits timeout="..." on <member>.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		reqType := r.FormValue("type")
		cmd := r.FormValue("cmd")
		w.Header().Set("Content-Type", "application/xml")

		mu.Lock()
		defer mu.Unlock()
		switch reqType {
		case "op":
			if strings.Contains(cmd, "<registered-ip>") {
				var b strings.Builder
				b.WriteString(`<response status="success"><result>`)
				for ip, tag := range registeredIPs {
					fmt.Fprintf(&b, `<entry ip="%s" from_agent="0" persistent="0" from_cloud="0"><tag><member>%s</member></tag></entry>`, ip, tag)
				}
				fmt.Fprintf(&b, `<count>%d</count></result></response>`, len(registeredIPs))
				_, _ = w.Write([]byte(b.String()))
				return
			}
			_, _ = w.Write([]byte(`<response status="success"><result><enabled>no</enabled></result></response>`))
		case "user-id":
			if strings.Contains(cmd, "<register>") {
				registerCmds = append(registerCmds, cmd)
				if strings.Contains(cmd, `ip="10.196.0.10"`) {
					registeredIPs["10.196.0.10"] = "k8s.cl_prod.ns_billing"
				}
				if strings.Contains(cmd, `ip="10.196.0.11"`) {
					registeredIPs["10.196.0.11"] = "k8s.cl_prod.ns_billing"
				}
			}
			if strings.Contains(cmd, "<unregister>") {
				unregisterCmds = append(unregisterCmds, cmd)
				if strings.Contains(cmd, `ip="10.196.0.10"`) {
					delete(registeredIPs, "10.196.0.10")
				}
			}
			_, _ = w.Write([]byte(`<response status="success"><result><uid-response><version>2.0</version><payload><register/></payload></uid-response></result></response>`))
		default:
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	var (
		clockMu sync.Mutex
		now     = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	tg, err := tagger.New(tagger.Config{ClusterName: "prod"})
	if err != nil {
		t.Fatalf("tagger.New: %v", err)
	}
	client, err := panos.NewClient(panos.PeerConfig{Name: "fw-1", Endpoint: srv.URL, APIKey: "k"})
	if err != nil {
		t.Fatalf("panos.NewClient: %v", err)
	}
	ctrl, err := controller.New(controller.Config{
		Tagger:        tg,
		Peers:         []*panos.Client{client},
		TagTTLSeconds: 600, // refresh window = 5m
		Now:           nowFn,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("controller.New: %v", err)
	}

	ctx := context.Background()
	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "1", Name: "b0", Namespace: "billing", PodIP: "10.196.0.10", Phase: "Running"})

	// 1. First reconcile after restart: firewall already has 10.196.0.10 with no timeout attribute
	//    and controller has no local timestamp, so it must proactively refresh once (without touching unmanaged tag).
	if err := ctrl.ReconcileFull(ctx); err != nil {
		t.Fatalf("ReconcileFull #1: %v", err)
	}
	mu.Lock()
	if len(registerCmds) != 1 || !strings.Contains(registerCmds[0], `ip="10.196.0.10"`) || !strings.Contains(registerCmds[0], `timeout="600"`) {
		mu.Unlock()
		t.Fatalf("expected 1 post-restart refresh for 10.196.0.10 with timeout=600, got %v", registerCmds)
	}
	if strings.Contains(registerCmds[0], "manual.ops.jumphost") || len(unregisterCmds) != 0 {
		mu.Unlock()
		t.Fatalf("unmanaged tag must not be touched; reg=%v unreg=%v", registerCmds, unregisterCmds)
	}
	mu.Unlock()

	// 2. Just before TTL/2 (4m59s): must NOT refresh again.
	advance(4*time.Minute + 59*time.Second)
	if err := ctrl.ReconcileFull(ctx); err != nil {
		t.Fatalf("ReconcileFull #2: %v", err)
	}
	mu.Lock()
	if len(registerCmds) != 1 {
		mu.Unlock()
		t.Fatalf("expected no refresh at 4m59s (< TTL/2), got %d calls", len(registerCmds))
	}
	mu.Unlock()

	// 3. At TTL/2 (5m00s): must proactively refresh 10.196.0.10.
	advance(1 * time.Second)
	if err := ctrl.ReconcileFull(ctx); err != nil {
		t.Fatalf("ReconcileFull #3: %v", err)
	}
	mu.Lock()
	if len(registerCmds) != 2 || !strings.Contains(registerCmds[1], `ip="10.196.0.10"`) {
		mu.Unlock()
		t.Fatalf("expected refresh at 5m00s (== TTL/2), got %v", registerCmds)
	}
	mu.Unlock()

	// 4. Register a second pod via FlushDelta at t=+7m00s (2m after b0 refresh).
	//    At t=+10m00s (b0 age=5m, b1 age=3m), ReconcileFull must refresh ONLY b0, not b1.
	advance(2 * time.Minute)
	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "2", Name: "b1", Namespace: "billing", PodIP: "10.196.0.11", Phase: "Running"})
	if err := ctrl.FlushDelta(ctx); err != nil {
		t.Fatalf("FlushDelta b1: %v", err)
	}
	advance(3 * time.Minute)
	if err := ctrl.ReconcileFull(ctx); err != nil {
		t.Fatalf("ReconcileFull #4: %v", err)
	}
	mu.Lock()
	if len(registerCmds) != 4 {
		mu.Unlock()
		t.Fatalf("expected 4 total register calls (init, b0@5m, b1 delta, b0@10m), got %d: %v", len(registerCmds), registerCmds)
	}
	last := registerCmds[3]
	mu.Unlock()
	if !strings.Contains(last, `ip="10.196.0.10"`) || strings.Contains(last, `ip="10.196.0.11"`) {
		t.Fatalf("expected only b0 (10.196.0.10) refreshed at t=+10m, got %s", last)
	}

	// 5. Deleting b0 clears its local timestamp; if it reappears externally before FlushDelta,
	//    ReconcileFull treats its age as unknown and refreshes it.
	ctrl.OnPodDelete(tagger.PodSnapshot{Namespace: "billing", Name: "b0"})
	if err := ctrl.FlushDelta(ctx); err != nil {
		t.Fatalf("FlushDelta delete b0: %v", err)
	}
	mu.Lock()
	registeredIPs["10.196.0.10"] = "k8s.cl_prod.ns_billing"
	mu.Unlock()
	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "3", Name: "b0", Namespace: "billing", PodIP: "10.196.0.10", Phase: "Running"})
	if err := ctrl.ReconcileFull(ctx); err != nil {
		t.Fatalf("ReconcileFull #5: %v", err)
	}
	mu.Lock()
	gotCalls := len(registerCmds)
	last = registerCmds[gotCalls-1]
	mu.Unlock()
	if gotCalls != 5 || !strings.Contains(last, `ip="10.196.0.10"`) {
		t.Fatalf("expected unknown-age refresh after delete+reseed, got calls=%d last=%s", gotCalls, last)
	}
}

func TestProactiveTTLRefreshRespectsReportedTimeout(t *testing.T) {
	var (
		reportedTTL   atomic.Int64
		registerCount atomic.Int64
	)
	reportedTTL.Store(500) // > TTL/2 (300)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/xml")
		switch r.FormValue("type") {
		case "op":
			fmt.Fprintf(w, `<response status="success"><result><entry ip="10.196.0.10" persistent="0"><tag><member timeout="%d">k8s.cl_prod.ns_billing</member></tag></entry></result></response>`, reportedTTL.Load())
		case "user-id":
			registerCount.Add(1)
			_, _ = w.Write([]byte(`<response status="success"><result><uid-response><version>2.0</version><payload><register/></payload></uid-response></result></response>`))
		}
	}))
	defer srv.Close()

	tg, _ := tagger.New(tagger.Config{ClusterName: "prod"})
	client, _ := panos.NewClient(panos.PeerConfig{Name: "fw-1", Endpoint: srv.URL, APIKey: "k"})
	ctrl, _ := controller.New(controller.Config{
		Tagger:        tg,
		Peers:         []*panos.Client{client},
		TagTTLSeconds: 600,
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "1", Name: "b0", Namespace: "billing", PodIP: "10.196.0.10", Phase: "Running"})

	// When PAN-OS explicitly reports timeout=500 (> 300), do NOT refresh even with empty local timestamp.
	if err := ctrl.ReconcileFull(context.Background()); err != nil {
		t.Fatalf("ReconcileFull (ttl=500): %v", err)
	}
	if got := registerCount.Load(); got != 0 {
		t.Fatalf("expected 0 refreshes when reported timeout=500 > 300, got %d", got)
	}

	// When PAN-OS explicitly reports timeout=100 (< 300), DO refresh.
	reportedTTL.Store(100)
	if err := ctrl.ReconcileFull(context.Background()); err != nil {
		t.Fatalf("ReconcileFull (ttl=100): %v", err)
	}
	if got := registerCount.Load(); got != 1 {
		t.Fatalf("expected 1 refresh when reported timeout=100 < 300, got %d", got)
	}
}
