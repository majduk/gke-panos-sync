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
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// EgressRule models a PAN-OS Security Policy rule matching a DAG tag + Custom URL/SNI Category.
type EgressRule struct {
	Name         string   `json:"name"`
	RequiredTag  string   `json:"required_tag"`
	AllowedFQDNs []string `json:"allowed_fqdns"`
}

// EgressDecision is the result of evaluating an outbound packet on the active firewall.
type EgressDecision struct {
	Allowed     bool     `json:"allowed"`
	ActivePeer  string   `json:"active_peer"`
	SourceIP    string   `json:"source_ip"`
	FQDN        string   `json:"fqdn"`
	MatchedTags []string `json:"matched_tags"`
	Rule        string   `json:"rule"`
	Reason      string   `json:"reason"`
}

// SimConfig configures the simulated Active/Standby VM-Series HA pair.
type SimConfig struct {
	APIKey              string
	PeerAName           string        // default: pan-fw-01a
	PeerBName           string        // default: pan-fw-01b
	AddrA               string        // default: 127.0.0.1:0
	AddrB               string        // default: 127.0.0.1:0
	APILatency          time.Duration // simulated PAN-OS XML-API processing latency
	HAReplicationDelay  time.Duration // simulated async HA2 replication delay
	DropHASync          bool          // simulates silent HA2 registered-ip sync drop
	RejectPassiveWrites bool          // optional: simulate PAN-OS rejecting direct user-id writes to passive
	Rules               []EgressRule
}

type tagRecord struct {
	ExpiresAt  time.Time // zero means never expires
	Persistent bool
}

type peerNode struct {
	name       string
	active     bool
	records    map[string]map[string]tagRecord // ip -> tag -> record
	writeCalls int64
	readCalls  int64
	server     *http.Server
	url        string
}

// HAPair simulates a two-node PAN-OS VM-Series Active/Standby HA pair speaking
// authentic PAN-OS XML-API payloads over independent HTTP endpoints.
type HAPair struct {
	mu                  sync.RWMutex
	apiKey              string
	apiLatency          time.Duration
	haReplicationDelay  time.Duration
	dropHASync          bool
	rejectPassiveWrites bool
	haSyncDroppedCount  int64
	rules               []EgressRule
	peerA               *peerNode
	peerB               *peerNode
}

// Start launches both simulated firewall HTTP listeners.
func Start(cfg SimConfig) (*HAPair, error) {
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("mockpanos: APIKey is required")
	}
	if cfg.PeerAName == "" {
		cfg.PeerAName = "pan-fw-01a"
	}
	if cfg.PeerBName == "" {
		cfg.PeerBName = "pan-fw-01b"
	}
	if cfg.AddrA == "" {
		cfg.AddrA = "127.0.0.1:0"
	}
	if cfg.AddrB == "" {
		cfg.AddrB = "127.0.0.1:0"
	}

	h := &HAPair{
		apiKey:              cfg.APIKey,
		apiLatency:          cfg.APILatency,
		haReplicationDelay:  cfg.HAReplicationDelay,
		dropHASync:          cfg.DropHASync,
		rejectPassiveWrites: cfg.RejectPassiveWrites,
		rules:               append([]EgressRule(nil), cfg.Rules...),
		peerA: &peerNode{
			name:    cfg.PeerAName,
			active:  true,
			records: make(map[string]map[string]tagRecord),
		},
		peerB: &peerNode{
			name:    cfg.PeerBName,
			active:  false,
			records: make(map[string]map[string]tagRecord),
		},
	}

	if err := h.listenPeer(h.peerA, h.peerB, cfg.AddrA); err != nil {
		return nil, err
	}
	if err := h.listenPeer(h.peerB, h.peerA, cfg.AddrB); err != nil {
		_ = h.Close(context.Background())
		return nil, err
	}
	return h, nil
}

func (h *HAPair) listenPeer(self, other *peerNode, addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s (%s): %w", self.name, addr, err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		h.handleXMLAPI(w, r, self, other)
	})
	mux.HandleFunc("/_sim/status", h.handleStatus)
	mux.HandleFunc("/_sim/failover", h.handleFailover)
	mux.HandleFunc("/_sim/ha-sync-drop", h.handleToggleHASyncDrop)
	mux.HandleFunc("/_sim/latency", h.handleSetLatency)
	mux.HandleFunc("/_sim/check-egress", h.handleCheckEgress)

	self.url = "http://" + ln.Addr().String()
	self.server = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		_ = self.server.Serve(ln)
	}()
	return nil
}

// URLA returns the base HTTP URL for Peer A (initially Active).
func (h *HAPair) URLA() string { return h.peerA.url }

// URLB returns the base HTTP URL for Peer B (initially Passive).
func (h *HAPair) URLB() string { return h.peerB.url }

// NameA returns Peer A's name.
func (h *HAPair) NameA() string { return h.peerA.name }

// NameB returns Peer B's name.
func (h *HAPair) NameB() string { return h.peerB.name }

// Close gracefully shuts down both listeners.
func (h *HAPair) Close(ctx context.Context) error {
	var firstErr error
	for _, p := range []*peerNode{h.peerA, h.peerB} {
		if p.server != nil {
			if err := p.server.Shutdown(ctx); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// SeedStaticTag inserts a pre-existing tag on both peers (e.g., manual ops tag)
// to prove the controller never modifies tags outside its managed prefix.
func (h *HAPair) SeedStaticTag(ip, tag string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range []*peerNode{h.peerA, h.peerB} {
		setTag(p.records, ip, tag, tagRecord{Persistent: true})
	}
}

// SetDropHASync enables or disables simulated HA2 sync drops.
func (h *HAPair) SetDropHASync(drop bool) {
	h.mu.Lock()
	h.dropHASync = drop
	h.mu.Unlock()
}

// SetAPILatency sets simulated XML-API write processing latency.
func (h *HAPair) SetAPILatency(d time.Duration) {
	h.mu.Lock()
	h.apiLatency = d
	h.mu.Unlock()
}

// Failover atomically swaps Active and Passive roles between Peer A and Peer B.
// Returns the name of the newly active firewall.
func (h *HAPair) Failover() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.peerA.active = !h.peerA.active
	h.peerB.active = !h.peerB.active
	if h.peerA.active {
		return h.peerA.name
	}
	return h.peerB.name
}

// ActivePeerName returns the name of the currently active peer.
func (h *HAPair) ActivePeerName() string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if h.peerA.active {
		return h.peerA.name
	}
	return h.peerB.name
}

// SnapshotTags returns a copy of map[ip][]tag for the named peer.
func (h *HAPair) SnapshotTags(peerName string) map[string][]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.peerA
	if peerName == h.peerB.name {
		p = h.peerB
	}
	now := time.Now()
	pruneExpired(p.records, now)
	out := make(map[string][]string, len(p.records))
	for ip, tags := range p.records {
		list := make([]string, 0, len(tags))
		for t := range tags {
			list = append(list, t)
		}
		sort.Strings(list)
		if len(list) > 0 {
			out[ip] = list
		}
	}
	return out
}

// HASyncDroppedCount returns how many HA2 replication operations were dropped during HA sync drift simulation.
func (h *HAPair) HASyncDroppedCount() int64 {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.haSyncDroppedCount
}

// CheckEgress evaluates a packet from sourceIP -> fqdn against the CURRENTLY ACTIVE
// firewall's Dynamic Address Group table and configured rules (fail-closed default deny).
func (h *HAPair) CheckEgress(sourceIP, fqdn string) EgressDecision {
	h.mu.Lock()
	defer h.mu.Unlock()
	active := h.peerA
	if !active.active {
		active = h.peerB
	}
	pruneExpired(active.records, time.Now())

	tagSet := active.records[sourceIP]
	matched := make([]string, 0, len(tagSet))
	for t := range tagSet {
		matched = append(matched, t)
	}
	sort.Strings(matched)

	normFQDN := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(fqdn), "."))
	for _, rule := range h.rules {
		if _, ok := tagSet[rule.RequiredTag]; !ok {
			continue
		}
		for _, allowed := range rule.AllowedFQDNs {
			allowedNorm := strings.ToLower(strings.TrimSuffix(allowed, "."))
			if allowedNorm == normFQDN || (strings.HasPrefix(allowedNorm, "*.") && strings.HasSuffix(normFQDN, allowedNorm[1:])) {
				return EgressDecision{
					Allowed:     true,
					ActivePeer:  active.name,
					SourceIP:    sourceIP,
					FQDN:        fqdn,
					MatchedTags: matched,
					Rule:        rule.Name,
					Reason:      "matched DAG tag and Custom URL/SNI category",
				}
			}
		}
	}
	reason := "no matching DAG tag for source IP (fail-closed)"
	if len(matched) > 0 {
		reason = "source IP tagged, but destination FQDN not in app Custom URL/SNI allowlist"
	}
	return EgressDecision{
		Allowed:     false,
		ActivePeer:  active.name,
		SourceIP:    sourceIP,
		FQDN:        fqdn,
		MatchedTags: matched,
		Rule:        "gke-default-deny",
		Reason:      reason,
	}
}

// --- XML API handler ---

type incomingUIDMessage struct {
	Payload struct {
		Unregister *incomingTagBlock `xml:"unregister"`
		Register   *incomingTagBlock `xml:"register"`
	} `xml:"payload"`
}

type incomingTagBlock struct {
	Entries []struct {
		IP         string `xml:"ip,attr"`
		Persistent string `xml:"persistent,attr"`
		Tag        struct {
			Members []struct {
				Timeout int    `xml:"timeout,attr"`
				Value   string `xml:",chardata"`
			} `xml:"member"`
		} `xml:"tag"`
	} `xml:"entry"`
}

func (h *HAPair) handleXMLAPI(w http.ResponseWriter, r *http.Request, self, other *peerNode) {
	w.Header().Set("Content-Type", "application/xml")
	if r.Header.Get("X-PAN-KEY") != h.apiKey {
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
		h.handleUserID(w, self, other, cmd)
	case "op":
		h.handleOp(w, self, other, cmd)
	default:
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `<response status="error" code="400"><msg><line>Unsupported type %q</line></msg></response>`, reqType)
	}
}

func (h *HAPair) handleUserID(w http.ResponseWriter, self, other *peerNode, cmd string) {
	h.mu.RLock()
	latency := h.apiLatency
	h.mu.RUnlock()
	if latency > 0 {
		time.Sleep(latency)
	}

	var parsed incomingUIDMessage
	if err := xml.Unmarshal([]byte(cmd), &parsed); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `<response status="error" code="400"><msg><line>Invalid uid-message XML: %v</line></msg></response>`, err)
		return
	}

	h.mu.Lock()
	self.writeCalls++
	if !self.active && h.rejectPassiveWrites {
		h.mu.Unlock()
		_, _ = w.Write([]byte(`<response status="error" code="17"><msg><line>Cannot apply user-id update on passive HA peer</line></msg></response>`))
		return
	}
	now := time.Now()
	applyBlock(self.records, &parsed, now)
	shouldReplicate := self.active
	dropSync := h.dropHASync
	repDelay := h.haReplicationDelay
	if shouldReplicate && dropSync {
		h.haSyncDroppedCount++
	}
	h.mu.Unlock()

	if shouldReplicate && !dropSync {
		if repDelay <= 0 {
			h.mu.Lock()
			applyBlock(other.records, &parsed, now)
			h.mu.Unlock()
		} else {
			copied := parsed
			go func() {
				time.Sleep(repDelay)
				h.mu.Lock()
				applyBlock(other.records, &copied, time.Now())
				h.mu.Unlock()
			}()
		}
	}

	_, _ = w.Write([]byte(`<response status="success"><result/></response>`))
}

func (h *HAPair) handleOp(w http.ResponseWriter, self, other *peerNode, cmd string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	self.readCalls++

	switch {
	case strings.Contains(cmd, "registered-ip"):
		now := time.Now()
		pruneExpired(self.records, now)
		var b strings.Builder
		b.WriteString(`<response status="success"><result>`)
		ips := make([]string, 0, len(self.records))
		for ip := range self.records {
			ips = append(ips, ip)
		}
		sort.Strings(ips)
		for _, ip := range ips {
			tags := self.records[ip]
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
		if self.active {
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

func (h *HAPair) handleStatus(w http.ResponseWriter, _ *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	pruneExpired(h.peerA.records, now)
	pruneExpired(h.peerB.records, now)

	toMap := func(r map[string]map[string]tagRecord) map[string][]string {
		out := make(map[string][]string, len(r))
		for ip, tags := range r {
			var list []string
			for t := range tags {
				list = append(list, t)
			}
			sort.Strings(list)
			out[ip] = list
		}
		return out
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"drop_ha_sync": h.dropHASync,
		"ha_sync_dropped_count":   h.haSyncDroppedCount,
		"api_latency_ms":          h.apiLatency.Milliseconds(),
		"peer_a": map[string]any{
			"name":        h.peerA.name,
			"url":         h.peerA.url,
			"active":      h.peerA.active,
			"write_calls": h.peerA.writeCalls,
			"read_calls":  h.peerA.readCalls,
			"tags":        toMap(h.peerA.records),
		},
		"peer_b": map[string]any{
			"name":        h.peerB.name,
			"url":         h.peerB.url,
			"active":      h.peerB.active,
			"write_calls": h.peerB.writeCalls,
			"read_calls":  h.peerB.readCalls,
			"tags":        toMap(h.peerB.records),
		},
	})
}

func (h *HAPair) handleFailover(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	newActive := h.Failover()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"active_peer": newActive})
}

func (h *HAPair) handleToggleHASyncDrop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	enabled, err := strconv.ParseBool(r.URL.Query().Get("enabled"))
	if err != nil {
		http.Error(w, "query param enabled=true|false required", http.StatusBadRequest)
		return
	}
	h.SetDropHASync(enabled)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]bool{"drop_ha_sync": enabled})
}

func (h *HAPair) handleSetLatency(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST required", http.StatusMethodNotAllowed)
		return
	}
	ms, err := strconv.Atoi(r.URL.Query().Get("ms"))
	if err != nil || ms < 0 {
		http.Error(w, "query param ms=<non-negative int> required", http.StatusBadRequest)
		return
	}
	h.SetAPILatency(time.Duration(ms) * time.Millisecond)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]int{"api_latency_ms": ms})
}

func (h *HAPair) handleCheckEgress(w http.ResponseWriter, r *http.Request) {
	ip := r.URL.Query().Get("ip")
	fqdn := r.URL.Query().Get("fqdn")
	if ip == "" || fqdn == "" {
		http.Error(w, "ip and fqdn query params required", http.StatusBadRequest)
		return
	}
	dec := h.CheckEgress(ip, fqdn)
	w.Header().Set("Content-Type", "application/json")
	if !dec.Allowed {
		w.WriteHeader(http.StatusForbidden)
	}
	_ = json.NewEncoder(w).Encode(dec)
}

func applyBlock(store map[string]map[string]tagRecord, msg *incomingUIDMessage, now time.Time) {
	if msg.Payload.Unregister != nil {
		for _, entry := range msg.Payload.Unregister.Entries {
			tags := store[entry.IP]
			if tags == nil {
				continue
			}
			for _, m := range entry.Tag.Members {
				delete(tags, strings.TrimSpace(m.Value))
			}
			if len(tags) == 0 {
				delete(store, entry.IP)
			}
		}
	}
	if msg.Payload.Register != nil {
		for _, entry := range msg.Payload.Register.Entries {
			persistent := entry.Persistent == "1"
			for _, m := range entry.Tag.Members {
				rec := tagRecord{Persistent: persistent}
				if m.Timeout > 0 {
					rec.ExpiresAt = now.Add(time.Duration(m.Timeout) * time.Second)
				}
				setTag(store, entry.IP, strings.TrimSpace(m.Value), rec)
			}
		}
	}
}

func setTag(store map[string]map[string]tagRecord, ip, tag string, rec tagRecord) {
	if ip == "" || tag == "" {
		return
	}
	tags := store[ip]
	if tags == nil {
		tags = make(map[string]tagRecord)
		store[ip] = tags
	}
	tags[tag] = rec
}

func pruneExpired(store map[string]map[string]tagRecord, now time.Time) {
	for ip, tags := range store {
		for t, rec := range tags {
			if !rec.ExpiresAt.IsZero() && now.After(rec.ExpiresAt) {
				delete(tags, t)
			}
		}
		if len(tags) == 0 {
			delete(store, ip)
		}
	}
}

func escapeXML(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}
