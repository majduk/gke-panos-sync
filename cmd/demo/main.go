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

package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"time"

	"github.com/example/pan-k8s-dag-poc/internal/controller"
	"github.com/example/pan-k8s-dag-poc/internal/gate"
	"github.com/example/pan-k8s-dag-poc/internal/mockpanos"
	"github.com/example/pan-k8s-dag-poc/internal/panos"
	"github.com/example/pan-k8s-dag-poc/internal/tagger"
)

func main() {
	const (
		cluster = "gke-prod-app-01"
		apiKey  = "poc-panos-secret-key"
	)
	prefix := fmt.Sprintf("k8s.cl_%s.ns_", cluster)

	banner("PAN-OS K8s DAG PoC: XML-API (type=user-id), HA Sync Drift Audit & Job Gate")

	// 1. Start mock PAN-OS Active/Standby HA pair (pa-01a Active, pa-01b Passive).
	pair, err := mockpanos.Start(mockpanos.SimConfig{
		APIKey:             apiKey,
		PeerAName:          "pan-fw-01a",
		PeerBName:          "pan-fw-01b",
		APILatency:         120 * time.Millisecond, // realistic PAN-OS mgmt-plane XML-API latency
		HAReplicationDelay: 25 * time.Millisecond,
		Rules: []mockpanos.EgressRule{
			{Name: "gke-billing-egress", RequiredTag: prefix + "billing", AllowedFQDNs: []string{"api.stripe.com"}},
			{Name: "gke-erp-egress", RequiredTag: prefix + "erp", AllowedFQDNs: []string{"erp.example.com"}},
			{Name: "gke-payments-egress", RequiredTag: prefix + "payments", AllowedFQDNs: []string{"gateway.adyen.com"}},
		},
	})
	must(err)
	defer pair.Close(context.Background())

	// Seed an unrelated static PAN-OS tag to prove the controller never modifies unmanaged tags.
	pair.SeedStaticTag("10.192.17.99", "manual.ops.jumphost")

	fmt.Printf("Mock PAN-OS HA Pair started:\n  • %s (Active) : %s\n  • %s (Passive): %s\n  • Simulated XML-API latency: 120ms | Unmanaged tag seeded: 10.192.17.99 -> manual.ops.jumphost\n",
		pair.NameA(), pair.URLA(), pair.NameB(), pair.URLB())

	// 2. Start controller wired via real PAN-OS XML-API client (X-PAN-KEY header auth).
	tg, err := tagger.New(tagger.Config{
		ClusterName:       cluster,
		ExcludeNamespaces: tagger.ParseNamespaceList("kube-system,kube-public"),
	})
	must(err)

	clientA, err := panos.NewClient(panos.PeerConfig{Name: pair.NameA(), Endpoint: pair.URLA(), APIKey: apiKey})
	must(err)
	clientB, err := panos.NewClient(panos.PeerConfig{Name: pair.NameB(), Endpoint: pair.URLB(), APIKey: apiKey})
	must(err)

	ctrl, err := controller.New(controller.Config{
		Tagger:            tg,
		Peers:             []*panos.Client{clientA, clientB},
		TagTTLSeconds:     3600,
		DebounceWindow:    20 * time.Millisecond,
		ReconcileInterval: 10 * time.Minute,
		HAAuditInterval:   10 * time.Minute, // triggered explicitly in demo for deterministic output
		HAHealMode:        controller.HealPushPassive,
		Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	must(err)
	ctrl.MarkInitialSynced()

	ctrlSrv := httptest.NewServer(ctrl.Handler())
	defer ctrlSrv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = ctrl.Run(ctx) }()
	time.Sleep(40 * time.Millisecond)

	// -------------------------------------------------------------------------
	section("1. Namespace-Only Tagging, hostNetwork Exclusion & Unmanaged Tag Safety")
	// -------------------------------------------------------------------------
	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "pod-1", Name: "billing-api-0", Namespace: "billing", PodIP: "10.196.0.15", Phase: "Running"})
	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "pod-2", Name: "node-exporter", Namespace: "billing", PodIP: "10.193.3.4", HostNetwork: true, Phase: "Running"})

	res, err := gate.WaitForTag(ctx, gate.Options{
		ControllerURL: ctrlSrv.URL,
		PodIP:         "10.196.0.15",
		Namespace:     "billing",
		PollInterval:  20 * time.Millisecond,
		Timeout:       3 * time.Second,
	})
	must(err)
	fmt.Printf("  billing/billing-api-0 (10.196.0.15) synced -> tag=%s in %s\n", res.ExpectedTag, res.Elapsed.Round(time.Millisecond))
	printDecision("billing pod -> api.stripe.com      ", pair.CheckEgress("10.196.0.15", "api.stripe.com"))
	printDecision("billing pod -> evil.example.com    ", pair.CheckEgress("10.196.0.15", "evil.example.com"))
	printDecision("hostNetwork node IP -> stripe.com  ", pair.CheckEgress("10.193.3.4", "api.stripe.com"))
	must(ctrl.ReconcileFull(ctx))
	fmt.Printf("  Unmanaged static tag check         : 10.192.17.99 -> %v (preserved!)\n", pair.SnapshotTags(pair.NameA())["10.192.17.99"])

	// -------------------------------------------------------------------------
	section("2. Short-Lived Job Startup Race: Ungated vs. wait-for-fw Init-Container")
	// -------------------------------------------------------------------------
	// 2a. Ungated job fires outbound request immediately at t=0ms (before 20ms debounce + 120ms API RTT).
	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "job-ungated", Name: "invoice-ungated", Namespace: "billing", PodIP: "10.196.0.21", Phase: "Running"})
	ungatedDec := pair.CheckEgress("10.196.0.21", "api.stripe.com")
	printDecision("UNGATED Job at t=0ms               ", ungatedDec)

	// 2b. Gated job blocks in init-container (wait-for-fw) until PAN-OS ACKs tag registration.
	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "job-gated", Name: "invoice-gated", Namespace: "billing", PodIP: "10.196.0.22", Phase: "Pending"})
	gateRes, err := gate.WaitForTag(ctx, gate.Options{
		ControllerURL: ctrlSrv.URL,
		PodIP:         "10.196.0.22",
		Namespace:     "billing",
		PollInterval:  15 * time.Millisecond,
		Timeout:       3 * time.Second,
	})
	must(err)
	gatedDec := pair.CheckEgress("10.196.0.22", "api.stripe.com")
	printDecision(fmt.Sprintf("GATED Job after %3dms (%d polls)   ", gateRes.Elapsed.Milliseconds(), gateRes.Attempts), gatedDec)

	// -------------------------------------------------------------------------
	section("3. Recycled Pod IP Safety (10.196.0.15: billing -> erp)")
	// -------------------------------------------------------------------------
	// Check gate BEFORE eviction completes -> must return 409 Conflict!
	conflictResp, conflictCode := ctrl.CheckPodReady("10.196.0.15", "erp", false)
	fmt.Printf("  Pre-eviction /v1/ready for erp     : HTTP %d (%s)\n", conflictCode, conflictResp.Reason)

	ctrl.OnPodDelete(tagger.PodSnapshot{UID: "pod-1", Name: "billing-api-0", Namespace: "billing"})
	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "pod-3", Name: "erp-worker-0", Namespace: "erp", PodIP: "10.196.0.15", Phase: "Pending"})
	erpRes, err := gate.WaitForTag(ctx, gate.Options{
		ControllerURL: ctrlSrv.URL,
		PodIP:         "10.196.0.15",
		Namespace:     "erp",
		PollInterval:  15 * time.Millisecond,
		Timeout:       3 * time.Second,
	})
	must(err)
	fmt.Printf("  Post-eviction /v1/ready for erp    : HTTP 200 (tag=%s, elapsed=%s)\n", erpRes.ExpectedTag, erpRes.Elapsed.Round(time.Millisecond))
	printDecision("recycled IP -> api.stripe.com (old)", pair.CheckEgress("10.196.0.15", "api.stripe.com"))
	printDecision("recycled IP -> erp.example.com    (new)", pair.CheckEgress("10.196.0.15", "erp.example.com"))

	// -------------------------------------------------------------------------
	section("4. HA Sync Drift Simulation: Silent HA2 Sync Drop -> Audit -> Auto-Heal")
	// -------------------------------------------------------------------------
	pair.SetDropHASync(true)
	fmt.Printf("  Fault injected: HA2 registered-ip replication DROPPED (HA link still reports 'up')\n")

	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "pod-4", Name: "pay-svc-0", Namespace: "payments", PodIP: "10.196.0.42", Phase: "Running"})
	_, err = gate.WaitForTag(ctx, gate.Options{
		ControllerURL: ctrlSrv.URL,
		PodIP:         "10.196.0.42",
		Namespace:     "payments",
		PollInterval:  15 * time.Millisecond,
		Timeout:       3 * time.Second,
	})
	must(err)
	time.Sleep(40 * time.Millisecond)

	fmt.Printf("  Before audit -> Active  (%s) 10.196.0.42: %v\n", pair.NameA(), pair.SnapshotTags(pair.NameA())["10.196.0.42"])
	fmt.Printf("  Before audit -> Passive (%s) 10.196.0.42: %v  <-- MISSING (HA sync drift!)\n", pair.NameB(), pair.SnapshotTags(pair.NameB())["10.196.0.42"])

	preHealResp, preHealCode := ctrl.CheckPodReady("10.196.0.42", "payments", true)
	fmt.Printf("  Gate (require_ha_sync=true)        : HTTP %d (%s)\n", preHealCode, preHealResp.Reason)

	report, err := ctrl.AuditHASync(ctx)
	must(err)
	fmt.Printf("  HA Audit result                    : missing=%d stale=%d heal_mode=%s healed=%v\n",
		len(report.MissingOnPassive), len(report.StaleOnPassive), report.HealMode, report.Healed)
	fmt.Printf("  After heal   -> Passive (%s) 10.196.0.42: %v  <-- SYNCED!\n", pair.NameB(), pair.SnapshotTags(pair.NameB())["10.196.0.42"])

	postHealResp, postHealCode := ctrl.CheckPodReady("10.196.0.42", "payments", true)
	fmt.Printf("  Gate (require_ha_sync=true)        : HTTP %d (active_acked=%v passive_synced=%v)\n",
		postHealCode, postHealResp.ActiveAcked, postHealResp.PassiveSynced)

	// -------------------------------------------------------------------------
	section("5. Live Active/Passive HA Failover (pa-01a -> pa-01b)")
	// -------------------------------------------------------------------------
	newActive := pair.Failover()
	fmt.Printf("  Triggered failover! New Active firewall: %s\n", newActive)
	printDecision("existing payments pod post-failover", pair.CheckEgress("10.196.0.42", "gateway.adyen.com"))

	flipped, err := ctrl.RefreshHARoles(ctx)
	must(err)
	fmt.Printf("  Controller HA role discovery       : flipped=%v primary_write_target=%s\n", flipped, ctrl.ActivePeerName())

	ctrl.OnPodUpsert(tagger.PodSnapshot{UID: "pod-5", Name: "pay-svc-1", Namespace: "payments", PodIP: "10.196.0.99", Phase: "Running"})
	_, err = gate.WaitForTag(ctx, gate.Options{
		ControllerURL: ctrlSrv.URL,
		PodIP:         "10.196.0.99",
		Namespace:     "payments",
		PollInterval:  15 * time.Millisecond,
		Timeout:       3 * time.Second,
	})
	must(err)
	printDecision("new pod registered on pa-01b       ", pair.CheckEgress("10.196.0.99", "gateway.adyen.com"))

	// -------------------------------------------------------------------------
	section("Prometheus /metrics Snapshot")
	// -------------------------------------------------------------------------
	mResp, err := http.Get(ctrlSrv.URL + "/metrics")
	must(err)
	body, _ := io.ReadAll(mResp.Body)
	_ = mResp.Body.Close()
	for _, line := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		if !strings.HasPrefix(line, "#") {
			fmt.Printf("  %s\n", line)
		}
	}
	fmt.Println()
}

func banner(title string) {
	line := strings.Repeat("=", len(title)+4)
	fmt.Printf("\n%s\n  %s\n%s\n", line, title, line)
}

func section(title string) {
	fmt.Printf("\n--- %s ---\n", title)
}

func printDecision(label string, d mockpanos.EgressDecision) {
	verdict := "DENIED "
	if d.Allowed {
		verdict = "ALLOWED"
	}
	fmt.Printf("  %s: [%s] peer=%s rule=%s (%s)\n", label, verdict, d.ActivePeer, d.Rule, d.Reason)
}

func must(err error) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: %v\n", err)
		os.Exit(1)
	}
}
