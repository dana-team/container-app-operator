package resourcemanagers

import (
	"context"
	"fmt"

	dnsrecordv1alpha1 "github.com/dana-team/provider-dns-v2/apis/namespaced/record/v1alpha1"

	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	cappv1alpha1 "github.com/dana-team/container-app-operator/api/v1alpha1"
	"github.com/dana-team/container-app-operator/internal/kinds/capp/cappmeta"
	rclient "github.com/dana-team/container-app-operator/internal/kinds/capp/resourceclient"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"

	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const (
	DNSRecord                        = "DNSRecord"
	eventCappDNSRecordCreationFailed = "DNSRecordCreationFailed"
	eventCappDNSRecordCreated        = "DNSRecordCreated"
	ClusterProviderConfigKind        = "ClusterProviderConfig"
)

type DNSRecordManager struct {
	rclient.ResourceManagerClient
	EventRecorder events.EventRecorder
	CappConfig    *cappv1alpha1.CappConfig
}

// prepareResource prepares a DNSRecord resource based on the provided Capp.
func (r DNSRecordManager) prepareResource(capp cappv1alpha1.Capp) dnsrecordv1alpha1.CNAMERecord {
	dnsConfig := r.CappConfig.Spec.DNSConfig

	resourceName := GenerateResourceName(capp.Spec.RouteSpec.Hostname, dnsConfig.Zone)
	recordName := GenerateRecordName(capp.Spec.RouteSpec.Hostname, dnsConfig.Zone)

	dnsRecord := dnsrecordv1alpha1.CNAMERecord{
		TypeMeta: metav1.TypeMeta{},
		ObjectMeta: metav1.ObjectMeta{
			Name:      resourceName,
			Namespace: capp.Namespace,
			Labels: cappmeta.MergeMaps(cappmeta.ManagedResourceLabels(capp.Name), map[string]string{
				cappmeta.CappNamespaceKey: capp.Namespace,
			}),
		},
		Spec: dnsrecordv1alpha1.CNAMERecordSpec{
			ForProvider: dnsrecordv1alpha1.CNAMERecordParameters{
				Name:  &recordName,
				Zone:  &dnsConfig.Zone,
				Cname: &dnsConfig.CNAME,
			},
		},
	}
	if dnsConfig.TTL != nil {
		ttl := float64(*dnsConfig.TTL)
		dnsRecord.Spec.ForProvider.TTL = &ttl
	}
	dnsRecord.Spec.ProviderConfigReference = &xpv2.ProviderConfigReference{
		Name: dnsConfig.Provider,
		Kind: ClusterProviderConfigKind,
	}

	return dnsRecord
}

// CleanUp attempts to delete all DNSRecords associated with a given Capp resource.
func (r DNSRecordManager) CleanUp(ctx context.Context, capp cappv1alpha1.Capp) error {
	dnsRecords, err := r.getPreviousDNSRecords(ctx, capp)
	if err != nil {
		return err
	}
	resources := make([]*dnsrecordv1alpha1.CNAMERecord, len(dnsRecords.Items))
	for i := range dnsRecords.Items {
		resources[i] = &dnsRecords.Items[i]
	}
	return deleteOwnedResources(ctx, r.K8sClient, &capp, resources)
}

// IsRequired is responsible to determine if resource DNSRecord is required.
func (r DNSRecordManager) IsRequired(capp cappv1alpha1.Capp) bool {
	return capp.Spec.RouteSpec.Hostname != ""
}

// Manage creates or updates a DNSRecord resource based on the provided Capp if it's required.
// If it's not, then it cleans up the resource if it exists.
func (r DNSRecordManager) Manage(ctx context.Context, capp cappv1alpha1.Capp) error {
	if r.IsRequired(capp) {
		return r.createOrUpdate(ctx, capp)
	}

	return r.CleanUp(ctx, capp)
}

// createOrUpdate creates or updates a DNSRecord resource.
func (r DNSRecordManager) createOrUpdate(ctx context.Context, capp cappv1alpha1.Capp) error {
	dnsRecordFromCapp := r.prepareResource(capp)
	dnsRecord := dnsrecordv1alpha1.CNAMERecord{}

	if err := r.K8sClient.Get(ctx, types.NamespacedName{Namespace: capp.Namespace, Name: dnsRecordFromCapp.Name}, &dnsRecord); err != nil {
		if errors.IsNotFound(err) {
			return createManagedResource(ctx, r.K8sClient, r.CreateResource, r.EventRecorder, &capp, &dnsRecordFromCapp,
				DNSRecord, eventCappDNSRecordCreated, eventCappDNSRecordCreationFailed)
		}
		return fmt.Errorf("failed to get DNSRecord %q: %w", dnsRecordFromCapp.Name, err)
	}

	needs, err := r.dnsRecordNeedsUpdate(dnsRecord, dnsRecordFromCapp, &capp)
	if err != nil {
		return err
	}
	if !needs {
		return nil
	}

	orig := dnsRecord.DeepCopy()
	if err := ensureOwnerReference(r.K8sClient, &capp, &dnsRecord, DNSRecord); err != nil {
		return err
	}
	dnsRecord.Spec.ForProvider = copyManagedDnsFields(dnsRecord.Spec.ForProvider, dnsRecordFromCapp.Spec.ForProvider)
	if dnsRecordFromCapp.Spec.ProviderConfigReference != nil {
		dnsRecord.Spec.ProviderConfigReference = dnsRecordFromCapp.Spec.ProviderConfigReference.DeepCopy()
	} else {
		dnsRecord.Spec.ProviderConfigReference = nil
	}

	if !managedResourceNeedsUpdate(orig.Spec, dnsRecord.Spec, orig.OwnerReferences, dnsRecord.OwnerReferences) {
		return nil
	}

	return r.UpdateResource(ctx, &dnsRecord)
}

// copyManagedDnsFields copies only the relevant fields from the desired DNSRecord fields.
// TTL is copied only when set, so a TTL late-initialized by the provider is not cleared.
func copyManagedDnsFields(current, desired dnsrecordv1alpha1.CNAMERecordParameters) dnsrecordv1alpha1.CNAMERecordParameters {
	out := *current.DeepCopy()
	src := desired.DeepCopy()
	out.Name = src.Name
	out.Zone = src.Zone
	out.Cname = src.Cname
	if src.TTL != nil {
		out.TTL = src.TTL
	}
	return out
}

func (r DNSRecordManager) dnsRecordNeedsUpdate(current, desired dnsrecordv1alpha1.CNAMERecord, capp *cappv1alpha1.Capp) (bool, error) {
	if !equality.Semantic.DeepEqual(current.Spec.ForProvider, copyManagedDnsFields(current.Spec.ForProvider, desired.Spec.ForProvider)) ||
		!equality.Semantic.DeepEqual(current.Spec.ProviderConfigReference, desired.Spec.ProviderConfigReference) {
		return true, nil
	}
	ok, err := controllerutil.HasOwnerReference(current.OwnerReferences, capp, r.K8sClient.Scheme())
	if err != nil {
		return false, err
	}
	return !ok, nil
}

// getPreviousDNSRecords returns a list of all DNSRecord objects that are related to the given Capp.
func (r DNSRecordManager) getPreviousDNSRecords(ctx context.Context, capp cappv1alpha1.Capp) (dnsrecordv1alpha1.CNAMERecordList, error) {
	dnsRecords := dnsrecordv1alpha1.CNAMERecordList{}
	if err := listManagedResources(ctx, r.K8sClient, capp, &dnsRecords, DNSRecord, labels.Set{
		cappmeta.CappNamespaceKey: capp.Namespace,
	}); err != nil {
		return dnsRecords, err
	}
	return dnsRecords, nil
}
