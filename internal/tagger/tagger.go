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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/netip"
	"regexp"
	"strings"
)

// MaxPANUSTagLen is the maximum length of a dynamic address group tag in PAN-OS.
const MaxPANUSTagLen = 127

var unsafeCharsRe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

// PodSnapshot is a minimal, source-agnostic representation of a Kubernetes Pod.
// Both the real client-go SharedInformer and the local simulator produce this type.
type PodSnapshot struct {
	UID         string
	Name        string
	Namespace   string
	PodIP       string
	PodIPs      []string // Dual-stack / multi-IP list (falls back to PodIP when empty)
	HostNetwork bool
	Phase       string // Pending, Running, Succeeded, Failed, Unknown
	Deleting    bool   // True when DeletionTimestamp is set (pod remains tagged while draining)
}

// Key returns the canonical namespaced pod key ("namespace/name").
func (p PodSnapshot) Key() string {
	return p.Namespace + "/" + p.Name
}

// Equal reports whether two PodSnapshots have identical tagging-relevant fields.
func (p PodSnapshot) Equal(other PodSnapshot) bool {
	if p.UID != other.UID || p.Name != other.Name || p.Namespace != other.Namespace ||
		p.PodIP != other.PodIP || p.HostNetwork != other.HostNetwork ||
		p.Phase != other.Phase || p.Deleting != other.Deleting ||
		len(p.PodIPs) != len(other.PodIPs) {
		return false
	}
	for i := range p.PodIPs {
		if p.PodIPs[i] != other.PodIPs[i] {
			return false
		}
	}
	return true
}

// Config controls namespace-only tag generation and Pod eligibility.
type Config struct {
	ClusterName        string
	TagPrefix          string // Defaults to "k8s"
	IncludeNamespaces  map[string]struct{}
	ExcludeNamespaces  map[string]struct{}
	AllowIPv6          bool
}

// Tagger deterministically maps eligible Kubernetes Pods to spoof-resistant,
// namespace-only PAN-OS dynamic address group tags (e.g., k8s.cl_prod-euc01.ns_billing).
type Tagger struct {
	cluster       string
	managedPrefix string
	includeNS     map[string]struct{}
	excludeNS     map[string]struct{}
	allowIPv6     bool
}

// New creates a validated Tagger.
func New(cfg Config) (*Tagger, error) {
	cluster := sanitize(cfg.ClusterName)
	if cluster == "" {
		return nil, fmt.Errorf("cluster name must not be empty")
	}
	prefix := sanitize(cfg.TagPrefix)
	if prefix == "" {
		prefix = "k8s"
	}
	return &Tagger{
		cluster:       cluster,
		managedPrefix: fmt.Sprintf("%s.cl_%s.ns_", prefix, cluster),
		includeNS:     cfg.IncludeNamespaces,
		excludeNS:     cfg.ExcludeNamespaces,
		allowIPv6:     cfg.AllowIPv6,
	}, nil
}

// ManagedPrefix returns the exact prefix owned by this controller instance
// (e.g., "k8s.cl_gke-prod-app-01.ns_"). Only tags starting with this prefix
// are audited, unregistered, or healed by the controller so unrelated PAN-OS
// tags are never modified.
func (t *Tagger) ManagedPrefix() string {
	return t.managedPrefix
}

// IsManagedTag reports whether tag belongs to this controller's cluster namespace scope.
func (t *Tagger) IsManagedTag(tag string) bool {
	return strings.HasPrefix(tag, t.managedPrefix)
}

// TagForNamespace returns the canonical PAN-OS tag for a Kubernetes namespace.
// Pod labels are intentionally ignored so workload owners cannot spoof another
// application's Dynamic Address Group by setting pod labels.
func (t *Tagger) TagForNamespace(namespace string) string {
	ns := sanitize(namespace)
	raw := t.managedPrefix + ns
	if len(raw) <= MaxPANUSTagLen {
		return raw
	}
	// Deterministic truncation with 8-char SHA-256 suffix to avoid collisions.
	sum := sha256.Sum256([]byte(raw))
	suffix := "-" + hex.EncodeToString(sum[:4])
	keep := MaxPANUSTagLen - len(suffix)
	return raw[:keep] + suffix
}

// Eligible evaluates whether a Pod should currently have an active IP-to-tag
// registration on PAN-OS. Returns (tag, true, "") if eligible, or ("", false, reason).
// Note: Deleting pods (DeletionTimestamp != nil) remain eligible until they reach a
// terminal phase (Succeeded/Failed) or are deleted so graceful shutdown draining is not disrupted.
func (t *Tagger) Eligible(p PodSnapshot) (string, bool, string) {
	tag, _, ok, reason := t.EligibleIPs(p)
	return tag, ok, reason
}

// EligibleIPs returns the PAN-OS tag and all valid, deduplicated routable Pod IPs
// (supporting dual-stack status.podIPs with fallback to status.podIP).
func (t *Tagger) EligibleIPs(p PodSnapshot) (string, []string, bool, string) {
	if p.Namespace == "" {
		return "", nil, false, "empty_namespace"
	}
	if p.HostNetwork {
		// CRITICAL: Never tag hostNetwork pods. Their PodIP equals the GKE Node IP,
		// which would grant this namespace's DAG egress rules to node-level traffic
		// and any other hostNetwork workloads sharing the node.
		return "", nil, false, "host_network_excluded"
	}
	switch p.Phase {
	case "Succeeded", "Failed":
		return "", nil, false, "pod_terminal_" + strings.ToLower(p.Phase)
	}
	if len(t.includeNS) > 0 {
		if _, ok := t.includeNS[p.Namespace]; !ok {
			return "", nil, false, "namespace_not_included"
		}
	}
	if _, excluded := t.excludeNS[p.Namespace]; excluded {
		return "", nil, false, "namespace_excluded"
	}

	candidates := p.PodIPs
	if len(candidates) == 0 && p.PodIP != "" {
		candidates = []string{p.PodIP}
	} else if len(candidates) > 0 && p.PodIP != "" {
		candidates = append([]string{p.PodIP}, candidates...)
	}
	if len(candidates) == 0 {
		return "", nil, false, "no_pod_ip"
	}

	seen := make(map[string]struct{}, len(candidates))
	valid := make([]string, 0, len(candidates))
	lastReason := "no_pod_ip"
	for _, raw := range candidates {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			lastReason = "invalid_pod_ip"
			continue
		}
		addr = addr.Unmap()
		if addr.Is6() && !t.allowIPv6 {
			lastReason = "ipv6_disabled"
			continue
		}
		if addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsUnspecified() {
			lastReason = "non_routable_ip"
			continue
		}
		canonical := addr.String()
		if _, dup := seen[canonical]; dup {
			continue
		}
		seen[canonical] = struct{}{}
		valid = append(valid, canonical)
	}
	if len(valid) == 0 {
		return "", nil, false, lastReason
	}
	return t.TagForNamespace(p.Namespace), valid, true, ""
}

func sanitize(s string) string {
	s = strings.TrimSpace(s)
	s = unsafeCharsRe.ReplaceAllString(s, "-")
	return strings.Trim(s, "-.")
}

// ParseNamespaceList converts a comma-separated string into a lookup set.
func ParseNamespaceList(csv string) map[string]struct{} {
	out := make(map[string]struct{})
	for _, part := range strings.Split(csv, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out[part] = struct{}{}
		}
	}
	return out
}
