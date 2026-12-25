package configuration

import (
	"errors"
	"net/url"
)

// Validate checks the configuration without modifying it or applying defaults.
func (c *Configuration) Validate() error {
	if err := c.Tags.validate(); err != nil {
		return err
	}
	if err := c.Health.validate(); err != nil {
		return err
	}
	if err := c.Storage.validate(); err != nil {
		return err
	}
	if err := c.HTTP.validate(); err != nil {
		return err
	}
	if err := c.Proxy.Validate(); err != nil {
		return err
	}
	deleteEnabled, _ := c.Storage["delete"]["enabled"].(bool)
	if c.Proxy.EvictionPolicy.LRU.MaxSize > 0 && !deleteEnabled {
		return errors.New("proxy.evictionpolicy.lru.maxsize requires storage.delete.enabled")
	}
	return c.Auth.Validate()
}

// Validate checks the mirror eviction, trust and TLS settings.
func (p Proxy) Validate() error {
	limit := p.EvictionPolicy.LRU.MaxSize
	if limit < 0 {
		return errors.New("proxy.evictionpolicy.lru.maxsize must be non-negative")
	}
	if limit > 0 && p.TTL != nil {
		return errors.New("proxy.evictionpolicy.lru.maxsize and proxy.ttl cannot both be set")
	}
	if limit > 0 && p.RemoteURL == "" {
		return errors.New("proxy.evictionpolicy.lru.maxsize requires proxy.remoteurl")
	}
	if len(p.Trust.Realms) > 0 && len(p.TrustedRealms) > 0 {
		return errors.New("proxy.trustedrealms is deprecated and cannot be combined with proxy.trust.realms")
	}

	hasCert, hasKey := p.TLS.Certificate != "", p.TLS.Key != ""
	if hasCert != hasKey {
		return errors.New("proxy.tls.certificate and proxy.tls.key must be provided together")
	}
	if !hasCert && len(p.TLS.RootCAs) == 0 && !p.TLS.InsecureSkipVerify {
		return nil
	}
	remote, err := url.Parse(p.RemoteURL)
	if err != nil || remote.Scheme != "https" || remote.Hostname() == "" {
		return errors.New("proxy.tls requires a valid HTTPS proxy.remoteurl")
	}
	return nil
}

func (t Tags) validate() error {
	if t.MaxTags < 0 {
		return errors.New("maxtags limit must be a non-negative integer value")
	}
	return nil
}

func (h Health) validate() error {
	for _, c := range h.FileCheckers {
		if c.Interval < 0 {
			return errors.New("health file checker interval must be a non-negative duration")
		}
	}
	for _, c := range h.HTTPCheckers {
		if c.Interval < 0 {
			return errors.New("health http checker interval must be a non-negative duration")
		}
	}
	for _, c := range h.TCPCheckers {
		if c.Interval < 0 {
			return errors.New("health tcp checker interval must be a non-negative duration")
		}
	}
	if h.StorageDriver.Interval < 0 {
		return errors.New("health storagedriver checker interval must be a non-negative duration")
	}
	return nil
}

func (h HTTP) validate() error {
	if h.DrainTimeout < 0 {
		return errors.New("http draintimeout must be a non-negative duration")
	}
	return nil
}

func (storage Storage) validate() error {
	drivers := storage.driverTypes()
	if err := checkStorageDrivers(drivers); err != nil {
		return err
	}
	if len(drivers) == 0 || drivers[0] == "" {
		return errors.New("no storage configuration provided")
	}
	return nil
}
