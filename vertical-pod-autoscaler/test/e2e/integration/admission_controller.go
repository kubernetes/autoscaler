/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package integration

import (
	"context"
	"time"

	ginkgo "github.com/onsi/ginkgo/v2"
	"github.com/onsi/gomega"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/kubernetes/test/e2e/framework"
	podsecurity "k8s.io/pod-security-admission/api"

	"k8s.io/autoscaler/vertical-pod-autoscaler/pkg/utils/status"
	"k8s.io/autoscaler/vertical-pod-autoscaler/test/e2e/utils"
)

// webhookRegistrationTimeout is how long to wait for the admission controller
// to register its webhook. It covers the admission controller's fixed 10s
// registration delay plus some slack.
const webhookRegistrationTimeout = 2 * time.Minute

// podDeletionTimeout is how long to wait for the admission controller pods to
// stop after their deployment is deleted.
const podDeletionTimeout = 2 * time.Minute

var _ = utils.AdmissionControllerE2eDescribe("Flags", func() {
	f := framework.NewDefaultFramework("vertical-pod-autoscaling")
	f.NamespacePodSecurityLevel = podsecurity.LevelBaseline

	var hamsterNamespace string

	ginkgo.BeforeEach(func() {
		hamsterNamespace = f.Namespace.Name
		utils.CreateAdmissionControllerCertsSecret(f, utils.VpaNamespace)
	})

	ginkgo.AfterEach(func() {
		// A test that fails while deploying the admission controller leaves
		// the framework namespace set to utils.VpaNamespace. Restore it so
		// that the framework deletes the test namespace.
		f.Namespace.Name = hamsterNamespace
		foreground := metav1.DeletePropagationForeground
		ignoreNotFound(f.ClientSet.AppsV1().Deployments(utils.VpaNamespace).Delete(context.TODO(), utils.AdmissionControllerDeploymentName, metav1.DeleteOptions{PropagationPolicy: &foreground}))
		// A pod that is still running can register the webhook or renew its
		// status lease again, so remove those only once its pods are gone.
		// Run the deletes even if the wait times out, and report it after.
		podsGoneErr := waitForAdmissionControllerPodsGone(f)
		// No webhook service runs in the integration cluster, so remove the
		// registered webhook to keep it away from other tests.
		ignoreNotFound(f.ClientSet.AdmissionregistrationV1().MutatingWebhookConfigurations().Delete(context.TODO(), utils.AdmissionControllerWebhookConfigName, metav1.DeleteOptions{}))
		ignoreNotFound(f.ClientSet.CoordinationV1().Leases(utils.VpaNamespace).Delete(context.TODO(), status.AdmissionControllerStatusName, metav1.DeleteOptions{}))
		ignoreNotFound(f.ClientSet.CoreV1().Secrets(utils.VpaNamespace).Delete(context.TODO(), utils.AdmissionControllerCertsSecretName, metav1.DeleteOptions{}))
		framework.ExpectNoError(podsGoneErr, "admission controller pods are still running")
	})

	ginkgo.It("starts admission controller with --webhook-labels parameter", func() {
		ginkgo.By("Setting up VPA deployment")
		f.Namespace.Name = utils.VpaNamespace
		vpaDeployment := utils.NewVPAComponentDeployment(f, utils.AdmissionControllerComponentConfig(
			"--webhook-labels=e2e-test:webhook-labels,team:vpa",
		))
		utils.StartDeploymentPods(f, vpaDeployment)
		f.Namespace.Name = hamsterNamespace

		webhookConfig := waitForWebhookConfiguration(f)
		gomega.Expect(webhookConfig.Labels).To(gomega.HaveKeyWithValue("e2e-test", "webhook-labels"))
		gomega.Expect(webhookConfig.Labels).To(gomega.HaveKeyWithValue("team", "vpa"))
	})

	ginkgo.It("starts admission controller with --webhook-timeout-seconds parameter", func() {
		const timeoutSeconds = int32(7)

		ginkgo.By("Setting up VPA deployment")
		f.Namespace.Name = utils.VpaNamespace
		vpaDeployment := utils.NewVPAComponentDeployment(f, utils.AdmissionControllerComponentConfig(
			"--webhook-timeout-seconds=7",
		))
		utils.StartDeploymentPods(f, vpaDeployment)
		f.Namespace.Name = hamsterNamespace

		webhookConfig := waitForWebhookConfiguration(f)
		gomega.Expect(webhookConfig.Webhooks).To(gomega.HaveLen(1))
		gomega.Expect(webhookConfig.Webhooks[0].TimeoutSeconds).NotTo(gomega.BeNil())
		gomega.Expect(*webhookConfig.Webhooks[0].TimeoutSeconds).To(gomega.Equal(timeoutSeconds),
			"webhook timeout should match the --webhook-timeout-seconds flag instead of the 30s default")
	})
})

// waitForWebhookConfiguration waits until the admission controller has
// registered its MutatingWebhookConfiguration and returns it.
func waitForWebhookConfiguration(f *framework.Framework) *admissionregistrationv1.MutatingWebhookConfiguration {
	ginkgo.By("Waiting for the admission controller to register its webhook")
	var webhookConfig *admissionregistrationv1.MutatingWebhookConfiguration
	gomega.Eventually(func() error {
		var err error
		webhookConfig, err = f.ClientSet.AdmissionregistrationV1().MutatingWebhookConfigurations().Get(
			context.TODO(), utils.AdmissionControllerWebhookConfigName, metav1.GetOptions{})
		return err
	}, webhookRegistrationTimeout, 5*time.Second).Should(gomega.Succeed())
	return webhookConfig
}

// waitForAdmissionControllerPodsGone waits until no admission controller pod
// is left in utils.VpaNamespace.
func waitForAdmissionControllerPodsGone(f *framework.Framework) error {
	selector := "app=" + utils.AdmissionControllerDeploymentName
	return wait.PollUntilContextTimeout(context.TODO(), 2*time.Second, podDeletionTimeout, true, func(ctx context.Context) (bool, error) {
		pods, err := f.ClientSet.CoreV1().Pods(utils.VpaNamespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
		if err != nil {
			// Keep polling on a List error until the timeout runs out.
			return false, nil
		}
		return len(pods.Items) == 0, nil
	})
}

// ignoreNotFound fails the test on a cleanup error, except when the object was
// never created because the test failed before creating it.
func ignoreNotFound(err error) {
	if apierrors.IsNotFound(err) {
		return
	}
	framework.ExpectNoError(err)
}
