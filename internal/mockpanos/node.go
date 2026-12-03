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

package mockpanos

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// NodeConfig configures a single distributed simulated PAN-OS VM-Series instance
// meant to run on its own GCE VM (e.g., pa-01a in europe-west1-b, pa-01b in europe-west1-c).
type NodeConfig struct {
	Name                string        // e.g., "pan-fw-01a"
	PeerName            string        // e.g., "pan-fw-01b"
	PeerURL             string        // e.g., "http://10.192.0.6:8441" (over VPC HA2 path)
	APIAddr             string        // e.g., "0.0.0.0:8441"
	HealthAddr          string        // e.g., "0.0.0.0:8081" (200 when active, 503 when passive for GCP ILB)
	APIKey              string        // Required X-PAN-KEY header (also authenticates HA2 peer calls)
	InitiallyActive     bool
	APILatency          time.Duration
	HAReplicationDelay  time.Duration
	DropHASync          bool
	RejectPassiveWrites bool
	Rules               []EgressRule
}

// Node runs a single PAN-OS XML-API firewall instance that communicates with its
// HA peer over real HTTP calls (for cross-VM HA2 replication & failover) and exposes
// a GCP LB health-check endpoint that returns 200 OK ONLY while Active.
type Node struct {
	mu                  sync.RWMutex
	name                string
	peerName            string
	peerURL             string
	apiKey              string
	active              bool
	apiLatency          time.Duration
	haReplicationDelay  time.Duration
	dropHASync          bool
	rejectPassiveWrites bool
	haSyncDroppedCount  int64
	haSyncSentCount     int64
	haSyncFailedCount   int64
	writeCalls          int64
	readCalls           int64
	records             map[string]map[string]tagRecord
	rules               []EgressRule

	httpClient   *http.Client
	apiServer    *http.Server
	healthServer *http.Server
	apiURL       string
	healthURL    string
}

// StartNode launches a standalone HA node listening on APIAddr and (optionally) HealthAddr.
func StartNode(cfg NodeConfig) (*Node, error) {
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("mockpanos node: APIKey is required")
	}
	if cfg.Name == "" {
		cfg.Name = "pan-fw-01a"
	}
	if cfg.APIAddr == "" {
		cfg.APIAddr = "0.0.0.0:8441"
	}

	n := &Node{
		name:                cfg.Name,
		peerName:            cfg.PeerName,
		peerURL:             strings.TrimRight(strings.TrimSpace(cfg.PeerURL), "/"),
		apiKey:              cfg.APIKey,
		active:              cfg.InitiallyActive,
		apiLatency:          cfg.APILatency,
		haReplicationDelay:  cfg.HAReplicationDelay,
		dropHASync:          cfg.DropHASync,
		rejectPassiveWrites: cfg.RejectPassiveWrites,
		records:             make(map[string]map[string]tagRecord),
		rules:               append([]EgressRule(nil), cfg.Rules...),
		httpClient:          &http.Client{Timeout: 3 * time.Second},
	}

	apiLn, err := net.Listen("tcp", cfg.APIAddr)
	if err != nil {
		return nil, fmt.Errorf("listen API %s: %w", cfg.APIAddr, err)
	}
	apiMux := http.NewServeMux()
	apiMux.HandleFunc("/api/", n.handleXMLAPI)
	apiMux.HandleFunc("/_ha/replicate", n.handleHAReplicate)
	apiMux.HandleFunc("/_ha/set-role", n.handleHASetRole)
	apiMux.HandleFunc("/_ha/healthz", n.handleHealthz)
	apiMux.HandleFunc("/_sim/status", n.handleStatus)
	apiMux.HandleFunc("/_sim/failover", n.handleFailover)
	apiMux.HandleFunc("/_sim/ha-sync-drop", n.handleToggleHASyncDrop)
	apiMux.HandleFunc("/_sim/latency", n.handleSetLatency)
	apiMux.HandleFunc("/_sim/check-egress", n.handleCheckEgress)

	n.apiURL = "http://" + apiLn.Addr().String()
	n.apiServer = &http.Server{Handler: apiMux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = n.apiServer.Serve(apiLn) }()

	if cfg.HealthAddr != "" {
		hLn, err := net.Listen("tcp", cfg.HealthAddr)
		if err != nil {
			_ = n.apiServer.Shutdown(context.Background())
			return nil, fmt.Errorf("listen health %s: %w", cfg.HealthAddr, err)
		}
		hMux := http.NewServeMux()
		hMux.HandleFunc("/_ha/healthz", n.handleHealthz)
		hMux.HandleFunc("/", n.handleHealthz)
		n.healthURL = "http://" + hLn.Addr().String()
		n.healthServer = &http.Server{Handler: hMux, ReadHeaderTimeout: 5 * time.Second}
		go func() { _ = n.healthServer.Serve(hLn) }()
	}

	return n, nil
}

// APIURL returns the bound HTTP base URL for XML-API requests.
func (n *Node) APIURL() string { return n.apiURL }

// HealthURL returns the bound HTTP base URL for GCP LB health-check probes.
func (n *Node) HealthURL() string { return n.healthURL }

// SetPeerURL sets/updates the peer URL (useful in tests using ephemeral :0 ports).
func (n *Node) SetPeerURL(u string) {
	n.mu.Lock()
	n.peerURL = strings.TrimRight(strings.TrimSpace(u), "/")
	n.mu.Unlock()
}

// SeedStaticTag inserts a persistent unmanaged tag on this node.
func (n *Node) SeedStaticTag(ip, tag string) {
	n.mu.Lock()
	setTag(n.records, ip, tag, tagRecord{Persistent: true})
	n.mu.Unlock()
}

// IsActive reports whether this node currently holds the Active HA role.
func (n *Node) IsActive() bool {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.active
}

// Close shuts down the API and health-check listeners.
func (n *Node) Close(ctx context.Context) error {
	var firstErr error
	if n.apiServer != nil {
		if err := n.apiServer.Shutdown(ctx); err != nil {
			firstErr = err
		}
	}
	if n.healthServer != nil {
		if err := n.healthServer.Shutdown(ctx); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// handleHealthz returns 200 OK ONLY when this node is Active (simulating PAN-OS
// Loopback.10 Active/Passive LB probing) and 503 Service Unavailable when Passive.
func (n *Node) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	n.mu.RLock()
	active := n.active
	name := n.name
	n.mu.RUnlock()
	if !active {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprintf(w, "passive:%s\n", name)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(w, "active:%s\n", name)
}

func (n *Node) handleXMLAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/xml")
	if r.Header.Get("X-PAN-KEY") != n.apiKey {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<response status="error" code="403"><msg><line>Invalid Credential</line></msg></response>`))
		return
	}
	if err := r.ParseForm(); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`<response status="error" code="400"><msg><line>Bad Form</line></msg></response>`))
		return
	}
	reqType := r.FormValue("type")
	cmd := strings.TrimSpace(r.FormValue("cmd"))

	switch reqType {
	case "user-id":
		n.handleUserID(w, cmd)
	case "op":
		n.handleOp(w, cmd)
	default:
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `<response status="error" code="400"><msg><line>Unsupported type %q</line></msg></response>`, reqType)
	}
}

func (n *Node) handleUserID(w http.ResponseWriter, cmd string) {
	n.mu.RLock()
	latency := n.apiLatency
	n.mu.RUnlock()
	if latency > 0 {
		time.Sleep(latency)
	}

	var parsed incomingUIDMessage
	if err := xml.Unmarshal([]byte(cmd), &parsed); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `<response status="error" code="400"><msg><line>Invalid uid-message XML: %v</line></msg></response>`, err)
		return
	}

	n.mu.Lock()
	n.writeCalls++
	if !n.active && n.rejectPassiveWrites {
		n.mu.Unlock()
		_, _ = w.Write([]byte(`<response status="error" code="17"><msg><line>Cannot apply user-id update on passive HA peer</line></msg></response>`))
		return
	}
	applyBlock(n.records, &parsed, time.Now())
	shouldReplicate := n.active && n.peerURL != ""
	dropSync := n.dropHASync
	repDelay := n.haReplicationDelay
	peerURL := n.peerURL
	if shouldReplicate && dropSync {
		n.haSyncDroppedCount++
	}
	n.mu.Unlock()

	if shouldReplicate && !dropSync {
		rawXML := []byte(cmd)
		send := func() {
			if repDelay > 0 {
				time.Sleep(repDelay)
			}
			req, err := http.NewRequest(http.MethodPost, peerURL+"/_ha/replicate", bytes.NewReader(rawXML))
			if err != nil {
				n.mu.Lock()
				n.haSyncFailedCount++
				n.mu.Unlock()
				return
			}
			req.Header.Set("X-PAN-KEY", n.apiKey)
			req.Header.Set("Content-Type", "application/xml")
			resp, err := n.httpClient.Do(req)
			n.mu.Lock()
			if err != nil || resp.StatusCode != http.StatusOK {
				n.haSyncFailedCount++
			} else {
				n.haSyncSentCount++
			}
			n.mu.Unlock()
			if resp != nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		}
		if repDelay <= 0 {
			send()
		} else {
			go send()
		}
	}

	_, _ = w.Write([]byte(`<response status="success"><result/></response>`))
}

func (n *Node) handleHAReplicate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("X-PAN-KEY") != n.apiKey {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var parsed incomingUIDMessage
	if err := xml.Unmarshal(body, &parsed); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	n.mu.Lock()
	applyBlock(n.records, &parsed, time.Now())
	n.mu.Unlock()
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("replicated\n"))
}

func (n *Node) handleHASetRole(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	if r.Header.Get("X-PAN-KEY") != n.apiKey {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	role := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("role")))
	if role != "active" && role != "passive" {
		http.Error(w, "role=active|passive required", http.StatusBadRequest)
		return
	}
	n.mu.Lock()
	n.active = role == "active"
	name := n.name
	n.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"name": name, "role": role})
}

func (n *Node) handleOp(w http.ResponseWriter, cmd string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.readCalls++

	switch {
	case strings.Contains(cmd, "registered-ip"):
		pruneExpired(n.records, time.Now())
		var b strings.Builder
		b.WriteString(`<response status="success"><result>`)
		ips := make([]string, 0, len(n.records))
		for ip := range n.records {
			ips = append(ips, ip)
		}
		sort.Strings(ips)
		for _, ip := range ips {
			tags := n.records[ip]
			if len(tags) == 0 {
				continue
			}
			keys := make([]string, 0, len(tags))
			persistent := "0"
			for t, rec := range tags {
				keys = append(keys, t)
				if rec.Persistent {
					persistent = "1"
				}
			}
			sort.Strings(keys)
			fmt.Fprintf(&b, `<entry ip="%s" from_agent="0" persistent="%s"><tag>`, ip, persistent)
			for _, t := range keys {
				rec := tags[t]
				if rec.ExpiresAt.IsZero() {
					fmt.Fprintf(&b, `<member>%s</member>`, escapeXML(t))
				} else {
					rem := int(time.Until(rec.ExpiresAt).Seconds())
					if rem < 1 {
						rem = 1
					}
					fmt.Fprintf(&b, `<member timeout="%d">%s</member>`, rem, escapeXML(t))
				}
			}
			b.WriteString(`</tag></entry>`)
		}
		b.WriteString(`</result></response>`)
		_, _ = w.Write([]byte(b.String()))

	case strings.Contains(cmd, "high-availability"):
		localState, peerState := "passive", "active"
		if n.active {
			localState, peerState = "active", "passive"
		}
		_, _ = fmt.Fprintf(w,
			`<response status="success"><result><enabled>yes</enabled><group><group-id>1</group-id><mode>active-passive</mode><local-info><state>%s</state></local-info><peer-info><state>%s</state><conn-status>up</conn-status></peer-info></group></result></response>`,
			localState, peerState,
		)
	default:
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`<response status="error" code="400"><msg><line>Unsupported op command</line></msg></response>`))
	}
}

func (n *Node) handleFailover(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	n.mu.Lock()
	targetSelfActive := !n.active
	peerURL := n.peerURL
	n.active = targetSelfActive
	selfName := n.name
	peerName := n.peerName
	n.mu.Unlock()

	peerRole := "passive"
	if !targetSelfActive {
		peerRole = "active"
	}
	peerUpdated := false
	var peerErr string
	if peerURL != "" {
		req, err := http.NewRequest(http.MethodPost, peerURL+"/_ha/set-role?role="+peerRole, nil)
		if err == nil {
			req.Header.Set("X-PAN-KEY", n.apiKey)
			resp, err := n.httpClient.Do(req)
			if err != nil {
				peerErr = err.Error()
			} else {
				peerUpdated = resp.StatusCode == http.StatusOK
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		}
	}

	activePeer := peerName
	if targetSelfActive {
		activePeer = selfName
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"active_peer":  activePeer,
		"local_node":   selfName,
		"local_active": targetSelfActive,
		"peer_updated": peerUpdated,
		"peer_error":   peerErr,
	})
}

func (n *Node) handleToggleHASyncDrop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	enabled, err := strconv.ParseBool(r.URL.Query().Get("enabled"))
	if err != nil {
		http.Error(w, "query param enabled=true|false required", http.StatusBadRequest)
		return
	}
	n.mu.Lock()
	n.dropHASync = enabled
	name := n.name
	n.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"node": name, "drop_ha_sync": enabled})
}

func (n *Node) handleSetLatency(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	ms, err := strconv.Atoi(r.URL.Query().Get("ms"))
	if err != nil || ms < 0 {
		http.Error(w, "query param ms=<non-negative int> required", http.StatusBadRequest)
		return
	}
	n.mu.Lock()
	n.apiLatency = time.Duration(ms) * time.Millisecond
	n.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]int{"api_latency_ms": ms})
}

func (n *Node) handleCheckEgress(w http.ResponseWriter, r *http.Request) {
	ip := r.URL.Query().Get("ip")
	fqdn := r.URL.Query().Get("fqdn")
	if ip == "" || fqdn == "" {
		http.Error(w, "ip and fqdn query params required", http.StatusBadRequest)
		return
	}
	n.mu.Lock()
	pruneExpired(n.records, time.Now())
	tagSet := n.records[ip]
	matched := make([]string, 0, len(tagSet))
	for t := range tagSet {
		matched = append(matched, t)
	}
	sort.Strings(matched)
	name := n.name
	rules := n.rules
	n.mu.Unlock()

	normFQDN := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(fqdn), "."))
	dec := EgressDecision{
		Allowed:     false,
		ActivePeer:  name,
		SourceIP:    ip,
		FQDN:        fqdn,
		MatchedTags: matched,
		Rule:        "gke-default-deny",
		Reason:      "no matching DAG tag for source IP (fail-closed)",
	}
	if len(matched) > 0 {
		dec.Reason = "source IP tagged, but destination FQDN not in app Custom URL/SNI allowlist"
	}
	for _, rule := range rules {
		if _, ok := tagSet[rule.RequiredTag]; !ok {
			continue
		}
		for _, allowed := range rule.AllowedFQDNs {
			a := strings.ToLower(strings.TrimSuffix(allowed, "."))
			if a == normFQDN || (strings.HasPrefix(a, "*.") && strings.HasSuffix(normFQDN, a[1:])) {
				dec.Allowed = true
				dec.Rule = rule.Name
				dec.Reason = "matched DAG tag and Custom URL/SNI category"
				break
			}
		}
		if dec.Allowed {
			break
		}
	}

	w.Header().Set("Content-Type", "application/json")
	if !dec.Allowed {
		w.WriteHeader(http.StatusForbidden)
	}
	_ = json.NewEncoder(w).Encode(dec)
}

func (n *Node) handleStatus(w http.ResponseWriter, _ *http.Request) {
	n.mu.Lock()
	defer n.mu.Unlock()
	pruneExpired(n.records, time.Now())
	tagsOut := make(map[string][]string, len(n.records))
	for ip, tags := range n.records {
		list := make([]string, 0, len(tags))
		for t := range tags {
			list = append(list, t)
		}
		sort.Strings(list)
		tagsOut[ip] = list
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"name":                    n.name,
		"peer_name":               n.peerName,
		"peer_url":                n.peerURL,
		"active":                  n.active,
		"drop_ha_sync": n.dropHASync,
		"ha_sync_sent_count":      n.haSyncSentCount,
		"ha_sync_dropped_count":   n.haSyncDroppedCount,
		"ha_sync_failed_count":    n.haSyncFailedCount,
		"api_latency_ms":          n.apiLatency.Milliseconds(),
		"write_calls":             n.writeCalls,
		"read_calls":              n.readCalls,
		"tags":                    tagsOut,
	})
}
