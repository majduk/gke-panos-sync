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

package mockpanos_test

import (
	"context"
	"net/http"
	"testing"

	"github.com/example/pan-k8s-dag-poc/internal/mockpanos"
	"github.com/example/pan-k8s-dag-poc/internal/panos"
)

func TestDistributedTwoNodeReplicationHealthAndFailover(t *testing.T) {
	const apiKey = "dist-key"
	nodeA, err := mockpanos.StartNode(mockpanos.NodeConfig{
		Name:            "pan-fw-01a",
		PeerName:        "pan-fw-01b",
		APIAddr:         "127.0.0.1:0",
		HealthAddr:      "127.0.0.1:0",
		APIKey:          apiKey,
		InitiallyActive: true,
	})
	if err != nil {
		t.Fatalf("StartNode A: %v", err)
	}
	defer nodeA.Close(context.Background())

	nodeB, err := mockpanos.StartNode(mockpanos.NodeConfig{
		Name:            "pan-fw-01b",
		PeerName:        "pan-fw-01a",
		PeerURL:         nodeA.APIURL(),
		APIAddr:         "127.0.0.1:0",
		HealthAddr:      "127.0.0.1:0",
		APIKey:          apiKey,
		InitiallyActive: false,
	})
	if err != nil {
		t.Fatalf("StartNode B: %v", err)
	}
	defer nodeB.Close(context.Background())
	nodeA.SetPeerURL(nodeB.APIURL())

	// Active responds 200 on health check; Passive responds 503 (drives real GCP ILB failover).
	checkHealth := func(u string, want int) {
		t.Helper()
		resp, err := http.Get(u + "/_ha/healthz")
		if err != nil {
			t.Fatalf("GET %s: %v", u, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s healthz = %d, want %d", u, resp.StatusCode, want)
		}
	}
	checkHealth(nodeA.HealthURL(), http.StatusOK)
	checkHealth(nodeB.HealthURL(), http.StatusServiceUnavailable)

	// XML-API write to A replicates over HTTP HA2 to B.
	cA, _ := panos.NewClient(panos.PeerConfig{Name: "pa-01a", Endpoint: nodeA.APIURL(), APIKey: apiKey})
	cB, _ := panos.NewClient(panos.PeerConfig{Name: "pa-01b", Endpoint: nodeB.APIURL(), APIKey: apiKey})
	ctx := context.Background()

	if err := cA.ApplyTagDiff(ctx, []panos.TagMapping{{IP: "10.196.0.10", Tag: "k8s.cl_test.ns_billing"}}, nil, 300); err != nil {
		t.Fatalf("ApplyTagDiff A: %v", err)
	}
	tagsB, err := cB.ListRegisteredIPs(ctx)
	if err != nil {
		t.Fatalf("ListRegisteredIPs B: %v", err)
	}
	if _, ok := tagsB["10.196.0.10"]["k8s.cl_test.ns_billing"]; !ok {
		t.Fatalf("expected HA2 replication to peer B, got %+v", tagsB)
	}

	// Trigger failover via POST /_sim/failover on A -> B becomes Active (200), A becomes Passive (503).
	resp, err := http.Post(nodeA.APIURL()+"/_sim/failover", "", nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("failover failed: resp=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	checkHealth(nodeA.HealthURL(), http.StatusServiceUnavailable)
	checkHealth(nodeB.HealthURL(), http.StatusOK)
}
