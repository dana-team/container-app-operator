package webhooks

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/Masterminds/semver/v3"
	cappv1alpha1 "github.com/dana-team/container-app-operator/api/v1alpha1"
	cappmeta "github.com/dana-team/container-app-operator/internal/kinds/capp/cappmeta"
	rmanagers "github.com/dana-team/container-app-operator/internal/kinds/capp/resourcemanagers"
	"github.com/dana-team/container-app-operator/internal/kinds/capp/rollout"
	imagename "github.com/google/go-containerregistry/pkg/name"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"knative.dev/pkg/apis"
	"knative.dev/pkg/network"
	kautoscaling "knative.dev/serving/pkg/apis/autoscaling"

	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

var lookupHost = net.DefaultResolver.LookupHost

type CappValidator struct {
	Client  client.Client
	Decoder admission.Decoder
	Log     logr.Logger

	// hostnamePatterns caches the compiled CappConfig allowedHostnamePatterns so they are
	// recompiled only when the patterns change, not on every admission request.
	hostnamePatterns hostnamePatternCache
}

// compiledHostnamePattern is a HostnamePattern together with its compiled, anchored regex.
// err is set instead of re when the pattern is not a valid regex.
type compiledHostnamePattern struct {
	pattern cappv1alpha1.HostnamePattern
	re      *regexp.Regexp
	err     error
}

// hostnamePatternCache holds the compiled form of the most recently seen allowedHostnamePatterns.
// It is keyed by the pattern list itself, so it stays correct across CappConfig updates and
// delete/recreate cycles without relying on object metadata. It is safe for concurrent use.
type hostnamePatternCache struct {
	mu       sync.RWMutex
	valid    bool
	source   []cappv1alpha1.HostnamePattern
	compiled []compiledHostnamePattern
}

// get returns the compiled form of patterns, compiling them only if they differ from the cached ones.
func (c *hostnamePatternCache) get(patterns []cappv1alpha1.HostnamePattern) []compiledHostnamePattern {
	c.mu.RLock()
	if c.valid && slices.Equal(c.source, patterns) {
		compiled := c.compiled
		c.mu.RUnlock()
		return compiled
	}
	c.mu.RUnlock()

	compiled := compileHostnamePatterns(patterns)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.source = slices.Clone(patterns)
	c.compiled = compiled
	c.valid = true
	return compiled
}

// compileHostnamePatterns compiles each pattern anchored as ^(?:pattern)$, so a pattern must match
// the whole hostname rather than any substring of it.
func compileHostnamePatterns(patterns []cappv1alpha1.HostnamePattern) []compiledHostnamePattern {
	compiled := make([]compiledHostnamePattern, len(patterns))
	for i, hp := range patterns {
		re, err := regexp.Compile("^(?:" + hp.Match + ")$")
		compiled[i] = compiledHostnamePattern{pattern: hp, re: re, err: err}
	}
	return compiled
}

// +kubebuilder:webhook:path=/validate-capp,mutating=false,sideEffects=None,failurePolicy=fail,groups=rcs.dana.io,resources=capps,verbs=create;update,versions=v1alpha1,name=capp.validate.rcs.dana.io,admissionReviewVersions=v1;v1beta1

func (c *CappValidator) Handle(ctx context.Context, req admission.Request) admission.Response {
	logger := log.FromContext(ctx).WithValues("webhook", "capp Webhook", "Name", req.Name)
	logger.Info("Webhook request received")

	capp := cappv1alpha1.Capp{}
	if err := c.Decoder.DecodeRaw(req.Object, &capp); err != nil {
		logger.Error(err, "could not decode capp object")
		return admission.Errored(http.StatusBadRequest, err)
	}

	if capp.DeletionTimestamp != nil {
		return admission.Allowed("object is being deleted")
	}

	var oldCapp *cappv1alpha1.Capp
	if req.Operation == admissionv1.Update {
		oldCapp = &cappv1alpha1.Capp{}
		err := c.Decoder.DecodeRaw(req.OldObject, oldCapp)
		if err != nil {
			logger.Error(err, "could not decode old capp object")
			return admission.Errored(http.StatusBadRequest, err)
		}
	}

	return c.handle(ctx, req.Operation, capp, oldCapp)
}

func (c *CappValidator) handle(ctx context.Context, operation admissionv1.Operation, capp cappv1alpha1.Capp, oldCapp *cappv1alpha1.Capp) admission.Response {
	config, err := rmanagers.GetCappConfig(ctx, c.Client)
	if err != nil {
		return admission.Denied("Failed to fetch CappConfig")
	}

	if err := validateHostnameImmutability(operation, capp, oldCapp); err != nil {
		return admission.Denied(err.Error())
	}

	if operation == admissionv1.Create || capp.Spec.RouteSpec.Hostname != oldCapp.Spec.RouteSpec.Hostname {
		allowedHostnamePatterns := c.hostnamePatterns.get(config.Spec.AllowedHostnamePatterns)
		if errs := validateDomainName(capp.Spec.RouteSpec.Hostname, allowedHostnamePatterns); errs != nil {
			return admission.Denied(errs.Error())
		}
		if capp.Annotations[cappmeta.SkipDNSCheckAnnotationKey] != "true" {
			taken, err := isDomainNameTaken(ctx, capp.Spec.RouteSpec.Hostname)
			if err != nil {
				return admission.Denied(fmt.Sprintf("hostname check error: %v", err))
			}
			if taken {
				return admission.Denied(fmt.Sprintf("invalid name %q: hostname must be unique and not already taken", capp.Spec.RouteSpec.Hostname))
			}
		}
	}

	if capp.Spec.LogSpec.PasswordSecret != "" {
		if err := validateSecretHasKeys(ctx, c.Client, capp.Namespace, capp.Spec.LogSpec.PasswordSecret, []string{capp.Spec.LogSpec.PasswordKey}); err != nil {
			return admission.Denied(err.Error())
		}
	}

	if err := validateNFSVolumeMounts(capp); err != nil {
		return admission.Denied(err.Error())
	}

	if err := validateTemplateAnnotations(capp); err != nil {
		return admission.Denied(err.Error())
	}

	if err := validateScaleSpec(capp, config.Spec.AutoscaleConfig); err != nil {
		return admission.Denied(err.Error())
	}

	if err := validateRolloutStrategy(capp); err != nil {
		return admission.Denied(err.Error())
	}

	if err := validateRolloutAnnotation(capp); err != nil {
		return admission.Denied(err.Error())
	}

	if err := validateImageUpdate(capp); err != nil {
		return admission.Denied(err.Error())
	}

	return admission.Allowed("")
}

func validateImageUpdate(capp cappv1alpha1.Capp) error {
	imageUpdate := capp.Spec.ImageUpdate
	if imageUpdate == nil {
		for _, container := range capp.Spec.ConfigurationSpec.Template.Spec.Containers {
			if container.Image == "" {
				return fmt.Errorf("invalid container %q: image is required when imageUpdate is not configured", container.Name)
			}
		}
		return nil
	}

	trackedContainerIndex := -1
	for i := range capp.Spec.ConfigurationSpec.Template.Spec.Containers {
		if capp.Spec.ConfigurationSpec.Template.Spec.Containers[i].Name == imageUpdate.ContainerName {
			trackedContainerIndex = i
			break
		}
	}
	if trackedContainerIndex == -1 {
		return fmt.Errorf("invalid imageUpdate.containerName %q: no matching container in configurationSpec", imageUpdate.ContainerName)
	}
	trackedContainer := capp.Spec.ConfigurationSpec.Template.Spec.Containers[trackedContainerIndex]
	if trackedContainer.Image != "" {
		return fmt.Errorf("invalid imageUpdate.containerName %q: matching container must omit image", imageUpdate.ContainerName)
	}
	for i, container := range capp.Spec.ConfigurationSpec.Template.Spec.Containers {
		if i != trackedContainerIndex && container.Image == "" {
			return fmt.Errorf("invalid container %q: image is required when imageUpdate targets %q", container.Name, imageUpdate.ContainerName)
		}
	}

	if _, err := imagename.NewRepository(imageUpdate.Repository, imagename.StrictValidation); err != nil {
		return fmt.Errorf("invalid imageUpdate.repository %q: must be a standard registry repository without a tag or digest", imageUpdate.Repository)
	}
	if imageUpdate.Tag == nil && imageUpdate.Semver == nil || imageUpdate.Tag != nil && imageUpdate.Semver != nil {
		return errors.New("invalid imageUpdate: exactly one of tag or semver must be set")
	}

	if imageUpdate.Tag != nil {
		if _, err := imagename.NewTag(imageUpdate.Repository+":"+*imageUpdate.Tag, imagename.StrictValidation); err != nil {
			return fmt.Errorf("invalid imageUpdate.tag %q: must be a valid OCI tag", *imageUpdate.Tag)
		}
	}
	if imageUpdate.Semver != nil {
		if _, err := semver.NewConstraint(imageUpdate.Semver.Range); err != nil {
			return fmt.Errorf("invalid imageUpdate.semver.range: %w", err)
		}
	}

	return nil
}

func validateHostnameImmutability(operation admissionv1.Operation, capp cappv1alpha1.Capp, oldCapp *cappv1alpha1.Capp) error {
	if operation != admissionv1.Update {
		return nil
	}

	oldHostname := oldCapp.Spec.RouteSpec.Hostname
	newHostname := capp.Spec.RouteSpec.Hostname
	if oldHostname == newHostname || oldHostname == "" {
		return nil
	}

	return fmt.Errorf("spec.routeSpec.hostname is immutable once set")
}

func validateNFSVolumeMounts(capp cappv1alpha1.Capp) error {
	if len(capp.Spec.VolumesSpec.NFSVolumes) == 0 {
		return nil
	}

	mountedVolumes := make(map[string]struct{})
	for _, container := range capp.Spec.ConfigurationSpec.Template.Spec.Containers {
		for _, volumeMount := range container.VolumeMounts {
			mountedVolumes[volumeMount.Name] = struct{}{}
		}
	}

	missingVolumes := make(map[string]struct{})
	for _, nfsVolume := range capp.Spec.VolumesSpec.NFSVolumes {
		if _, ok := mountedVolumes[nfsVolume.Name]; ok {
			continue
		}
		missingVolumes[nfsVolume.Name] = struct{}{}
	}

	if len(missingVolumes) == 0 {
		return nil
	}

	missingVolumeNames := slices.Collect(maps.Keys(missingVolumes))
	slices.Sort(missingVolumeNames)

	return fmt.Errorf("invalid nfsVolumes: volumes [%s] must be mounted by at least one container", strings.Join(missingVolumeNames, ", "))
}

func validateSecretHasKeys(ctx context.Context, r client.Reader, namespace, name string, requiredKeys []string) error {
	secret := &corev1.Secret{}
	key := types.NamespacedName{Namespace: namespace, Name: name}
	if err := r.Get(ctx, key, secret); err != nil {
		if k8serrors.IsNotFound(err) {
			return fmt.Errorf("secret %q not found in namespace %q", name, namespace)
		}
		return fmt.Errorf("failed to look up secret %q: %w", name, err)
	}

	for _, k := range requiredKeys {
		if value, ok := secret.Data[k]; ok && len(value) > 0 {
			continue
		}
		if value, ok := secret.StringData[k]; ok && value != "" {
			continue
		}
		return fmt.Errorf("secret %q is missing required key %q", name, k)
	}

	return nil
}

func validateTemplateAnnotations(capp cappv1alpha1.Capp) error {
	prefix := kautoscaling.GroupName + "/"
	for key := range capp.Spec.ConfigurationSpec.Template.Annotations {
		if strings.HasPrefix(key, prefix) {
			return fmt.Errorf("forbidden annotation %q in template annotations: autoscaling annotations are derived by the operator and cannot be set directly", key)
		}
	}
	return nil
}

func validateScaleSpec(capp cappv1alpha1.Capp, autoscaleConfig cappv1alpha1.AutoscaleConfig) error {
	minReplicas := capp.Spec.ScaleSpec.MinReplicas
	maxReplicas := capp.Spec.ScaleSpec.MaxReplicas
	scaleDelay := capp.Spec.ScaleSpec.ScaleDelaySeconds

	if minReplicas != nil && int(*minReplicas) > autoscaleConfig.MinReplicasLimit {
		return fmt.Errorf("invalid minReplicas %d: must be less than or equal to global min scale %d", *minReplicas, autoscaleConfig.MinReplicasLimit)
	}

	if maxReplicas != nil && int(*maxReplicas) > autoscaleConfig.MaxReplicasLimit {
		return fmt.Errorf("invalid maxReplicas %d: must be less than or equal to global max scale %d", *maxReplicas, autoscaleConfig.MaxReplicasLimit)
	}

	if maxReplicas != nil && minReplicas != nil && *maxReplicas < *minReplicas {
		return fmt.Errorf("invalid maxReplicas %d: must be greater than or equal to minReplicas %d", *maxReplicas, *minReplicas)
	}

	if capp.Spec.ScaleSpec.ScalesToZero() {
		activationScale := capp.Spec.ScaleSpec.GetActivationScale(autoscaleConfig.ActivationScale)
		if maxActivationScale := autoscaleConfig.GetMaxActivationScale(); activationScale > maxActivationScale {
			return fmt.Errorf("invalid activationScale %d: must be less than or equal to global max activation scale %d",
				activationScale, maxActivationScale)
		}

		if maxReplicas != nil && int(*maxReplicas) < activationScale {
			return fmt.Errorf("invalid maxReplicas %d: must be greater than or equal to activationScale %d",
				*maxReplicas, activationScale)
		}
	}

	if scaleDelay != nil && int(*scaleDelay) > autoscaleConfig.MaxScaleDelay {
		return fmt.Errorf("invalid scaleDelaySeconds %d: must be less than or equal to global max scale delay %d", *scaleDelay, autoscaleConfig.MaxScaleDelay)
	}

	return nil
}

// validateDomainName checks that the hostname is a valid domain name, fully matches one of the
// allowed patterns, and is not part of the cluster's domain.
func validateDomainName(domainName string, allowedPatterns []compiledHostnamePattern) (errs *apis.FieldError) {
	if domainName == "" {
		return nil
	}
	err := validation.IsFullyQualifiedDomainName(field.NewPath("name"), domainName)
	if err != nil {
		errs = errs.Also(apis.ErrGeneric(fmt.Sprintf(
			"invalid name %q: %s", domainName, err.ToAggregate()), "name"))
	}
	matched := false
	descriptions := make([]string, 0, len(allowedPatterns))
	for i, cp := range allowedPatterns {
		hp := cp.pattern
		if cp.err != nil {
			errs = errs.Also(apis.ErrGeneric(fmt.Sprintf("invalid pattern %q: %s", hp.Match, cp.err), fmt.Sprintf("allowedHostnamePatterns[%d].match", i)))
			continue
		}
		if hp.Explanation != "" {
			descriptions = append(descriptions, hp.Explanation)
		} else {
			descriptions = append(descriptions, hp.Match)
		}
		if cp.re.MatchString(domainName) {
			matched = true
			break
		}
	}
	if !matched {
		msg := fmt.Sprintf("invalid name %q: must match one of the allowed patterns", domainName)
		if len(descriptions) > 0 {
			msg = fmt.Sprintf("%s (%s)", msg, strings.Join(descriptions, ", "))
		}
		errs = errs.Also(apis.ErrGeneric(msg, "name").ViaField("routeSpec").ViaField("hostname"))
	}

	clusterLocalDomain := network.GetClusterDomainName()
	if strings.HasSuffix(domainName, "."+clusterLocalDomain) {
		errs = errs.Also(apis.ErrGeneric(
			fmt.Sprintf("invalid name %q: must not be a subdomain of cluster local domain %q", domainName, clusterLocalDomain), "name"))
	}
	return errs
}

func isDomainNameTaken(ctx context.Context, domainName string) (bool, error) {
	_, err := lookupHost(ctx, domainName)
	if err != nil {
		var dnsErr *net.DNSError
		if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// validateRolloutStrategy validates the staged rollout strategy of a Capp, if one is set.
func validateRolloutStrategy(capp cappv1alpha1.Capp) error {
	strategy := capp.Spec.RouteSpec.RolloutStrategy
	if strategy == nil {
		return nil
	}

	for i, stage := range strategy.Stages {
		if i > 0 && stage.Percent <= strategy.Stages[i-1].Percent {
			return fmt.Errorf("invalid rolloutStrategy: stage %d: percent %d must be greater than the previous stage's percent %d",
				i, stage.Percent, strategy.Stages[i-1].Percent)
		}
		if i == len(strategy.Stages)-1 {
			if stage.Duration != nil {
				return fmt.Errorf("invalid rolloutStrategy: stage %d: duration must not be set on the last stage", i)
			}
			break
		}
		if stage.Duration == nil {
			return fmt.Errorf("invalid rolloutStrategy: stage %d: duration is required on all but the last stage", i)
		}
		if stage.Duration.Duration <= 0 {
			return fmt.Errorf("invalid rolloutStrategy: stage %d: duration must be positive", i)
		}
	}

	if strategy.ProgressDeadline != nil && strategy.ProgressDeadline.Duration <= 0 {
		return fmt.Errorf("invalid rolloutStrategy: progressDeadline must be positive")
	}

	return nil
}

// validateRolloutAnnotation rejects a rollout annotation whose value is not promote:<revision>, abort:<revision>
// or retry:<revision>.
func validateRolloutAnnotation(capp cappv1alpha1.Capp) error {
	value, ok := capp.Annotations[cappmeta.RolloutAnnotationKey]
	if !ok {
		return nil
	}
	if action, _, valid := rollout.ParseAction(value); !valid || action == rollout.ActionNone {
		return fmt.Errorf("invalid annotation %s: value %q must be %s:<revision>, %s:<revision> or %s:<revision>",
			cappmeta.RolloutAnnotationKey, value, cappmeta.RolloutActionPromote, cappmeta.RolloutActionAbort, cappmeta.RolloutActionRetry)
	}
	return nil
}
