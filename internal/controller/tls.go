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

package controller

import (
	"crypto/tls"
	"fmt"
	"os"
	"sync"
	"time"
)

// CertReloader loads a TLS certificate/key pair from disk and transparently reloads it
// whenever either file's modification time or size changes (e.g. cert-manager / CSI rotation).
type CertReloader struct {
	certFile string
	keyFile  string

	mu          sync.RWMutex
	cert        *tls.Certificate
	certModTime time.Time
	certSize    int64
	keyModTime  time.Time
	keySize     int64
}

// NewCertReloader validates and loads the initial TLS key pair.
func NewCertReloader(certFile, keyFile string) (*CertReloader, error) {
	r := &CertReloader{certFile: certFile, keyFile: keyFile}
	if err := r.reload(); err != nil {
		return nil, err
	}
	return r, nil
}

// GetCertificate implements tls.Config.GetCertificate with automatic on-disk reload.
func (r *CertReloader) GetCertificate(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
	ci, err := os.Stat(r.certFile)
	if err != nil {
		return r.cachedOrErr(err)
	}
	ki, err := os.Stat(r.keyFile)
	if err != nil {
		return r.cachedOrErr(err)
	}

	r.mu.RLock()
	unchanged := r.cert != nil &&
		ci.ModTime().Equal(r.certModTime) && ci.Size() == r.certSize &&
		ki.ModTime().Equal(r.keyModTime) && ki.Size() == r.keySize
	cached := r.cert
	r.mu.RUnlock()
	if unchanged {
		return cached, nil
	}

	if err := r.reload(); err != nil {
		return r.cachedOrErr(err)
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cert, nil
}

// TLSConfig returns a hardened server tls.Config backed by this reloader.
func (r *CertReloader) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: r.GetCertificate,
	}
}

func (r *CertReloader) reload() error {
	ci, err := os.Stat(r.certFile)
	if err != nil {
		return fmt.Errorf("stat tls cert %s: %w", r.certFile, err)
	}
	ki, err := os.Stat(r.keyFile)
	if err != nil {
		return fmt.Errorf("stat tls key %s: %w", r.keyFile, err)
	}
	pair, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		return fmt.Errorf("load tls key pair (%s, %s): %w", r.certFile, r.keyFile, err)
	}

	r.mu.Lock()
	r.cert = &pair
	r.certModTime = ci.ModTime()
	r.certSize = ci.Size()
	r.keyModTime = ki.ModTime()
	r.keySize = ki.Size()
	r.mu.Unlock()
	return nil
}

func (r *CertReloader) cachedOrErr(err error) (*tls.Certificate, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.cert != nil {
		return r.cert, nil
	}
	return nil, err
}
