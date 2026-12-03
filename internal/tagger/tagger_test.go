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

package tagger

import (
	"strings"
	"testing"
)

func TestTagForNamespaceAndLimits(t *testing.T) {
	tg, err := New(Config{
		ClusterName: "gke-prod-app-01",
		ExcludeNamespaces: map[string]struct{}{
			"kube-system": {},
		},
	})
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}

	got := tg.TagForNamespace("billing")
	want := "k8s.cl_gke-prod-app-01.ns_billing"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if !tg.IsManagedTag(got) {
		t.Fatalf("expected %q to be managed", got)
	}
	if tg.IsManagedTag("manual.ops.allow") {
		t.Fatalf("unrelated tag must not be managed")
	}
	if tg.IsManagedTag("k8s.cl_other-cluster.ns_billing") {
		t.Fatalf("other cluster tag must not be managed")
	}

	longA := tg.TagForNamespace(strings.Repeat("a", 120) + "-1")
	longB := tg.TagForNamespace(strings.Repeat("a", 120) + "-2")
	if len(longA) > MaxPANUSTagLen || len(longB) > MaxPANUSTagLen {
		t.Fatalf("tag exceeded PAN-OS 127-char limit: %d / %d", len(longA), len(longB))
	}
	if longA == longB {
		t.Fatalf("expected deterministic hash suffix to distinguish truncated tags: %q", longA)
	}
	if !tg.IsManagedTag(longA) {
		t.Fatalf("truncated tag must retain managed prefix: %q", longA)
	}
}

func TestEligibleExclusions(t *testing.T) {
	tg, err := New(Config{
		ClusterName:       "prod-euc01",
		ExcludeNamespaces: ParseNamespaceList("kube-system,kube-public"),
	})
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}

	cases := []struct {
		name       string
		pod        PodSnapshot
		wantOK     bool
		wantReason string
	}{
		{
			name:   "running workload pod",
			pod:    PodSnapshot{Name: "api-1", Namespace: "billing", PodIP: "10.196.0.15", Phase: "Running"},
			wantOK: true,
		},
		{
			name:   "pending pod with IP assigned (init container stage - must register early!)",
			pod:    PodSnapshot{Name: "job-1", Namespace: "billing", PodIP: "10.196.0.16", Phase: "Pending"},
			wantOK: true,
		},
		{
			name:       "hostNetwork pod excluded to prevent tagging node IP",
			pod:        PodSnapshot{Name: "node-agent", Namespace: "billing", PodIP: "10.193.3.4", HostNetwork: true, Phase: "Running"},
			wantOK:     false,
			wantReason: "host_network_excluded",
		},
		{
			name:       "excluded namespace",
			pod:        PodSnapshot{Name: "coredns-1", Namespace: "kube-system", PodIP: "10.196.0.2", Phase: "Running"},
			wantOK:     false,
			wantReason: "namespace_excluded",
		},
		{
			name:       "terminal succeeded job",
			pod:        PodSnapshot{Name: "job-done", Namespace: "billing", PodIP: "10.196.0.17", Phase: "Succeeded"},
			wantOK:     false,
			wantReason: "pod_terminal_succeeded",
		},
		{
			name:   "deleting pod remains eligible while draining",
			pod:    PodSnapshot{Name: "api-old", Namespace: "billing", PodIP: "10.196.0.18", Phase: "Running", Deleting: true},
			wantOK: true,
		},
		{
			name:       "no pod IP yet",
			pod:        PodSnapshot{Name: "sched", Namespace: "billing", PodIP: "", Phase: "Pending"},
			wantOK:     false,
			wantReason: "no_pod_ip",
		},
		{
			name:       "ipv6 disabled by default",
			pod:        PodSnapshot{Name: "v6", Namespace: "billing", PodIP: "fd00::1", Phase: "Running"},
			wantOK:     false,
			wantReason: "ipv6_disabled",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tag, ok, reason := tg.Eligible(tc.pod)
			if ok != tc.wantOK {
				t.Fatalf("got ok=%v (reason=%q), want %v", ok, reason, tc.wantOK)
			}
			if !tc.wantOK && reason != tc.wantReason {
				t.Fatalf("got reason=%q, want %q", reason, tc.wantReason)
			}
			if tc.wantOK && tag != "k8s.cl_prod-euc01.ns_billing" {
				t.Fatalf("unexpected tag %q", tag)
			}
		})
	}
}

func TestEligibleIPsDualStackAndEqual(t *testing.T) {
	v4Only, err := New(Config{ClusterName: "prod-euc01", AllowIPv6: false})
	if err != nil {
		t.Fatalf("New v4Only: %v", err)
	}
	dual, err := New(Config{ClusterName: "prod-euc01", AllowIPv6: true})
	if err != nil {
		t.Fatalf("New dual: %v", err)
	}

	pod := PodSnapshot{
		UID:       "ds-1",
		Name:      "web-0",
		Namespace: "billing",
		PodIP:     "10.196.0.25",
		PodIPs:    []string{"10.196.0.25", "::ffff:10.196.0.25", "fd00:10::25", "127.0.0.1", "fe80::1"},
		Phase:     "Running",
	}

	_, ipsV4, ok, reason := v4Only.EligibleIPs(pod)
	if !ok || len(ipsV4) != 1 || ipsV4[0] != "10.196.0.25" {
		t.Fatalf("v4Only got ok=%v ips=%v reason=%q, want [10.196.0.25]", ok, ipsV4, reason)
	}

	_, ipsDual, ok, reason := dual.EligibleIPs(pod)
	if !ok || len(ipsDual) != 2 || ipsDual[0] != "10.196.0.25" || ipsDual[1] != "fd00:10::25" {
		t.Fatalf("dual got ok=%v ips=%v reason=%q, want [10.196.0.25 fd00:10::25]", ok, ipsDual, reason)
	}

	same := pod
	same.PodIPs = []string{"10.196.0.25", "::ffff:10.196.0.25", "fd00:10::25", "127.0.0.1", "fe80::1"}
	if !pod.Equal(same) {
		t.Fatalf("expected identical PodSnapshots to be Equal")
	}
	diff := pod
	diff.PodIPs = []string{"10.196.0.25"}
	if pod.Equal(diff) {
		t.Fatalf("expected PodSnapshots with different PodIPs not to be Equal")
	}
}
