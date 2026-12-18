package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var _ = Describe("AgenticRun admission policy", Label("AgenticRunAdmission"), func() {
	const (
		policyName = "agentic.openshift.io-agenticrun-creator"
		saName     = "tenant-edit"
	)

	var client *Client
	var testNamespace string

	BeforeEach(func() {
		var err error
		client, err = GetClient(nil)
		Expect(err).NotTo(HaveOccurred())
		testNamespace = fmt.Sprintf("ols-agenticrun-admission-%d", time.Now().UnixNano())

		By("waiting for the AgenticRun creator admission policy")
		Eventually(func() error {
			policy := &unstructured.Unstructured{}
			policy.SetGroupVersionKind(schema.GroupVersionKind{
				Group:   "admissionregistration.k8s.io",
				Version: "v1",
				Kind:    "ValidatingAdmissionPolicy",
			})
			policy.SetName(policyName)
			return client.Get(policy)
		}, client.conditionCheckTimeout, DefaultPollInterval).Should(Succeed())

		Eventually(func() error {
			binding := &unstructured.Unstructured{}
			binding.SetGroupVersionKind(schema.GroupVersionKind{
				Group:   "admissionregistration.k8s.io",
				Version: "v1",
				Kind:    "ValidatingAdmissionPolicyBinding",
			})
			binding.SetName(policyName)
			return client.Get(binding)
		}, client.conditionCheckTimeout, DefaultPollInterval).Should(Succeed())

		By("creating a tenant namespace and edit service account")
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}}
		Expect(client.Create(namespace)).To(Succeed())
		_, err = client.CreateServiceAccount(testNamespace, saName)
		Expect(err).NotTo(HaveOccurred())
		runOc(client, "adm", "policy", "add-role-to-user", "edit", serviceAccountUsername(testNamespace, saName), "-n", testNamespace)
	})

	AfterEach(func() {
		if client == nil || testNamespace == "" {
			return
		}
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}}
		err := client.Delete(namespace)
		if err != nil && !apierrors.IsNotFound(err) {
			Expect(err).NotTo(HaveOccurred())
		}
	})

	It("denies AgenticRun create from a namespace edit service account", func() {
		user := serviceAccountUsername(testNamespace, saName)

		By("verifying RBAC would otherwise allow AgenticRun creation")
		canI := runOc(client, "auth", "can-i", "create", "agenticruns.agentic.openshift.io", "-n", testNamespace, "--as", user)
		Expect(strings.TrimSpace(canI)).To(Equal("yes"))

		manifest := fmt.Sprintf(`apiVersion: agentic.openshift.io/v1alpha1
kind: AgenticRun
metadata:
  name: denied-edit-user
  namespace: %s
spec:
  request: admission policy e2e denial test
  analysis:
    agent: default
`, testNamespace)
		manifestPath := writeTempManifest(manifest)
		defer os.Remove(manifestPath)

		By("verifying admission denies the create request")
		output, err := runOcExpectError(client, "create", "--as", user, "-f", manifestPath)
		Expect(err).To(HaveOccurred())
		Expect(output).To(ContainSubstring("ValidatingAdmissionPolicy '" + policyName + "'"))
		Expect(output).To(ContainSubstring("restricted to the OpenShift Lightspeed alerts adapter service account"))

		By("verifying the denied AgenticRun was not persisted")
		output, err = runOcExpectError(client, "get", "agenticrun", "denied-edit-user", "-n", testNamespace)
		Expect(err).To(HaveOccurred())
		Expect(output).To(ContainSubstring("NotFound"))
	})
})

func serviceAccountUsername(namespace, name string) string {
	return fmt.Sprintf("system:serviceaccount:%s:%s", namespace, name)
}

func writeTempManifest(content string) string {
	file, err := os.CreateTemp("", "agenticrun-admission-*.yaml")
	Expect(err).NotTo(HaveOccurred())
	_, err = file.WriteString(content)
	Expect(err).NotTo(HaveOccurred())
	Expect(file.Close()).To(Succeed())
	return file.Name()
}

func runOc(client *Client, args ...string) string {
	output, err := runOcExpectError(client, args...)
	Expect(err).NotTo(HaveOccurred(), "oc %s failed: %s", strings.Join(args, " "), output)
	return output
}

func runOcExpectError(client *Client, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), DefaultClientTimeout)
	defer cancel()
	fullArgs := append([]string{"--kubeconfig", client.kubeconfigPath}, args...)
	cmd := exec.CommandContext(ctx, "oc", fullArgs...) //nolint:gosec // e2e test helper executes fixed oc commands with test-controlled args.
	output, err := cmd.CombinedOutput()
	return string(output), err
}
