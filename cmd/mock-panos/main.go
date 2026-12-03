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
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/example/pan-k8s-dag-poc/internal/mockpanos"
)

func main() {
	mode := flag.String("mode", envOr("MOCK_MODE", "pair"), "Run mode: pair (both HA peers in one process) or node (single HA VM peer)")
	apiKey := flag.String("api-key", envOr("PAN_API_KEY", "poc-panos-api-key"), "Required X-PAN-KEY header value")
	cluster := flag.String("cluster", envOr("CLUSTER_NAME", "gke-prod-app-01"), "Cluster name for default sample DAG egress rules")
	latency := flag.Duration("api-latency", 50*time.Millisecond, "Simulated PAN-OS XML-API write latency")
	haDelay := flag.Duration("ha-delay", 15*time.Millisecond, "Simulated async HA2 replication delay")
	dropHA := flag.Bool("drop-ha-sync", false, "Start with simulated HA2 registered-ip sync drop enabled")

	// Pair-mode flags (single-host local run).
	addrA := flag.String("addr-a", "127.0.0.1:18441", "[pair mode] Listen address for Peer A (initially Active)")
	addrB := flag.String("addr-b", "127.0.0.1:18442", "[pair mode] Listen address for Peer B (initially Passive)")

	// Node-mode flags (2 separate zonal GCE VMs behind GCP Internal Passthrough NLB).
	nodeName := flag.String("name", envOr("NODE_NAME", "pan-fw-01a"), "[node mode] Local firewall hostname")
	peerName := flag.String("peer-name", envOr("PEER_NAME", "pan-fw-01b"), "[node mode] Remote HA peer hostname")
	peerURL := flag.String("peer-url", os.Getenv("PEER_URL"), "[node mode] Remote HA peer API base URL (e.g. http://10.192.0.6:8441)")
	apiAddr := flag.String("api-addr", envOr("API_ADDR", "0.0.0.0:8441"), "[node mode] XML-API listen address")
	healthAddr := flag.String("health-addr", envOr("HEALTH_ADDR", "0.0.0.0:8081"), "[node mode] GCP LB HTTP health-check listen address (200=active, 503=passive)")
	initialRole := flag.String("initial-role", envOr("INITIAL_ROLE", "active"), "[node mode] Initial HA role: active | passive")
	flag.Parse()

	prefix := fmt.Sprintf("k8s.cl_%s.ns_", *cluster)
	rules := []mockpanos.EgressRule{
		{Name: "gke-billing-egress", RequiredTag: prefix + "billing", AllowedFQDNs: []string{"api.stripe.com", "*.billing.example.com"}},
		{Name: "gke-erp-egress", RequiredTag: prefix + "erp", AllowedFQDNs: []string{"erp.example.com", "auth.microsoftonline.com"}},
		{Name: "gke-payments-egress", RequiredTag: prefix + "payments", AllowedFQDNs: []string{"gateway.adyen.com"}},
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	switch *mode {
	case "pair":
		pair, err := mockpanos.Start(mockpanos.SimConfig{
			APIKey:             *apiKey,
			AddrA:              *addrA,
			AddrB:              *addrB,
			APILatency:         *latency,
			HAReplicationDelay: *haDelay,
			DropHASync:         *dropHA,
			Rules:              rules,
		})
		if err != nil {
			slog.Error("failed to start mock PAN-OS HA pair", "err", err)
			os.Exit(1)
		}
		pair.SeedStaticTag("10.192.17.99", "manual.ops.jumphost")
		slog.Info("mock PAN-OS HA pair running",
			"peer_a", pair.NameA(), "url_a", pair.URLA(),
			"peer_b", pair.NameB(), "url_b", pair.URLB(),
			"api_latency", latency.String(),
			"drop_ha_sync", *dropHA,
		)
		<-sigCh
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = pair.Close(ctx)

	case "node":
		node, err := mockpanos.StartNode(mockpanos.NodeConfig{
			Name:               *nodeName,
			PeerName:           *peerName,
			PeerURL:            *peerURL,
			APIAddr:            *apiAddr,
			HealthAddr:         *healthAddr,
			APIKey:             *apiKey,
			InitiallyActive:    *initialRole == "active",
			APILatency:         *latency,
			HAReplicationDelay: *haDelay,
			DropHASync:         *dropHA,
			Rules:              rules,
		})
		if err != nil {
			slog.Error("failed to start mock PAN-OS HA node", "err", err)
			os.Exit(1)
		}
		node.SeedStaticTag("10.192.17.99", "manual.ops.jumphost")
		slog.Info("mock PAN-OS HA node running",
			"name", *nodeName,
			"initial_role", *initialRole,
			"api_url", node.APIURL(),
			"health_url", node.HealthURL(),
			"peer_url", *peerURL,
			"api_latency", latency.String(),
		)
		<-sigCh
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = node.Close(ctx)

	default:
		slog.Error("invalid --mode (expected pair or node)", "mode", *mode)
		os.Exit(1)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
