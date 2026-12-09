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
	"github.com/opencontainers/go-digest"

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
	embedded          distribution.Namespace // provides local registry functionality
	scheduler         *scheduler.TTLExpirationScheduler
	ttl               *time.Duration
	cacheWriteTimeout time.Duration
	rangePassthrough  bool
	remoteURL         url.URL
	upstream          *upstreamTransport
	authChallenger    authChallenger
	basicAuth         auth.CredentialStore
	transport         http.RoundTripper
}

// NewRegistryPullThroughCache creates a registry acting as a pull through cache
func NewRegistryPullThroughCache(ctx context.Context, registry distribution.Namespace, driver driver.StorageDriver, config configuration.Proxy) (distribution.Namespace, error) {
	return newRegistryPullThroughCache(ctx, registry, driver, config, http.DefaultTransport)
}

func newRegistryPullThroughCache(ctx context.Context, registry distribution.Namespace, driver driver.StorageDriver, config configuration.Proxy, tr http.RoundTripper) (distribution.Namespace, error) {
	origins, err := challenge.TrustedRealmOrigins(config.RemoteURL, config.TrustedRealms)
	if err != nil {
		return nil, err
	}
	remoteURL, err := url.Parse(config.RemoteURL)
	if err != nil {
		return nil, err
	}

	challenger := &remoteAuthChallenger{
		remoteURL:      *remoteURL,
		trustedOrigins: origins,
		transport:      tr,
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

	v := storage.NewVacuum(ctx, driver)

	var s *scheduler.TTLExpirationScheduler
	var ttl *time.Duration
	if config.TTL == nil {
		// Default TTL is 7 days
		ttl = &repositoryTTL
	} else if *config.TTL > 0 {
		ttl = config.TTL
	} else {
		// TTL is disabled, never expire
		ttl = nil
	}

	// Set default cache write timeout if not specified
	cacheWriteTimeout := 5 * time.Minute
	if config.CacheWriteTimeout != nil && *config.CacheWriteTimeout > 0 {
		cacheWriteTimeout = *config.CacheWriteTimeout
	}

	if ttl != nil {
		s = scheduler.New(ctx, driver, "/scheduler-state.json")
		s.OnBlobExpire(func(ref reference.Reference) error {
			var r reference.Canonical
			var ok bool
			if r, ok = ref.(reference.Canonical); !ok {
				return fmt.Errorf("unexpected reference type : %T", ref)
			}

			repo, err := registry.Repository(ctx, r)
			if err != nil {
				return err
			}

			blobs := repo.Blobs(ctx)

			// Clear the repository reference and descriptor caches
			err = blobs.Delete(ctx, r.Digest())
			if err != nil && !errors.Is(err, distribution.ErrBlobUnknown) {
				// The link stays and still uses the blob data: keep its entry.
				// If deletion is disabled, no expiry removes the data.
				if !errors.Is(err, distribution.ErrUnsupported) {
					_ = s.AddBlob(r, *ttl)
				}
				return err
			}

			// Keep the blob data while another repository references it.
			if s.Shared(r) {
				return nil
			}

			err = v.RemoveBlob(r.Digest().String())
			if err != nil {
				return err
			}

			return nil
		})

		s.OnManifestExpire(func(ref reference.Reference) error {
			var r reference.Canonical
			var ok bool
			if r, ok = ref.(reference.Canonical); !ok {
				return fmt.Errorf("unexpected reference type : %T", ref)
			}

			repo, err := registry.Repository(ctx, r)
			if err != nil {
				return err
			}

			manifests, err := repo.Manifests(ctx)
			if err != nil {
				return err
			}
			err = manifests.Delete(ctx, r.Digest())
			if err != nil {
				return err
			}
			return nil
		})

		s.OnReconcile(reconcileBlobLinks(ctx, driver, *ttl))

		err = s.Start()
		if err != nil {
			return nil, err
		}
	}

	return &proxyingRegistry{
		embedded:          registry,
		scheduler:         s,
		ttl:               ttl,
		cacheWriteTimeout: cacheWriteTimeout,
		rangePassthrough:  config.RangePassthrough,
		remoteURL:         *remoteURL,
		upstream:          newUpstreamTransport(remoteURL, tr),
		authChallenger:    challenger,
		basicAuth:         basicAuth,
		transport:         tr,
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
	tr := transport.NewTransport(pr.upstream, pr.upstreamAuthorizer(ctx, name.Name(), pr.transport))
	localRepo, err := pr.embedded.Repository(ctx, name)
	if err != nil {
		return nil, err
	}
	localManifests, err := localRepo.Manifests(ctx, storage.SkipLayerVerification())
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
			localStore:        localRepo.Blobs(ctx),
			remoteStore:       remoteRepo.Blobs(ctx),
			scheduler:         pr.scheduler,
			ttl:               pr.ttl,
			cacheWriteTimeout: pr.cacheWriteTimeout,
			rangePassthrough:  pr.rangePassthrough,
			repositoryName:    name,
			authChallenger:    pr.authChallenger,
		},
		manifests: &proxyManifestStore{
			repositoryName:  name,
			localManifests:  localManifests, // Options?
			remoteManifests: remoteManifests,
			ctx:             ctx,
			scheduler:       pr.scheduler,
			ttl:             pr.ttl,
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
	if pr.scheduler == nil {
		return nil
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

// reconcileBlobLinks returns a reconciler that schedules each repository
// blob link in storage that has no scheduler entry.
func reconcileBlobLinks(ctx context.Context, drv driver.StorageDriver, ttl time.Duration) scheduler.Reconciler {
	return func(s *scheduler.TTLExpirationScheduler) error {
		root := storage.RepositoriesRootPath()
		added := 0
		err := drv.Walk(ctx, root, func(info driver.FileInfo) error {
			ref, ok := blobLinkRef(root, info.Path())
			if !ok {
				return nil
			}
			isNew, err := s.AddBlobIfAbsent(ref, ttl)
			if isNew {
				added++
			}
			return err
		})
		// The repositories directory does not exist before the first pull.
		if err != nil && !errors.As(err, &driver.PathNotFoundError{}) {
			return err
		}
		dcontext.GetLogger(ctx).Infof("Scheduled %d blob links that had no expiry", added)
		return nil
	}
}

// blobLinkRef parses the path of a repository blob link,
// "<root>/<repository>/_layers/<algorithm>/<hex>/link".
func blobLinkRef(root, p string) (reference.Canonical, bool) {
	repo, link, ok := strings.Cut(strings.TrimPrefix(p, root+"/"), "/_layers/")
	if !ok {
		return nil, false
	}
	alg, rest, _ := strings.Cut(link, "/")
	hex, ok := strings.CutSuffix(rest, "/link")
	if !ok {
		return nil, false
	}
	named, err := reference.WithName(repo)
	if err != nil {
		return nil, false
	}
	ref, err := reference.WithDigest(named, digest.NewDigestFromEncoded(digest.Algorithm(alg), hex))
	return ref, err == nil
}
