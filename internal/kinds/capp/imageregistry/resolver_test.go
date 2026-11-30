package imageregistry

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/Masterminds/semver/v3"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	remoteTransport "github.com/google/go-containerregistry/pkg/v1/remote/transport"
	corev1 "k8s.io/api/core/v1"

	cappv1alpha1 "github.com/dana-team/container-app-operator/api/v1alpha1"
)

const (
	testRepository      = "registry.example.com/team/app"
	testTag             = "stable"
	testDigestAlgorithm = "sha256"
	testDigestHex       = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	testVersion         = "v1.2.1"
	testPrerelease      = "v1.3.0-rc.1"
)

func TestSelectSemverTag(t *testing.T) {
	tests := []struct {
		name       string
		tags       []string
		prefix     string
		constraint string
		want       string
	}{
		{
			name:       "selects highest normalized version with lexical tie breaker",
			tags:       []string{"v1.2", "v1.4", "v1.4.0", "v1.3.0"},
			prefix:     "v",
			constraint: ">= 1.2, < 2.0",
			want:       "v1.4",
		},
		{
			name:       "excludes prerelease unless range permits it",
			tags:       []string{testVersion, testPrerelease},
			prefix:     "v",
			constraint: ">= 1.2.0, < 1.3.0",
			want:       testVersion,
		},
		{
			name:       "includes prerelease when range permits it",
			tags:       []string{testVersion, testPrerelease},
			prefix:     "v",
			constraint: ">= 1.2.0-0, < 1.3.0",
			want:       testPrerelease,
		},
		{
			name:       "does not infer a prefix",
			tags:       []string{"v1.4.0", "1.3.0"},
			constraint: ">= 1.0, < 2.0",
			want:       "1.3.0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			constraint, err := semver.NewConstraint(tt.constraint)
			if err != nil {
				t.Fatalf("semver.NewConstraint(%q) error = %v", tt.constraint, err)
			}

			got, err := selectSemverTag(tt.tags, tt.prefix, constraint)
			if err != nil {
				t.Fatalf("selectSemverTag(%v, %q, %q) error = %v", tt.tags, tt.prefix, tt.constraint, err)
			}
			if got != tt.want {
				t.Errorf("selectSemverTag(%v, %q, %q) = %q, want %q", tt.tags, tt.prefix, tt.constraint, got, tt.want)
			}
		})
	}
}

func TestSelectSemverTagReportsNoMatch(t *testing.T) {
	constraint, err := semver.NewConstraint("^2.0")
	if err != nil {
		t.Fatalf("semver.NewConstraint() error = %v", err)
	}

	_, err = selectSemverTag([]string{"v1.9.0", "latest"}, "v", constraint)
	var resolutionError *Error
	if !errors.As(err, &resolutionError) || resolutionError.Reason != ReasonNoMatchingTag {
		t.Errorf("selectSemverTag() error = %v, want reason %q", err, ReasonNoMatchingTag)
	}
}

func TestCredentialFor(t *testing.T) {
	secret := &corev1.Secret{
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{
			corev1.DockerConfigJsonKey: []byte(`{"auths":{"https://registry.example.com/v1/":{"username":"user","password":"secret"}}}`),
		},
	}
	if _, err := credentialFor("registry.example.com", secret); err != nil {
		t.Errorf("credentialFor() error = %v, want nil", err)
	}
}

func TestCredentialForSupportsDockerCredentialForms(t *testing.T) {
	auth := base64.RawStdEncoding.EncodeToString([]byte("user:secret"))
	tests := []struct {
		name        string
		credentials string
	}{
		{name: "auth", credentials: `{"auth":"` + auth + `"}`},
		{name: "username and password", credentials: `{"username":"user","password":"secret"}`},
		{name: "identity token", credentials: `{"identitytoken":"token"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			secret := dockerConfigSecret(`{"auths":{"registry.example.com":` + tt.credentials + `}}`)
			if _, err := credentialFor("registry.example.com", secret); err != nil {
				t.Errorf("credentialFor(%q, %s) error = %v, want nil", "registry.example.com", tt.credentials, err)
			}
		})
	}
}

func TestCredentialForRejectsCredentialHelpers(t *testing.T) {
	tests := []struct {
		name   string
		config string
	}{
		{name: "credential store", config: `{"auths":{"registry.example.com":{"username":"user","password":"secret"}},"credsStore":"desktop"}`},
		{name: "credential helper", config: `{"auths":{"registry.example.com":{"username":"user","password":"secret"}},"credHelpers":{"registry.example.com":"desktop"}}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := credentialFor("registry.example.com", dockerConfigSecret(tt.config))
			assertReason(t, "credentialFor", err, ReasonCredentialInvalid)
		})
	}
}

func TestCredentialForRejectsDifferentRegistry(t *testing.T) {
	secret := &corev1.Secret{
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{
			corev1.DockerConfigJsonKey: []byte(`{"auths":{"registry.other.example":{"username":"user","password":"secret"}}}`),
		},
	}

	_, err := credentialFor("registry.example.com", secret)
	var resolutionError *Error
	if !errors.As(err, &resolutionError) || resolutionError.Reason != ReasonCredentialInvalid {
		t.Errorf("credentialFor() error = %v, want reason %q", err, ReasonCredentialInvalid)
	}
}

func TestCredentialForIgnoresMalformedUnrelatedEntry(t *testing.T) {
	secret := &corev1.Secret{
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{
			corev1.DockerConfigJsonKey: []byte(`{"auths":{"registry.example.com":{"username":"user","password":"secret"},"registry.other.example":"not credentials"}}`),
		},
	}
	if _, err := credentialFor("registry.example.com", secret); err != nil {
		t.Errorf("credentialFor() error = %v, want nil", err)
	}
}

func TestCredentialForRejectsConflictingNormalizedEntries(t *testing.T) {
	secret := &corev1.Secret{
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{
			corev1.DockerConfigJsonKey: []byte(`{"auths":{"registry.example.com":{"username":"user","password":"one"},"https://REGISTRY.EXAMPLE.COM/v1/":{"username":"user","password":"two"}}}`),
		},
	}

	_, err := credentialFor("registry.example.com", secret)
	var resolutionError *Error
	if !errors.As(err, &resolutionError) || resolutionError.Reason != ReasonCredentialInvalid {
		t.Errorf("credentialFor() error = %v, want reason %q", err, ReasonCredentialInvalid)
	}
}

func TestResolverFallsBackToGetWhenHeadIsUnsupported(t *testing.T) {
	tag := testTag
	resolver := newResolver(fakeRegistry{
		headError: &remoteTransport.Error{StatusCode: http.StatusMethodNotAllowed},
		getDigest: validTestDigest(),
	}, ObservationTimeout)
	update := &cappv1alpha1.ImageUpdateSpec{
		Repository: testRepository,
		Tag:        &tag,
	}

	got, err := resolver.Resolve(context.Background(), update, registrySecret())
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if want := validTestDigest().String(); got.Digest != want {
		t.Errorf("Resolve() digest = %q, want %q", got.Digest, want)
	}
}

func TestResolverResolvesExactTag(t *testing.T) {
	resolver := newResolver(fakeRegistry{headDigest: validTestDigest()}, ObservationTimeout)
	update := &cappv1alpha1.ImageUpdateSpec{Repository: testRepository, Tag: pointer(testTag)}

	got, err := resolver.Resolve(context.Background(), update, registrySecret())
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if got.Tag != testTag {
		t.Errorf("Resolve() tag = %q, want %q", got.Tag, testTag)
	}
	if want := validTestDigest().String(); got.Digest != want {
		t.Errorf("Resolve() digest = %q, want %q", got.Digest, want)
	}
}

func TestResolverClassifiesRegistryFailures(t *testing.T) {
	tag := testTag
	semverRange := ">= 1.0, < 2.0"
	tests := []struct {
		name     string
		registry fakeRegistry
		update   *cappv1alpha1.ImageUpdateSpec
		want     Reason
	}{
		{
			name:     "empty SemVer listing",
			registry: fakeRegistry{},
			update:   &cappv1alpha1.ImageUpdateSpec{Repository: testRepository, Semver: &cappv1alpha1.ImageUpdateSemver{Range: semverRange}},
			want:     ReasonNoMatchingTag,
		},
		{
			name:     "registry rejects credentials",
			registry: fakeRegistry{headError: &remoteTransport.Error{StatusCode: http.StatusUnauthorized}},
			update:   &cappv1alpha1.ImageUpdateSpec{Repository: testRepository, Tag: &tag},
			want:     ReasonRegistryUnauthorized,
		},
		{
			name:     "selected manifest is absent",
			registry: fakeRegistry{headError: &remoteTransport.Error{StatusCode: http.StatusNotFound}},
			update:   &cappv1alpha1.ImageUpdateSpec{Repository: testRepository, Tag: &tag},
			want:     ReasonManifestNotFound,
		},
		{
			name:     "rate limited registry",
			registry: fakeRegistry{headError: &remoteTransport.Error{StatusCode: http.StatusTooManyRequests}},
			update:   &cappv1alpha1.ImageUpdateSpec{Repository: testRepository, Tag: &tag},
			want:     ReasonRegistryUnavailable,
		},
		{
			name:     "response has invalid digest",
			registry: fakeRegistry{headDigest: v1.Hash{Algorithm: testDigestAlgorithm, Hex: "not-a-digest"}},
			update:   &cappv1alpha1.ImageUpdateSpec{Repository: testRepository, Tag: &tag},
			want:     ReasonRegistryUnavailable,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resolver := newResolver(tt.registry, ObservationTimeout)
			_, err := resolver.Resolve(context.Background(), tt.update, registrySecret())
			assertReason(t, "Resolve", err, tt.want)
		})
	}
}

func TestResolverClassifiesObservationTimeout(t *testing.T) {
	tag := testTag
	resolver := newResolver(fakeRegistry{
		headFn: func(ctx context.Context, _ name.Tag, _ authn.Authenticator) (v1.Hash, error) {
			<-ctx.Done()
			return v1.Hash{}, ctx.Err()
		},
	}, time.Nanosecond)
	update := &cappv1alpha1.ImageUpdateSpec{
		Repository: testRepository,
		Tag:        &tag,
	}

	_, err := resolver.Resolve(context.Background(), update, registrySecret())
	var resolutionError *Error
	if !errors.As(err, &resolutionError) || resolutionError.Reason != ReasonRegistryUnavailable {
		t.Errorf("Resolve() error = %v, want reason %q", err, ReasonRegistryUnavailable)
	}
}

func TestResolverPropagatesCallerCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := NewResolver().Resolve(ctx, &cappv1alpha1.ImageUpdateSpec{}, registrySecret())
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Resolve() error = %v, want %v", err, context.Canceled)
	}
}

func TestRegistryTransport(t *testing.T) {
	requestURL, err := url.Parse("https://registry.example.com/v2/team/app/manifests/stable")
	if err != nil {
		t.Fatalf("url.Parse() error = %v", err)
	}

	tests := []struct {
		name       string
		requestURL *url.URL
		statusCode int
		wantErr    bool
	}{
		{
			name:       "allows HTTPS registry request",
			requestURL: requestURL,
			statusCode: http.StatusOK,
		},
		{
			name:       "rejects redirected registry request",
			requestURL: requestURL,
			statusCode: http.StatusTemporaryRedirect,
			wantErr:    true,
		},
		{
			name:       "rejects plaintext request",
			requestURL: &url.URL{Scheme: "http", Host: "registry.example.com", Path: "/v2/"},
			wantErr:    true,
		},
		{
			name:       "allows HTTPS bearer service request",
			requestURL: &url.URL{Scheme: "https", Host: "token.example.com", Path: "/token"},
			statusCode: http.StatusOK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			transport := registryTransport{
				registry: "registry.example.com",
				inner: roundTripperFunc(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: tt.statusCode, Body: http.NoBody}, nil
				}),
			}
			request := &http.Request{URL: tt.requestURL}
			response, err := transport.RoundTrip(request)
			if response != nil {
				if closeErr := response.Body.Close(); closeErr != nil {
					t.Errorf("registryTransport.RoundTrip(%s) response body close error = %v", tt.requestURL, closeErr)
				}
			}
			if gotErr := err != nil; gotErr != tt.wantErr {
				t.Errorf("registryTransport.RoundTrip(%s) error = %v, want error presence = %t", tt.requestURL, err, tt.wantErr)
			}
		})
	}
}

func registrySecret() *corev1.Secret {
	return dockerConfigSecret(`{"auths":{"registry.example.com":{"username":"user","password":"secret"}}}`)
}

func dockerConfigSecret(config string) *corev1.Secret {
	return &corev1.Secret{
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{
			corev1.DockerConfigJsonKey: []byte(config),
		},
	}
}

func validTestDigest() v1.Hash {
	return v1.Hash{Algorithm: testDigestAlgorithm, Hex: testDigestHex}
}

func pointer(value string) *string {
	return &value
}

func assertReason(t *testing.T, function string, err error, want Reason) {
	t.Helper()
	var resolutionError *Error
	if !errors.As(err, &resolutionError) || resolutionError.Reason != want {
		t.Errorf("%s() error = %v, want reason %q", function, err, want)
	}
}

type fakeRegistry struct {
	listTags   []string
	listError  error
	headError  error
	headFn     func(context.Context, name.Tag, authn.Authenticator) (v1.Hash, error)
	headDigest v1.Hash
	getError   error
	getDigest  v1.Hash
}

func (f fakeRegistry) List(context.Context, name.Repository, authn.Authenticator) ([]string, error) {
	return f.listTags, f.listError
}

func (f fakeRegistry) Head(ctx context.Context, tag name.Tag, authenticator authn.Authenticator) (v1.Hash, error) {
	if f.headFn != nil {
		return f.headFn(ctx, tag, authenticator)
	}
	return f.headDigest, f.headError
}

func (f fakeRegistry) Get(context.Context, name.Tag, authn.Authenticator) (v1.Hash, error) {
	return f.getDigest, f.getError
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}
