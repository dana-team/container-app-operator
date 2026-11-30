// Package imageregistry resolves configured registry tags to immutable digests.
package imageregistry

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	remoteTransport "github.com/google/go-containerregistry/pkg/v1/remote/transport"
	corev1 "k8s.io/api/core/v1"

	cappv1alpha1 "github.com/dana-team/container-app-operator/api/v1alpha1"
)

const (
	// ObservationTimeout bounds one complete registry observation.
	ObservationTimeout   = 30 * time.Second
	invalidSecretMessage = "registry authentication is invalid"
)

// Reason identifies a safe, stable registry-observation failure category.
type Reason string

const (
	ReasonCredentialNotFound   Reason = cappv1alpha1.ImageUpdateReasonCredentialNotFound
	ReasonCredentialInvalid    Reason = cappv1alpha1.ImageUpdateReasonCredentialInvalid
	ReasonRegistryUnauthorized Reason = cappv1alpha1.ImageUpdateReasonRegistryUnauthorized
	ReasonRegistryUnavailable  Reason = cappv1alpha1.ImageUpdateReasonRegistryUnavailable
	ReasonNoMatchingTag        Reason = cappv1alpha1.ImageUpdateReasonNoMatchingTag
	ReasonManifestNotFound     Reason = cappv1alpha1.ImageUpdateReasonManifestNotFound
)

// Error reports a safe failure reason suitable for status mapping.
type Error struct {
	Reason  Reason
	message string
}

// Error returns a message that contains no registry transport or credential data.
func (e *Error) Error() string {
	return e.message
}

// Result is the original selected tag and its immutable manifest or index digest.
type Result struct {
	Tag    string
	Digest string
}

// Resolver selects a configured image tag and resolves its registry descriptor.
type Resolver struct {
	registry registry
	timeout  time.Duration
}

type registry interface {
	List(context.Context, name.Repository, authn.Authenticator) ([]string, error)
	Head(context.Context, name.Tag, authn.Authenticator) (v1.Hash, error)
	Get(context.Context, name.Tag, authn.Authenticator) (v1.Hash, error)
}

type remoteRegistry struct{ transport http.RoundTripper }

// NewResolver returns a resolver that uses HTTPS registry access.
func NewResolver() *Resolver {
	return newResolver(remoteRegistry{transport: remote.DefaultTransport}, ObservationTimeout)
}

// NewResolverWithCABundle returns an HTTPS resolver that augments the system trust store with bundlePath.
func NewResolverWithCABundle(bundlePath string) (*Resolver, error) {
	bundle, err := os.ReadFile(bundlePath) // #nosec G304 -- the operator configuration selects the mounted CA bundle.
	if err != nil {
		return nil, fmt.Errorf("read registry CA bundle: %w", err)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM(bundle) {
		return nil, errors.New("registry CA bundle contains no certificates")
	}
	transport, ok := remote.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("registry transport does not support TLS configuration")
	}
	configured := transport.Clone()
	configured.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return newResolver(remoteRegistry{transport: configured}, ObservationTimeout), nil
}

func newResolver(registry registry, timeout time.Duration) *Resolver {
	return &Resolver{registry: registry, timeout: timeout}
}

// Resolve validates the supplied Docker pull secret, selects a tag, and returns its immutable digest.
func (r *Resolver) Resolve(ctx context.Context, update *cappv1alpha1.ImageUpdateSpec, secret *corev1.Secret) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if update == nil {
		return Result{}, &Error{Reason: ReasonRegistryUnavailable, message: "image update configuration is unavailable"}
	}

	repository, err := name.NewRepository(update.Repository, name.StrictValidation)
	if err != nil {
		return Result{}, &Error{Reason: ReasonRegistryUnavailable, message: "registry repository is unavailable"}
	}
	authenticator, err := credentialFor(repository.RegistryStr(), secret)
	if err != nil {
		return Result{}, err
	}

	observationCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	tag, err := r.selectTag(ctx, observationCtx, repository, update, authenticator)
	if err != nil {
		return Result{}, err
	}
	digest, err := r.resolveDigest(ctx, observationCtx, repository.Tag(tag), authenticator)
	if err != nil {
		return Result{}, err
	}
	return Result{Tag: tag, Digest: digest.String()}, nil
}

func (r *Resolver) selectTag(callerCtx, observationCtx context.Context, repository name.Repository, update *cappv1alpha1.ImageUpdateSpec, authenticator authn.Authenticator) (string, error) {
	if update.Tag != nil {
		return *update.Tag, nil
	}
	if update.Semver == nil {
		return "", &Error{Reason: ReasonNoMatchingTag, message: "no image tag selection is configured"}
	}

	constraint, err := semver.NewConstraint(update.Semver.Range)
	if err != nil {
		return "", &Error{Reason: ReasonNoMatchingTag, message: "no registry tag matches the configured version range"}
	}
	tags, err := r.registry.List(observationCtx, repository, authenticator)
	if err != nil {
		return "", classifyRegistryError(callerCtx, observationCtx, err, false)
	}
	return selectSemverTag(tags, update.Semver.Prefix, constraint)
}

func (r *Resolver) resolveDigest(callerCtx, observationCtx context.Context, tag name.Tag, authenticator authn.Authenticator) (v1.Hash, error) {
	digest, err := r.registry.Head(observationCtx, tag, authenticator)
	if err == nil {
		return validDigest(digest)
	}
	if callerCtx.Err() != nil {
		return v1.Hash{}, callerCtx.Err()
	}
	if observationCtx.Err() != nil {
		return v1.Hash{}, registryUnavailableError()
	}
	if !headUnsupported(err) {
		return v1.Hash{}, classifyRegistryError(callerCtx, observationCtx, err, true)
	}

	digest, err = r.registry.Get(observationCtx, tag, authenticator)
	if err != nil {
		return v1.Hash{}, classifyRegistryError(callerCtx, observationCtx, err, true)
	}
	return validDigest(digest)
}

func selectSemverTag(tags []string, prefix string, constraint *semver.Constraints) (string, error) {
	var selected *semverTag
	for _, tag := range tags {
		if !strings.HasPrefix(tag, prefix) {
			continue
		}
		// Masterminds/semver accepts a leading v, but it is only eligible when configured as the literal prefix.
		if prefix == "" && strings.HasPrefix(tag, "v") {
			continue
		}
		version, err := semver.NewVersion(strings.TrimPrefix(tag, prefix))
		if err != nil || !constraint.Check(version) {
			continue
		}
		candidate := semverTag{original: tag, version: version}
		if selected == nil || candidate.higherThan(*selected) {
			selected = &candidate
		}
	}
	if selected == nil {
		return "", &Error{Reason: ReasonNoMatchingTag, message: "no registry tag matches the configured version range"}
	}
	return selected.original, nil
}

type semverTag struct {
	original string
	version  *semver.Version
}

func (t semverTag) higherThan(other semverTag) bool {
	comparison := t.version.Compare(other.version)
	return comparison > 0 || comparison == 0 && t.original < other.original
}

func credentialFor(registry string, secret *corev1.Secret) (authn.Authenticator, error) {
	if secret == nil {
		return nil, &Error{Reason: ReasonCredentialNotFound, message: "registry credentials were not found"}
	}
	if secret.Type != corev1.SecretTypeDockerConfigJson {
		return nil, &Error{Reason: ReasonCredentialInvalid, message: invalidSecretMessage}
	}
	configJSON, found := secret.Data[corev1.DockerConfigJsonKey]
	if !found || len(configJSON) == 0 {
		return nil, &Error{Reason: ReasonCredentialInvalid, message: invalidSecretMessage}
	}

	var config dockerConfig
	if err := json.Unmarshal(configJSON, &config); err != nil || config.CredsStore != "" || len(config.CredHelpers) != 0 {
		return nil, &Error{Reason: ReasonCredentialInvalid, message: invalidSecretMessage}
	}

	var matched *authn.AuthConfig
	for address, rawCredentials := range config.Auths {
		normalized, err := normalizeRegistryAddress(address)
		if err != nil || normalized != registry {
			continue
		}
		var credentials authn.AuthConfig
		if err := json.Unmarshal(rawCredentials, &credentials); err != nil || emptyCredentials(credentials) {
			return nil, &Error{Reason: ReasonCredentialInvalid, message: invalidSecretMessage}
		}
		if matched != nil && *matched != credentials {
			return nil, &Error{Reason: ReasonCredentialInvalid, message: invalidSecretMessage}
		}
		value := credentials
		matched = &value
	}
	if matched == nil {
		return nil, &Error{Reason: ReasonCredentialInvalid, message: invalidSecretMessage}
	}
	return authn.FromConfig(*matched), nil
}

type dockerConfig struct {
	Auths       map[string]json.RawMessage `json:"auths"`
	CredsStore  string                     `json:"credsStore"`
	CredHelpers map[string]string          `json:"credHelpers"`
}

func emptyCredentials(credentials authn.AuthConfig) bool {
	return credentials.Auth == "" && credentials.Username == "" && credentials.Password == "" && credentials.IdentityToken == "" && credentials.RegistryToken == ""
}

func normalizeRegistryAddress(address string) (string, error) {
	if !strings.Contains(address, "://") {
		if strings.Contains(address, "/") || address == "" {
			return "", errors.New("invalid registry address")
		}
		return strings.ToLower(address), nil
	}
	parsed, err := url.Parse(address)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/v1/") {
		return "", errors.New("invalid registry address")
	}
	return strings.ToLower(parsed.Host), nil
}

func validDigest(digest v1.Hash) (v1.Hash, error) {
	if _, err := v1.NewHash(digest.String()); err != nil || digest.String() == "" {
		return v1.Hash{}, &Error{Reason: ReasonRegistryUnavailable, message: "registry returned no valid image digest"}
	}
	return digest, nil
}

func classifyRegistryError(callerCtx, observationCtx context.Context, err error, manifest bool) error {
	if callerCtx.Err() != nil {
		return callerCtx.Err()
	}
	if observationCtx.Err() != nil {
		return registryUnavailableError()
	}
	var registryError *remoteTransport.Error
	if errors.As(err, &registryError) {
		switch registryError.StatusCode {
		case http.StatusUnauthorized, http.StatusForbidden:
			return &Error{Reason: ReasonRegistryUnauthorized, message: "registry credentials were rejected"}
		case http.StatusNotFound:
			if manifest {
				return &Error{Reason: ReasonManifestNotFound, message: "selected image manifest was not found"}
			}
		}
	}
	return registryUnavailableError()
}

func registryUnavailableError() error {
	return &Error{Reason: ReasonRegistryUnavailable, message: "registry is unavailable"}
}

func headUnsupported(err error) bool {
	var registryError *remoteTransport.Error
	return errors.As(err, &registryError) && (registryError.StatusCode == http.StatusMethodNotAllowed || registryError.StatusCode == http.StatusNotImplemented)
}

func (r remoteRegistry) List(ctx context.Context, repository name.Repository, authenticator authn.Authenticator) ([]string, error) {
	return remote.List(repository, r.options(ctx, repository.RegistryStr(), authenticator)...)
}

func (r remoteRegistry) Head(ctx context.Context, tag name.Tag, authenticator authn.Authenticator) (v1.Hash, error) {
	descriptor, err := remote.Head(tag, r.options(ctx, tag.RegistryStr(), authenticator)...)
	if err != nil {
		return v1.Hash{}, err
	}
	return descriptor.Digest, nil
}

func (r remoteRegistry) Get(ctx context.Context, tag name.Tag, authenticator authn.Authenticator) (v1.Hash, error) {
	descriptor, err := remote.Get(tag, r.options(ctx, tag.RegistryStr(), authenticator)...)
	if err != nil {
		return v1.Hash{}, err
	}
	return descriptor.Digest, nil
}

func (r remoteRegistry) options(ctx context.Context, registry string, authenticator authn.Authenticator) []remote.Option {
	transport := r.transport
	if transport == nil {
		transport = remote.DefaultTransport
	}
	return []remote.Option{
		remote.WithAuth(authenticator),
		remote.WithContext(ctx),
		remote.WithTransport(registryTransport{registry: registry, inner: transport}),
	}
}

type registryTransport struct {
	registry string
	inner    http.RoundTripper
}

// RoundTrip permits HTTPS bearer-token service requests but rejects registry redirects and HTTP downgrades.
func (t registryTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Scheme != "https" {
		return nil, errors.New("registry request must use HTTPS")
	}

	response, err := t.inner.RoundTrip(request)
	if err != nil || request.URL.Host != t.registry || response.StatusCode < http.StatusMultipleChoices || response.StatusCode >= http.StatusBadRequest {
		return response, err
	}
	if err := response.Body.Close(); err != nil {
		return nil, err
	}
	return nil, errors.New("registry request was redirected")
}

var _ registry = remoteRegistry{}
