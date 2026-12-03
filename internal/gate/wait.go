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

package gate

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Options configures WaitForTag polling against the controller's /v1/ready endpoint.
type Options struct {
	ControllerURL   string
	PodIP           string
	Namespace       string
	RequireHASync   bool
	TLSCAFile       string // Optional PEM CA bundle for HTTPS verification of ControllerURL
	BearerTokenFile string // Optional projected ServiceAccount token file for TokenReview auth
	PollInterval    time.Duration
	Timeout         time.Duration
}

// Result summarizes the outcome of waiting for the PAN-OS DAG tag registration.
type Result struct {
	Ready         bool          `json:"ready"`
	IP            string        `json:"ip"`
	Namespace     string        `json:"namespace"`
	ExpectedTag   string        `json:"expected_tag"`
	ActivePeer    string        `json:"active_peer"`
	ActiveAcked   bool          `json:"active_acked"`
	PassiveSynced bool          `json:"passive_synced"`
	Reason        string        `json:"reason,omitempty"`
	Attempts      int           `json:"attempts"`
	Elapsed       time.Duration `json:"elapsed"`
	LastHTTPCode  int           `json:"last_http_code"`
}

// WaitForTag polls GET /v1/ready until the controller returns 200 OK (ready=true),
// fails fast on 401/403 authentication/authorization denials, or returns an error on timeout.
func WaitForTag(ctx context.Context, opts Options) (Result, error) {
	if opts.ControllerURL == "" || opts.PodIP == "" || opts.Namespace == "" {
		return Result{}, fmt.Errorf("controller URL, pod IP, and namespace are required")
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 50 * time.Millisecond
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 15 * time.Second
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile := strings.TrimSpace(opts.TLSCAFile); caFile != "" {
		pemBytes, err := os.ReadFile(caFile)
		if err != nil {
			return Result{}, fmt.Errorf("read tls ca file %s: %w", caFile, err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pemBytes) {
			return Result{}, fmt.Errorf("parse tls ca bundle %s", caFile)
		}
		tlsCfg.RootCAs = pool
	}
	transport.TLSClientConfig = tlsCfg

	endpoint := strings.TrimRight(opts.ControllerURL, "/") + "/v1/ready?" + url.Values{
		"ip":              {opts.PodIP},
		"namespace":       {opts.Namespace},
		"require_ha_sync": {strconv.FormatBool(opts.RequireHASync)},
	}.Encode()

	waitCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	client := &http.Client{Timeout: 3 * time.Second, Transport: transport}
	tokenFile := strings.TrimSpace(opts.BearerTokenFile)
	start := time.Now()
	var last Result
	attempts := 0

	for {
		attempts++
		req, err := http.NewRequestWithContext(waitCtx, http.MethodGet, endpoint, nil)
		if err != nil {
			return last, err
		}
		if tokenFile != "" {
			rawTok, tokErr := os.ReadFile(tokenFile)
			if tokErr != nil {
				return last, fmt.Errorf("read bearer token file %s: %w", tokenFile, tokErr)
			}
			tok := strings.TrimSpace(string(rawTok))
			if tok == "" {
				return last, fmt.Errorf("bearer token file %s is empty", tokenFile)
			}
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := client.Do(req)
		if err == nil {
			var decoded Result
			_ = json.NewDecoder(resp.Body).Decode(&decoded)
			_ = resp.Body.Close()
			decoded.Attempts = attempts
			decoded.Elapsed = time.Since(start)
			decoded.LastHTTPCode = resp.StatusCode
			last = decoded
			if resp.StatusCode == http.StatusOK && decoded.Ready {
				return decoded, nil
			}
			if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
				return last, fmt.Errorf("denied by controller (http=%d): %s", resp.StatusCode, decoded.Reason)
			}
		} else {
			last.Attempts = attempts
			last.Elapsed = time.Since(start)
			last.Reason = err.Error()
		}

		timer := time.NewTimer(opts.PollInterval)
		select {
		case <-waitCtx.Done():
			timer.Stop()
			return last, fmt.Errorf("timed out after %s (%d attempts, http=%d): %s",
				time.Since(start).Round(time.Millisecond), attempts, last.LastHTTPCode, last.Reason)
		case <-timer.C:
		}
	}
}
