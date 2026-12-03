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

package panos

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultMaxBatchSize limits entries per PAN-OS type=user-id XML request to
	// avoid management-plane timeouts or payload limits during cluster bursts.
	DefaultMaxBatchSize = 500
	// DefaultTimeout is the per-request HTTP timeout.
	DefaultTimeout = 10 * time.Second
)

// PeerConfig defines connection parameters for a single PAN-OS firewall peer.
type PeerConfig struct {
	Name               string // e.g., "pan-fw-01a"
	Endpoint           string // e.g., "https://10.0.255.5" or "http://127.0.0.1:8441"
	APIKey             string // Static key (sent exclusively in X-PAN-KEY header, never URL query)
	APIKeyFile         string // Optional file path hot-reloaded on mtime/size change (preferred in K8s)
	TLSCAFile          string // Optional PEM CA bundle for PAN-OS mgmt cert verification
	InsecureSkipVerify bool   // Lab/sim only
	Timeout            time.Duration
	MaxBatchSize       int
	MaxRetries         int
}

// TagMapping represents a single IP-to-tag registration or unregistration.
type TagMapping struct {
	IP  string
	Tag string
}

// HAState represents the parsed result of `show high-availability state`.
type HAState struct {
	Enabled        bool
	Mode           string // e.g., "active-passive"
	LocalState     string // e.g., "active", "passive", "suspended", "non-functional"
	PeerState      string
	PeerConnStatus string // e.g., "up", "down"
}

// IsActive returns true if the peer is currently processing traffic.
func (h HAState) IsActive() bool {
	if !h.Enabled {
		// Standalone firewall acts as active.
		return true
	}
	s := strings.ToLower(strings.TrimSpace(h.LocalState))
	return s == "active" || s == "active-primary"
}

// IsPassive returns true if the peer is the standby HA member.
func (h HAState) IsPassive() bool {
	if !h.Enabled {
		return false
	}
	s := strings.ToLower(strings.TrimSpace(h.LocalState))
	return s == "passive" || s == "active-secondary"
}

// APIError captures structured errors returned by the PAN-OS XML API.
type APIError struct {
	Peer       string
	HTTPStatus int
	Code       string
	Message    string
	Retryable  bool
}

func (e *APIError) Error() string {
	return fmt.Sprintf("panos[%s] http=%d code=%s: %s", e.Peer, e.HTTPStatus, e.Code, e.Message)
}

// Client is a minimal, production-style PAN-OS 11.1 XML-API client focused on
// Dynamic Address Group registered-ip operations and HA state discovery.
type Client struct {
	name         string
	apiURL       string
	apiKeyFile   string
	keyMu        sync.RWMutex
	apiKey       string
	keyModTime   time.Time
	keySize      int64
	httpClient   *http.Client
	maxBatchSize int
	maxRetries   int
}

// NewClient constructs a PAN-OS XML API client for a single firewall peer.
func NewClient(cfg PeerConfig) (*Client, error) {
	if strings.TrimSpace(cfg.Endpoint) == "" {
		return nil, fmt.Errorf("peer %q: endpoint is required", cfg.Name)
	}
	keyFile := strings.TrimSpace(cfg.APIKeyFile)
	staticKey := strings.TrimSpace(cfg.APIKey)
	if keyFile == "" && staticKey == "" {
		return nil, fmt.Errorf("peer %q: api key or api key file is required", cfg.Name)
	}
	var (
		initialKey string
		modTime    time.Time
		keySize    int64
	)
	if keyFile != "" {
		k, mt, sz, err := readAPIKeyFile(keyFile)
		if err != nil {
			return nil, fmt.Errorf("peer %q: load api key file: %w", cfg.Name, err)
		}
		initialKey, modTime, keySize = k, mt, sz
	} else {
		initialKey = staticKey
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if _, err := url.ParseRequestURI(base); err != nil {
		return nil, fmt.Errorf("peer %q: invalid endpoint %q: %w", cfg.Name, cfg.Endpoint, err)
	}

	tlsCfg := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: cfg.InsecureSkipVerify, //nolint:gosec // Explicitly gated behind lab flag.
	}
	if cfg.TLSCAFile != "" {
		pemBytes, err := os.ReadFile(cfg.TLSCAFile)
		if err != nil {
			return nil, fmt.Errorf("peer %q: read CA file: %w", cfg.Name, err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, fmt.Errorf("peer %q: failed to parse CA PEM in %s", cfg.Name, cfg.TLSCAFile)
		}
		tlsCfg.RootCAs = pool
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	batch := cfg.MaxBatchSize
	if batch <= 0 {
		batch = DefaultMaxBatchSize
	}
	retries := cfg.MaxRetries
	if retries < 0 {
		retries = 0
	}
	if retries == 0 {
		retries = 2
	}

	return &Client{
		name:       cfg.Name,
		apiURL:     base + "/api/",
		apiKeyFile: keyFile,
		apiKey:     initialKey,
		keyModTime: modTime,
		keySize:    keySize,
		httpClient: &http.Client{
			Timeout: timeout,
			Transport: &http.Transport{
				TLSClientConfig:     tlsCfg,
				MaxIdleConns:        16,
				MaxIdleConnsPerHost: 8,
				IdleConnTimeout:     60 * time.Second,
			},
		},
		maxBatchSize: batch,
		maxRetries:   retries,
	}, nil
}

// Name returns the human-readable firewall name (e.g., pan-fw-01a).
func (c *Client) Name() string { return c.name }

// Endpoint returns the base API URL (without any credentials).
func (c *Client) Endpoint() string { return c.apiURL }

// --- PAN-OS XML wire types ---

type uidMessage struct {
	XMLName xml.Name   `xml:"uid-message"`
	Version string     `xml:"version"`
	Type    string     `xml:"type"`
	Payload uidPayload `xml:"payload"`
}

type uidPayload struct {
	Unregister *uidTagBlock `xml:"unregister,omitempty"`
	Register   *uidTagBlock `xml:"register,omitempty"`
}

type uidTagBlock struct {
	Entries []uidEntry `xml:"entry"`
}

type uidEntry struct {
	IP         string        `xml:"ip,attr"`
	Persistent string        `xml:"persistent,attr,omitempty"`
	Tag        uidTagMembers `xml:"tag"`
}

type uidTagMembers struct {
	Members []uidMember `xml:"member"`
}

type uidMember struct {
	Timeout int    `xml:"timeout,attr,omitempty"`
	Value   string `xml:",chardata"`
}

type xmlResponse struct {
	Status string `xml:"status,attr"`
	Code   string `xml:"code,attr"`
	Msg    struct {
		Text  string   `xml:",chardata"`
		Lines []string `xml:"line"`
	} `xml:"msg"`
	Result struct {
		InnerXML []byte `xml:",innerxml"`
	} `xml:"result"`
}

type uidResultMsg struct {
	Msg struct {
		Lines []struct {
			Text string `xml:",chardata"`
			UID  struct {
				Code    string `xml:"code,attr"`
				Message string `xml:"message,attr"`
			} `xml:"uid-response"`
		} `xml:"line"`
	} `xml:"msg"`
}

type registeredIPResult struct {
	Entries []struct {
		IP         string `xml:"ip,attr"`
		Persistent string `xml:"persistent,attr"`
		FromAgent  string `xml:"from_agent,attr"`
		Tag        struct {
			Members []struct {
				Timeout int    `xml:"timeout,attr"`
				Value   string `xml:",chardata"`
			} `xml:"member"`
		} `xml:"tag"`
	} `xml:"entry"`
}

type haStateResult struct {
	Enabled string `xml:"enabled"`
	Group   struct {
		Mode      string `xml:"mode"`
		LocalInfo struct {
			State string `xml:"state"`
		} `xml:"local-info"`
		PeerInfo struct {
			State      string `xml:"state"`
			ConnStatus string `xml:"conn-status"`
		} `xml:"peer-info"`
	} `xml:"group"`
}

// BuildUIDMessage builds a PAN-OS uid-message XML payload.
// Unregistrations are always ordered before registrations inside the same
// payload (and the caller should also send unregistrations in a separate batch
// when reclaiming a recycled Pod IP across namespaces for strict ordering).
func BuildUIDMessage(registers, unregisters []TagMapping, ttlSeconds int) ([]byte, error) {
	msg := uidMessage{
		Version: "2.0",
		Type:    "update",
	}
	if len(unregisters) > 0 {
		msg.Payload.Unregister = &uidTagBlock{Entries: groupMappings(unregisters, false, 0)}
	}
	if len(registers) > 0 {
		msg.Payload.Register = &uidTagBlock{Entries: groupMappings(registers, true, ttlSeconds)}
	}
	return xml.Marshal(msg)
}

func groupMappings(items []TagMapping, includePersistent bool, ttlSeconds int) []uidEntry {
	byIP := make(map[string]map[string]struct{}, len(items))
	for _, m := range items {
		if m.IP == "" || m.Tag == "" {
			continue
		}
		set := byIP[m.IP]
		if set == nil {
			set = make(map[string]struct{})
			byIP[m.IP] = set
		}
		set[m.Tag] = struct{}{}
	}
	ips := make([]string, 0, len(byIP))
	for ip := range byIP {
		ips = append(ips, ip)
	}
	sort.Strings(ips)

	entries := make([]uidEntry, 0, len(ips))
	for _, ip := range ips {
		tags := make([]string, 0, len(byIP[ip]))
		for t := range byIP[ip] {
			tags = append(tags, t)
		}
		sort.Strings(tags)
		members := make([]uidMember, 0, len(tags))
		for _, t := range tags {
			m := uidMember{Value: t}
			if includePersistent && ttlSeconds > 0 {
				m.Timeout = ttlSeconds
			}
			members = append(members, m)
		}
		e := uidEntry{
			IP:  ip,
			Tag: uidTagMembers{Members: members},
		}
		if includePersistent {
			// persistent="0" avoids writing ephemeral pod churn to PAN-OS config disk;
			// the controller reconciles full desired state on restart or failover.
			e.Persistent = "0"
		}
		entries = append(entries, e)
	}
	return entries
}

// ApplyTagDiff submits unregistrations followed by registrations via POST /api/?type=user-id.
// Sending unregistrations first guarantees recycled Pod IPs drop stale tags before acquiring new ones.
func (c *Client) ApplyTagDiff(ctx context.Context, registers, unregisters []TagMapping, ttlSeconds int) error {
	return c.ApplyTagDiffWithProgress(ctx, registers, unregisters, ttlSeconds, nil)
}

// ApplyTagDiffWithProgress submits unregistrations followed by registrations in batches and invokes
// onBatch after each committed batch so callers can track partial progress if a later batch fails.
func (c *Client) ApplyTagDiffWithProgress(
	ctx context.Context,
	registers, unregisters []TagMapping,
	ttlSeconds int,
	onBatch func(appliedReg, appliedUnreg []TagMapping),
) error {
	for start := 0; start < len(unregisters); start += c.maxBatchSize {
		end := start + c.maxBatchSize
		if end > len(unregisters) {
			end = len(unregisters)
		}
		batch := unregisters[start:end]
		payload, err := BuildUIDMessage(nil, batch, 0)
		if err != nil {
			return fmt.Errorf("marshal unregister payload: %w", err)
		}
		if err := c.postUserID(ctx, payload); err != nil {
			return err
		}
		if onBatch != nil {
			onBatch(nil, batch)
		}
	}
	for start := 0; start < len(registers); start += c.maxBatchSize {
		end := start + c.maxBatchSize
		if end > len(registers) {
			end = len(registers)
		}
		batch := registers[start:end]
		payload, err := BuildUIDMessage(batch, nil, ttlSeconds)
		if err != nil {
			return fmt.Errorf("marshal register payload: %w", err)
		}
		if err := c.postUserID(ctx, payload); err != nil {
			return err
		}
		if onBatch != nil {
			onBatch(batch, nil)
		}
	}
	return nil
}

func (c *Client) postUserID(ctx context.Context, uidXML []byte) error {
	form := url.Values{}
	form.Set("type", "user-id")
	form.Set("cmd", string(uidXML))

	resp, err := c.doWithRetry(ctx, form)
	if err != nil {
		return err
	}
	// Check for embedded uid-response errors even when outer status="success".
	if len(resp.Result.InnerXML) > 0 {
		var inner uidResultMsg
		wrapped := append(append([]byte("<result>"), resp.Result.InnerXML...), []byte("</result>")...)
		if err := xml.Unmarshal(wrapped, &inner); err == nil {
			for _, line := range inner.Msg.Lines {
				if line.UID.Code != "" && line.UID.Code != "0" {
					return &APIError{
						Peer:       c.name,
						HTTPStatus: http.StatusOK,
						Code:       line.UID.Code,
						Message:    line.UID.Message,
						Retryable:  false,
					}
				}
			}
		}
	}
	return nil
}

// ListRegisteredIPs executes `show object registered-ip all` and returns
// map[ip]map[tag]timeoutSeconds. timeoutSeconds is 0 when PAN-OS omits the
// timeout attribute on <member> (e.g., PAN-OS 11.1 XML API).
func (c *Client) ListRegisteredIPs(ctx context.Context) (map[string]map[string]int, error) {
	form := url.Values{}
	form.Set("type", "op")
	form.Set("cmd", "<show><object><registered-ip><all></all></registered-ip></object></show>")

	resp, err := c.doWithRetry(ctx, form)
	if err != nil {
		return nil, err
	}

	out := make(map[string]map[string]int)
	if len(resp.Result.InnerXML) == 0 {
		return out, nil
	}
	var parsed registeredIPResult
	wrapped := append(append([]byte("<result>"), resp.Result.InnerXML...), []byte("</result>")...)
	if err := xml.Unmarshal(wrapped, &parsed); err != nil {
		return nil, fmt.Errorf("panos[%s]: parse registered-ip result: %w", c.name, err)
	}
	for _, entry := range parsed.Entries {
		ip := strings.TrimSpace(entry.IP)
		if ip == "" {
			continue
		}
		tags := out[ip]
		if tags == nil {
			tags = make(map[string]int, len(entry.Tag.Members))
			out[ip] = tags
		}
		for _, m := range entry.Tag.Members {
			tag := strings.TrimSpace(m.Value)
			if tag != "" {
				tags[tag] = m.Timeout
			}
		}
	}
	return out, nil
}

// GetHAState executes `show high-availability state` on this peer.
func (c *Client) GetHAState(ctx context.Context) (HAState, error) {
	form := url.Values{}
	form.Set("type", "op")
	form.Set("cmd", "<show><high-availability><state></state></high-availability></show>")

	resp, err := c.doWithRetry(ctx, form)
	if err != nil {
		return HAState{}, err
	}
	var parsed haStateResult
	wrapped := append(append([]byte("<result>"), resp.Result.InnerXML...), []byte("</result>")...)
	if err := xml.Unmarshal(wrapped, &parsed); err != nil {
		return HAState{}, fmt.Errorf("panos[%s]: parse ha state result: %w", c.name, err)
	}
	enabled := strings.EqualFold(strings.TrimSpace(parsed.Enabled), "yes") ||
		strings.TrimSpace(parsed.Group.LocalInfo.State) != ""
	return HAState{
		Enabled:        enabled,
		Mode:           strings.TrimSpace(parsed.Group.Mode),
		LocalState:     strings.TrimSpace(parsed.Group.LocalInfo.State),
		PeerState:      strings.TrimSpace(parsed.Group.PeerInfo.State),
		PeerConnStatus: strings.TrimSpace(parsed.Group.PeerInfo.ConnStatus),
	}, nil
}

func (c *Client) doWithRetry(ctx context.Context, form url.Values) (*xmlResponse, error) {
	var lastErr error
	backoff := 50 * time.Millisecond

	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
			backoff *= 2
		}

		resp, err := c.doOnce(ctx, form)
		if err == nil {
			return resp, nil
		}
		lastErr = err
		var apiErr *APIError
		if errors.As(err, &apiErr) && !apiErr.Retryable {
			return nil, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, lastErr
}

func readAPIKeyFile(path string) (string, time.Time, int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", time.Time{}, 0, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", time.Time{}, 0, err
	}
	key := strings.TrimSpace(string(raw))
	if key == "" {
		return "", time.Time{}, 0, fmt.Errorf("api key file %s is empty", path)
	}
	return key, info.ModTime(), info.Size(), nil
}

func (c *Client) currentAPIKey() (string, error) {
	if c.apiKeyFile == "" {
		return c.apiKey, nil
	}
	info, err := os.Stat(c.apiKeyFile)
	if err != nil {
		return "", fmt.Errorf("panos[%s]: stat api key file: %w", c.name, err)
	}
	c.keyMu.RLock()
	cached, modTime, size := c.apiKey, c.keyModTime, c.keySize
	c.keyMu.RUnlock()
	if info.ModTime().Equal(modTime) && info.Size() == size {
		return cached, nil
	}
	c.keyMu.Lock()
	defer c.keyMu.Unlock()
	if info.ModTime().Equal(c.keyModTime) && info.Size() == c.keySize {
		return c.apiKey, nil
	}
	raw, err := os.ReadFile(c.apiKeyFile)
	if err != nil {
		return "", fmt.Errorf("panos[%s]: reload api key file: %w", c.name, err)
	}
	key := strings.TrimSpace(string(raw))
	if key == "" {
		return "", fmt.Errorf("panos[%s]: reloaded api key file is empty", c.name)
	}
	c.apiKey = key
	c.keyModTime = info.ModTime()
	c.keySize = info.Size()
	return key, nil
}

func (c *Client) doOnce(ctx context.Context, form url.Values) (*xmlResponse, error) {
	apiKey, err := c.currentAPIKey()
	if err != nil {
		return nil, &APIError{
			Peer:      c.name,
			Code:      "key_reload",
			Message:   err.Error(),
			Retryable: false,
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("panos[%s]: build request: %w", c.name, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// Always authenticate via header so API keys never leak into HTTP access logs.
	req.Header.Set("X-PAN-KEY", apiKey)

	httpResp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, &APIError{
			Peer:      c.name,
			Message:   err.Error(),
			Retryable: true,
		}
	}
	defer httpResp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(httpResp.Body, 16<<20))
	if err != nil {
		return nil, &APIError{
			Peer:       c.name,
			HTTPStatus: httpResp.StatusCode,
			Message:    fmt.Sprintf("read body: %v", err),
			Retryable:  true,
		}
	}

	if httpResp.StatusCode == http.StatusUnauthorized || httpResp.StatusCode == http.StatusForbidden {
		return nil, &APIError{
			Peer:       c.name,
			HTTPStatus: httpResp.StatusCode,
			Code:       "auth",
			Message:    strings.TrimSpace(string(body)),
			Retryable:  false,
		}
	}
	if httpResp.StatusCode >= 500 || httpResp.StatusCode == http.StatusTooManyRequests {
		return nil, &APIError{
			Peer:       c.name,
			HTTPStatus: httpResp.StatusCode,
			Code:       "transient",
			Message:    strings.TrimSpace(string(body)),
			Retryable:  true,
		}
	}

	var parsed xmlResponse
	if err := xml.Unmarshal(body, &parsed); err != nil {
		return nil, &APIError{
			Peer:       c.name,
			HTTPStatus: httpResp.StatusCode,
			Code:       "invalid_xml",
			Message:    fmt.Sprintf("unmarshal error (%v): %s", err, truncate(string(body), 200)),
			Retryable:  false,
		}
	}
	if !strings.EqualFold(parsed.Status, "success") {
		msg := strings.TrimSpace(parsed.Msg.Text)
		if len(parsed.Msg.Lines) > 0 {
			msg = strings.Join(parsed.Msg.Lines, "; ")
		}
		return nil, &APIError{
			Peer:       c.name,
			HTTPStatus: httpResp.StatusCode,
			Code:       parsed.Code,
			Message:    msg,
			Retryable:  false,
		}
	}
	return &parsed, nil
}

func truncate(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
