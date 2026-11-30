package controllers

import (
	"context"
	"crypto/sha256"
	stderrors "errors"
	"fmt"
	"time"

	cappv1alpha1 "github.com/dana-team/container-app-operator/api/v1alpha1"
	"github.com/dana-team/container-app-operator/internal/kinds/capp/imageregistry"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
)

const defaultImageUpdatePollInterval = 5 * time.Minute

var errImageObservationSuperseded = stderrors.New("image observation superseded")

// reconcileImageUpdate records a registry observation before returning the immutable image to apply.
func (r *CappReconciler) reconcileImageUpdate(ctx context.Context, capp *cappv1alpha1.Capp, config *cappv1alpha1.CappConfig) (*imageregistry.Result, time.Duration, error) {
	if capp.Spec.ImageUpdate == nil {
		if capp.Status.ImageUpdate != nil || meta.FindStatusCondition(capp.Status.Conditions, cappv1alpha1.CappConditionImageUpdateResolved) != nil {
			if err := r.updateImageUpdateStatus(ctx, capp, nil, ""); err != nil {
				return nil, 0, err
			}
		}
		return nil, 0, nil
	}

	pollInterval, err := imageUpdatePollInterval(config)
	if err != nil {
		return nil, 0, err
	}
	source := imageUpdateSourceID(capp.Spec.ImageUpdate)
	if imageUpdateNeedsPending(capp, source) {
		pending := &cappv1alpha1.ImageUpdateStatus{ObservedSource: source}
		meta.SetStatusCondition(&pending.Conditions, metav1.Condition{
			Type:               cappv1alpha1.CappConditionImageUpdateResolved,
			Status:             metav1.ConditionUnknown,
			Reason:             cappv1alpha1.ImageUpdateReasonPending,
			Message:            "registry image observation is pending",
			ObservedGeneration: capp.Generation,
		})
		if err := r.updateImageUpdateStatus(ctx, capp, pending, ""); err != nil {
			return nil, 0, err
		}
	}

	secret := &corev1.Secret{}
	key := types.NamespacedName{Namespace: capp.Namespace, Name: capp.Spec.ImageUpdate.CredentialsSecretRef.Name}
	if err := r.Get(ctx, key, secret); err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, 0, fmt.Errorf("get registry credential Secret: %w", err)
		}
		if result, remaining, fresh := cachedImageUpdateObservation(capp.Status.ImageUpdate, source, "", pollInterval, time.Now()); fresh {
			return result, remaining, nil
		}
		return r.recordImageUpdateFailure(ctx, capp, imageregistry.ReasonCredentialNotFound, "registry credential Secret "+key.Name+" was not found", pollInterval, "")
	}
	if result, remaining, fresh := cachedImageUpdateObservation(capp.Status.ImageUpdate, source, secret.ResourceVersion, pollInterval, time.Now()); fresh {
		return result, remaining, nil
	}

	resolver := r.ImageResolver
	if resolver == nil {
		resolver = imageregistry.NewResolver()
	}
	result, err := resolver.Resolve(ctx, capp.Spec.ImageUpdate, secret)
	current, currentErr := r.imageObservationCurrent(ctx, capp, secret.ResourceVersion)
	if currentErr != nil {
		return nil, 0, currentErr
	}
	if !current {
		return nil, 0, errImageObservationSuperseded
	}
	if err == nil {
		observed := capp.Status.ImageUpdate.DeepCopy()
		if observed == nil {
			observed = &cappv1alpha1.ImageUpdateStatus{}
		}
		observed.SelectedTag = result.Tag
		observed.ResolvedDigest = result.Digest
		now := metav1.Now()
		observed.LastObservedTime = &now
		observed.ObservedSecretResourceVersion = secret.ResourceVersion
		meta.SetStatusCondition(&observed.Conditions, metav1.Condition{
			Type:               cappv1alpha1.CappConditionImageUpdateResolved,
			Status:             metav1.ConditionTrue,
			Reason:             cappv1alpha1.ImageUpdateReasonResolved,
			Message:            "registry image resolved",
			ObservedGeneration: capp.Generation,
		})
		observed.ObservedSource = source
		if err := r.updateImageUpdateStatus(ctx, capp, observed, secret.ResourceVersion); err != nil {
			if stderrors.Is(err, errImageObservationSuperseded) {
				return nil, 0, errImageObservationSuperseded
			}
			return nil, 0, err
		}
		return &result, pollInterval, nil
	}
	if ctx.Err() != nil {
		return nil, 0, ctx.Err()
	}
	var registryErr *imageregistry.Error
	if !stderrors.As(err, &registryErr) {
		return nil, 0, err
	}
	return r.recordImageUpdateFailure(ctx, capp, registryErr.Reason, registryErr.Error(), pollInterval, secret.ResourceVersion)
}

func (r *CappReconciler) imageObservationCurrent(ctx context.Context, observed *cappv1alpha1.Capp, secretResourceVersion string) (bool, error) {
	latest := &cappv1alpha1.Capp{}
	if err := r.Get(ctx, clientObjectKey(observed), latest); err != nil {
		return false, err
	}
	if latest.Generation != observed.Generation || !equality.Semantic.DeepEqual(latest.Spec.ImageUpdate, observed.Spec.ImageUpdate) {
		return false, nil
	}
	secret := &corev1.Secret{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: observed.Namespace, Name: observed.Spec.ImageUpdate.CredentialsSecretRef.Name}, secret); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return secret.ResourceVersion == secretResourceVersion, nil
}

func (r *CappReconciler) recordImageUpdateFailure(ctx context.Context, capp *cappv1alpha1.Capp, reason imageregistry.Reason, message string, pollInterval time.Duration, secretResourceVersion string) (*imageregistry.Result, time.Duration, error) {
	observed := capp.Status.ImageUpdate.DeepCopy()
	if observed == nil {
		observed = &cappv1alpha1.ImageUpdateStatus{}
	}
	observed.ObservedSource = imageUpdateSourceID(capp.Spec.ImageUpdate)
	now := metav1.Now()
	observed.LastObservedTime = &now
	observed.ObservedSecretResourceVersion = secretResourceVersion
	meta.SetStatusCondition(&observed.Conditions, metav1.Condition{
		Type:               cappv1alpha1.CappConditionImageUpdateResolved,
		Status:             metav1.ConditionFalse,
		Reason:             string(reason),
		Message:            message,
		ObservedGeneration: capp.Generation,
	})
	if err := r.updateImageUpdateStatus(ctx, capp, observed, ""); err != nil {
		if stderrors.Is(err, errImageObservationSuperseded) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	if reason == imageregistry.ReasonRegistryUnavailable {
		return nil, 0, fmt.Errorf("registry image observation unavailable: %s", reason)
	}
	if observed.ResolvedDigest != "" {
		return &imageregistry.Result{Tag: observed.SelectedTag, Digest: observed.ResolvedDigest}, pollInterval, nil
	}
	return nil, pollInterval, nil
}

func cachedImageUpdateObservation(status *cappv1alpha1.ImageUpdateStatus, source, secretResourceVersion string, pollInterval time.Duration, now time.Time) (*imageregistry.Result, time.Duration, bool) {
	if status == nil || status.ObservedSource != source || status.ObservedSecretResourceVersion != secretResourceVersion || status.LastObservedTime == nil {
		return nil, 0, false
	}
	if condition := meta.FindStatusCondition(status.Conditions, cappv1alpha1.CappConditionImageUpdateResolved); condition != nil && condition.Reason == string(imageregistry.ReasonRegistryUnavailable) {
		return nil, 0, false
	}
	remaining := status.LastObservedTime.Add(pollInterval).Sub(now)
	if remaining <= 0 {
		return nil, 0, false
	}
	if status.ResolvedDigest == "" {
		return nil, remaining, true
	}
	return &imageregistry.Result{Tag: status.SelectedTag, Digest: status.ResolvedDigest}, remaining, true
}

func imageUpdateNeedsPending(capp *cappv1alpha1.Capp, source string) bool {
	return capp.Status.ImageUpdate == nil || capp.Status.ImageUpdate.ObservedSource != source
}

func imageUpdateSourceID(update *cappv1alpha1.ImageUpdateSpec) string {
	if update == nil {
		return ""
	}
	value := update.Repository + "\x00" + update.ContainerName + "\x00" + update.CredentialsSecretRef.Name
	if update.Tag != nil {
		value += "\x00tag\x00" + *update.Tag
	} else if update.Semver != nil {
		value += "\x00semver\x00" + update.Semver.Range + "\x00" + update.Semver.Prefix
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(value)))
}

func imageUpdatePollInterval(config *cappv1alpha1.CappConfig) (time.Duration, error) {
	if config.Spec.ImageUpdate.PollInterval == "" {
		return defaultImageUpdatePollInterval, nil
	}
	interval, err := time.ParseDuration(config.Spec.ImageUpdate.PollInterval)
	if err != nil {
		return 0, fmt.Errorf("parse image update poll interval: %w", err)
	}
	return interval, nil
}

// updateImageUpdateStatus changes only the registry-observation fields, preserving rollout and availability status.
func (r *CappReconciler) updateImageUpdateStatus(ctx context.Context, capp *cappv1alpha1.Capp, imageUpdate *cappv1alpha1.ImageUpdateStatus, secretResourceVersion string) error {
	var persisted *cappv1alpha1.Capp
	var previousImageUpdate *cappv1alpha1.ImageUpdateStatus
	var previousCondition *metav1.Condition
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		latest := &cappv1alpha1.Capp{}
		if err := r.Get(ctx, clientObjectKey(capp), latest); err != nil {
			return err
		}
		if imageUpdate == nil && latest.Spec.ImageUpdate != nil {
			return errImageObservationSuperseded
		}
		if imageUpdate != nil && (latest.Spec.ImageUpdate == nil || imageUpdate.ObservedSource != imageUpdateSourceID(latest.Spec.ImageUpdate)) {
			return errImageObservationSuperseded
		}
		if secretResourceVersion != "" {
			secret := &corev1.Secret{}
			key := types.NamespacedName{Namespace: latest.Namespace, Name: latest.Spec.ImageUpdate.CredentialsSecretRef.Name}
			if err := r.Get(ctx, key, secret); err != nil || secret.ResourceVersion != secretResourceVersion {
				return errImageObservationSuperseded
			}
		}
		previousImageUpdate = latest.Status.ImageUpdate.DeepCopy()
		previousCondition = meta.FindStatusCondition(latest.Status.Conditions, cappv1alpha1.CappConditionImageUpdateResolved)
		latest.Status.ImageUpdate = imageUpdate.DeepCopy()
		if imageUpdate == nil {
			meta.RemoveStatusCondition(&latest.Status.Conditions, cappv1alpha1.CappConditionImageUpdateResolved)
		} else if condition := meta.FindStatusCondition(imageUpdate.Conditions, cappv1alpha1.CappConditionImageUpdateResolved); condition != nil {
			meta.SetStatusCondition(&latest.Status.Conditions, *condition)
		}
		if err := r.Status().Update(ctx, latest); err != nil {
			return err
		}
		persisted = latest
		return nil
	})
	if err != nil {
		return fmt.Errorf("update image observation status: %w", err)
	}
	r.emitImageUpdateEvent(persisted, previousImageUpdate, previousCondition)
	capp.Status = persisted.Status
	return nil
}

func (r *CappReconciler) emitImageUpdateEvent(capp *cappv1alpha1.Capp, previous *cappv1alpha1.ImageUpdateStatus, previousCondition *metav1.Condition) {
	if r.EventRecorder == nil || capp.Status.ImageUpdate == nil {
		return
	}
	condition := meta.FindStatusCondition(capp.Status.ImageUpdate.Conditions, cappv1alpha1.CappConditionImageUpdateResolved)
	if condition == nil || condition.Status == metav1.ConditionUnknown {
		return
	}
	changed := previousCondition == nil || previousCondition.Status != condition.Status || previousCondition.Reason != condition.Reason
	if condition.Status == metav1.ConditionTrue {
		changed = changed || previous == nil || previous.ResolvedDigest != capp.Status.ImageUpdate.ResolvedDigest
	}
	if !changed {
		return
	}
	eventType := corev1.EventTypeNormal
	if condition.Status == metav1.ConditionFalse {
		eventType = corev1.EventTypeWarning
	}
	r.EventRecorder.Eventf(capp, nil, eventType, condition.Reason, "ImageUpdate", "%s", condition.Message)
}

func clientObjectKey(capp *cappv1alpha1.Capp) types.NamespacedName {
	return types.NamespacedName{Namespace: capp.Namespace, Name: capp.Name}
}

func overlayResolvedImage(capp *cappv1alpha1.Capp, digest string) {
	for i := range capp.Spec.ConfigurationSpec.Template.Spec.Containers {
		container := &capp.Spec.ConfigurationSpec.Template.Spec.Containers[i]
		if container.Name == capp.Spec.ImageUpdate.ContainerName {
			container.Image = capp.Spec.ImageUpdate.Repository + "@" + digest
			return
		}
	}
}
