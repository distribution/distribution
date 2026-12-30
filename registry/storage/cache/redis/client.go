package redis

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"

	"github.com/distribution/distribution/v3/configuration"
	"github.com/distribution/distribution/v3/internal/dcontext"
	"github.com/redis/go-redis/v9"
)

// ErrClientCertificate indicates that the configured TLS key pair could not be loaded.
var ErrClientCertificate = errors.New("failed to load redis client certificate")

// NewClient creates a client for the same Redis instance used by the registry
// and garbage collector.
func NewClient(ctx context.Context, cfg configuration.Redis) (redis.UniversalClient, error) {
	if len(cfg.Options.Addrs) == 0 {
		return nil, errors.New("redis configuration required for blob descriptor cache")
	}
	opts := redis.UniversalOptions{
		Addrs:                 cfg.Options.Addrs,
		ClientName:            cfg.Options.ClientName,
		DB:                    cfg.Options.DB,
		Protocol:              cfg.Options.Protocol,
		Username:              cfg.Options.Username,
		Password:              cfg.Options.Password,
		SentinelUsername:      cfg.Options.SentinelUsername,
		SentinelPassword:      cfg.Options.SentinelPassword,
		MaxRetries:            cfg.Options.MaxRetries,
		MinRetryBackoff:       cfg.Options.MinRetryBackoff,
		MaxRetryBackoff:       cfg.Options.MaxRetryBackoff,
		DialTimeout:           cfg.Options.DialTimeout,
		ReadTimeout:           cfg.Options.ReadTimeout,
		WriteTimeout:          cfg.Options.WriteTimeout,
		ContextTimeoutEnabled: cfg.Options.ContextTimeoutEnabled,
		PoolFIFO:              cfg.Options.PoolFIFO,
		PoolSize:              cfg.Options.PoolSize,
		PoolTimeout:           cfg.Options.PoolTimeout,
		MinIdleConns:          cfg.Options.MinIdleConns,
		MaxIdleConns:          cfg.Options.MaxIdleConns,
		MaxActiveConns:        cfg.Options.MaxActiveConns,
		ConnMaxIdleTime:       cfg.Options.ConnMaxIdleTime,
		ConnMaxLifetime:       cfg.Options.ConnMaxLifetime,
		MaxRedirects:          cfg.Options.MaxRedirects,
		ReadOnly:              cfg.Options.ReadOnly,
		RouteByLatency:        cfg.Options.RouteByLatency,
		RouteRandomly:         cfg.Options.RouteRandomly,
		MasterName:            cfg.Options.MasterName,
		DisableIdentity:       cfg.Options.DisableIdentity,
		IdentitySuffix:        cfg.Options.IdentitySuffix,
		UnstableResp3:         cfg.Options.UnstableResp3,
	}

	if cfg.TLS.Certificate != "" || cfg.TLS.Key != "" || len(cfg.TLS.RootCAs) != 0 {
		tlsConf := &tls.Config{}
		switch {
		case cfg.TLS.Certificate != "" && cfg.TLS.Key != "":
			cert, err := tls.LoadX509KeyPair(cfg.TLS.Certificate, cfg.TLS.Key)
			if err != nil {
				return nil, fmt.Errorf("%w: %w", ErrClientCertificate, err)
			}
			tlsConf.Certificates = []tls.Certificate{cert}
		case cfg.TLS.Certificate != "" || cfg.TLS.Key != "":
			dcontext.GetLogger(ctx).Warn("redis TLS client certificate configuration is incomplete; both redis.tls.certificate and redis.tls.key must be set to enable mTLS, continuing without client certificates")
		}
		if len(cfg.TLS.RootCAs) != 0 {
			pool := x509.NewCertPool()
			for _, ca := range cfg.TLS.RootCAs {
				caPem, err := os.ReadFile(ca)
				if err != nil {
					return nil, fmt.Errorf("failed reading redis client CA: %w", err)
				}

				if !pool.AppendCertsFromPEM(caPem) {
					return nil, fmt.Errorf("could not add redis CA %q to pool", ca)
				}
			}
			tlsConf.RootCAs = pool
		}
		opts.TLSConfig = tlsConf
	}

	opts.OnConnect = func(ctx context.Context, cn *redis.Conn) error {
		return cn.Ping(ctx).Err()
	}
	return redis.NewUniversalClient(&opts), nil
}
