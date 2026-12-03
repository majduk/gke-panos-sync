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
	"os"
	"strconv"
	"time"

	"github.com/example/pan-k8s-dag-poc/internal/gate"
)

// wait-for-fw is a lightweight Kubernetes init-container binary that blocks
// main container startup until the pan-k8s-dag-controller confirms the Pod's IP
// is registered exclusively to its namespace tag on the active PAN-OS firewall
// (and optionally synced to the passive HA peer).
func main() {
	controllerURL := flag.String("controller-url", envOr("CONTROLLER_URL", "http://pan-dag-controller.pan-dag-system.svc.cluster.local:8080"), "Controller base URL")
	podIP := flag.String("pod-ip", os.Getenv("POD_IP"), "Pod IP (populated via Kubernetes Downward API status.podIP)")
	namespace := flag.String("namespace", os.Getenv("POD_NAMESPACE"), "Pod namespace (populated via Downward API metadata.namespace)")
	requireHA := flag.Bool("require-ha-sync", envBool("REQUIRE_HA_SYNC", false), "Also wait until passive HA peer has verified the tag")
	tlsCAFile := flag.String("tls-ca-file", os.Getenv("CONTROLLER_TLS_CA_FILE"), "Optional PEM CA bundle for verifying controller HTTPS certificate")
	tokenFile := flag.String("token-file", os.Getenv("CONTROLLER_TOKEN_FILE"), "Optional projected ServiceAccount bearer token file for TokenReview auth")
	poll := flag.Duration("poll-interval", 50*time.Millisecond, "Polling interval")
	timeout := flag.Duration("timeout", 15*time.Second, "Maximum wait time before exiting non-zero (fail-closed)")
	flag.Parse()

	res, err := gate.WaitForTag(context.Background(), gate.Options{
		ControllerURL:   *controllerURL,
		PodIP:           *podIP,
		Namespace:       *namespace,
		RequireHASync:   *requireHA,
		TLSCAFile:       *tlsCAFile,
		BearerTokenFile: *tokenFile,
		PollInterval:    *poll,
		Timeout:         *timeout,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "[wait-for-fw] FAIL-CLOSED: ip=%s ns=%s err=%v\n", *podIP, *namespace, err)
		os.Exit(1)
	}
	fmt.Printf("[wait-for-fw] READY: ip=%s ns=%s tag=%s active_peer=%s passive_synced=%v attempts=%d elapsed=%s\n",
		res.IP, res.Namespace, res.ExpectedTag, res.ActivePeer, res.PassiveSynced, res.Attempts, res.Elapsed.Round(time.Millisecond))
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	}
	return fallback
}
