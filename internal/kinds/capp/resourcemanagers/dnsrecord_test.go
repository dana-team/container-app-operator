package resourcemanagers

import (
	"context"
	"testing"

	xpv2 "github.com/crossplane/crossplane/apis/v2/core/v2"
	"github.com/dana-team/container-app-operator/internal/kinds/capp/cappmeta"
	rclient "github.com/dana-team/container-app-operator/internal/kinds/capp/resourceclient"
	dnsrecordv1alpha1 "github.com/dana-team/provider-dns-v2/apis/namespaced/record/v1alpha1"
	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

func newDNSRecordScheme() *runtime.Scheme {
	s := newScheme()
	utilruntime.Must(dnsrecordv1alpha1.AddToScheme(s))
	return s
}

func newDNSRecordManager(k8sClient client.Client) DNSRecordManager {
	return DNSRecordManager{
		ResourceManagerClient: rclient.ResourceManagerClient{K8sClient: k8sClient, Log: logr.Discard()},
		EventRecorder:         events.NewFakeRecorder(10),
		CappConfig:            newCappConfigWithDNS(),
	}
}

func newDNSRecordClient(objects ...client.Object) client.Client {
	return newFakeClient(newDNSRecordScheme(), objects...)
}

func newCNAMERecord(mutate func(*dnsrecordv1alpha1.CNAMERecord)) *dnsrecordv1alpha1.CNAMERecord {
	recordName := hostnameBare
	zone := dnsZone
	cname := dnsCNAME
	rec := &dnsrecordv1alpha1.CNAMERecord{
		ObjectMeta: metav1.ObjectMeta{
			Name:      hostnameFQDN,
			Namespace: cappNamespace,
			Labels: cappmeta.MergeMaps(cappmeta.ManagedResourceLabels(cappName), map[string]string{
				cappmeta.CappNamespaceKey: cappNamespace,
			}),
		},
		Spec: dnsrecordv1alpha1.CNAMERecordSpec{
			ForProvider: dnsrecordv1alpha1.CNAMERecordParameters{
				Name:  &recordName,
				Zone:  &zone,
				Cname: &cname,
			},
		},
	}
	rec.Spec.ProviderConfigReference = &xpv2.ProviderConfigReference{
		Name: dnsProvider,
		Kind: ClusterProviderConfigKind,
	}
	if mutate != nil {
		mutate(rec)
	}
	return rec
}

func TestDNSRecordManagerCreateOrUpdate(t *testing.T) {
	ctx := context.Background()

	t.Run("creates when not found", func(t *testing.T) {
		dm := newDNSRecordManager(newDNSRecordClient())
		capp := newCappWithHostname(hostnameBare)

		require.NoError(t, dm.createOrUpdate(ctx, capp))

		got := &dnsrecordv1alpha1.CNAMERecord{}
		require.NoError(t, dm.K8sClient.Get(ctx, types.NamespacedName{Name: hostnameFQDN, Namespace: cappNamespace}, got))
		require.Equal(t, hostnameFQDN, got.Name)
		require.Equal(t, dnsCNAME, *got.Spec.ForProvider.Cname)
	})

	t.Run("creates FQDN hostname", func(t *testing.T) {
		dm := newDNSRecordManager(newDNSRecordClient())
		capp := newCappWithHostname(hostnameFQDN)

		require.NoError(t, dm.createOrUpdate(ctx, capp))

		got := &dnsrecordv1alpha1.CNAMERecord{}
		require.NoError(t, dm.K8sClient.Get(ctx, types.NamespacedName{Name: hostnameFQDN, Namespace: cappNamespace}, got))
		require.Equal(t, hostnameBare, *got.Spec.ForProvider.Name)
	})

	t.Run("updates when ForProvider differs", func(t *testing.T) {
		staleCname := "stale.ingress.capp-zone.com."
		existing := newCNAMERecord(func(rec *dnsrecordv1alpha1.CNAMERecord) {
			rec.Spec.ForProvider.Cname = &staleCname
		})
		dm := newDNSRecordManager(newDNSRecordClient(existing))
		capp := newCappWithHostname(hostnameBare)

		require.NoError(t, dm.createOrUpdate(ctx, capp))

		got := &dnsrecordv1alpha1.CNAMERecord{}
		require.NoError(t, dm.K8sClient.Get(ctx, types.NamespacedName{Name: hostnameFQDN, Namespace: cappNamespace}, got))
		require.Equal(t, dnsCNAME, *got.Spec.ForProvider.Cname)
	})

	t.Run("updates when ProviderConfigReference differs", func(t *testing.T) {
		wrongProvider := "wrong-provider"
		existing := newCNAMERecord(func(rec *dnsrecordv1alpha1.CNAMERecord) {
			rec.Spec.ProviderConfigReference = &xpv2.ProviderConfigReference{
				Name: wrongProvider,
				Kind: ClusterProviderConfigKind,
			}
		})
		dm := newDNSRecordManager(newDNSRecordClient(existing))
		capp := newCappWithHostname(hostnameBare)

		require.NoError(t, dm.createOrUpdate(ctx, capp))

		got := &dnsrecordv1alpha1.CNAMERecord{}
		require.NoError(t, dm.K8sClient.Get(ctx, types.NamespacedName{Name: hostnameFQDN, Namespace: cappNamespace}, got))
		require.Equal(t, dnsProvider, got.Spec.ProviderConfigReference.Name)
	})

	t.Run("adds owner reference when missing", func(t *testing.T) {
		existing := newCNAMERecord(nil)
		dm := newDNSRecordManager(newDNSRecordClient(existing))
		capp := newCappWithHostname(hostnameBare)

		require.NoError(t, dm.createOrUpdate(ctx, capp))

		got := &dnsrecordv1alpha1.CNAMERecord{}
		require.NoError(t, dm.K8sClient.Get(ctx, types.NamespacedName{Name: hostnameFQDN, Namespace: cappNamespace}, got))
		require.Equal(t, cappName, got.OwnerReferences[0].Name)
	})

	t.Run("leaves TTL unset when not configured", func(t *testing.T) {
		dm := newDNSRecordManager(newDNSRecordClient())
		capp := newCappWithHostname(hostnameBare)

		require.NoError(t, dm.createOrUpdate(ctx, capp))

		got := &dnsrecordv1alpha1.CNAMERecord{}
		require.NoError(t, dm.K8sClient.Get(ctx, types.NamespacedName{Name: hostnameFQDN, Namespace: cappNamespace}, got))
		require.Nil(t, got.Spec.ForProvider.TTL)
	})

	t.Run("sets TTL from CappConfig on create", func(t *testing.T) {
		dm := newDNSRecordManager(newDNSRecordClient())
		ttl := int32(300)
		dm.CappConfig.Spec.DNSConfig.TTL = &ttl
		capp := newCappWithHostname(hostnameBare)

		require.NoError(t, dm.createOrUpdate(ctx, capp))

		got := &dnsrecordv1alpha1.CNAMERecord{}
		require.NoError(t, dm.K8sClient.Get(ctx, types.NamespacedName{Name: hostnameFQDN, Namespace: cappNamespace}, got))
		require.NotNil(t, got.Spec.ForProvider.TTL)
		require.Equal(t, float64(300), *got.Spec.ForProvider.TTL)
	})

	t.Run("updates when TTL differs", func(t *testing.T) {
		staleTTL := float64(3600)
		existing := newCNAMERecord(func(rec *dnsrecordv1alpha1.CNAMERecord) {
			rec.Spec.ForProvider.TTL = &staleTTL
		})
		dm := newDNSRecordManager(newDNSRecordClient(existing))
		ttl := int32(60)
		dm.CappConfig.Spec.DNSConfig.TTL = &ttl
		capp := newCappWithHostname(hostnameBare)

		require.NoError(t, dm.createOrUpdate(ctx, capp))

		got := &dnsrecordv1alpha1.CNAMERecord{}
		require.NoError(t, dm.K8sClient.Get(ctx, types.NamespacedName{Name: hostnameFQDN, Namespace: cappNamespace}, got))
		require.Equal(t, float64(60), *got.Spec.ForProvider.TTL)
	})

	t.Run("keeps existing TTL when not configured", func(t *testing.T) {
		existingTTL := float64(3600)
		existing := newCNAMERecord(func(rec *dnsrecordv1alpha1.CNAMERecord) {
			rec.Spec.ForProvider.TTL = &existingTTL
		})
		dm := newDNSRecordManager(newDNSRecordClient(existing))
		capp := newCappWithHostname(hostnameBare)

		require.NoError(t, dm.createOrUpdate(ctx, capp))

		got := &dnsrecordv1alpha1.CNAMERecord{}
		require.NoError(t, dm.K8sClient.Get(ctx, types.NamespacedName{Name: hostnameFQDN, Namespace: cappNamespace}, got))
		require.Equal(t, existingTTL, *got.Spec.ForProvider.TTL)
	})

	t.Run("skips update when unchanged", func(t *testing.T) {
		dm := newDNSRecordManager(newDNSRecordClient())
		capp := newCappWithHostname(hostnameBare)
		require.NoError(t, dm.createOrUpdate(ctx, capp))

		before := &dnsrecordv1alpha1.CNAMERecord{}
		require.NoError(t, dm.K8sClient.Get(ctx, types.NamespacedName{Name: hostnameFQDN, Namespace: cappNamespace}, before))
		beforeRV := before.ResourceVersion

		require.NoError(t, dm.createOrUpdate(ctx, capp))

		after := &dnsrecordv1alpha1.CNAMERecord{}
		require.NoError(t, dm.K8sClient.Get(ctx, types.NamespacedName{Name: hostnameFQDN, Namespace: cappNamespace}, after))
		require.Equal(t, beforeRV, after.ResourceVersion)
	})

}

func TestDNSRecordManagerManage(t *testing.T) {
	ctx := context.Background()

	t.Run("reconciles when hostname is set", func(t *testing.T) {
		dm := newDNSRecordManager(newDNSRecordClient())
		capp := newCappWithHostname(hostnameBare)
		require.NoError(t, dm.Manage(ctx, capp))
	})

	t.Run("cleans up when hostname is empty", func(t *testing.T) {
		existing := newCNAMERecord(nil)
		fakeClient := newDNSRecordClient(existing)
		dm := newDNSRecordManager(fakeClient)
		capp := newBaseCapp()

		require.NoError(t, dm.Manage(ctx, capp))

		got := &dnsrecordv1alpha1.CNAMERecord{}
		getErr := fakeClient.Get(ctx, types.NamespacedName{Name: hostnameFQDN, Namespace: cappNamespace}, got)
		require.True(t, errors.IsNotFound(getErr))
	})
}

func TestDNSRecordManagerCleanUp(t *testing.T) {
	ctx := context.Background()

	t.Run("succeeds when none exist", func(t *testing.T) {
		dm := newDNSRecordManager(newFakeClient(newDNSRecordScheme()))
		require.NoError(t, dm.CleanUp(ctx, newBaseCapp()))
	})

	t.Run("skips delete when deleting and has owner reference", func(t *testing.T) {
		capp := cappWithDeletionTimestamp(newBaseCapp())

		record := newCNAMERecord(nil)
		require.NoError(t, controllerutil.SetOwnerReference(&capp, record, newDNSRecordScheme()))

		dm := newDNSRecordManager(newFakeClient(newDNSRecordScheme(), record))
		require.NoError(t, dm.CleanUp(ctx, capp))

		got := &dnsrecordv1alpha1.CNAMERecord{}
		require.NoError(t, dm.K8sClient.Get(ctx, types.NamespacedName{Name: hostnameFQDN, Namespace: cappNamespace}, got))
	})

	t.Run("deletes when deleting and lacks owner reference", func(t *testing.T) {
		capp := cappWithDeletionTimestamp(newBaseCapp())

		record := newCNAMERecord(nil)
		dm := newDNSRecordManager(newFakeClient(newDNSRecordScheme(), record))
		require.NoError(t, dm.CleanUp(ctx, capp))

		got := &dnsrecordv1alpha1.CNAMERecord{}
		getErr := dm.K8sClient.Get(ctx, types.NamespacedName{Name: hostnameFQDN, Namespace: cappNamespace}, got)
		require.True(t, errors.IsNotFound(getErr))
	})
}
