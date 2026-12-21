package token

import (
	"context"
	"crypto"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"time"

	"github.com/go-jose/go-jose/v4"
	"github.com/sirupsen/logrus"
)

const maxJWKSSize = 1 << 20 // 1 MiB after HTTP decompression

func checkJWKSRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	// Check each hop, including an HTTP endpoint that upgraded to HTTPS.
	if req.URL.Scheme != "https" && (req.URL.Scheme != "http" || via[len(via)-1].URL.Scheme == "https") {
		return errors.New("refusing insecure JWKS redirect")
	}
	return nil
}

func (ac *accessController) loadJWKS() (map[string]crypto.PublicKey, error) {
	var (
		data []byte
		err  error
	)
	if ac.jwksClient != nil {
		req, reqErr := http.NewRequestWithContext(ac.jwksCtx, http.MethodGet, ac.jwks, nil)
		if reqErr != nil || req.URL.Hostname() == "" || (req.URL.Scheme != "http" && req.URL.Scheme != "https") {
			return nil, errors.New("jwks must be a file path or a valid HTTP or HTTPS URL")
		}
		resp, fetchErr := ac.jwksClient.Do(req)
		if fetchErr != nil {
			return nil, fmt.Errorf("fetching JWKS: %w", fetchErr)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("fetching JWKS: unexpected status %d", resp.StatusCode)
		}
		data, err = io.ReadAll(io.LimitReader(resp.Body, maxJWKSSize+1))
		if len(data) > maxJWKSSize {
			return nil, fmt.Errorf("JWKS response exceeds %d bytes", maxJWKSSize)
		}
	} else {
		data, err = os.ReadFile(ac.jwks)
	}
	if err != nil {
		return nil, fmt.Errorf("reading JWKS: %w", err)
	}

	var set jose.JSONWebKeySet
	if err := json.Unmarshal(data, &set); err != nil {
		return nil, fmt.Errorf("parsing JWKS: %w", err)
	}
	// An explicit empty array revokes all JWKS keys. A missing or null
	// array is a malformed response and must leave the previous keys intact.
	if set.Keys == nil {
		return nil, errors.New("JWKS must contain a keys array")
	}
	keys := maps.Clone(ac.rootKeys)
	for _, key := range set.Keys {
		keys[key.KeyID] = key.Public()
	}
	return keys, nil
}

// Published key maps are immutable, so verification never waits for I/O.
func (ac *accessController) keys() map[string]crypto.PublicKey {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	return ac.trustedKeys
}

func (ac *accessController) refreshPeriodically(interval time.Duration) {
	defer close(ac.pollDone)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ac.jwksCtx.Done():
			return
		case <-ticker.C:
			ac.refresh(ac.jwksCtx, 0)
		}
	}
}

func (ac *accessController) refresh(ctx context.Context, minInterval time.Duration) {
	ac.mu.Lock()
	if ac.jwks == "" || ac.jwksCtx.Err() != nil || ctx.Err() != nil {
		ac.mu.Unlock()
		return
	}
	// Join an active refresh before applying the rate limit to a new one.
	done := ac.refreshing
	if done == nil {
		if time.Since(ac.lastRefresh) < minInterval {
			ac.mu.Unlock()
			return
		}
		done = make(chan struct{})
		ac.refreshing = done
		go ac.reload()
	}
	ac.mu.Unlock()

	select {
	case <-ctx.Done():
	case <-ac.jwksCtx.Done():
	case <-done:
	}
}

func (ac *accessController) reload() {
	keys, err := ac.loadJWKS()
	ac.mu.Lock()
	if ac.jwksCtx.Err() == nil {
		ac.lastRefresh = time.Now()
		if err == nil {
			ac.trustedKeys = keys
		}
	}
	close(ac.refreshing)
	ac.refreshing = nil
	ac.mu.Unlock()

	if err != nil && ac.jwksCtx.Err() == nil {
		logrus.Warnf("failed to refresh JWKS: %v", err)
	}
}

// Close stops polling and cancels any outstanding JWKS request.
func (ac *accessController) Close() error {
	if ac.cancel == nil {
		return nil
	}
	// Serialize cancellation with starting a refresh and publishing its keys.
	ac.mu.Lock()
	ac.cancel()
	done := ac.refreshing
	ac.mu.Unlock()

	if ac.pollDone != nil {
		<-ac.pollDone
	}
	// A blocked filesystem read cannot be canceled. Its result is discarded.
	if ac.jwksClient != nil && done != nil {
		<-done
	}
	return nil
}
