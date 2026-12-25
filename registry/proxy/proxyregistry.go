package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/distribution/reference"

	"github.com/distribution/distribution/v3"
	"github.com/distribution/distribution/v3/configuration"
	"github.com/distribution/distribution/v3/internal/client"
	"github.com/distribution/distribution/v3/internal/client/auth"
	"github.com/distribution/distribution/v3/internal/client/auth/challenge"
	"github.com/distribution/distribution/v3/internal/client/transport"
	"github.com/distribution/distribution/v3/internal/dcontext"
	"github.com/distribution/distribution/v3/registry/proxy/scheduler"
	"github.com/distribution/distribution/v3/registry/storage"
	"github.com/distribution/distribution/v3/registry/storage/driver"
)

var repositoryTTL = 24 * 7 * time.Hour

// proxyingRegistry fetches content from a remote registry and caches it locally
type proxyingRegistry struct {
	downloads         sync.Map               // repository and digest -> *blobDownload
	embedded          distribution.Namespace // provides local registry functionality
	scheduler         *scheduler.Cache
	cache             *blobCache
	cacheWriteTimeout time.Duration
	rangePassthrough  bool
	remoteURL         url.URL
	upstream          *upstreamTransport
	authChallenger    authChallenger
	basicAuth         auth.CredentialStore
}

type options struct {
	cache    storage.Cache
	upstream *upstreamTransport
}

// Option configures a pull-through cache.
type Option func(*options)

// WithCache supplies the storage captured before registry middleware
// wrapped the namespace. Client requests still use the wrapped namespace.
func WithCache(store storage.Cache) Option {
	return func(o *options) { o.cache = store }
}

// NewRegistryPullThroughCache creates a pull-through cache. If middleware
// wraps the registry, supply its underlying storage with WithCache for eviction.
func NewRegistryPullThroughCache(ctx context.Context, registry distribution.Namespace, driver driver.StorageDriver, config configuration.Proxy, opts ...Option) (distribution.Namespace, error) {
	if err := config.Validate(); err != nil {
		return nil, err
	}
	realmsField, realms := config.TrustedRealmsConfig()
	origins, err := challenge.TrustedOrigins(realmsField, config.RemoteURL, realms)
	if err != nil {
		return nil, err
	}
	redirectOrigins, err := challenge.TrustedOrigins("proxy.trust.redirects", config.RemoteURL, config.Trust.Redirects)
	if err != nil {
		return nil, err
	}
	remoteURL, err := url.Parse(config.RemoteURL)
	if err != nil {
		return nil, err
	}

	o := options{cache: storage.CacheFor(registry)}
	o.upstream, err = newProxyTransport(config.TLS, remoteURL, redirectOrigins)
	if err != nil {
		return nil, err
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&o)
		}
	}
	limit := config.EvictionPolicy.LRU.MaxSize
	ttl := repositoryTTL
	if limit > 0 {
		ttl = 0
	} else if config.TTL != nil {
		ttl = *config.TTL
	}
	if (ttl > 0 || limit > 0) && o.cache == (storage.Cache{}) {
		return nil, errors.New("proxy eviction requires local storage: use proxy.WithCache when wrapping the registry")
	}
	if ttl > 0 && !o.cache.DeleteEnabled() {
		dcontext.GetLogger(ctx).Warn("proxy expiry disabled because storage deletion is disabled")
	}

	challenger := &remoteAuthChallenger{
		remoteURL:      *remoteURL,
		trustedOrigins: origins,
		transport:      &o.upstream.registryTransport,
		cm:             challenge.NewSimpleManager(),
	}
	var basicAuth auth.CredentialStore
	if config.Exec != nil {
		challenger.cs, err = configureExecAuth(*config.Exec)
		basicAuth = challenger.cs
	} else {
		challenger.cs, basicAuth, err = challenger.configureAuth(ctx, config.Username, config.Password)
	}
	if err != nil {
		return nil, err
	}

	if limit > 0 {
		if err := o.cache.ValidateLRU(); err != nil {
			return nil, err
		}
	} else if err := discardLRUIndex(ctx, driver); err != nil {
		return nil, fmt.Errorf("invalidating proxy cache index: %w", err)
	}

	// A zero TTL clears saved deadlines and pending deletions before
	// LRU can reuse a digest. Only one eviction worker runs at a time.
	s, err := scheduler.NewCache(ctx, driver, o.cache, ttl)
	if err != nil {
		return nil, err
	}

	var cache *blobCache
	if limit > 0 {
		cache, err = newBlobCache(ctx, o.cache, driver, limit)
		if err != nil {
			return nil, err
		}
	}

	// Set default cache write timeout if not specified
	cacheWriteTimeout := 5 * time.Minute
	if config.CacheWriteTimeout != nil && *config.CacheWriteTimeout > 0 {
		cacheWriteTimeout = *config.CacheWriteTimeout
	}

	return &proxyingRegistry{
		embedded:          registry,
		scheduler:         s,
		cache:             cache,
		cacheWriteTimeout: cacheWriteTimeout,
		rangePassthrough:  config.RangePassthrough,
		remoteURL:         *remoteURL,
		upstream:          o.upstream,
		authChallenger:    challenger,
		basicAuth:         basicAuth,
	}, nil
}

func (pr *proxyingRegistry) Scope() distribution.Scope {
	return distribution.GlobalScope
}

func (pr *proxyingRegistry) Repositories(ctx context.Context, repos []string, last string) (n int, err error) {
	return pr.embedded.Repositories(ctx, repos, last)
}

func (pr *proxyingRegistry) upstreamAuthorizer(ctx context.Context, repository string, tr http.RoundTripper) transport.RequestModifier {
	tkopts := auth.TokenHandlerOptions{
		Transport:   tr,
		Credentials: pr.authChallenger.credentialStore(),
		Scopes: []auth.Scope{
			auth.RepositoryScope{
				Repository: repository,
				Actions:    []string{"pull"},
			},
		},
		Logger: dcontext.GetLogger(ctx),
	}

	return auth.NewAuthorizer(pr.authChallenger.challengeManager(),
		auth.NewTokenHandlerWithOptions(tkopts), auth.NewBasicHandler(pr.basicAuth))
}

func (pr *proxyingRegistry) Repository(ctx context.Context, name reference.Named) (distribution.Repository, error) {
	authorizer := pr.upstreamAuthorizer(ctx, name.Name(), &pr.upstream.registryTransport)
	tr := transport.NewTransport(pr.upstream, authorizer)
	localRepo, err := pr.embedded.Repository(ctx, name)
	if err != nil {
		return nil, err
	}
	localManifests, err := localRepo.Manifests(ctx, storage.SkipLayerVerification(), storage.SkipReferrerIndexing())
	if err != nil {
		return nil, err
	}

	remoteRepo, err := client.NewRepository(name, pr.remoteURL.String(), tr)
	if err != nil {
		return nil, err
	}

	remoteManifests, err := remoteRepo.Manifests(ctx)
	if err != nil {
		return nil, err
	}

	return &proxiedRepository{
		blobStore: &proxyBlobStore{
			downloads:         &pr.downloads,
			localStore:        localRepo.Blobs(ctx),
			localStatter:      pr.embedded.BlobStatter(),
			remoteStore:       remoteRepo.Blobs(ctx),
			scheduler:         pr.scheduler,
			cache:             pr.cache,
			cacheWriteTimeout: pr.cacheWriteTimeout,
			rangePassthrough:  pr.rangePassthrough,
			repositoryName:    name,
			authChallenger:    pr.authChallenger,
		},
		manifests: &proxyManifestStore{
			repositoryName:  name,
			localManifests:  localManifests, // Options?
			remoteManifests: remoteManifests,
			scheduler:       pr.scheduler,
			cache:           pr.cache,
			authChallenger:  pr.authChallenger,
		},
		name: name,
		tags: &proxyTagService{
			localTags:      localRepo.Tags(ctx),
			remoteTags:     remoteRepo.Tags(ctx),
			authChallenger: pr.authChallenger,
		},
	}, nil
}

func (pr *proxyingRegistry) Blobs() distribution.BlobEnumerator {
	return pr.embedded.Blobs()
}

func (pr *proxyingRegistry) BlobStatter() distribution.BlobStatter {
	return pr.embedded.BlobStatter()
}

type Closer interface {
	// Close release all resources used by this object
	Close() error
}

func (pr *proxyingRegistry) Close() error {
	if pr.upstream != nil {
		pr.upstream.CloseIdleConnections()
	}
	if pr.cache != nil {
		pr.cache.stop()
		return <-pr.cache.done
	}
	return pr.scheduler.Stop()
}

// authChallenger encapsulates a request to the upstream to establish credential challenges
type authChallenger interface {
	tryEstablishChallenges(context.Context) error
	challengeManager() challenge.Manager
	credentialStore() auth.CredentialStore
}

type remoteAuthChallenger struct {
	remoteURL      url.URL
	trustedOrigins map[string]struct{}
	transport      http.RoundTripper
	sync.Mutex
	cm challenge.Manager
	cs auth.CredentialStore
}

func (r *remoteAuthChallenger) credentialStore() auth.CredentialStore {
	return r.cs
}

func (r *remoteAuthChallenger) challengeManager() challenge.Manager {
	return challenge.NewFilteringManager(r.cm, func(c challenge.Challenge) bool {
		if !strings.EqualFold(c.Scheme, "bearer") {
			return true
		}
		_, trusted := r.trustedRealm(c.Parameters["realm"])
		return trusted
	})
}

// tryEstablishChallenges will attempt to get a challenge type for the upstream if none currently exist
func (r *remoteAuthChallenger) tryEstablishChallenges(ctx context.Context) error {
	r.Lock()
	defer r.Unlock()

	remoteURL := r.remoteURL
	remoteURL.Path = "/v2/"
	challenges, err := r.cm.GetChallenges(remoteURL)
	if err != nil {
		return err
	}

	if len(challenges) > 0 {
		return nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, remoteURL.String(), nil)
	if err != nil {
		return err
	}
	resp, err := auth.NewHTTPClient(r.transport).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if err := r.cm.AddResponse(resp); err != nil {
		return err
	}
	for _, c := range challenge.ResponseChallenges(resp) {
		r.discoveryRealm(ctx, c)
	}
	dcontext.GetLogger(ctx).Infof("Challenge established with upstream: %s", challenge.CanonicalOrigin(&remoteURL))

	return nil
}

// proxiedRepository uses proxying blob and manifest services to serve content
// locally, or pulling it through from a remote and caching it locally if it doesn't
// already exist
type proxiedRepository struct {
	blobStore distribution.BlobStore
	manifests distribution.ManifestService
	name      reference.Named
	tags      distribution.TagService
}

func (pr *proxiedRepository) Manifests(ctx context.Context, options ...distribution.ManifestServiceOption) (distribution.ManifestService, error) {
	return pr.manifests, nil
}

func (pr *proxiedRepository) Blobs(ctx context.Context) distribution.BlobStore {
	return pr.blobStore
}

func (pr *proxiedRepository) Named() reference.Named {
	return pr.name
}

func (pr *proxiedRepository) Tags(ctx context.Context) distribution.TagService {
	return pr.tags
}
