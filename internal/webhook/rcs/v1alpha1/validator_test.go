package webhooks

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	cappv1alpha1 "github.com/dana-team/container-app-operator/api/v1alpha1"
	cappmeta "github.com/dana-team/container-app-operator/internal/kinds/capp/cappmeta"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	admissionv1 "k8s.io/api/admission/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	knativeautoscaling "knative.dev/serving/pkg/apis/autoscaling"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func TestCappValidatorHandle(t *testing.T) {
	scheme := newScheme(t)
	decoder := admission.NewDecoder(scheme)

	tests := []struct {
		name            string
		operation       admissionv1.Operation
		capp            *cappv1alpha1.Capp
		oldCapp         *cappv1alpha1.Capp
		existingObjects []client.Object
		expectAllow     bool
		expectMsg       string
	}{
		{
			name:      "Allow capp without sources",
			operation: admissionv1.Create,
			capp: &cappv1alpha1.Capp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      cappName,
					Namespace: nsName,
				},
				Spec: cappv1alpha1.CappSpec{
					ScaleSpec: cappv1alpha1.ScaleSpec{
						Metric: knativeautoscaling.CPU,
					},
					RouteSpec: cappv1alpha1.RouteSpec{
						Hostname: "valid-hostname.com",
					},
					LogSpec: cappv1alpha1.LogSpec{},
				},
			},
			expectAllow: true,
		},
		{
			name:      "denies capp with scaleDelaySeconds exceeding global limit",
			operation: admissionv1.Create,
			capp: &cappv1alpha1.Capp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      cappName,
					Namespace: nsName,
				},
				Spec: cappv1alpha1.CappSpec{
					ScaleSpec: cappv1alpha1.ScaleSpec{
						ScaleDelaySeconds: ptr.To(int32(150)),
					},
				},
			},
			expectAllow: false,
			expectMsg:   "must be less than or equal to global max scale delay",
		},
		{
			name:        "allows update when hostname remains unchanged",
			operation:   admissionv1.Update,
			capp:        newCapp(unchangedHostname),
			oldCapp:     newCapp(unchangedHostname),
			expectAllow: true,
		},
		{
			name:        "rejects update when hostname changes",
			operation:   admissionv1.Update,
			capp:        newCapp(newHostname),
			oldCapp:     newCapp(oldHostname),
			expectAllow: false,
			expectMsg:   "spec.routeSpec.hostname is immutable once set",
		},
		{
			name:      "allows update when capp is terminating with forbidden annotation",
			operation: admissionv1.Update,
			capp: func() *cappv1alpha1.Capp {
				now := metav1.Now()
				capp := newCapp("")
				capp.DeletionTimestamp = &now
				capp.Finalizers = []string{cappCleanupFinalizer}
				capp.Spec.ConfigurationSpec.Template.Annotations = map[string]string{
					knativeautoscaling.GroupName + "/minScale": "3",
				}
				return capp
			}(),
			oldCapp: func() *cappv1alpha1.Capp {
				now := metav1.Now()
				capp := newCapp("")
				capp.DeletionTimestamp = &now
				capp.Finalizers = []string{cappCleanupFinalizer}
				capp.Spec.ConfigurationSpec.Template.Annotations = map[string]string{
					knativeautoscaling.GroupName + "/minScale": "3",
				}
				return capp
			}(),
			expectAllow: true,
		},
		{
			name:      "denies capp when password secret does not exist",
			operation: admissionv1.Create,
			capp: &cappv1alpha1.Capp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      cappName,
					Namespace: nsName,
				},
				Spec: cappv1alpha1.CappSpec{
					ScaleSpec: cappv1alpha1.ScaleSpec{
						Metric: knativeautoscaling.CPU,
					},
					LogSpec: cappv1alpha1.LogSpec{
						Type:           cappv1alpha1.LogTypeElastic,
						Host:           elasticHost,
						Target:         elasticTarget,
						User:           elasticSecretKey,
						PasswordSecret: missingSecretName,
						PasswordKey:    elasticPasswordKey,
					},
				},
			},
			expectAllow: false,
			expectMsg:   "secret \"" + missingSecretName + "\" not found",
		},
		{
			name:      "denies capp when passwordSecret is missing passwordKey",
			operation: admissionv1.Create,
			capp: &cappv1alpha1.Capp{
				ObjectMeta: metav1.ObjectMeta{
					Name:      cappName,
					Namespace: nsName,
				},
				Spec: cappv1alpha1.CappSpec{
					ScaleSpec: cappv1alpha1.ScaleSpec{
						Metric: knativeautoscaling.CPU,
					},
					LogSpec: cappv1alpha1.LogSpec{
						Type:           cappv1alpha1.LogTypeElastic,
						Host:           elasticHost,
						Target:         elasticTarget,
						User:           elasticSecretKey,
						PasswordSecret: existingSecretName,
						PasswordKey:    elasticPasswordKey,
					},
				},
			},
			existingObjects: []client.Object{
				&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      existingSecretName,
						Namespace: nsName,
					},
					Data: map[string][]byte{"some-other-key": []byte("value")},
				},
			},
			expectAllow: false,
			expectMsg:   missingRequiredKeyMessage,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			validator := newCappValidator(t, scheme, decoder, tc.existingObjects...)

			raw, err := json.Marshal(tc.capp)
			if err != nil {
				t.Fatal(err)
			}

			req := admission.Request{
				AdmissionRequest: admissionv1.AdmissionRequest{
					Operation: tc.operation,
					Object: runtime.RawExtension{
						Raw: raw,
					},
					Name:      cappName,
					Namespace: nsName,
				},
			}
			if tc.operation == admissionv1.Update {
				oldRaw, marshalErr := json.Marshal(tc.oldCapp)
				require.NoError(t, marshalErr)
				req.OldObject = runtime.RawExtension{Raw: oldRaw}
			}

			resp := validator.Handle(context.Background(), req)
			assert.Equal(t, tc.expectAllow, resp.Allowed, "Expected allowed: %v, got: %v. Result: %v", tc.expectAllow, resp.Allowed, resp.Result)
			if !tc.expectAllow && tc.expectMsg != "" {
				assert.Contains(t, resp.Result.Message, tc.expectMsg)
			}
		})
	}

	t.Run("denies create when hostname is taken", func(t *testing.T) {
		withLookupHost(t, lookupHostTaken)
		validator := newCappValidator(t, scheme, decoder)

		capp := newCapp("taken.example.com")
		raw, err := json.Marshal(capp)
		require.NoError(t, err)

		req := admission.Request{
			AdmissionRequest: admissionv1.AdmissionRequest{
				Operation: admissionv1.Create,
				Object:    runtime.RawExtension{Raw: raw},
				Name:      cappName,
				Namespace: nsName,
			},
		}

		resp := validator.Handle(context.Background(), req)
		assert.False(t, resp.Allowed)
		assert.Contains(t, resp.Result.Message, "hostname must be unique")
	})

	t.Run("allows create with skip-dns-check annotation when hostname is taken", func(t *testing.T) {
		withLookupHost(t, lookupHostTaken)
		validator := newCappValidator(t, scheme, decoder)

		capp := withSkipDNSCheck(newCapp("taken.example.com"))
		raw, err := json.Marshal(capp)
		require.NoError(t, err)

		req := admission.Request{
			AdmissionRequest: admissionv1.AdmissionRequest{
				Operation: admissionv1.Create,
				Object:    runtime.RawExtension{Raw: raw},
				Name:      cappName,
				Namespace: nsName,
			},
		}

		resp := validator.Handle(context.Background(), req)
		assert.True(t, resp.Allowed, "expected allowed with skip-dns-check annotation, got: %v", resp.Result)
	})

}

func TestValidateSecretHasKeys(t *testing.T) {
	const (
		secretName     = "existing-secret"
		secretPassword = "password"
	)

	ctx := context.Background()
	scheme := newScheme(t)

	tests := []struct {
		name            string
		secretName      string
		data            map[string]string
		stringData      map[string]string
		requiredKeys    []string
		wantErrContains []string
	}{
		{
			name:         "allows secret with required key in data",
			secretName:   secretName,
			data:         map[string]string{elasticSecretKey: secretPassword},
			requiredKeys: []string{elasticSecretKey},
		},
		{
			name:         "allows secret with required key in stringData",
			secretName:   secretName,
			stringData:   map[string]string{elasticSecretKey: secretPassword},
			requiredKeys: []string{elasticSecretKey},
		},
		{
			name:            "rejects when secret not found",
			secretName:      missingSecretName,
			requiredKeys:    []string{elasticSecretKey},
			wantErrContains: []string{"not found", missingSecretName},
		},
		{
			name:            "rejects when required key is missing",
			secretName:      secretName,
			data:            map[string]string{"wrong-key": "value"},
			requiredKeys:    []string{elasticSecretKey},
			wantErrContains: []string{missingRequiredKeyMessage, elasticSecretKey},
		},
		{
			name:            "rejects when required key is empty",
			secretName:      secretName,
			data:            map[string]string{elasticSecretKey: ""},
			requiredKeys:    []string{elasticSecretKey},
			wantErrContains: []string{missingRequiredKeyMessage, elasticSecretKey},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var objects []client.Object
			if tc.data != nil || tc.stringData != nil {
				secretData := make(map[string][]byte, len(tc.data))
				for key, value := range tc.data {
					secretData[key] = []byte(value)
				}
				objects = []client.Object{&corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      tc.secretName,
						Namespace: nsName,
					},
					Data:       secretData,
					StringData: tc.stringData,
				}}
			}

			fakeClient := fake.NewClientBuilder().
				WithScheme(scheme).
				WithObjects(objects...).
				Build()

			err := validateSecretHasKeys(ctx, fakeClient, nsName, tc.secretName, tc.requiredKeys)
			if len(tc.wantErrContains) == 0 {
				require.NoError(t, err)
				return
			}

			require.Error(t, err)
			for _, s := range tc.wantErrContains {
				require.Contains(t, err.Error(), s)
			}
		})
	}
}

func TestValidateHostnameImmutability(t *testing.T) {
	tests := []struct {
		name        string
		operation   admissionv1.Operation
		oldHostname string
		newHostname string
		wantErr     bool
	}{
		{
			name:      "allows create",
			operation: admissionv1.Create,
		},
		{
			name:        "allows update when hostname remains unchanged",
			operation:   admissionv1.Update,
			oldHostname: unchangedHostname,
			newHostname: unchangedHostname,
		},
		{
			name:        "allows update when hostname is set from empty",
			operation:   admissionv1.Update,
			newHostname: newHostname,
		},
		{
			name:        "rejects update when hostname changes",
			operation:   admissionv1.Update,
			oldHostname: oldHostname,
			newHostname: newHostname,
			wantErr:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			capp := *newCapp(tc.newHostname)
			oldCapp := newCapp(tc.oldHostname)

			err := validateHostnameImmutability(tc.operation, capp, oldCapp)
			if !tc.wantErr {
				require.NoError(t, err)
				return
			}

			require.Error(t, err)
			require.Contains(t, err.Error(), "spec.routeSpec.hostname")
			require.Contains(t, err.Error(), "immutable")
		})
	}
}

func TestValidateNFSVolumeMounts(t *testing.T) {
	invalidNFSVolumesMsg := "invalid nfsVolumes"
	mustBeMountedMsg := "must be mounted by at least one container"
	nfsVolumeName := "shared-data"

	tests := []struct {
		name            string
		nfsVolumes      []cappv1alpha1.NFSVolume
		containers      []corev1.Container
		wantErrContains []string
	}{
		{
			name: "allows when no nfs volumes are defined",
		},
		{
			name: "allows when all nfs volumes are mounted",
			nfsVolumes: []cappv1alpha1.NFSVolume{
				{Name: nfsVolumeName},
			},
			containers: []corev1.Container{
				{
					Name: "main",
					VolumeMounts: []corev1.VolumeMount{
						{Name: nfsVolumeName, MountPath: "/mnt/shared-data"},
					},
				},
			},
		},
		{
			name: "reports missing mount when nfs volume is not mounted",
			nfsVolumes: []cappv1alpha1.NFSVolume{
				{Name: nfsVolumeName},
			},
			containers: []corev1.Container{
				{
					Name: "main",
					VolumeMounts: []corev1.VolumeMount{
						{Name: "other-volume", MountPath: "/mnt/other-volume"},
					},
				},
			},
			wantErrContains: []string{
				invalidNFSVolumesMsg,
				nfsVolumeName,
				mustBeMountedMsg,
			},
		},
		{
			name: "reports missing volumes",
			nfsVolumes: []cappv1alpha1.NFSVolume{
				{Name: mountedNFSVolumeName},
				{Name: "z-data"},
				{Name: unmountedNFSVolumeName},
				{Name: unmountedNFSVolumeName},
			},
			containers: []corev1.Container{
				{
					Name: mountedNFSVolumeName,
					VolumeMounts: []corev1.VolumeMount{
						{Name: mountedNFSVolumeName, MountPath: "/mnt/mounted"},
					},
				},
			},
			wantErrContains: []string{
				invalidNFSVolumesMsg,
				unmountedNFSVolumeName,
				"z-data",
				mustBeMountedMsg,
			},
		},
	}

	for _, tc := range tests {

		t.Run(tc.name, func(t *testing.T) {
			capp := cappv1alpha1.Capp{
				Spec: cappv1alpha1.CappSpec{
					VolumesSpec: cappv1alpha1.VolumesSpec{
						NFSVolumes: tc.nfsVolumes,
					},
				},
			}
			capp.Spec.ConfigurationSpec.Template.Spec.Containers = tc.containers

			err := validateNFSVolumeMounts(capp)
			if len(tc.wantErrContains) == 0 {
				require.NoError(t, err)
				return
			}

			require.Error(t, err)
			for _, expectedSubstring := range tc.wantErrContains {
				require.Contains(t, err.Error(), expectedSubstring)
			}
		})
	}
}

func TestValidateTemplateAnnotations(t *testing.T) {
	forbiddenKey := knativeautoscaling.GroupName + "/minScale"

	tests := []struct {
		name            string
		annotations     map[string]string
		wantErrContains []string
	}{
		{
			name:        "allows capp with non-autoscaling annotations",
			annotations: map[string]string{"app.example.com/foo": "bar"},
		},
		{
			name:            "rejects capp with autoscaling annotation",
			annotations:     map[string]string{forbiddenKey: "3"},
			wantErrContains: []string{"forbidden annotation", forbiddenKey},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			capp := cappv1alpha1.Capp{}
			capp.Spec.ConfigurationSpec.Template.Annotations = tc.annotations

			err := validateTemplateAnnotations(capp)
			if len(tc.wantErrContains) == 0 {
				require.NoError(t, err)
				return
			}

			require.Error(t, err)
			for _, s := range tc.wantErrContains {
				assert.Contains(t, err.Error(), s)
			}
		})
	}
}

func TestValidateScaleSpec(t *testing.T) {
	const maxReplicasErrMsg = "maxReplicas"

	tests := []struct {
		name              string
		minReplicas       *int32
		maxReplicas       *int32
		scaleDelaySeconds *int32
		activationScale   *int32
		autoscaleConfig   cappv1alpha1.AutoscaleConfig
		wantErrContains   []string
	}{
		{
			name:        "allows when minReplicas is at the limit",
			minReplicas: ptr.To(int32(10)),
			autoscaleConfig: cappv1alpha1.AutoscaleConfig{
				MinReplicasLimit:   10,
				MaxScaleDelay:      100,
				ActivationScale:    3,
				MaxActivationScale: ptr.To(10),
			},
		},
		{
			name:              "allows when scaleDelaySeconds is at the limit",
			scaleDelaySeconds: ptr.To(int32(100)),
			autoscaleConfig: cappv1alpha1.AutoscaleConfig{
				MinReplicasLimit:   10,
				MaxScaleDelay:      100,
				ActivationScale:    3,
				MaxActivationScale: ptr.To(10),
			},
		},
		{
			name:        "rejects when minReplicas exceeds the limit",
			minReplicas: ptr.To(int32(11)),
			autoscaleConfig: cappv1alpha1.AutoscaleConfig{
				MinReplicasLimit:   10,
				MaxScaleDelay:      100,
				ActivationScale:    3,
				MaxActivationScale: ptr.To(10),
			},
			wantErrContains: []string{"minReplicas"},
		},
		{
			name:              "rejects when scaleDelaySeconds exceeds the limit",
			scaleDelaySeconds: ptr.To(int32(101)),
			autoscaleConfig: cappv1alpha1.AutoscaleConfig{
				MinReplicasLimit:   10,
				MaxScaleDelay:      100,
				ActivationScale:    3,
				MaxActivationScale: ptr.To(10),
			},
			wantErrContains: []string{"scaleDelaySeconds"},
		},
		{
			name:        "allows when maxReplicas is at the limit",
			maxReplicas: ptr.To(int32(10)),
			autoscaleConfig: cappv1alpha1.AutoscaleConfig{
				MinReplicasLimit:   10,
				MaxScaleDelay:      100,
				ActivationScale:    3,
				MaxActivationScale: ptr.To(10),
				MaxReplicasLimit:   10,
			},
		},
		{
			name:        "rejects when maxReplicas exceeds the limit",
			maxReplicas: ptr.To(int32(11)),
			autoscaleConfig: cappv1alpha1.AutoscaleConfig{
				MinReplicasLimit:   10,
				MaxScaleDelay:      100,
				ActivationScale:    3,
				MaxActivationScale: ptr.To(10),
				MaxReplicasLimit:   10,
			},
			wantErrContains: []string{maxReplicasErrMsg},
		},
		{
			name:        "rejects when maxReplicas is less than minReplicas",
			minReplicas: ptr.To(int32(5)),
			maxReplicas: ptr.To(int32(3)),
			autoscaleConfig: cappv1alpha1.AutoscaleConfig{
				MinReplicasLimit:   10,
				MaxScaleDelay:      100,
				ActivationScale:    3,
				MaxActivationScale: ptr.To(10),
				MaxReplicasLimit:   10,
			},
			wantErrContains: []string{maxReplicasErrMsg, "minReplicas"},
		},
		{
			name:        "allows when maxReplicas equals minReplicas",
			minReplicas: ptr.To(int32(3)),
			maxReplicas: ptr.To(int32(3)),
			autoscaleConfig: cappv1alpha1.AutoscaleConfig{
				MinReplicasLimit:   10,
				MaxScaleDelay:      100,
				ActivationScale:    3,
				MaxActivationScale: ptr.To(10),
				MaxReplicasLimit:   10,
			},
		},
		{
			name:        "rejects when maxReplicas is less than activationScale and minReplicas is unset",
			maxReplicas: ptr.To(int32(1)),
			autoscaleConfig: cappv1alpha1.AutoscaleConfig{
				MinReplicasLimit:   10,
				MaxScaleDelay:      100,
				MaxReplicasLimit:   10,
				ActivationScale:    3,
				MaxActivationScale: ptr.To(5),
			},
			activationScale: ptr.To(int32(2)),
			wantErrContains: []string{maxReplicasErrMsg, "activationScale"},
		},
		{
			name:        "allows when maxReplicas equals activationScale and minReplicas is unset",
			maxReplicas: ptr.To(int32(2)),
			autoscaleConfig: cappv1alpha1.AutoscaleConfig{
				MinReplicasLimit:   10,
				MaxScaleDelay:      100,
				MaxReplicasLimit:   10,
				ActivationScale:    3,
				MaxActivationScale: ptr.To(5),
			},
			activationScale: ptr.To(int32(2)),
		},
		{
			name:        "rejects when cluster default activationScale exceeds maxReplicas and minReplicas is unset",
			maxReplicas: ptr.To(int32(2)),
			autoscaleConfig: cappv1alpha1.AutoscaleConfig{
				MinReplicasLimit:   10,
				MaxScaleDelay:      100,
				MaxReplicasLimit:   10,
				ActivationScale:    3,
				MaxActivationScale: ptr.To(5),
			},
			wantErrContains: []string{maxReplicasErrMsg, "activationScale 3"},
		},
		{
			name:            "rejects when activationScale exceeds maxActivationScale",
			activationScale: ptr.To(int32(6)),
			autoscaleConfig: cappv1alpha1.AutoscaleConfig{
				MinReplicasLimit:   10,
				MaxScaleDelay:      100,
				MaxReplicasLimit:   10,
				ActivationScale:    3,
				MaxActivationScale: ptr.To(5),
			},
			wantErrContains: []string{"invalid activationScale 6", "max activation scale 5"},
		},
		{
			name:            "allows when activationScale equals maxActivationScale",
			activationScale: ptr.To(int32(5)),
			autoscaleConfig: cappv1alpha1.AutoscaleConfig{
				MinReplicasLimit:   10,
				MaxScaleDelay:      100,
				MaxReplicasLimit:   10,
				ActivationScale:    3,
				MaxActivationScale: ptr.To(5),
			},
		},
		{
			name:        "rejects when maxReplicas is less than activationScale and minReplicas is 0",
			minReplicas: ptr.To(int32(0)),
			maxReplicas: ptr.To(int32(1)),
			autoscaleConfig: cappv1alpha1.AutoscaleConfig{
				MinReplicasLimit:   10,
				MaxScaleDelay:      100,
				MaxReplicasLimit:   10,
				ActivationScale:    3,
				MaxActivationScale: ptr.To(5),
			},
			activationScale: ptr.To(int32(2)),
			wantErrContains: []string{maxReplicasErrMsg, "activationScale"},
		},
		{
			name:            "rejects activationScale above maxActivationScale when minReplicas is 0",
			minReplicas:     ptr.To(int32(0)),
			activationScale: ptr.To(int32(6)),
			autoscaleConfig: cappv1alpha1.AutoscaleConfig{
				MinReplicasLimit:   10,
				MaxScaleDelay:      100,
				MaxReplicasLimit:   10,
				ActivationScale:    3,
				MaxActivationScale: ptr.To(5),
			},
			wantErrContains: []string{"invalid activationScale 6", "max activation scale 5"},
		},
		{
			name:            "allows activationScale at maxActivationScale when minReplicas is 0",
			minReplicas:     ptr.To(int32(0)),
			activationScale: ptr.To(int32(5)),
			maxReplicas:     ptr.To(int32(5)),
			autoscaleConfig: cappv1alpha1.AutoscaleConfig{
				MinReplicasLimit:   10,
				MaxScaleDelay:      100,
				MaxReplicasLimit:   10,
				ActivationScale:    3,
				MaxActivationScale: ptr.To(5),
			},
		},
		{
			name:            "allows activationScale above maxActivationScale when minReplicas is set",
			minReplicas:     ptr.To(int32(2)),
			activationScale: ptr.To(int32(10)),
			autoscaleConfig: cappv1alpha1.AutoscaleConfig{
				MinReplicasLimit:   10,
				MaxScaleDelay:      100,
				MaxReplicasLimit:   10,
				ActivationScale:    3,
				MaxActivationScale: ptr.To(3),
			},
		},
		{
			name:            "rejects activationScale above cluster activationScale when maxActivationScale is unset",
			activationScale: ptr.To(int32(4)),
			autoscaleConfig: cappv1alpha1.AutoscaleConfig{
				MinReplicasLimit: 10,
				MaxScaleDelay:    100,
				MaxReplicasLimit: 10,
				ActivationScale:  3,
			},
			wantErrContains: []string{"invalid activationScale 4", "max activation scale 3"},
		},
		{
			name:            "allows activationScale of 1",
			activationScale: ptr.To(int32(1)),
			maxReplicas:     ptr.To(int32(1)),
			autoscaleConfig: cappv1alpha1.AutoscaleConfig{
				MinReplicasLimit:   10,
				MaxScaleDelay:      100,
				MaxReplicasLimit:   10,
				ActivationScale:    3,
				MaxActivationScale: ptr.To(5),
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			capp := cappv1alpha1.Capp{
				Spec: cappv1alpha1.CappSpec{
					ScaleSpec: cappv1alpha1.ScaleSpec{
						MinReplicas:       tc.minReplicas,
						MaxReplicas:       tc.maxReplicas,
						ScaleDelaySeconds: tc.scaleDelaySeconds,
						ActivationScale:   tc.activationScale,
					},
				},
			}

			err := validateScaleSpec(capp, tc.autoscaleConfig)
			if len(tc.wantErrContains) == 0 {
				require.NoError(t, err)
				return
			}

			require.Error(t, err)
			for _, s := range tc.wantErrContains {
				assert.Contains(t, err.Error(), s)
			}
		})
	}
}

func TestValidateDomainName(t *testing.T) {
	tests := []struct {
		name            string
		domainName      string
		allowedPatterns []cappv1alpha1.HostnamePattern
		wantErr         bool
		errContains     string
	}{
		{
			name:            "Valid domain matching specific pattern",
			domainName:      exampleHostname,
			allowedPatterns: []cappv1alpha1.HostnamePattern{{Match: allowedHostnamePattern}},
			wantErr:         false,
		},
		{
			name:            "Valid domain matching wild card",
			domainName:      "myapp.any.com",
			allowedPatterns: []cappv1alpha1.HostnamePattern{{Match: `.*`}},
			wantErr:         false,
		},
		{
			name:            "Invalid domain not matching pattern",
			domainName:      nonMatchingHostname,
			allowedPatterns: []cappv1alpha1.HostnamePattern{{Match: allowedHostnamePattern}},
			wantErr:         true,
			errContains:     errMustMatchAllowedPatterns,
		},
		{
			name:            "Empty allowed patterns (deny all)",
			domainName:      exampleHostname,
			allowedPatterns: []cappv1alpha1.HostnamePattern{},
			wantErr:         true,
			errContains:     errMustMatchAllowedPatterns,
		},
		{
			name:            "Multiple patterns, one match",
			domainName:      "myapp.org",
			allowedPatterns: []cappv1alpha1.HostnamePattern{{Match: comPattern}, {Match: orgPattern}},
			wantErr:         false,
		},
		{
			name:            "Multiple patterns, no match",
			domainName:      "myapp.net",
			allowedPatterns: []cappv1alpha1.HostnamePattern{{Match: comPattern}, {Match: orgPattern}},
			wantErr:         true,
			errContains:     errMustMatchAllowedPatterns,
		},
		{
			name:            "Invalid FQDN syntax",
			domainName:      "-invalid-start",
			allowedPatterns: []cappv1alpha1.HostnamePattern{{Match: `.*`}},
			wantErr:         true,
		},
		{
			name:            "Invalid hostname with leading dots rejected as FQDN",
			domainName:      "...aaa.a....",
			allowedPatterns: []cappv1alpha1.HostnamePattern{{Match: `.*`}},
			wantErr:         true,
		},
		{
			name:            "Invalid hostname with underscore rejected as FQDN under wildcard patterns",
			domainName:      "invalid_domain!",
			allowedPatterns: []cappv1alpha1.HostnamePattern{{Match: `.*`}},
			wantErr:         true,
		},
		{
			name:            "Explanation appears in error message",
			domainName:      nonMatchingHostname,
			allowedPatterns: []cappv1alpha1.HostnamePattern{{Match: allowedHostnamePattern, Explanation: "subdomains of example.com only"}},
			wantErr:         true,
			errContains:     "subdomains of example.com only",
		},
		{
			name:            "Raw pattern shown when explanation absent",
			domainName:      nonMatchingHostname,
			allowedPatterns: []cappv1alpha1.HostnamePattern{{Match: allowedHostnamePattern}},
			wantErr:         true,
			errContains:     allowedHostnamePattern,
		},
		{
			name:            "Pattern must match the whole hostname, not a suffix of it",
			domainName:      "myapp.example.com.attacker.net",
			allowedPatterns: []cappv1alpha1.HostnamePattern{{Match: allowedHostnamePattern}},
			wantErr:         true,
			errContains:     errMustMatchAllowedPatterns,
		},
		{
			name:            "Pattern must match the whole hostname, not a prefix of it",
			domainName:      "evil-myapp.org",
			allowedPatterns: []cappv1alpha1.HostnamePattern{{Match: `myapp\.org`}},
			wantErr:         true,
			errContains:     errMustMatchAllowedPatterns,
		},
		{
			name:            "Alternation is anchored as a whole",
			domainName:      "myapp.org.attacker.net",
			allowedPatterns: []cappv1alpha1.HostnamePattern{{Match: `.*\.com|.*\.org`}},
			wantErr:         true,
			errContains:     errMustMatchAllowedPatterns,
		},
		{
			name:            "Alternation matches either branch fully",
			domainName:      "myapp.org",
			allowedPatterns: []cappv1alpha1.HostnamePattern{{Match: `.*\.com|.*\.org`}},
			wantErr:         false,
		},
		{
			name:            "Already anchored pattern still works",
			domainName:      exampleHostname,
			allowedPatterns: []cappv1alpha1.HostnamePattern{{Match: `^.*\.example\.com$`}},
			wantErr:         false,
		},
		{
			name:            "Invalid regex pattern is reported and skipped",
			domainName:      exampleHostname,
			allowedPatterns: []cappv1alpha1.HostnamePattern{{Match: `(`}},
			wantErr:         true,
			errContains:     "allowedHostnamePatterns[0].match",
		},
		{
			name:            "Invalid regex pattern is reported even when a later pattern matches",
			domainName:      exampleHostname,
			allowedPatterns: []cappv1alpha1.HostnamePattern{{Match: `(`}, {Match: allowedHostnamePattern}},
			wantErr:         true,
			errContains:     `invalid pattern "("`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			errs := validateDomainName(tt.domainName, compileHostnamePatterns(tt.allowedPatterns))
			if tt.wantErr {
				assert.NotNil(t, errs)
				if tt.errContains != "" {
					assert.Contains(t, errs.Error(), tt.errContains)
				}
			} else {
				assert.Nil(t, errs)
			}
		})
	}
}

func newCappValidator(t *testing.T, scheme *runtime.Scheme, decoder admission.Decoder, extraObjects ...client.Object) *CappValidator {
	t.Helper()

	objects := append([]client.Object{newCappConfig()}, extraObjects...)
	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objects...).
		Build()

	return &CappValidator{
		Client:  fakeClient,
		Decoder: decoder,
	}
}

func TestValidateRolloutStrategy(t *testing.T) {
	dur := func(d time.Duration) *metav1.Duration { return &metav1.Duration{Duration: d} }
	tests := []struct {
		name     string
		strategy *cappv1alpha1.RolloutStrategy
		wantErr  string
	}{
		{name: "nil strategy"},
		{
			name: "canary",
			strategy: &cappv1alpha1.RolloutStrategy{Stages: []cappv1alpha1.RolloutStage{
				{Percent: 10, Duration: dur(5 * time.Minute)},
				{Percent: 50, Duration: dur(10 * time.Minute)},
				{Percent: 100},
			}},
		},
		{
			name:     "steady split",
			strategy: &cappv1alpha1.RolloutStrategy{Stages: []cappv1alpha1.RolloutStage{{Percent: 50}}},
		},
		{
			name:     "blue-green",
			strategy: &cappv1alpha1.RolloutStrategy{Stages: []cappv1alpha1.RolloutStage{{Percent: 0}}},
		},
		{
			name:     "missing duration on non-final stage",
			strategy: &cappv1alpha1.RolloutStrategy{Stages: []cappv1alpha1.RolloutStage{{Percent: 10}, {Percent: 100}}},
			wantErr:  "stage 0: duration is required on all but the last stage",
		},
		{
			name:     "zero duration on non-final stage",
			strategy: &cappv1alpha1.RolloutStrategy{Stages: []cappv1alpha1.RolloutStage{{Percent: 10, Duration: dur(0)}, {Percent: 100}}},
			wantErr:  "stage 0: duration must be positive",
		},
		{
			name: "negative progressDeadline",
			strategy: &cappv1alpha1.RolloutStrategy{
				Stages:           []cappv1alpha1.RolloutStage{{Percent: 100}},
				ProgressDeadline: dur(-time.Minute),
			},
			wantErr: "progressDeadline must be positive",
		},
		{
			name: "decreasing percents",
			strategy: &cappv1alpha1.RolloutStrategy{Stages: []cappv1alpha1.RolloutStage{
				{Percent: 50, Duration: dur(5 * time.Minute)},
				{Percent: 10, Duration: dur(5 * time.Minute)},
				{Percent: 100},
			}},
			wantErr: "stage 1: percent 10 must be greater than the previous stage's percent 50",
		},
		{
			name: "equal percents",
			strategy: &cappv1alpha1.RolloutStrategy{Stages: []cappv1alpha1.RolloutStage{
				{Percent: 10, Duration: dur(5 * time.Minute)},
				{Percent: 10, Duration: dur(5 * time.Minute)},
				{Percent: 100},
			}},
			wantErr: "stage 1: percent 10 must be greater than the previous stage's percent 10",
		},
		{
			name: "100 before the last stage",
			strategy: &cappv1alpha1.RolloutStrategy{Stages: []cappv1alpha1.RolloutStage{
				{Percent: 100, Duration: dur(5 * time.Minute)},
				{Percent: 50},
			}},
			wantErr: "stage 1: percent 50 must be greater than the previous stage's percent 100",
		},
		{
			name: "duration on a final 100% stage",
			strategy: &cappv1alpha1.RolloutStrategy{Stages: []cappv1alpha1.RolloutStage{
				{Percent: 10, Duration: dur(5 * time.Minute)},
				{Percent: 100, Duration: dur(5 * time.Minute)},
			}},
			wantErr: "stage 1: duration must not be set on the last stage",
		},
		{
			name:     "duration on a final 50% stage",
			strategy: &cappv1alpha1.RolloutStrategy{Stages: []cappv1alpha1.RolloutStage{{Percent: 50, Duration: dur(5 * time.Minute)}}},
			wantErr:  "stage 0: duration must not be set on the last stage",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			capp := cappv1alpha1.Capp{Spec: cappv1alpha1.CappSpec{RouteSpec: cappv1alpha1.RouteSpec{RolloutStrategy: tc.strategy}}}
			err := validateRolloutStrategy(capp)
			if tc.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

func TestValidateImageUpdate(t *testing.T) {
	const (
		repository                      = "registry.example.com/team/app"
		invalidImageUpdateRepositoryMsg = "invalid imageUpdate.repository"
	)
	tag := "stable"
	tests := []struct {
		name   string
		update *cappv1alpha1.ImageUpdateSpec
		image  string
		want   string
	}{
		{name: "exact tag", update: &cappv1alpha1.ImageUpdateSpec{ContainerName: testContainerName, Repository: repository, Tag: &tag}},
		{name: "semver selection", update: &cappv1alpha1.ImageUpdateSpec{ContainerName: testContainerName, Repository: "registry.example.com:5000/team/app", Semver: &cappv1alpha1.ImageUpdateSemver{Range: "^1.0"}}},
		{name: "missing selection", update: &cappv1alpha1.ImageUpdateSpec{ContainerName: testContainerName, Repository: repository}, want: "exactly one of tag or semver"},
		{name: "both selections", update: &cappv1alpha1.ImageUpdateSpec{ContainerName: testContainerName, Repository: repository, Tag: &tag, Semver: &cappv1alpha1.ImageUpdateSemver{Range: "^1.0"}}, want: "exactly one of tag or semver"},
		{name: "invalid semver range", update: &cappv1alpha1.ImageUpdateSpec{ContainerName: testContainerName, Repository: repository, Semver: &cappv1alpha1.ImageUpdateSemver{Range: "invalid"}}, want: "imageUpdate.semver.range"},
		{name: "missing container", update: &cappv1alpha1.ImageUpdateSpec{ContainerName: "missing", Repository: repository, Tag: &tag}, want: "no matching container"},
		{name: "image on tracked container", update: &cappv1alpha1.ImageUpdateSpec{ContainerName: testContainerName, Repository: repository, Tag: &tag}, image: "registry.example.com/team/app:static", want: "must omit image"},
		{name: "implicit registry", update: &cappv1alpha1.ImageUpdateSpec{ContainerName: testContainerName, Repository: "team/app", Tag: &tag}, want: invalidImageUpdateRepositoryMsg},
		{name: "invalid registry port", update: &cappv1alpha1.ImageUpdateSpec{ContainerName: testContainerName, Repository: "registry.example.com:http/team/app", Tag: &tag}, want: invalidImageUpdateRepositoryMsg},
		{name: "tagged repository", update: &cappv1alpha1.ImageUpdateSpec{ContainerName: testContainerName, Repository: "registry.example.com/team/app:stable", Tag: &tag}, want: invalidImageUpdateRepositoryMsg},
		{name: "digest repository", update: &cappv1alpha1.ImageUpdateSpec{ContainerName: testContainerName, Repository: "registry.example.com/team/app@sha256:abc", Tag: &tag}, want: invalidImageUpdateRepositoryMsg},
		{name: "invalid tag", update: &cappv1alpha1.ImageUpdateSpec{ContainerName: testContainerName, Repository: repository, Tag: ptr.To("bad/tag")}, want: "valid OCI tag"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			capp := newCapp("")
			capp.Spec.ConfigurationSpec.Template.Spec.Containers = []corev1.Container{{Name: testContainerName, Image: tt.image}}
			capp.Spec.ImageUpdate = tt.update

			err := validateImageUpdate(*capp)
			if tt.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestValidateStaticImageMode(t *testing.T) {
	tests := []struct {
		name       string
		containers []corev1.Container
		want       string
	}{
		{name: "image on every container", containers: []corev1.Container{{Name: "app", Image: "registry.example.com/team/app:static"}, {Name: "sidecar", Image: "registry.example.com/team/sidecar:static"}}},
		{name: "missing image", containers: []corev1.Container{{Name: "app"}}, want: "image is required when imageUpdate is not configured"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			capp := newCapp("")
			capp.Spec.ConfigurationSpec.Template.Spec.Containers = tt.containers

			err := validateImageUpdate(*capp)
			if tt.want == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestValidateImageUpdateRequiresStaticImageForOtherContainers(t *testing.T) {
	tag := "stable"
	capp := newCapp("")
	capp.Spec.ConfigurationSpec.Template.Spec.Containers = []corev1.Container{{Name: testContainerName}, {Name: "sidecar"}}
	capp.Spec.ImageUpdate = &cappv1alpha1.ImageUpdateSpec{ContainerName: testContainerName, Repository: "registry.example.com/team/app", Tag: &tag}

	require.ErrorContains(t, validateImageUpdate(*capp), "image is required when imageUpdate targets")
}

func TestValidateRolloutAnnotation(t *testing.T) {
	tests := []struct {
		name       string
		annotation *string
		wantErr    bool
	}{
		{name: "no annotation"},
		{name: "promote with revision", annotation: ptr.To("promote:r2")},
		{name: "abort with revision", annotation: ptr.To("abort:r2")},
		{name: "retry with revision", annotation: ptr.To("retry:r2")},
		{name: "bare retry", annotation: ptr.To("retry"), wantErr: true},
		{name: "empty retry revision", annotation: ptr.To("retry:"), wantErr: true},
		{name: "bare promote", annotation: ptr.To("promote"), wantErr: true},
		{name: "bare abort", annotation: ptr.To("abort"), wantErr: true},
		{name: "empty revision", annotation: ptr.To("promote:"), wantErr: true},
		{name: "empty value", annotation: ptr.To(""), wantErr: true},
		{name: "unknown action", annotation: ptr.To("promot:r2"), wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			capp := cappv1alpha1.Capp{}
			if tc.annotation != nil {
				capp.Annotations = map[string]string{cappmeta.RolloutAnnotationKey: *tc.annotation}
			}
			err := validateRolloutAnnotation(capp)
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), cappmeta.RolloutAnnotationKey)
				return
			}
			assert.NoError(t, err)
		})
	}
}
