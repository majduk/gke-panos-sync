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
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"github.com/example/pan-k8s-dag-poc/internal/controller"
	"github.com/example/pan-k8s-dag-poc/internal/panos"
	"github.com/example/pan-k8s-dag-poc/internal/tagger"
)

func main() {
	mode := flag.String("mode", envOr("CONTROLLER_MODE", "k8s"), "Event source mode: k8s (client-go SharedInformer) or sim (HTTP /_sim/pods)")
	kubeconfig := flag.String("kubeconfig", os.Getenv("KUBECONFIG"), "Optional kubeconfig path (defaults to in-cluster SA config)")
	cluster := flag.String("cluster", envOr("CLUSTER_NAME", "gke-prod-app-01"), "GKE cluster name embedded in PAN-OS tags")
	tagPrefix := flag.String("tag-prefix", envOr("TAG_PREFIX", "k8s"), "Root tag prefix (default: k8s -> k8s.cl_<cluster>.ns_<ns>)")
	nsSelector := flag.String("namespace-label-selector", envOr("NAMESPACE_LABEL_SELECTOR", "pan-dag-egress=enabled"), "Dynamic Namespace label selector in k8s mode (set empty string to disable)")
	includeNS := flag.String("include-namespaces", os.Getenv("INCLUDE_NAMESPACES"), "Optional static comma-separated namespace allowlist")
	excludeNS := flag.String("exclude-namespaces", envOr("EXCLUDE_NAMESPACES", "kube-system,kube-public,kube-node-lease,gke-managed-system"), "Comma-separated namespaces to skip")
	allowIPv6 := flag.Bool("allow-ipv6", envBool("ALLOW_IPV6", false), "Register IPv6 addresses from dual-stack status.podIPs")

	peerAName := flag.String("peer-a-name", envOr("PAN_PEER_A_NAME", "pan-fw-01a"), "PAN-OS HA peer A hostname")
	peerAURL := flag.String("peer-a-url", envOr("PAN_PEER_A_URL", "http://127.0.0.1:18441"), "PAN-OS HA peer A management URL")
	peerBName := flag.String("peer-b-name", envOr("PAN_PEER_B_NAME", "pan-fw-01b"), "PAN-OS HA peer B hostname")
	peerBURL := flag.String("peer-b-url", os.Getenv("PAN_PEER_B_URL"), "Optional PAN-OS HA peer B management URL (enables Active/Standby HA audit)")

	apiKey := flag.String("api-key", os.Getenv("PAN_API_KEY"), "Shared fallback PAN-OS XML-API key (prefer mounted --api-key-file for rotation)")
	apiKeyFile := flag.String("api-key-file", os.Getenv("PAN_API_KEY_FILE"), "Shared hot-reloaded PAN-OS XML-API key file (e.g. Secret Manager CSI / K8s Secret volume)")
	peerAKeyFile := flag.String("peer-a-api-key-file", os.Getenv("PAN_PEER_A_API_KEY_FILE"), "Optional per-peer hot-reloaded API key file for peer A")
	peerBKeyFile := flag.String("peer-b-api-key-file", os.Getenv("PAN_PEER_B_API_KEY_FILE"), "Optional per-peer hot-reloaded API key file for peer B")
	caFile := flag.String("tls-ca-file", os.Getenv("PAN_TLS_CA_FILE"), "Optional PEM CA bundle for PAN-OS mgmt TLS verification")
	insecure := flag.Bool("tls-insecure", envBool("PAN_TLS_INSECURE", false), "Skip PAN-OS TLS cert verification (allowed in --mode=sim only)")

	ttlSec := flag.Int("tag-ttl-seconds", 3600, "PAN-OS registered-ip timeout TTL in seconds (refreshed at < TTL/2)")
	debounce := flag.Duration("debounce", 25*time.Millisecond, "Coalescing debounce window for burst Pod updates")
	deltaRetryBase := flag.Duration("delta-retry-base", 200*time.Millisecond, "Initial backoff duration after a failed delta/initial sync")
	deltaRetryMax := flag.Duration("delta-retry-max", 30*time.Second, "Maximum backoff cap for failed delta/initial sync retries")
	reconcileEvery := flag.Duration("reconcile-interval", 5*time.Minute, "Full Active peer reconciliation interval")
	haAuditEvery := flag.Duration("ha-audit-interval", 30*time.Second, "Active-vs-Passive HA sync drift audit interval")
	haAuditMin := flag.Duration("ha-audit-min-interval", 2*time.Second, "Minimum cooldown between on-demand /v1/ready?require_ha_sync=true audits")
	haHealMode := flag.String("ha-heal-mode", envOr("HA_HEAL_MODE", "push-passive"), "HA drift heal mode: push-passive | retouch-active | detect-only")

	listenAddr := flag.String("listen-addr", envOr("LISTEN_ADDR", ":8080"), "Workload-facing HTTP(S) listen address for /v1/ready")
	adminListenAddr := flag.String("admin-listen-addr", envOr("ADMIN_LISTEN_ADDR", ":9090"), "Internal operations HTTP listen address for /healthz, /readyz, /metrics")
	tlsCertFile := flag.String("tls-cert-file", os.Getenv("TLS_CERT_FILE"), "Optional TLS certificate PEM file for --listen-addr (hot-reloaded)")
	tlsKeyFile := flag.String("tls-key-file", os.Getenv("TLS_KEY_FILE"), "Optional TLS private key PEM file for --listen-addr (hot-reloaded)")
	readyCheckSourceIP := flag.String("ready-check-source-ip", os.Getenv("READY_CHECK_SOURCE_IP"), "Require caller RemoteAddr == queried ip on /v1/ready (default: true in k8s, false in sim)")
	readyAuthMode := flag.String("ready-auth-mode", envOr("READY_AUTH_MODE", "none"), "Additional /v1/ready auth mode: none | tokenreview")
	readyTokenAudience := flag.String("ready-token-audience", os.Getenv("READY_TOKEN_AUDIENCE"), "Optional expected audience for Kubernetes TokenReview")
	enableDebugState := flag.Bool("enable-debug-state", envBool("ENABLE_DEBUG_STATE", false), "Expose GET /v1/state on --admin-listen-addr (disabled by default)")

	leaderElect := flag.Bool("leader-elect", envBool("LEADER_ELECT", false), "Enable Kubernetes Lease leader election for multi-replica HA deployments")
	leaderElectNS := flag.String("leader-elect-namespace", envOr("LEADER_ELECT_NAMESPACE", "pan-dag-system"), "Namespace storing the leader-election Lease")
	leaderElectName := flag.String("leader-elect-lease-name", envOr("LEADER_ELECT_LEASE_NAME", "pan-dag-controller-leader"), "Name of the leader-election Lease")
	leaderElectID := flag.String("leader-elect-id", envOr("POD_NAME", ""), "Unique identity for leader election (defaults to hostname)")
	flag.Parse()

	log := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if *mode != "k8s" && *mode != "sim" {
		log.Error("unknown --mode (expected k8s or sim)", "mode", *mode)
		os.Exit(1)
	}
	if *insecure {
		if *mode == "k8s" {
			log.Error("--tls-insecure is forbidden in --mode=k8s; configure --tls-ca-file instead")
			os.Exit(1)
		}
		log.Warn("TLS certificate verification disabled (--tls-insecure); use strictly for local sim")
	}
	if (*tlsCertFile == "") != (*tlsKeyFile == "") {
		log.Error("both --tls-cert-file and --tls-key-file must be set together")
		os.Exit(1)
	}

	peerAKey := envOr("PAN_PEER_A_API_KEY", *apiKey)
	peerBKey := envOr("PAN_PEER_B_API_KEY", *apiKey)
	resolvedPeerAKeyFile := firstNonEmpty(*peerAKeyFile, *apiKeyFile)
	resolvedPeerBKeyFile := firstNonEmpty(*peerBKeyFile, *apiKeyFile)
	if resolvedPeerAKeyFile == "" && peerAKey == "" {
		log.Error("peer A credentials required (--peer-a-api-key-file, --api-key-file, PAN_PEER_A_API_KEY, or PAN_API_KEY)")
		os.Exit(1)
	}
	if *peerBURL != "" && resolvedPeerBKeyFile == "" && peerBKey == "" {
		log.Error("peer B credentials required (--peer-b-api-key-file, --api-key-file, PAN_PEER_B_API_KEY, or PAN_API_KEY)")
		os.Exit(1)
	}

	checkSourceIP := *mode == "k8s"
	if strings.TrimSpace(*readyCheckSourceIP) != "" {
		parsed, err := strconv.ParseBool(strings.TrimSpace(*readyCheckSourceIP))
		if err != nil {
			log.Error("invalid --ready-check-source-ip boolean", "value", *readyCheckSourceIP, "err", err)
			os.Exit(1)
		}
		checkSourceIP = parsed
	}

	var (
		clientset     *kubernetes.Clientset
		tokenReviewer controller.TokenReviewFunc
	)
	if *mode == "k8s" {
		var err error
		clientset, err = controller.BuildK8sClientset(*kubeconfig)
		if err != nil {
			log.Error("failed to initialize kubernetes client", "err", err)
			os.Exit(1)
		}
	}

	switch strings.ToLower(strings.TrimSpace(*readyAuthMode)) {
	case "", "none":
	case "tokenreview":
		if clientset == nil {
			log.Error("--ready-auth-mode=tokenreview requires --mode=k8s")
			os.Exit(1)
		}
		tokenReviewer = controller.NewK8sTokenReviewer(clientset, strings.TrimSpace(*readyTokenAudience))
		log.Info("enabled Kubernetes TokenReview auth on /v1/ready", "audience", strings.TrimSpace(*readyTokenAudience))
	default:
		log.Error("unknown --ready-auth-mode (expected none or tokenreview)", "mode", *readyAuthMode)
		os.Exit(1)
	}

	tg, err := tagger.New(tagger.Config{
		ClusterName:       *cluster,
		TagPrefix:         *tagPrefix,
		IncludeNamespaces: tagger.ParseNamespaceList(*includeNS),
		ExcludeNamespaces: tagger.ParseNamespaceList(*excludeNS),
		AllowIPv6:         *allowIPv6,
	})
	if err != nil {
		log.Error("invalid tagger config", "err", err)
		os.Exit(1)
	}

	peerA, err := panos.NewClient(panos.PeerConfig{
		Name:               *peerAName,
		Endpoint:           *peerAURL,
		APIKey:             peerAKey,
		APIKeyFile:         resolvedPeerAKeyFile,
		TLSCAFile:          *caFile,
		InsecureSkipVerify: *insecure,
	})
	if err != nil {
		log.Error("init peer A client failed", "err", err)
		os.Exit(1)
	}
	peers := []*panos.Client{peerA}
	if *peerBURL != "" {
		peerB, err := panos.NewClient(panos.PeerConfig{
			Name:               *peerBName,
			Endpoint:           *peerBURL,
			APIKey:             peerBKey,
			APIKeyFile:         resolvedPeerBKeyFile,
			TLSCAFile:          *caFile,
			InsecureSkipVerify: *insecure,
		})
		if err != nil {
			log.Error("init peer B client failed", "err", err)
			os.Exit(1)
		}
		peers = append(peers, peerB)
	}

	nsFilterEnabled := *mode == "k8s" && strings.TrimSpace(*nsSelector) != ""
	ctrl, err := controller.New(controller.Config{
		Tagger:                 tg,
		Peers:                  peers,
		TagTTLSeconds:          *ttlSec,
		DebounceWindow:         *debounce,
		DeltaRetryBase:         *deltaRetryBase,
		DeltaRetryMax:          *deltaRetryMax,
		ReconcileInterval:      *reconcileEvery,
		HAAuditInterval:        *haAuditEvery,
		HAAuditMinInterval:     *haAuditMin,
		HAHealMode:             controller.HAHealMode(*haHealMode),
		NamespaceFilterEnabled: nsFilterEnabled,
		RequireSourceIPMatch:   checkSourceIP,
		TokenReviewer:          tokenReviewer,
		EnableDebugState:       *enableDebugState,
		EnableSimEndpoints:     *mode == "sim",
		Logger:                 log,
	})
	if err != nil {
		log.Error("init controller failed", "err", err)
		os.Exit(1)
	}
	if *mode == "k8s" && *leaderElect {
		ctrl.SetLeader(false)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	readySrv := &http.Server{
		Addr:              *listenAddr,
		Handler:           ctrl.ReadyHandler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	var adminSrv *http.Server
	if strings.TrimSpace(*adminListenAddr) == "" || *adminListenAddr == *listenAddr {
		if *mode == "k8s" {
			log.Error("--admin-listen-addr must be set and distinct from --listen-addr in --mode=k8s")
			os.Exit(1)
		}
		readySrv.Handler = ctrl.Handler()
	} else {
		adminSrv = &http.Server{
			Addr:              *adminListenAddr,
			Handler:           ctrl.AdminHandler(),
			ReadHeaderTimeout: 5 * time.Second,
		}
	}

	if *tlsCertFile != "" {
		reloader, err := controller.NewCertReloader(*tlsCertFile, *tlsKeyFile)
		if err != nil {
			log.Error("failed to load server TLS cert/key", "err", err)
			os.Exit(1)
		}
		readySrv.TLSConfig = reloader.TLSConfig()
	}

	go func() {
		log.Info("ready server listening",
			"addr", readySrv.Addr,
			"tls", readySrv.TLSConfig != nil,
			"check_source_ip", checkSourceIP,
			"auth_mode", *readyAuthMode,
			"mode", *mode,
			"managed_prefix", tg.ManagedPrefix(),
		)
		var serveErr error
		if readySrv.TLSConfig != nil {
			serveErr = readySrv.ListenAndServeTLS("", "")
		} else {
			serveErr = readySrv.ListenAndServe()
		}
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			log.Error("ready HTTP server error", "err", serveErr)
			stop()
		}
	}()

	if adminSrv != nil {
		go func() {
			log.Info("admin server listening",
				"addr", adminSrv.Addr,
				"debug_state", *enableDebugState,
			)
			if err := adminSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Error("admin HTTP server error", "err", err)
				stop()
			}
		}()
	}

	runController := func(runCtx context.Context) {
		if *mode == "k8s" {
			if err := controller.StartK8sInformers(runCtx, clientset, *reconcileEvery, *nsSelector, ctrl, log); err != nil {
				if !errors.Is(err, context.Canceled) {
					log.Error("failed to start kubernetes informers", "err", err)
					stop()
				}
				return
			}
		} else {
			ctrl.MarkInformerSynced()
			log.Info("running in standalone simulator mode; inject pods via POST /_sim/pods")
		}
		if err := ctrl.Run(runCtx); err != nil && !errors.Is(err, context.Canceled) {
			log.Error("controller stopped with error", "err", err)
			stop()
		}
	}

	if *mode == "k8s" && *leaderElect {
		id := strings.TrimSpace(*leaderElectID)
		if id == "" {
			host, err := os.Hostname()
			if err != nil || host == "" {
				log.Error("could not determine leader-election identity; set --leader-elect-id or POD_NAME", "err", err)
				os.Exit(1)
			}
			id = host
		}
		lock := &resourcelock.LeaseLock{
			LeaseMeta: metav1.ObjectMeta{
				Name:      *leaderElectName,
				Namespace: *leaderElectNS,
			},
			Client: clientset.CoordinationV1(),
			LockConfig: resourcelock.ResourceLockConfig{
				Identity: id,
			},
		}
		log.Info("starting Kubernetes leader election",
			"identity", id, "namespace", *leaderElectNS, "lease", *leaderElectName)
		leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
			Lock:            lock,
			ReleaseOnCancel: true,
			LeaseDuration:   15 * time.Second,
			RenewDeadline:   10 * time.Second,
			RetryPeriod:     2 * time.Second,
			Callbacks: leaderelection.LeaderCallbacks{
				OnStartedLeading: func(leadCtx context.Context) {
					log.Info("acquired leader lease; starting reconciliation", "identity", id)
					ctrl.SetLeader(true)
					runController(leadCtx)
				},
				OnStoppedLeading: func() {
					ctrl.SetLeader(false)
					if ctx.Err() == nil {
						log.Error("lost leader lease; exiting cleanly for restart", "identity", id)
						stop()
					} else {
						log.Info("released leader lease on shutdown", "identity", id)
					}
				},
				OnNewLeader: func(current string) {
					if current == id {
						return
					}
					log.Info("observed current leader", "leader", current, "identity", id)
				},
			},
		})
	} else {
		runController(ctx)
	}

	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = readySrv.Shutdown(shutCtx)
	if adminSrv != nil {
		_ = adminSrv.Shutdown(shutCtx)
	}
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

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
