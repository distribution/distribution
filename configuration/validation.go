package configuration

import "errors"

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
	if err := c.Proxy.validate(); err != nil {
		return err
	}
	return c.Auth.Validate()
}

func (p Proxy) validate() error {
	if len(p.Trust.Realms) > 0 && len(p.TrustedRealms) > 0 {
		return errors.New("proxy.trustedrealms is deprecated and cannot be combined with proxy.trust.realms")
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
