package controllers

import (
	"context"
	stderrors "errors"
	"fmt"
	"time"

	cmapi "github.com/cert-manager/cert-manager/pkg/apis/certmanager/v1"

	"github.com/dana-team/container-app-operator/internal/kinds/capp/cappmeta"
	"github.com/dana-team/container-app-operator/internal/kinds/capp/imageregistry"

	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	nfspvcv1alpha1 "github.com/dana-team/nfspvc-operator/api/v1alpha1"
	dnsrecordv1alpha1 "github.com/dana-team/provider-dns-v2/apis/namespaced/record/v1alpha1"

	loggingv1beta1 "github.com/kube-logging/logging-operator/pkg/sdk/logging/api/v1beta1"

	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kapis "knative.dev/pkg/apis"
	duckv1 "knative.dev/pkg/apis/duck/v1"
	"knative.dev/serving/pkg/apis/serving"
	knativev1 "knative.dev/serving/pkg/apis/serving/v1"
	knativev1beta1 "knative.dev/serving/pkg/apis/serving/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	corev1 "k8s.io/api/core/v1"
	netv1alpha1 "knative.dev/networking/pkg/apis/networking/v1alpha1"

	"github.com/dana-team/container-app-operator/internal/kinds/capp/status"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	utilerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"

	cappv1alpha1 "github.com/dana-team/container-app-operator/api/v1alpha1"
	rclient "github.com/dana-team/container-app-operator/internal/kinds/capp/resourceclient"
	rmanagers "github.com/dana-team/container-app-operator/internal/kinds/capp/resourcemanagers"
	"github.com/go-logr/logr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	cappControllerName       = "CappController"
	RequeueTime              = 5 * time.Second
	credentialSecretIndexKey = "spec.imageUpdate.credentialsSecretRef.name"
)

// CappReconciler reconciles a Capp object
type CappReconciler struct {
	client.Client
	Scheme        *runtime.Scheme
	EventRecorder events.EventRecorder

	// gatewayAPIInstalled and listenerSetInstalled record which Gateway API kinds the API server served at startup.
	// Watches are set up only for installed kinds, so the operator also starts on clusters without Gateway API.
	gatewayAPIInstalled  bool
	listenerSetInstalled bool

	// APIReader reads from the API server, bypassing the cache. The hostname claim is read through it, because the
	// claim may have been created earlier in the same reconcile, before the cache has it.
	APIReader client.Reader

	// ImageResolver resolves configured registry tags. It is injectable so reconciliation can be tested without a registry.
	ImageResolver imageResolver
}

// +kubebuilder:rbac:groups=rcs.dana.io,resources=capps,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=rcs.dana.io,resources=capps/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=rcs.dana.io,resources=capps/finalizers,verbs=update
// +kubebuilder:rbac:groups="rcs.dana.io",resources=cappconfigs,verbs=get;list;watch;
// +kubebuilder:rbac:groups=serving.knative.dev,resources=services,verbs=get;list;watch;update;create;delete
// +kubebuilder:rbac:groups=serving.knative.dev,resources=domainmappings,verbs=get;list;watch;update;create;delete
// +kubebuilder:rbac:groups=serving.knative.dev,resources=revisions,verbs=get;list;watch;update;create
// +kubebuilder:rbac:groups=logging.banzaicloud.io,resources=syslogngflows,verbs=get;list;watch;update;create;delete
// +kubebuilder:rbac:groups=logging.banzaicloud.io,resources=syslogngoutputs,verbs=get;list;watch;update;create;delete
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch;delete
// +kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=events,verbs=get;list;watch;update;create;patch
// +kubebuilder:rbac:groups="events.k8s.io",resources=events,verbs=get;list;watch;update;create;patch;
// +kubebuilder:rbac:groups="nfspvc.dana.io",resources=nfspvcs,verbs=get;list;watch;update;create;delete
// +kubebuilder:rbac:groups="record.dns-v2.m.crossplane.io",resources=cnamerecords,verbs=get;list;watch;update;create;delete
// +kubebuilder:rbac:groups="cert-manager.io",resources=certificates,verbs=get;list;watch;update;create;delete
// +kubebuilder:rbac:groups="gateway.networking.k8s.io",resources=httproutes;listenersets;referencegrants,verbs=get;list;watch;update;create;delete
// +kubebuilder:rbac:groups="networking.internal.knative.dev",resources=clusterdomainclaims,verbs=get;list;watch;update;create;delete

// SetupWithManager sets up the controller with the Manager.
func (r *CappReconciler) SetupWithManager(mgr ctrl.Manager) error {
	logger := mgr.GetLogger().WithName(cappControllerName)
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &cappv1alpha1.Capp{}, credentialSecretIndexKey, credentialSecretIndexValues); err != nil {
		return fmt.Errorf("index Capps by registry credential Secret: %w", err)
	}

	var err error
	if r.gatewayAPIInstalled, err = kindInstalled(mgr, schema.GroupVersionKind{Group: gatewayv1.GroupVersion.Group, Version: gatewayv1.GroupVersion.Version, Kind: rmanagers.HTTPRoute}); err != nil {
		return err
	}
	if r.listenerSetInstalled, err = kindInstalled(mgr, schema.GroupVersionKind{Group: gatewayv1.GroupVersion.Group, Version: gatewayv1.GroupVersion.Version, Kind: rmanagers.ListenerSet}); err != nil {
		return err
	}
	logger.Info("Gateway API kinds detected", "httpRoute", r.gatewayAPIInstalled, "listenerSet", r.listenerSetInstalled)

	b := ctrl.NewControllerManagedBy(mgr).
		For(&cappv1alpha1.Capp{},
			builder.WithPredicates(
				predicate.Or(
					predicate.GenerationChangedPredicate{},
					predicate.AnnotationChangedPredicate{},
					predicate.LabelChangedPredicate{},
				),
			),
		).
		Named(cappControllerName).
		Watches(
			&knativev1.Service{},
			handler.EnqueueRequestsFromMapFunc(r.findCappFromEvent),
			builder.WithPredicates(knativeServiceWatchPredicate()),
		).
		Watches(
			&knativev1.Revision{},
			handler.EnqueueRequestsFromMapFunc(r.findCappFromRevision),
			builder.WithPredicates(revisionWatchPredicate()),
		).
		Watches(
			&knativev1beta1.DomainMapping{},
			handler.EnqueueRequestsFromMapFunc(r.findCappFromLabels),
			builder.WithPredicates(domainMappingWatchPredicate()),
		).
		Watches(
			&cmapi.Certificate{},
			handler.EnqueueRequestsFromMapFunc(r.findCappFromLabels),
			builder.WithPredicates(certificateWatchPredicate()),
		).
		Watches(
			&dnsrecordv1alpha1.CNAMERecord{},
			handler.EnqueueRequestsFromMapFunc(r.findCappFromLabels),
			builder.WithPredicates(cnameRecordWatchPredicate()),
		).
		Watches(
			&loggingv1beta1.SyslogNGOutput{},
			handler.EnqueueRequestsFromMapFunc(r.findCappFromEvent),
			builder.WithPredicates(syslogNGOutputWatchPredicate()),
		).
		Watches(
			&loggingv1beta1.SyslogNGFlow{},
			handler.EnqueueRequestsFromMapFunc(r.findCappFromEvent),
			builder.WithPredicates(syslogNGFlowWatchPredicate()),
		).
		Watches(
			&nfspvcv1alpha1.NfsPvc{},
			handler.EnqueueRequestsFromMapFunc(r.findCappFromLabels),
			builder.WithPredicates(nfsPvcWatchPredicate()),
		).
		Watches(
			&cappv1alpha1.CappConfig{},
			handler.EnqueueRequestsFromMapFunc(r.findCappsForCappConfig),
			builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		// A claim the operator holds can be deleted by someone else, for example by the finalizer of the
		// DomainMapping it replaces; the Capp is reconciled so the claim is created again.
		Watches(
			&netv1alpha1.ClusterDomainClaim{},
			handler.EnqueueRequestsFromMapFunc(findCappFromClaim),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(object client.Object) bool {
				_, ok := rmanagers.ClaimCappRequest(object)
				return ok
			})),
		).
		// cert-manager writes the TLS Secret after the Certificate; the listener that serves it waits for it.
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.findCappFromLabels),
			builder.WithPredicates(issuedTLSSecretPredicate()),
		).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.findCappsForCredentialSecret),
			builder.WithPredicates(registryCredentialSecretPredicate()),
		)

	if r.gatewayAPIInstalled {
		b = b.Watches(
			&gatewayv1.HTTPRoute{},
			handler.EnqueueRequestsFromMapFunc(r.findCappFromLabels),
			builder.WithPredicates(managedResourcePredicate(), predicate.Or(
				predicate.GenerationChangedPredicate{},
				statusChangedPredicate(func(route *gatewayv1.HTTPRoute) any { return stripRouteStatusTimes(route.Status) }),
			)),
		)
	}
	if r.listenerSetInstalled {
		b = b.Watches(
			&gatewayv1.ListenerSet{},
			handler.EnqueueRequestsFromMapFunc(r.findCappFromLabels),
			builder.WithPredicates(managedResourcePredicate(), predicate.Or(
				predicate.GenerationChangedPredicate{},
				statusChangedPredicate(func(ls *gatewayv1.ListenerSet) any { return stripListenerSetStatusTimes(ls.Status) }),
			)),
		)
	}

	return b.Complete(r)
}

// kindInstalled reports whether the API server serves gvk. A missing kind is not an error.
func kindInstalled(mgr ctrl.Manager, gvk schema.GroupVersionKind) (bool, error) {
	if _, err := mgr.GetRESTMapper().RESTMapping(gvk.GroupKind(), gvk.Version); err != nil {
		if meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to look up %s: %w", gvk.String(), err)
	}
	return true, nil
}

// managedResourcePredicate passes only objects the operator created for a Capp. Knative copies the Capp labels onto
// the HTTPRoutes it creates, so the owner reference is what tells them apart.
func managedResourcePredicate() predicate.Predicate {
	return predicate.NewPredicateFuncs(func(object client.Object) bool {
		return object.GetLabels()[cappmeta.CappResourceKey] != "" && rmanagers.IsOwnedByAnyCapp(object)
	})
}

// issuedTLSSecretPredicate passes the creation of a TLS Secret that cert-manager issued for a Capp's Certificate.
func issuedTLSSecretPredicate() predicate.Predicate {
	issued := func(object client.Object) bool {
		return object.GetLabels()[cappmeta.CappResourceKey] != "" && object.GetAnnotations()[cmapi.CertificateNameKey] != ""
	}
	return predicate.Funcs{
		CreateFunc:  func(e event.CreateEvent) bool { return issued(e.Object) },
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// findCappFromClaim maps a ClusterDomainClaim to the Capp named in its labels.
func findCappFromClaim(_ context.Context, object client.Object) []reconcile.Request {
	key, ok := rmanagers.ClaimCappRequest(object)
	if !ok {
		return nil
	}
	return []reconcile.Request{{NamespacedName: key}}
}

func stripRouteStatusTimes(routeStatus gatewayv1.HTTPRouteStatus) gatewayv1.HTTPRouteStatus {
	out := *routeStatus.DeepCopy()
	for i := range out.Parents {
		for j := range out.Parents[i].Conditions {
			out.Parents[i].Conditions[j].LastTransitionTime = metav1.Time{}
		}
	}
	return out
}

func stripListenerSetStatusTimes(lsStatus gatewayv1.ListenerSetStatus) gatewayv1.ListenerSetStatus {
	out := *lsStatus.DeepCopy()
	for i := range out.Conditions {
		out.Conditions[i].LastTransitionTime = metav1.Time{}
	}
	for i := range out.Listeners {
		for j := range out.Listeners[i].Conditions {
			out.Listeners[i].Conditions[j].LastTransitionTime = metav1.Time{}
		}
	}
	return out
}

func statusChangedPredicate[T client.Object](statusOf func(T) any) predicate.Predicate {
	return predicate.TypedFuncs[client.Object]{
		UpdateFunc: func(e event.TypedUpdateEvent[client.Object]) bool {
			oldObj, okOld := e.ObjectOld.(T)
			newObj, okNew := e.ObjectNew.(T)
			if !okOld || !okNew {
				return false
			}
			return !equality.Semantic.DeepEqual(statusOf(oldObj), statusOf(newObj))
		},
	}
}

func knativeServiceWatchPredicate() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		statusChangedPredicate(knativeServiceStatus),
	)
}

func knativeServiceStatus(ksvc *knativev1.Service) any {
	out := ksvc.Status.DeepCopy()
	for i := range out.Conditions {
		out.Conditions[i].LastTransitionTime = kapis.VolatileTime{}
	}

	return out
}

func nfsPvcWatchPredicate() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		statusChangedPredicate(nfsPvcStatus),
	)
}

func nfsPvcStatus(nfspvc *nfspvcv1alpha1.NfsPvc) any {
	out := nfspvc.Status.DeepCopy()
	for i := range out.Conditions {
		out.Conditions[i].LastTransitionTime = metav1.Time{}
	}

	return out
}

func syslogNGFlowWatchPredicate() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		statusChangedPredicate(func(flow *loggingv1beta1.SyslogNGFlow) any { return flow.Status }),
	)
}

func syslogNGOutputWatchPredicate() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		statusChangedPredicate(func(output *loggingv1beta1.SyslogNGOutput) any { return output.Status }),
	)
}

// revisionWatchPredicate triggers on Revision creation and deletion, and on changes to the Ready condition status.
// A rollout reacts to a candidate that becomes unhealthy after it was first Ready, which the Knative Service does not report.
func revisionWatchPredicate() predicate.Predicate {
	return predicate.TypedFuncs[client.Object]{
		CreateFunc: func(_ event.TypedCreateEvent[client.Object]) bool { return true },
		DeleteFunc: func(_ event.TypedDeleteEvent[client.Object]) bool { return true },
		UpdateFunc: func(e event.TypedUpdateEvent[client.Object]) bool {
			oldObj, okOld := e.ObjectOld.(*knativev1.Revision)
			newObj, okNew := e.ObjectNew.(*knativev1.Revision)
			if !okOld || !okNew {
				return false
			}
			return conditionStatusChanged(
				knativeConditions(oldObj.Status.Conditions),
				knativeConditions(newObj.Status.Conditions),
				string(kapis.ConditionReady),
			)
		},
	}
}

// cnameRecordWatchPredicate triggers on lifecycle changes that affect Capp flow.
func cnameRecordWatchPredicate() predicate.Predicate {
	return predicate.TypedFuncs[client.Object]{
		DeleteFunc: func(_ event.TypedDeleteEvent[client.Object]) bool { return true },
		UpdateFunc: func(e event.TypedUpdateEvent[client.Object]) bool {
			oldObj, okOld := e.ObjectOld.(*dnsrecordv1alpha1.CNAMERecord)
			newObj, okNew := e.ObjectNew.(*dnsrecordv1alpha1.CNAMERecord)
			if !okOld || !okNew {
				return false
			}
			return cnameRecordConditionChanged(oldObj, newObj, xpv2.TypeReady) ||
				cnameRecordConditionChanged(oldObj, newObj, xpv2.TypeSynced)
		},
	}
}

func cnameRecordConditionChanged(
	oldObj, newObj *dnsrecordv1alpha1.CNAMERecord,
	conditionType xpv2.ConditionType,
) bool {
	oldCond := oldObj.Status.GetCondition(conditionType)
	newCond := newObj.Status.GetCondition(conditionType)
	return oldCond.Status != newCond.Status || oldCond.ObservedGeneration != newCond.ObservedGeneration
}

// conditionStatusChanged reports whether the status value of condType differs
// between oldConds and newConds. Both type and status are compared as strings
// so this works across knative, cert-manager, and any other condition schema.
func conditionStatusChanged(oldConds, newConds []conditionPair, condType string) bool {
	find := func(conds []conditionPair) string {
		for _, c := range conds {
			if c.condType == condType {
				return c.status
			}
		}
		return ""
	}
	return find(oldConds) != find(newConds)
}

type conditionPair struct {
	condType string
	status   string
}

// domainMappingWatchPredicate triggers on spec changes (generation), Ready condition changes or observed generation changes.
func domainMappingWatchPredicate() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		predicate.TypedFuncs[client.Object]{
			UpdateFunc: func(e event.TypedUpdateEvent[client.Object]) bool {
				oldObj, okOld := e.ObjectOld.(*knativev1beta1.DomainMapping)
				newObj, okNew := e.ObjectNew.(*knativev1beta1.DomainMapping)
				if !okOld || !okNew {
					return false
				}
				return conditionStatusChanged(
					knativeConditions(oldObj.Status.Conditions),
					knativeConditions(newObj.Status.Conditions),
					string(knativev1beta1.DomainMappingConditionReady),
				) || oldObj.Status.ObservedGeneration != newObj.Status.ObservedGeneration
			},
		},
	)
}

func knativeConditions(conds duckv1.Conditions) []conditionPair {
	out := make([]conditionPair, len(conds))
	for i, c := range conds {
		out[i] = conditionPair{condType: string(c.Type), status: string(c.Status)}
	}
	return out
}

// certificateWatchPredicate triggers on spec changes (generation), Ready condition changes or observed generation changes.
func certificateWatchPredicate() predicate.Predicate {
	return predicate.Or(
		predicate.GenerationChangedPredicate{},
		predicate.TypedFuncs[client.Object]{
			UpdateFunc: func(e event.TypedUpdateEvent[client.Object]) bool {
				oldObj, okOld := e.ObjectOld.(*cmapi.Certificate)
				newObj, okNew := e.ObjectNew.(*cmapi.Certificate)
				if !okOld || !okNew {
					return false
				}
				return conditionStatusChanged(
					certificateConditions(oldObj.Status.Conditions),
					certificateConditions(newObj.Status.Conditions),
					string(cmapi.CertificateConditionReady),
				) || certificateReadyObservedGeneration(oldObj) != certificateReadyObservedGeneration(newObj)
			},
		},
	)
}

// certificateReadyObservedGeneration returns the generation the Certificate's Ready condition was set for.
func certificateReadyObservedGeneration(cert *cmapi.Certificate) int64 {
	for _, c := range cert.Status.Conditions {
		if c.Type == cmapi.CertificateConditionReady {
			return c.ObservedGeneration
		}
	}
	return 0
}

func certificateConditions(conds []cmapi.CertificateCondition) []conditionPair {
	out := make([]conditionPair, len(conds))
	for i, c := range conds {
		out[i] = conditionPair{condType: string(c.Type), status: string(c.Status)}
	}
	return out
}

// findCappFromEvent maps a watched object to a Capp reconcile request by name.
func (r *CappReconciler) findCappFromEvent(ctx context.Context, object client.Object) []reconcile.Request {
	request := reconcile.Request{NamespacedName: types.NamespacedName{
		Namespace: object.GetNamespace(),
		Name:      object.GetName(),
	}}

	return []reconcile.Request{request}
}

// findCappFromRevision maps a Knative Revision to the Capp of the Knative Service that owns it, by the service label.
func (r *CappReconciler) findCappFromRevision(ctx context.Context, object client.Object) []reconcile.Request {
	serviceName := object.GetLabels()[serving.ServiceLabelKey]
	if serviceName == "" {
		return nil
	}

	return []reconcile.Request{{NamespacedName: types.NamespacedName{
		Namespace: object.GetNamespace(),
		Name:      serviceName,
	}}}
}

// findCappsForCappConfig enqueues every Capp in the cluster when CappConfig changes.
func (r *CappReconciler) findCappsForCappConfig(ctx context.Context, _ client.Object) []reconcile.Request {
	logger := log.FromContext(ctx)

	cappList := cappv1alpha1.CappList{}
	if err := r.List(ctx, &cappList); err != nil {
		logger.Error(err, "failed to list Capps for CappConfig change")
		return nil
	}

	requests := make([]reconcile.Request, 0, len(cappList.Items))
	for _, capp := range cappList.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{
				Name:      capp.Name,
				Namespace: capp.Namespace,
			},
		})
	}

	return requests
}

func registryCredentialSecretPredicate() predicate.Predicate {
	changed := func(oldSecret, newSecret *corev1.Secret) bool {
		return oldSecret.Type != newSecret.Type || !equality.Semantic.DeepEqual(oldSecret.Data[corev1.DockerConfigJsonKey], newSecret.Data[corev1.DockerConfigJsonKey])
	}
	return predicate.TypedFuncs[client.Object]{
		CreateFunc: func(e event.TypedCreateEvent[client.Object]) bool { return true },
		DeleteFunc: func(e event.TypedDeleteEvent[client.Object]) bool { return true },
		UpdateFunc: func(e event.TypedUpdateEvent[client.Object]) bool {
			oldSecret, oldOK := e.ObjectOld.(*corev1.Secret)
			newSecret, newOK := e.ObjectNew.(*corev1.Secret)
			return oldOK && newOK && changed(oldSecret, newSecret)
		},
	}
}

// findCappsForCredentialSecret maps a credential change only to Capps that reference it in the same namespace.
func (r *CappReconciler) findCappsForCredentialSecret(ctx context.Context, object client.Object) []reconcile.Request {
	capps := &cappv1alpha1.CappList{}
	if err := r.List(ctx, capps, client.InNamespace(object.GetNamespace()), client.MatchingFields{credentialSecretIndexKey: object.GetName()}); err != nil {
		log.FromContext(ctx).Error(err, "failed to list Capps for registry credential change")
		return nil
	}
	var requests []reconcile.Request
	for _, capp := range capps.Items {
		requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&capp)})
	}
	return requests
}

func credentialSecretIndexValues(object client.Object) []string {
	capp, ok := object.(*cappv1alpha1.Capp)
	if !ok || capp.Spec.ImageUpdate == nil {
		return nil
	}
	return []string{capp.Spec.ImageUpdate.CredentialsSecretRef.Name}
}

// findCappFromLabels finds the owner Capp of a resource based on labels.
func (r *CappReconciler) findCappFromLabels(ctx context.Context, object client.Object) []reconcile.Request {
	labels := object.GetLabels()
	cappName := labels[cappmeta.CappResourceKey]
	if cappName == "" {
		return nil
	}

	request := reconcile.Request{NamespacedName: types.NamespacedName{
		Namespace: object.GetNamespace(),
		Name:      cappName,
	}}

	return []reconcile.Request{request}
}

func (r *CappReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithValues("CappName", req.Name, "CappNamespace", req.Namespace)
	logger.Info("Starting Reconcile")
	capp := cappv1alpha1.Capp{}
	if err := r.Get(ctx, req.NamespacedName, &capp); err != nil {
		if errors.IsNotFound(err) {
			logger.Info(fmt.Sprintf("Didn't find Capp: %s, from the namespace: %s", capp.Name, capp.Namespace))
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to get Capp: %w", err)
	}

	rmClient := rclient.ResourceManagerClient{K8sClient: r.Client, Log: logger}

	cappConfig, err := rmanagers.GetCappConfig(ctx, r.Client)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to get CappConfig: %w", err)
	}

	resourceManagers := []rmanagers.ResourceManagerEntry{
		{Name: rmanagers.KnativeService, Manager: rmanagers.KnativeServiceManager{ResourceManagerClient: rmClient, EventRecorder: r.EventRecorder, CappConfig: cappConfig}},
		{Name: rmanagers.NfsPvc, Manager: rmanagers.NFSPVCManager{ResourceManagerClient: rmClient, EventRecorder: r.EventRecorder}},
		{Name: rmanagers.SyslogNGOutput, Manager: rmanagers.SyslogNGOutputManager{ResourceManagerClient: rmClient, EventRecorder: r.EventRecorder}},
		{Name: rmanagers.SyslogNGFlow, Manager: rmanagers.SyslogNGFlowManager{ResourceManagerClient: rmClient, EventRecorder: r.EventRecorder}},
		// With Gateway API routing the claim comes first, and the Certificate, ListenerSet and HTTPRoute managers check
		// it again before writing, so nothing is issued or routed for a hostname someone else holds. The HTTPRoute
		// comes before the DomainMapping cleanup, so a switch to Gateway API serves the new route before the old one is
		// deleted; a switch back keeps the HTTPRoute until the DomainMapping is Ready.
		{Name: rmanagers.ClusterDomainClaim, Manager: rmanagers.ClusterDomainClaimManager{ResourceManagerClient: rmClient, EventRecorder: r.EventRecorder, CappConfig: cappConfig, APIReader: r.APIReader}},
		{Name: rmanagers.Certificate, Manager: rmanagers.CertificateManager{ResourceManagerClient: rmClient, EventRecorder: r.EventRecorder, CappConfig: cappConfig, APIReader: r.APIReader}},
		{Name: rmanagers.ListenerSet, Manager: rmanagers.ListenerSetManager{ResourceManagerClient: rmClient, EventRecorder: r.EventRecorder, CappConfig: cappConfig, APIReader: r.APIReader, Installed: r.listenerSetInstalled}},
		{Name: rmanagers.HTTPRoute, Manager: rmanagers.HTTPRouteManager{ResourceManagerClient: rmClient, EventRecorder: r.EventRecorder, CappConfig: cappConfig, APIReader: r.APIReader, Installed: r.gatewayAPIInstalled, ListenerSetInstalled: r.listenerSetInstalled}},
		{Name: rmanagers.DomainMapping, Manager: rmanagers.DomainMappingManager{ResourceManagerClient: rmClient, EventRecorder: r.EventRecorder, CappConfig: cappConfig}},
		{Name: rmanagers.DNSRecord, Manager: rmanagers.DNSRecordManager{ResourceManagerClient: rmClient, EventRecorder: r.EventRecorder, CappConfig: cappConfig}},
	}

	deleted, err := handleResourceDeletion(ctx, capp, rmClient, resourceManagers)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to handle Capp deletion: %w", err)
	}

	if deleted {
		return ctrl.Result{}, nil
	}

	imageResult, pollAfter, err := r.reconcileImageUpdate(ctx, &capp, cappConfig)
	if err != nil {
		if stderrors.Is(err, errImageObservationSuperseded) {
			logger.Info("Image observation superseded during reconcile, requeuing")
			return ctrl.Result{RequeueAfter: RequeueTime}, nil
		}
		return ctrl.Result{}, err
	}
	if imageResult != nil {
		overlayResolvedImage(&capp, imageResult.Digest)
	}

	if err := ensureFinalizer(ctx, capp, rmClient); err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to ensure finalizer in Capp: %w", err)
	}

	requeueAfter, err := r.runRollout(ctx, &capp)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("failed to run rollout: %w", err)
	}

	if err := r.SyncApplication(ctx, capp, resourceManagers, cappConfig, logger); err != nil {
		if hasConflictError(err) {
			logger.Info(fmt.Sprintf("Conflict detected, requeuing: %s", err.Error()))
			return ctrl.Result{RequeueAfter: RequeueTime}, nil
		}
		if stderrors.Is(err, errRolloutAnnotationChanged) {
			logger.Info("Rollout annotation changed during reconcile, requeuing")
			return ctrl.Result{RequeueAfter: RequeueTime}, nil
		}
		return ctrl.Result{}, fmt.Errorf("failed to sync Capp: %w", err)
	}

	if pollAfter > 0 && (requeueAfter == 0 || pollAfter < requeueAfter) {
		requeueAfter = pollAfter
	}
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

type imageResolver interface {
	Resolve(context.Context, *cappv1alpha1.ImageUpdateSpec, *corev1.Secret) (imageregistry.Result, error)
}

// SyncApplication manages the lifecycle of Capp.
// It ensures all manifests are applied according to the specification and synchronizes the status accordingly.
func (r *CappReconciler) SyncApplication(ctx context.Context, capp cappv1alpha1.Capp, resourceManagers []rmanagers.ResourceManagerEntry, cappConfig *cappv1alpha1.CappConfig, logger logr.Logger) error {
	var syncErrors []error
	syncErrorsByManager := map[string]error{}
	for _, entry := range resourceManagers {
		if err := entry.Manager.Manage(ctx, capp); err != nil {
			err = fmt.Errorf("%s: %w", entry.Name, err)
			syncErrors = append(syncErrors, err)
			if !errors.IsConflict(err) {
				syncErrorsByManager[entry.Name] = err
			}
		}
	}

	if err := status.SyncStatus(ctx, capp, logger, r.Client, rmanagers.ManagerMap(resourceManagers), cappConfig, syncErrorsByManager); err != nil {
		return err
	}

	// The rollout status is persisted at this point, so the action was consumed even if a manager failed below.
	// A failed status write returns above and leaves the annotation for the next reconcile.
	if err := r.removeRolloutAnnotation(ctx, &capp); err != nil {
		return err
	}

	return utilerrors.NewAggregate(syncErrors)
}

// hasConflictError reports whether err, or if err aggregates multiple child-resource
// sync failures, every error within it is a K8s conflict. A mix of a conflict and a
// non-conflict error is treated as non-conflict, so it isn't silently requeued.
func hasConflictError(err error) bool {
	if errors.IsConflict(err) {
		return true
	}
	var agg utilerrors.Aggregate
	if stderrors.As(err, &agg) {
		errs := agg.Errors()
		if len(errs) == 0 {
			return false
		}
		for _, e := range errs {
			if !errors.IsConflict(e) {
				return false
			}
		}
		return true
	}
	return false
}
