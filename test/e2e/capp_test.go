package e2e

import (
	"context"
	"fmt"

	"github.com/dana-team/container-app-operator/test/e2e/consts"
	"github.com/dana-team/container-app-operator/test/e2e/mocks"
	"github.com/dana-team/container-app-operator/test/e2e/utils"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/client-go/util/retry"
	"k8s.io/utils/ptr"
	"knative.dev/serving/pkg/apis/autoscaling"
	knativev1 "knative.dev/serving/pkg/apis/serving/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Validate capp creation", func() {
	It("Should default scale metric when unset", func() {
		baseCapp := mocks.CreateBaseCapp()
		By("Creating Capp with no scale metric")
		desiredCapp := utils.CreateCapp(Default, k8sClient, baseCapp)
		Expect(desiredCapp.Spec.ScaleSpec.Metric).ShouldNot(BeNil())
	})

	It("Should succeed all adapter functions", func() {
		baseCapp := mocks.CreateBaseCapp()
		desiredCapp := utils.CreateCapp(Default, k8sClient, baseCapp)

		By("Checks unique creation of Capp")
		assertionCapp := utils.GetCapp(k8sClient, desiredCapp.Name, desiredCapp.Namespace)
		Expect(assertionCapp.Name).ShouldNot(Equal(baseCapp.Name))

		By("Checks if Capp updated successfully")
		err := retry.RetryOnConflict(utils.NewRetryOnConflictBackoff(), func() error {
			assertionCapp := utils.GetCapp(k8sClient, desiredCapp.Name, desiredCapp.Namespace)
			assertionCapp.Spec.ScaleSpec.Metric = consts.RPSScaleMetric

			return utils.UpdateResource(k8sClient, assertionCapp)
		})
		Expect(err).ToNot(HaveOccurred())

		Eventually(func() string {
			assertionCapp = utils.GetCapp(k8sClient, assertionCapp.Name, assertionCapp.Namespace)
			return assertionCapp.Spec.ScaleSpec.Metric
		}, consts.Timeout, consts.Interval).Should(Equal(consts.RPSScaleMetric), "Should fetch capp.")

		By("Checks if deleted successfully")
		utils.DeleteCapp(Default, k8sClient, assertionCapp)
	})

	It("Validate state functionality", func() {
		By("Creating a capp instance")
		testCapp := mocks.CreateBaseCapp()
		createdCapp := utils.CreateCapp(Default, k8sClient, testCapp)

		By("Checking if the capp state is enabled")
		Eventually(func() string {
			capp := utils.GetCapp(k8sClient, createdCapp.Name, createdCapp.Namespace)
			return capp.Status.StateStatus.State
		}, consts.Timeout, consts.Interval).Should(Equal(consts.EnabledState))

		By("Checking if the ksvc was created successfully")
		ksvcObject := mocks.CreateKnativeServiceObject(createdCapp.Name)
		Eventually(func() (bool, error) {
			return utils.ResourceExists(k8sClient, ksvcObject)
		}, consts.Timeout, consts.Interval).Should(BeTrue(), "Should find a resource.")

		By("Checking if the revision is ready")
		revisionName := createdCapp.Name + consts.FirstRevisionSuffix
		checkRevisionReadiness(revisionName)

		By("Updating the capp status to be disabled")
		err := retry.RetryOnConflict(utils.NewRetryOnConflictBackoff(), func() error {
			assertionCapp := utils.GetCapp(k8sClient, createdCapp.Name, createdCapp.Namespace)
			assertionCapp.Spec.State = consts.DisabledState

			return utils.UpdateResource(k8sClient, assertionCapp)
		})
		Expect(err).ToNot(HaveOccurred())

		By("Checking if the capp state is disabled")
		Eventually(func() string {
			capp := utils.GetCapp(k8sClient, createdCapp.Name, createdCapp.Namespace)
			return capp.Status.StateStatus.State
		}, consts.Timeout, consts.Interval).Should(Equal(consts.DisabledState))

		By("Checking if the ksvc and the revision were deleted successfully")
		Eventually(func() (bool, error) {
			return utils.ResourceExists(k8sClient, ksvcObject)
		}, consts.Timeout, consts.Interval).ShouldNot(BeTrue(), "Should not find a resource.")
		Eventually(func() (bool, error) {
			revision := mocks.CreateRevisionObject(revisionName)
			return utils.ResourceExists(k8sClient, revision)
		}, consts.Timeout, consts.Interval).ShouldNot(BeTrue(), "Should not find a resource.")

		By("Updating the capp status to be enabled")
		err = retry.RetryOnConflict(utils.NewRetryOnConflictBackoff(), func() error {
			assertionCapp := utils.GetCapp(k8sClient, createdCapp.Name, createdCapp.Namespace)
			assertionCapp.Spec.State = consts.EnabledState

			return utils.UpdateResource(k8sClient, assertionCapp)
		})
		Expect(err).ToNot(HaveOccurred())

		By("Checking if the ksvc was recreated successfully")
		Eventually(func() (bool, error) {
			return utils.ResourceExists(k8sClient, ksvcObject)
		}, consts.Timeout, consts.Interval).Should(BeTrue(), "Should find a resource.")

		By("Checking if the revision is ready")
		checkRevisionReadiness(revisionName)
	})
	It("Should validate minReplicas defaulting and validation", func() {
		baseCapp := mocks.CreateBaseCapp()
		baseCapp.Name = utils.GenerateCappName()

		By("Creating Capp with no minReplicas (should stay unset)")
		createdCapp := utils.CreateCapp(Default, k8sClient, baseCapp)
		Eventually(func() *int32 {
			capp := utils.GetCapp(k8sClient, createdCapp.Name, createdCapp.Namespace)
			return capp.Spec.ScaleSpec.MinReplicas
		}, consts.Timeout, consts.Interval).Should(BeNil())

		By("Verifying KSVC uses the CappConfig's activationScale when minReplicas is unset")
		cappConfig := utils.GetCappConfig(k8sClient, consts.CappConfigName, consts.ControllerNS)
		Eventually(func() bool {
			ksvc := &knativev1.Service{}
			utils.GetResource(k8sClient, ksvc, createdCapp.Name, createdCapp.Namespace)
			_, hasMinScale := ksvc.Spec.Template.Annotations[autoscaling.MinScaleAnnotationKey]
			activationScale := ksvc.Spec.Template.Annotations[autoscaling.ActivationScaleKey]
			return !hasMinScale && activationScale == fmt.Sprintf("%d", cappConfig.Spec.AutoscaleConfig.ActivationScale)
		}, consts.Timeout, consts.Interval).Should(BeTrue())

		By("Updating Capp with valid minReplicas")
		err := retry.RetryOnConflict(utils.NewRetryOnConflictBackoff(), func() error {
			capp := utils.GetCapp(k8sClient, createdCapp.Name, createdCapp.Namespace)
			capp.Spec.ScaleSpec.MinReplicas = ptr.To(int32(3))
			return utils.UpdateResource(k8sClient, capp)
		})
		Expect(err).ToNot(HaveOccurred())

		By("Verifying Capp has minReplicas=3")
		Eventually(func() int32 {
			capp := utils.GetCapp(k8sClient, createdCapp.Name, createdCapp.Namespace)
			return ptr.Deref(capp.Spec.ScaleSpec.MinReplicas, 0)
		}, consts.Timeout, consts.Interval).Should(Equal(int32(3)))

		By("Verifying KSVC annotation for minReplicas=3")
		Eventually(func() string {
			ksvc := &knativev1.Service{}
			utils.GetResource(k8sClient, ksvc, createdCapp.Name, createdCapp.Namespace)
			return ksvc.Spec.Template.Annotations[autoscaling.MinScaleAnnotationKey]
		}, consts.Timeout, consts.Interval).Should(Equal("3"))

		By("Updating Capp with invalid minReplicas (> GlobalMinScale)")

		err = retry.RetryOnConflict(utils.NewRetryOnConflictBackoff(), func() error {
			capp := utils.GetCapp(k8sClient, createdCapp.Name, createdCapp.Namespace)
			capp.Spec.ScaleSpec.MinReplicas = ptr.To(int32(20))
			return utils.UpdateResource(k8sClient, capp)
		})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("must be less than or equal to global min scale"))

		By("Cleaning up")
		utils.DeleteCapp(Default, k8sClient, createdCapp)
	})

	It("Should validate activationScale defaulting, propagation and validation", func() {
		baseCapp := mocks.CreateBaseCapp()
		cappConfig := utils.GetCappConfig(k8sClient, consts.CappConfigName, consts.ControllerNS)
		autoscaleConfig := cappConfig.Spec.AutoscaleConfig

		By("Creating Capp with no activationScale (should stay unset)")
		createdCapp := utils.CreateCapp(Default, k8sClient, baseCapp)
		Eventually(func() *int32 {
			capp := utils.GetCapp(k8sClient, createdCapp.Name, createdCapp.Namespace)
			return capp.Spec.ScaleSpec.ActivationScale
		}, consts.Timeout, consts.Interval).Should(BeNil())

		By("Verifying KSVC activation-scale annotation uses the CappConfig's activationScale")
		Eventually(func() string {
			ksvc := &knativev1.Service{}
			utils.GetResource(k8sClient, ksvc, createdCapp.Name, createdCapp.Namespace)
			return ksvc.Spec.Template.Annotations[autoscaling.ActivationScaleKey]
		}, consts.Timeout, consts.Interval).Should(Equal(fmt.Sprintf("%d", autoscaleConfig.ActivationScale)))

		By("Updating Capp with a custom activationScale")
		err := retry.RetryOnConflict(utils.NewRetryOnConflictBackoff(), func() error {
			capp := utils.GetCapp(k8sClient, createdCapp.Name, createdCapp.Namespace)
			capp.Spec.ScaleSpec.ActivationScale = ptr.To(int32(2))
			return utils.UpdateResource(k8sClient, capp)
		})
		Expect(err).ToNot(HaveOccurred())

		By("Verifying KSVC activation-scale annotation follows the Capp")
		Eventually(func() string {
			ksvc := &knativev1.Service{}
			utils.GetResource(k8sClient, ksvc, createdCapp.Name, createdCapp.Namespace)
			return ksvc.Spec.Template.Annotations[autoscaling.ActivationScaleKey]
		}, consts.Timeout, consts.Interval).Should(Equal("2"))

		By("Updating Capp with minReplicas 0")
		err = retry.RetryOnConflict(utils.NewRetryOnConflictBackoff(), func() error {
			capp := utils.GetCapp(k8sClient, createdCapp.Name, createdCapp.Namespace)
			capp.Spec.ScaleSpec.MinReplicas = ptr.To(int32(0))
			return utils.UpdateResource(k8sClient, capp)
		})
		Expect(err).ToNot(HaveOccurred())

		By("Verifying KSVC keeps activation-scale alongside min-scale 0")
		Eventually(func() bool {
			ksvc := &knativev1.Service{}
			utils.GetResource(k8sClient, ksvc, createdCapp.Name, createdCapp.Namespace)
			annotations := ksvc.Spec.Template.Annotations
			return annotations[autoscaling.MinScaleAnnotationKey] == "0" && annotations[autoscaling.ActivationScaleKey] == "2"
		}, consts.Timeout, consts.Interval).Should(BeTrue())

		By("Updating Capp with maxReplicas below activationScale while minReplicas is 0")
		err = retry.RetryOnConflict(utils.NewRetryOnConflictBackoff(), func() error {
			capp := utils.GetCapp(k8sClient, createdCapp.Name, createdCapp.Namespace)
			capp.Spec.ScaleSpec.MaxReplicas = ptr.To(int32(1))
			return utils.UpdateResource(k8sClient, capp)
		})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("maxReplicas must be greater than or equal to activationScale"))

		By("Updating Capp with activationScale above the CappConfig's maxActivationScale")
		err = retry.RetryOnConflict(utils.NewRetryOnConflictBackoff(), func() error {
			capp := utils.GetCapp(k8sClient, createdCapp.Name, createdCapp.Namespace)
			capp.Spec.ScaleSpec.ActivationScale = ptr.To(int32(autoscaleConfig.GetMaxActivationScale() + 1))
			return utils.UpdateResource(k8sClient, capp)
		})
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("must be less than or equal to global max activation scale"))

		By("Updating Capp with activationScale 1")
		err = retry.RetryOnConflict(utils.NewRetryOnConflictBackoff(), func() error {
			capp := utils.GetCapp(k8sClient, createdCapp.Name, createdCapp.Namespace)
			capp.Spec.ScaleSpec.ActivationScale = ptr.To(int32(1))
			return utils.UpdateResource(k8sClient, capp)
		})
		Expect(err).ToNot(HaveOccurred())

		By("Verifying KSVC has no activation-scale annotation")
		Eventually(func() bool {
			ksvc := &knativev1.Service{}
			utils.GetResource(k8sClient, ksvc, createdCapp.Name, createdCapp.Namespace)
			_, hasActivationScale := ksvc.Spec.Template.Annotations[autoscaling.ActivationScaleKey]
			return hasActivationScale
		}, consts.Timeout, consts.Interval).Should(BeFalse())

		By("Updating Capp with minReplicas set and activationScale above the CappConfig's maxActivationScale")
		err = retry.RetryOnConflict(utils.NewRetryOnConflictBackoff(), func() error {
			capp := utils.GetCapp(k8sClient, createdCapp.Name, createdCapp.Namespace)
			capp.Spec.ScaleSpec.MinReplicas = ptr.To(int32(1))
			capp.Spec.ScaleSpec.ActivationScale = ptr.To(int32(autoscaleConfig.GetMaxActivationScale() + 1))
			return utils.UpdateResource(k8sClient, capp)
		})
		Expect(err).ToNot(HaveOccurred())

		By("Cleaning up")
		utils.DeleteCapp(Default, k8sClient, createdCapp)
	})

	It("Should reject a CappConfig with an invalid maxActivationScale", func() {
		By("Setting maxActivationScale below activationScale (dry-run)")
		cappConfig := utils.GetCappConfig(k8sClient, consts.CappConfigName, consts.ControllerNS)
		cappConfig.Spec.AutoscaleConfig.MaxActivationScale = ptr.To(cappConfig.Spec.AutoscaleConfig.ActivationScale - 1)
		err := k8sClient.Update(context.Background(), cappConfig, client.DryRunAll)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("maxActivationScale must be greater than or equal to activationScale"))

		By("Setting maxActivationScale above maxReplicasLimit (dry-run)")
		cappConfig = utils.GetCappConfig(k8sClient, consts.CappConfigName, consts.ControllerNS)
		cappConfig.Spec.AutoscaleConfig.MaxActivationScale = ptr.To(cappConfig.Spec.AutoscaleConfig.MaxReplicasLimit + 1)
		err = k8sClient.Update(context.Background(), cappConfig, client.DryRunAll)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("maxActivationScale must be less than or equal to maxReplicasLimit"))
	})
})
