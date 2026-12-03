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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestXMLAPIClientHeaderAuthAndBatching(t *testing.T) {
	var calls atomic.Int32
	var seenUnregFirst atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("key") != "" {
			t.Errorf("API key must NEVER be passed in URL query string")
		}
		if r.Header.Get("X-PAN-KEY") != "secret-key-123" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`<response status="error" code="403"><msg><line>Invalid Credential</line></msg></response>`))
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm: %v", err)
		}
		n := calls.Add(1)
		cmd := r.FormValue("cmd")
		switch r.FormValue("type") {
		case "user-id":
			if n == 1 && strings.Contains(cmd, "<unregister>") {
				seenUnregFirst.Store(true)
			}
			_, _ = w.Write([]byte(`<response status="success"><result/></response>`))
		case "op":
			if strings.Contains(cmd, "registered-ip") {
				_, _ = w.Write([]byte(`<response status="success"><result>
					<entry ip="10.196.0.15" from_agent="0" persistent="0">
						<tag><member timeout="3590">k8s.cl_prod.ns_billing</member></tag>
					</entry>
				</result></response>`))
				return
			}
			if strings.Contains(cmd, "high-availability") {
				_, _ = w.Write([]byte(`<response status="success"><result>
					<enabled>yes</enabled>
					<group><mode>active-passive</mode>
						<local-info><state>active</state></local-info>
						<peer-info><state>passive</state><conn-status>up</conn-status></peer-info>
					</group>
				</result></response>`))
				return
			}
		}
	}))
	defer srv.Close()

	c, err := NewClient(PeerConfig{
		Name:         "pa-01a",
		Endpoint:     srv.URL,
		APIKey:       "secret-key-123",
		MaxBatchSize: 2,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := context.Background()
	err = c.ApplyTagDiff(
		ctx,
		[]TagMapping{
			{IP: "10.196.0.15", Tag: "k8s.cl_prod.ns_erp"},
			{IP: "10.196.0.16", Tag: "k8s.cl_prod.ns_erp"},
			{IP: "10.196.0.17", Tag: "k8s.cl_prod.ns_erp"},
		},
		[]TagMapping{{IP: "10.196.0.15", Tag: "k8s.cl_prod.ns_billing"}},
		3600,
	)
	if err != nil {
		t.Fatalf("ApplyTagDiff: %v", err)
	}
	if !seenUnregFirst.Load() {
		t.Fatalf("expected unregister batch to be sent before register batch")
	}
	if calls.Load() != 3 {
		t.Fatalf("expected 3 batched calls (1 unreg + 2 reg), got %d", calls.Load())
	}

	ips, err := c.ListRegisteredIPs(ctx)
	if err != nil {
		t.Fatalf("ListRegisteredIPs: %v", err)
	}
	if ips["10.196.0.15"]["k8s.cl_prod.ns_billing"] != 3590 {
		t.Fatalf("unexpected registered-ip map: %+v", ips)
	}

	ha, err := c.GetHAState(ctx)
	if err != nil {
		t.Fatalf("GetHAState: %v", err)
	}
	if !ha.Enabled || !ha.IsActive() || ha.PeerState != "passive" {
		t.Fatalf("unexpected HA state: %+v", ha)
	}
}

func TestAPIKeyFileHotReload(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "api-key")
	if err := os.WriteFile(keyPath, []byte("key-v1\n"), 0o600); err != nil {
		t.Fatalf("write key v1: %v", err)
	}

	var mu sync.Mutex
	var seenKeys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenKeys = append(seenKeys, r.Header.Get("X-PAN-KEY"))
		mu.Unlock()
		_, _ = w.Write([]byte(`<response status="success"><result/></response>`))
	}))
	defer srv.Close()

	c, err := NewClient(PeerConfig{Name: "pa-01a", Endpoint: srv.URL, APIKeyFile: keyPath})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if _, err := c.ListRegisteredIPs(context.Background()); err != nil {
		t.Fatalf("call 1: %v", err)
	}

	// Rotate key on disk with distinct mtime.
	if err := os.WriteFile(keyPath, []byte("key-v2-rotated\n"), 0o600); err != nil {
		t.Fatalf("write key v2: %v", err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(keyPath, future, future)

	if _, err := c.ListRegisteredIPs(context.Background()); err != nil {
		t.Fatalf("call 2: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenKeys) != 2 || seenKeys[0] != "key-v1" || seenKeys[1] != "key-v2-rotated" {
		t.Fatalf("expected rotated API keys [key-v1 key-v2-rotated], got %v", seenKeys)
	}
}

func TestApplyTagDiffWithProgressPartialFailure(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 2 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`<response status="error" code="17"><msg><line>batch 2 failed</line></msg></response>`))
			return
		}
		_, _ = w.Write([]byte(`<response status="success"><result/></response>`))
	}))
	defer srv.Close()

	c, err := NewClient(PeerConfig{Name: "pa-01a", Endpoint: srv.URL, APIKey: "k", MaxBatchSize: 1})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	var committed []TagMapping
	err = c.ApplyTagDiffWithProgress(
		context.Background(),
		[]TagMapping{
			{IP: "10.196.0.1", Tag: "k8s.cl_p.ns_a"},
			{IP: "10.196.0.2", Tag: "k8s.cl_p.ns_a"},
			{IP: "10.196.0.3", Tag: "k8s.cl_p.ns_a"},
		},
		nil,
		300,
		func(reg, _ []TagMapping) {
			committed = append(committed, reg...)
		},
	)
	if err == nil {
		t.Fatalf("expected error on batch 2")
	}
	if len(committed) != 1 || committed[0].IP != "10.196.0.1" {
		t.Fatalf("expected exactly batch 1 recorded as committed, got %+v", committed)
	}
}
