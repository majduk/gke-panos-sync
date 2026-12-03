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

package metrics

import (
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
)

// Registry exposes thread-safe Prometheus text-format metrics without external deps.
type Registry struct {
	DesiredPods          atomic.Int64
	RegisterOps          atomic.Int64
	UnregisterOps        atomic.Int64
	IPReuseEvictions     atomic.Int64
	ExcludedHostNetPods  atomic.Int64
	HADriftDetected      atomic.Int64
	HADriftHealed        atomic.Int64
	HADriftRemaining     atomic.Int64
	HAFailoversDetected  atomic.Int64
	HASplitBrain         atomic.Int64
	HANoActive           atomic.Int64
	IsLeader             atomic.Int64
	InitialSynced        atomic.Int64
	WatchedNamespaces    atomic.Int64
	ReconcileRuns        atomic.Int64
	HAAuditRuns          atomic.Int64
	HAAuditThrottled     atomic.Int64
	DeltaRetries         atomic.Int64
	APIErrors            atomic.Int64
	ReadyChecksOK        atomic.Int64
	ReadyChecksPending   atomic.Int64
	ReadyChecksConflict  atomic.Int64
	ReadyChecksDenied    atomic.Int64
	LastSyncDurationMs   atomic.Int64

	mu         sync.RWMutex
	activePeer string
}

// New creates a fresh metrics registry.
func New() *Registry {
	return &Registry{}
}

// SetActivePeer records which HA peer name is currently recognized as active.
func (r *Registry) SetActivePeer(name string) {
	r.mu.Lock()
	r.activePeer = name
	r.mu.Unlock()
}

// ServeHTTP writes metrics in Prometheus text exposition format (0.0.4).
func (r *Registry) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	r.mu.RLock()
	active := r.activePeer
	r.mu.RUnlock()

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	fmt.Fprintf(w, "# HELP pan_dag_desired_pods Number of eligible Kubernetes pods tracked for PAN-OS DAG tagging.\n")
	fmt.Fprintf(w, "# TYPE pan_dag_desired_pods gauge\n")
	fmt.Fprintf(w, "pan_dag_desired_pods %d\n", r.DesiredPods.Load())

	fmt.Fprintf(w, "# HELP pan_dag_register_total Total IP-to-tag registrations pushed to PAN-OS.\n")
	fmt.Fprintf(w, "# TYPE pan_dag_register_total counter\n")
	fmt.Fprintf(w, "pan_dag_register_total %d\n", r.RegisterOps.Load())

	fmt.Fprintf(w, "# HELP pan_dag_unregister_total Total IP-to-tag unregistrations pushed to PAN-OS.\n")
	fmt.Fprintf(w, "# TYPE pan_dag_unregister_total counter\n")
	fmt.Fprintf(w, "pan_dag_unregister_total %d\n", r.UnregisterOps.Load())

	fmt.Fprintf(w, "# HELP pan_dag_ip_reuse_evictions_total Stale namespace tags explicitly unregistered before reusing a recycled Pod IP.\n")
	fmt.Fprintf(w, "# TYPE pan_dag_ip_reuse_evictions_total counter\n")
	fmt.Fprintf(w, "pan_dag_ip_reuse_evictions_total %d\n", r.IPReuseEvictions.Load())

	fmt.Fprintf(w, "# HELP pan_dag_excluded_hostnetwork_pods_total Pods skipped because hostNetwork=true.\n")
	fmt.Fprintf(w, "# TYPE pan_dag_excluded_hostnetwork_pods_total counter\n")
	fmt.Fprintf(w, "pan_dag_excluded_hostnetwork_pods_total %d\n", r.ExcludedHostNetPods.Load())

	fmt.Fprintf(w, "# HELP pan_dag_ha_drift_detected_total Total IP-to-tag drift entries found between Active and Passive peers (HA sync drift monitor).\n")
	fmt.Fprintf(w, "# TYPE pan_dag_ha_drift_detected_total counter\n")
	fmt.Fprintf(w, "pan_dag_ha_drift_detected_total %d\n", r.HADriftDetected.Load())

	fmt.Fprintf(w, "# HELP pan_dag_ha_drift_healed_total Total IP-to-tag drift entries auto-healed on Passive peer.\n")
	fmt.Fprintf(w, "# TYPE pan_dag_ha_drift_healed_total counter\n")
	fmt.Fprintf(w, "pan_dag_ha_drift_healed_total %d\n", r.HADriftHealed.Load())

	fmt.Fprintf(w, "# HELP pan_dag_ha_drift_remaining Current unresolved IP-to-tag drift entries between Active and Passive peers.\n")
	fmt.Fprintf(w, "# TYPE pan_dag_ha_drift_remaining gauge\n")
	fmt.Fprintf(w, "pan_dag_ha_drift_remaining %d\n", r.HADriftRemaining.Load())

	fmt.Fprintf(w, "# HELP pan_dag_ha_failovers_detected_total Total Active/Passive HA role transitions observed.\n")
	fmt.Fprintf(w, "# TYPE pan_dag_ha_failovers_detected_total counter\n")
	fmt.Fprintf(w, "pan_dag_ha_failovers_detected_total %d\n", r.HAFailoversDetected.Load())

	fmt.Fprintf(w, "# HELP pan_dag_ha_split_brain 1 if more than one PAN-OS peer reports active simultaneously, else 0.\n")
	fmt.Fprintf(w, "# TYPE pan_dag_ha_split_brain gauge\n")
	fmt.Fprintf(w, "pan_dag_ha_split_brain %d\n", r.HASplitBrain.Load())

	fmt.Fprintf(w, "# HELP pan_dag_ha_no_active 1 if zero PAN-OS peers report active, else 0.\n")
	fmt.Fprintf(w, "# TYPE pan_dag_ha_no_active gauge\n")
	fmt.Fprintf(w, "pan_dag_ha_no_active %d\n", r.HANoActive.Load())

	fmt.Fprintf(w, "# HELP pan_dag_is_leader 1 if this controller replica currently holds the leader lease, else 0.\n")
	fmt.Fprintf(w, "# TYPE pan_dag_is_leader gauge\n")
	fmt.Fprintf(w, "pan_dag_is_leader %d\n", r.IsLeader.Load())

	fmt.Fprintf(w, "# HELP pan_dag_initial_synced 1 once informer sync and initial PAN-OS reconciliation have completed, else 0.\n")
	fmt.Fprintf(w, "# TYPE pan_dag_initial_synced gauge\n")
	fmt.Fprintf(w, "pan_dag_initial_synced %d\n", r.InitialSynced.Load())

	fmt.Fprintf(w, "# HELP pan_dag_watched_namespaces Number of namespaces matching the dynamic label selector (0 if disabled).\n")
	fmt.Fprintf(w, "# TYPE pan_dag_watched_namespaces gauge\n")
	fmt.Fprintf(w, "pan_dag_watched_namespaces %d\n", r.WatchedNamespaces.Load())

	fmt.Fprintf(w, "# HELP pan_dag_reconcile_runs_total Total periodic full reconciliation passes completed.\n")
	fmt.Fprintf(w, "# TYPE pan_dag_reconcile_runs_total counter\n")
	fmt.Fprintf(w, "pan_dag_reconcile_runs_total %d\n", r.ReconcileRuns.Load())

	fmt.Fprintf(w, "# HELP pan_dag_ha_audit_runs_total Total Active-vs-Passive HA sync audit passes completed.\n")
	fmt.Fprintf(w, "# TYPE pan_dag_ha_audit_runs_total counter\n")
	fmt.Fprintf(w, "pan_dag_ha_audit_runs_total %d\n", r.HAAuditRuns.Load())

	fmt.Fprintf(w, "# HELP pan_dag_ha_audit_throttled_total On-demand HA audit triggers coalesced due to cooldown or active run.\n")
	fmt.Fprintf(w, "# TYPE pan_dag_ha_audit_throttled_total counter\n")
	fmt.Fprintf(w, "pan_dag_ha_audit_throttled_total %d\n", r.HAAuditThrottled.Load())

	fmt.Fprintf(w, "# HELP pan_dag_delta_retries_total Scheduled exponential-backoff retries after failed delta or initial syncs.\n")
	fmt.Fprintf(w, "# TYPE pan_dag_delta_retries_total counter\n")
	fmt.Fprintf(w, "pan_dag_delta_retries_total %d\n", r.DeltaRetries.Load())

	fmt.Fprintf(w, "# HELP pan_dag_api_errors_total Total PAN-OS XML-API request errors.\n")
	fmt.Fprintf(w, "# TYPE pan_dag_api_errors_total counter\n")
	fmt.Fprintf(w, "pan_dag_api_errors_total %d\n", r.APIErrors.Load())

	fmt.Fprintf(w, "# HELP pan_dag_ready_checks_total Init-container /v1/ready gate checks by outcome.\n")
	fmt.Fprintf(w, "# TYPE pan_dag_ready_checks_total counter\n")
	fmt.Fprintf(w, "pan_dag_ready_checks_total{result=\"ready\"} %d\n", r.ReadyChecksOK.Load())
	fmt.Fprintf(w, "pan_dag_ready_checks_total{result=\"pending\"} %d\n", r.ReadyChecksPending.Load())
	fmt.Fprintf(w, "pan_dag_ready_checks_total{result=\"conflict\"} %d\n", r.ReadyChecksConflict.Load())
	fmt.Fprintf(w, "pan_dag_ready_checks_total{result=\"denied\"} %d\n", r.ReadyChecksDenied.Load())

	fmt.Fprintf(w, "# HELP pan_dag_last_sync_duration_milliseconds Duration of the most recent PAN-OS user-id batch sync.\n")
	fmt.Fprintf(w, "# TYPE pan_dag_last_sync_duration_milliseconds gauge\n")
	fmt.Fprintf(w, "pan_dag_last_sync_duration_milliseconds %d\n", r.LastSyncDurationMs.Load())

	if active != "" {
		fmt.Fprintf(w, "# HELP pan_dag_ha_active_peer_info Currently active PAN-OS HA peer (value is always 1).\n")
		fmt.Fprintf(w, "# TYPE pan_dag_ha_active_peer_info gauge\n")
		fmt.Fprintf(w, "pan_dag_ha_active_peer_info{peer=%q} 1\n", active)
	}
}
