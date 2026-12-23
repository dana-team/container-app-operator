package resourcemanagers

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/dana-team/container-app-operator/internal/kinds/capp/cappmeta"
	rclient "github.com/dana-team/container-app-operator/internal/kinds/capp/resourceclient"
	"github.com/dana-team/container-app-operator/internal/kinds/capp/rollout"

	cappv1alpha1 "github.com/dana-team/container-app-operator/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/utils/ptr"
	kautoscaling "knative.dev/serving/pkg/apis/autoscaling"
	knativev1 "knative.dev/serving/pkg/apis/serving/v1"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	KnativeService                        = "KnativeService"
	eventCappKnativeServiceCreationFailed = "KnativeServiceCreationFailed"
	eventCappKnativeServiceCreated        = "KnativeServiceCreated"
	eventCappDisabled                     = "CappDisabled"
	eventCappEnabled                      = "CappEnabled"
	knativeServiceKind                    = "Service"

	kubectlKubernetesIOAnnotationPrefix = "kubectl.kubernetes.io/"

	rpsScaleKey         = "rps"
	cpuScaleKey         = "cpu"
	memoryScaleKey      = "memory"
	concurrencyScaleKey = "concurrency"
)

var kpaMetrics = []string{"rps", "concurrency"}

type KnativeServiceManager struct {
	rclient.ResourceManagerClient
	EventRecorder events.EventRecorder
	CappConfig    *cappv1alpha1.CappConfig
}

// prepareResource generates a Knative Service definition from a given Capp resource.
func (k KnativeServiceManager) prepareResource(capp cappv1alpha1.Capp, ctx context.Context) knativev1.Service {
	knativeServiceAnnotations := make(map[string]string, len(capp.Annotations))
	for k, v := range capp.Annotations {
		if !strings.HasPrefix(k, cappmeta.CappAPIGroup) && !strings.HasPrefix(k, kubectlKubernetesIOAnnotationPrefix) {
			knativeServiceAnnotations[k] = v
		}
	}
	knativeServiceLabels := map[string]string{}

	if capp.Labels != nil {
		maps.Copy(knativeServiceLabels, capp.Labels)

	}
	knativeServiceLabels[cappmeta.CappResourceKey] = capp.Name

	knativeService := knativev1.Service{
		TypeMeta: metav1.TypeMeta{},
		ObjectMeta: metav1.ObjectMeta{
			Name:        capp.Name,
			Namespace:   capp.Namespace,
			Labels:      cappmeta.ManagedResourceLabels(capp.Name),
			Annotations: knativeServiceAnnotations,
		},
		Spec: knativev1.ServiceSpec{
			ConfigurationSpec: *capp.Spec.ConfigurationSpec.DeepCopy(),
		},
	}

	// NFS volumes must be added before defaulting, because Knative forces readOnly on mounts whose volume it cannot
	// identify as writable.
	for _, nfsVolume := range capp.Spec.VolumesSpec.NFSVolumes {
		knativeService.Spec.Template.Spec.Volumes = append(knativeService.Spec.Template.Spec.Volumes, corev1.Volume{
			Name: nfsVolume.Name,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: nfsVolume.Name,
				},
			},
		})
	}

	// set defaults
	knativeService.Spec.Template.Spec.EnableServiceLinks = new(bool)
	knativeService.Spec.ConfigurationSpec.SetDefaults(ctx)
	knativeService.Spec.RouteSpec.SetDefaults(ctx)
	if traffic := buildTraffic(capp); traffic != nil {
		knativeService.Spec.Traffic = traffic
	}
	knativeService.Spec.Template.Spec.SetDefaults(ctx)
	// An unset timeout stays nil so the Knative webhook applies the cluster default. Knative treats zero as unset too.
	timeout := capp.Spec.RouteSpec.RouteTimeoutSeconds
	if timeout != nil && *timeout == 0 {
		timeout = nil
	}
	knativeService.Spec.Template.Spec.TimeoutSeconds = timeout

	knativeService.Spec.Template.Annotations = cappmeta.MergeMaps(knativeServiceAnnotations, setAutoScaler(capp, k.CappConfig.Spec.AutoscaleConfig))
	knativeService.Spec.Template.Labels = knativeServiceLabels

	return knativeService
}

// buildTraffic converts the rollout status traffic split into Knative traffic targets.
// Without a rollout strategy, traffic is pinned to the stable revision only while a rejected candidate is pinned.
// It returns nil otherwise, leaving Knative defaults in place.
func buildTraffic(capp cappv1alpha1.Capp) []knativev1.TrafficTarget {
	if capp.Status.Rollout == nil {
		return nil
	}
	if capp.Spec.RouteSpec.RolloutStrategy == nil {
		if pinned := capp.Status.Rollout.PinnedRevision; pinned != "" {
			return []knativev1.TrafficTarget{{
				RevisionName:   pinned,
				Percent:        ptr.To(int64(100)),
				Tag:            rollout.TagStable,
				LatestRevision: ptr.To(false),
			}}
		}
		return nil
	}
	if len(capp.Status.Rollout.Traffic) == 0 {
		return nil
	}

	targets := make([]knativev1.TrafficTarget, 0, len(capp.Status.Rollout.Traffic))
	for _, entry := range capp.Status.Rollout.Traffic {
		targets = append(targets, knativev1.TrafficTarget{
			RevisionName:   entry.RevisionName,
			Percent:        ptr.To(entry.Percent),
			Tag:            entry.Tag,
			LatestRevision: ptr.To(false),
		})
	}

	return targets
}

// DesiredTemplate returns the revision template that the Knative Service of the Capp must hold.
func (k KnativeServiceManager) DesiredTemplate(ctx context.Context, capp cappv1alpha1.Capp) knativev1.RevisionTemplateSpec {
	return k.prepareResource(capp, ctx).Spec.Template
}

// TemplateApplied reports whether the Knative Service holds every field set in the desired template. Fields that are
// unset in the desired template are ignored, because the Knative webhook and other mutating webhooks default them using
// cluster config this operator cannot see. Removing any field or trailing list element is not detected here; the
// generation, configuration and latest revision checks in the status cover it once Knative sees the update. A mutating
// webhook that prepends to a list or rewrites a value set in the desired template makes this report false permanently.
func (k KnativeServiceManager) TemplateApplied(ctx context.Context, capp cappv1alpha1.Capp, ksvc *knativev1.Service) bool {
	return equality.Semantic.DeepDerivative(k.DesiredTemplate(ctx, capp), ksvc.Spec.Template)
}

// CleanUp ensures the Knative Service is not left behind when it is no longer required for this Capp.
func (k KnativeServiceManager) CleanUp(ctx context.Context, capp cappv1alpha1.Capp) error {
	var ksvc knativev1.Service
	if err := k.K8sClient.Get(ctx, types.NamespacedName{Namespace: capp.Namespace, Name: capp.Name}, &ksvc); err != nil {
		return client.IgnoreNotFound(err)
	}
	if capp.DeletionTimestamp != nil {
		if ok, err := controllerutil.HasOwnerReference(ksvc.OwnerReferences, &capp, k.K8sClient.Scheme()); err != nil || ok {
			return err
		}
	}
	return client.IgnoreNotFound(k.DeleteResource(ctx, &ksvc))
}

// IsRequired determines if a Knative service (ksvc) is required based on the Capp's spec.
func (k KnativeServiceManager) IsRequired(capp cappv1alpha1.Capp) bool {
	return capp.Spec.State == cappv1alpha1.CappStateEnabled
}

// Manage creates or updates a KnativeService resource based on the provided Capp if it's required.
// If it's not, then it cleans up the resource if it exists.
func (k KnativeServiceManager) Manage(ctx context.Context, capp cappv1alpha1.Capp) error {
	if k.IsRequired(capp) {
		return k.createOrUpdate(ctx, capp)
	}

	k.Log.Info("Attempting to disable Capp")
	if err := k.CleanUp(ctx, capp); err != nil {
		return err
	}

	k.EventRecorder.Eventf(&capp, nil, corev1.EventTypeNormal, eventCappDisabled, eventCappDisabled, fmt.Sprintf("Capp %s state changed to disabled", capp.Name))
	k.Log.Info("Successfully disabled Capp")

	return nil
}

// createOrUpdate creates or updates a KSVC resource.
func (k KnativeServiceManager) createOrUpdate(ctx context.Context, capp cappv1alpha1.Capp) error {
	if capp.Spec.ImageUpdate != nil && (capp.Status.ImageUpdate == nil || capp.Status.ImageUpdate.ResolvedDigest == "") {
		// A tracked container deliberately omits its static image. Do not create an invalid Service until
		// registry discovery has supplied an immutable image.
		return nil
	}
	knativeServiceFromCapp := k.prepareResource(capp, ctx)
	knativeService := knativev1.Service{}

	if err := k.K8sClient.Get(ctx, types.NamespacedName{Namespace: capp.Namespace, Name: capp.Name}, &knativeService); err != nil {
		if errors.IsNotFound(err) {
			if err := createManagedResource(ctx, k.K8sClient, k.CreateResource, k.EventRecorder, &capp, &knativeServiceFromCapp,
				KnativeService, eventCappKnativeServiceCreated, eventCappKnativeServiceCreationFailed); err != nil {
				return err
			}

			if capp.Status.StateStatus.State == cappv1alpha1.CappStateDisabled && k.IsRequired(capp) &&
				!capp.Status.StateStatus.LastChange.IsZero() {
				k.Log.Info("Capp resumed to enabled state")
				k.EventRecorder.Eventf(&capp, nil, corev1.EventTypeNormal, eventCappEnabled, eventCappEnabled, fmt.Sprintf("Capp %q state changed to enabled", capp.Name))
			}
			return nil
		}
		return fmt.Errorf("failed to get KnativeService %q: %w", knativeService.Name, err)
	}

	orig := knativeService.DeepCopy()
	knativeService.Spec = *knativeServiceFromCapp.Spec.DeepCopy()
	if err := ensureOwnerReference(k.K8sClient, &capp, &knativeService, KnativeService); err != nil {
		return err
	}
	if managedResourceNeedsUpdate(orig.Spec, knativeService.Spec, orig.OwnerReferences, knativeService.OwnerReferences) {
		k.Log.V(1).Info("KnativeService spec or owner metadata differs from desired; applying update",
			"knativeService", knativeService.Name,
			"namespace", knativeService.Namespace,
			"resourceVersion", knativeService.ResourceVersion,
			"generation", knativeService.Generation)
	}
	return updateManagedResourceIfNeeded(ctx, k.UpdateResource, &knativeService, orig.Spec, knativeService.Spec, orig.OwnerReferences)
}

// setAutoScaler takes a Capp and returns autoscaler annotations based on the Capp's ScaleSpec.Metric value.
func setAutoScaler(capp cappv1alpha1.Capp, defaults cappv1alpha1.AutoscaleConfig) map[string]string {
	scaleMetric := capp.Spec.ScaleSpec.Metric
	autoScaleAnnotations := make(map[string]string)
	if scaleMetric == "" {
		return autoScaleAnnotations
	}

	autoScaleAnnotations[kautoscaling.ClassAnnotationKey] = getAutoScaleClassByMetric(scaleMetric)
	autoScaleAnnotations[kautoscaling.MetricAnnotationKey] = scaleMetric
	autoScaleAnnotations[kautoscaling.TargetAnnotationKey] = getTargetValue(scaleMetric, defaults)

	if capp.Spec.ScaleSpec.ScaleDelaySeconds != nil {
		autoScaleAnnotations[kautoscaling.ScaleDownDelayAnnotationKey] = (time.Duration(*capp.Spec.ScaleSpec.ScaleDelaySeconds) * time.Second).String()
	}

	if capp.Spec.ScaleSpec.MinReplicas != nil {
		autoScaleAnnotations[kautoscaling.MinScaleAnnotationKey] = fmt.Sprintf("%d", *capp.Spec.ScaleSpec.MinReplicas)
	}

	if capp.Spec.ScaleSpec.ScalesToZero() {
		// Knative rejects activation-scale values below 2; omitting the annotation gives its default of 1.
		if activationScale := capp.Spec.ScaleSpec.GetActivationScale(defaults.ActivationScale); activationScale > 1 {
			autoScaleAnnotations[kautoscaling.ActivationScaleKey] = fmt.Sprintf("%d", activationScale)
		}
	}

	if capp.Spec.ScaleSpec.MaxReplicas != nil {
		autoScaleAnnotations[kautoscaling.MaxScaleAnnotationKey] = fmt.Sprintf("%d", *capp.Spec.ScaleSpec.MaxReplicas)
	}

	return autoScaleAnnotations
}

func getTargetValue(scaleMetric string, autoscale cappv1alpha1.AutoscaleConfig) string {
	switch scaleMetric {
	case rpsScaleKey:
		return fmt.Sprintf("%d", autoscale.RPS)
	case cpuScaleKey:
		return fmt.Sprintf("%d", autoscale.CPU)
	case memoryScaleKey:
		return fmt.Sprintf("%d", autoscale.Memory)
	case concurrencyScaleKey:
		return fmt.Sprintf("%d", autoscale.Concurrency)
	default:
		return ""
	}
}

func getAutoScaleClassByMetric(metric string) string {
	if slices.Contains(kpaMetrics, metric) {
		return "kpa.autoscaling.knative.dev"
	}
	return "hpa.autoscaling.knative.dev"
}
