package e2e

import (
	"context"
	"fmt"
	"os/exec"
	"path"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	olsv1alpha1 "github.com/openshift/lightspeed-operator/api/v1alpha1"
	"github.com/openshift/lightspeed-operator/internal/controller/utils"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// Test Design Notes:
// - Uses Ordered to ensure serial execution (critical for test isolation)
// - All tests share a single cluster-scoped OLSConfig CR
// - Uses DeleteAndWait in AfterAll to prevent resource pollution between test suites
// - Tests verify operator reconciliation behavior by modifying the CR and checking results
var _ = Describe("Reconciliation From OLSConfig CR", Ordered, func() {
	var cr *olsv1alpha1.OLSConfig
	var err error
	var client *Client
	var originalDefaultModel string

	BeforeAll(func() {
		client, err = GetClient(nil)
		Expect(err).NotTo(HaveOccurred())

		// Try to delete any existing CR first (idempotent cleanup from previous failed runs)
		existingCR := &olsv1alpha1.OLSConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name: "cluster",
			},
		}
		_ = client.DeleteAndWait(existingCR, 3*time.Minute) // Ignore error if doesn't exist

		By("Creating a OLSConfig CR")
		cr, err = generateOLSConfig()
		Expect(err).NotTo(HaveOccurred())
		originalDefaultModel = cr.Spec.OLSConfig.DefaultModel
		err = client.Create(cr)
		Expect(err).NotTo(HaveOccurred())
	})

	AfterAll(func() {
		client, err = GetClient(nil)
		Expect(err).NotTo(HaveOccurred())
		err = mustGather("reconciliation_test")
		Expect(err).NotTo(HaveOccurred())
		By("Ensuring operator is ready before CR deletion")
		operatorDeployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      OperatorDeploymentName,
				Namespace: OLSNameSpace,
			},
		}
		err = client.WaitForDeploymentRollout(operatorDeployment)
		Expect(err).NotTo(HaveOccurred())
		By("Deleting the OLSConfig CR and waiting for cleanup")
		Expect(cr).NotTo(BeNil())
		err = client.DeleteAndWait(cr, 3*time.Minute)
		Expect(err).NotTo(HaveOccurred())

	})

	It("should setup application server", func() {

		By("make application server deployment running")
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      AppServerDeploymentName,
				Namespace: OLSNameSpace,
			},
		}
		// The first RHOKP image pull can take several minutes on a fresh cluster.
		err = client.WaitForDeploymentRolloutWithTimeout(deployment, 15*time.Minute)
		Expect(err).NotTo(HaveOccurred())

		By("writing and removing a scratch file as the OLS container user")
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		output, execErr := exec.CommandContext(ctx, "oc", "--kubeconfig", client.kubeconfigPath, //nolint:gosec // test helper: oc exec
			"-n", OLSNameSpace, "exec", "deployment/"+AppServerDeploymentName,
			"-c", utils.OLSAppServerContainerName, "--", "sh", "-ec",
			`f=$(mktemp /app-root/ols-scratch/probe.XXXXXX); trap 'rm -f "$f"' EXIT; printf '%s' scratch > "$f"; test "$(cat "$f")" = scratch; rm "$f"; test ! -e "$f"`,
		).CombinedOutput()
		Expect(execErr).NotTo(HaveOccurred(), "%s", output)

		By("exposing its HTTPS port in a service")
		service := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      AppServerServiceName,
				Namespace: OLSNameSpace,
			},
		}
		err = client.WaitForServiceCreated(service)
		Expect(err).NotTo(HaveOccurred())
		Expect(service.Spec.Ports).To(ContainElement(corev1.ServicePort{
			Name:       "https",
			Protocol:   corev1.ProtocolTCP,
			Port:       AppServerServiceHTTPSPort,
			TargetPort: intstr.FromString("https"),
		}))

	})

	It("should setup console plugin", func() {

		By("make console plugin deployment running")
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      ConsolePluginDeploymentName,
				Namespace: OLSNameSpace,
			},
		}
		err = client.WaitForDeploymentRollout(deployment)
		Expect(err).NotTo(HaveOccurred())

		By("exposing its HTTPS port in a service")
		service := &corev1.Service{
			ObjectMeta: metav1.ObjectMeta{
				Name:      ConsolePluginServiceName,
				Namespace: OLSNameSpace,
			},
		}
		err = client.WaitForServiceCreated(service)
		Expect(err).NotTo(HaveOccurred())
		Expect(service.Spec.Ports).To(ContainElement(corev1.ServicePort{
			Name:       "https",
			Protocol:   corev1.ProtocolTCP,
			Port:       OLSConsolePluginServiceHTTPSPort,
			TargetPort: intstr.FromString("https"),
		}))
	})

	It("should setup a cache", func() {
		// todo: implement this test after replacing redis with other solution
	})

	It("should reconcile app deployment after changing deployment settings", func() {

		By("get current deployment replicas to determine new value")
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      AppServerDeploymentName,
				Namespace: OLSNameSpace,
			},
		}
		err = client.Get(deployment)
		Expect(err).NotTo(HaveOccurred())

		// Increment from current deployment value
		newReplicas := *deployment.Spec.Replicas + 1

		By("update the replica number in the OLSConfig CR")
		err = client.Update(cr, func(obj ctrlclient.Object) error {
			olsConfig := obj.(*olsv1alpha1.OLSConfig)
			olsConfig.Spec.OLSConfig.DeploymentConfig.APIContainer.Replicas = &newReplicas
			return nil
		})
		Expect(err).NotTo(HaveOccurred())

		By("check the replica number of the deployment that should be updated")
		err = client.WaitForDeploymentCondition(deployment, func(dep *appsv1.Deployment) (bool, error) {
			return *dep.Spec.Replicas == newReplicas, nil
		})
		Expect(err).NotTo(HaveOccurred())
	})

	It("should reconcile app configmap after changing application settings", func() {
		By("fetch the app deployment generation")
		var generation int64
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      AppServerDeploymentName,
				Namespace: OLSNameSpace,
			},
		}
		err := client.Get(deployment)
		Expect(err).NotTo(HaveOccurred())
		generation = deployment.Generation

		By("update LogLevel in the OLSConfig CR")
		err = client.Update(cr, func(obj ctrlclient.Object) error {
			cr := obj.(*olsv1alpha1.OLSConfig)
			if cr.Spec.OLSConfig.LogLevel == olsv1alpha1.LogLevelDebug {
				cr.Spec.OLSConfig.LogLevel = olsv1alpha1.LogLevelInfo
			} else {
				cr.Spec.OLSConfig.LogLevel = olsv1alpha1.LogLevelDebug
			}
			return nil
		})
		Expect(err).NotTo(HaveOccurred())

		configMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      AppServerConfigMapName,
				Namespace: OLSNameSpace,
			},
		}

		By("wait for the app configmap to be updated")
		err = client.WaitForConfigMapContainString(configMap, AppServerConfigMapKey, "app_log_level: "+string(cr.Spec.OLSConfig.LogLevel))
		Expect(err).NotTo(HaveOccurred())

		By("check the app deployment generation that should be inscreased")
		err = client.WaitForDeploymentCondition(deployment, func(dep *appsv1.Deployment) (bool, error) {
			if dep.Generation <= generation {
				return false, fmt.Errorf("current generation %d is inferior to observed generation %d", dep.Generation, generation)
			}
			return true, nil
		})
		Expect(err).NotTo(HaveOccurred())
		generation = deployment.Generation

		By("update models in the OLSConfig CR")
		err = client.Update(cr, func(obj ctrlclient.Object) error {
			cr := obj.(*olsv1alpha1.OLSConfig)
			cr.Spec.OLSConfig.DefaultModel = OpenAIAlternativeModel
			modelExists := false
			for _, m := range cr.Spec.LLMConfig.Providers[0].Models {
				if m.Name == OpenAIAlternativeModel {
					modelExists = true
					break
				}
			}
			if !modelExists {
				cr.Spec.LLMConfig.Providers[0].Models = append(cr.Spec.LLMConfig.Providers[0].Models, olsv1alpha1.ModelSpec{Name: OpenAIAlternativeModel})
			}
			return nil
		})
		Expect(err).NotTo(HaveOccurred())

		By("wait for the app configmap to be updated")
		configMap = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      AppServerConfigMapName,
				Namespace: OLSNameSpace,
			},
		}
		err = client.WaitForConfigMapContainString(configMap, AppServerConfigMapKey, "default_model: "+OpenAIAlternativeModel)
		Expect(err).NotTo(HaveOccurred())

		By("check the app deployment generation that should be inscreased")
		err = client.WaitForDeploymentCondition(deployment, func(dep *appsv1.Deployment) (bool, error) {
			if dep.Generation <= generation {
				return false, fmt.Errorf("current generation %d is inferior to observed generation %d", dep.Generation, generation)
			}
			return true, nil
		})
		Expect(err).NotTo(HaveOccurred())
		generation = deployment.Generation

		By("change LLM token secret reference")
		err = client.Update(cr, func(obj ctrlclient.Object) error {
			cr := obj.(*olsv1alpha1.OLSConfig)
			cr.Spec.LLMConfig.Providers[0].CredentialsSecretRef.Name = LLMTokenSecondSecretName
			return nil
		})
		Expect(err).NotTo(HaveOccurred())

		By("check the app deployment generation that should be inscreased")
		err = client.WaitForDeploymentCondition(deployment, func(dep *appsv1.Deployment) (bool, error) {
			if dep.Generation <= generation {
				return false, fmt.Errorf("current generation %d is inferior to observed generation %d", dep.Generation, generation)
			}
			return true, nil
		})
		Expect(err).NotTo(HaveOccurred())

		By("check the app configmap to contain the new secret volume")
		err = client.WaitForConfigMapContainString(configMap, AppServerConfigMapKey, path.Join("/etc/apikeys", LLMTokenSecondSecretName))
		Expect(err).NotTo(HaveOccurred())

		By("check the deployment to mounted the new secret volume")
		var secretVolumeDefaultMode = int32(420)
		Expect(deployment.Spec.Template.Spec.Volumes).To(ContainElement(corev1.Volume{
			Name: "secret-" + LLMTokenSecondSecretName,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName:  LLMTokenSecondSecretName,
					DefaultMode: &secretVolumeDefaultMode,
				},
			},
		}))

	})

	It("should setup CA cert volumes and app configs after setting additional CA", func() {
		const (
			cmCACert1Name   = "ca-cert-1"
			caCert1FileName = "ca-cert-1.crt"
			caCert2FileName = "ca-cert-2.crt"
		)
		By("create additional CA configmap")
		caCertConfigMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      cmCACert1Name,
				Namespace: OLSNameSpace,
			},
			Data: map[string]string{
				caCert1FileName: TestCACert,
			},
		}
		err = client.Create(caCertConfigMap)
		Expect(err).NotTo(HaveOccurred())
		defer func() {
			err = client.DeleteAndWait(caCertConfigMap, 30*time.Second)
			Expect(err).NotTo(HaveOccurred())
		}()

		By("update additional CA in the OLSConfig CR")
		err = client.Update(cr, func(obj ctrlclient.Object) error {
			cr := obj.(*olsv1alpha1.OLSConfig)
			cr.Spec.OLSConfig.AdditionalCAConfigMapRef = &corev1.LocalObjectReference{
				Name: cmCACert1Name,
			}
			return nil
		})
		Expect(err).NotTo(HaveOccurred())

		defer func() {
			appServerDeployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{
					Name:      AppServerDeploymentName,
					Namespace: OLSNameSpace,
				},
			}
			err = client.Get(appServerDeployment)
			Expect(err).NotTo(HaveOccurred())
			generationBeforeCARemoval := appServerDeployment.Generation
			err = client.Update(cr, func(obj ctrlclient.Object) error {
				config := obj.(*olsv1alpha1.OLSConfig)
				config.Spec.OLSConfig.AdditionalCAConfigMapRef = nil
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
			// Wait for the cleanup's generation bump so the next spec cannot
			// mistake it for its own CR change. Do not wait for rollout
			// readiness: app server readiness depends on the external LLM and
			// is not part of this spec's contract.
			err = client.WaitForDeploymentNextGeneration(appServerDeployment, generationBeforeCARemoval)
			Expect(err).NotTo(HaveOccurred())
		}()

		By("check the OLS configmap to contain the additional CA cert")
		olsConfigMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      AppServerConfigMapName,
				Namespace: OLSNameSpace,
			},
		}
		err = client.WaitForConfigMapContainString(olsConfigMap, AppServerConfigMapKey, "/etc/certs/ols-user-ca/"+caCert1FileName)
		Expect(err).NotTo(HaveOccurred())
		err = client.WaitForConfigMapContainString(olsConfigMap, AppServerConfigMapKey, "certificate_directory: /etc/certs/cert-bundle")
		Expect(err).NotTo(HaveOccurred())

		By("check the app deployment to mount the additional CA cert configmap")
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      AppServerDeploymentName,
				Namespace: OLSNameSpace,
			},
		}
		volumeDefaultMode := int32(420)
		err = client.WaitForDeploymentCondition(deployment, func(dep *appsv1.Deployment) (bool, error) {
			var certVolumeExist, certBundleVolumeExist, certVolumeMountExist, certBundleVolumeMountExist bool
			for _, volume := range dep.Spec.Template.Spec.Volumes {
				if apiequality.Semantic.DeepEqual(volume, corev1.Volume{
					Name: AdditionalCAVolumeName,
					VolumeSource: corev1.VolumeSource{
						ConfigMap: &corev1.ConfigMapVolumeSource{
							LocalObjectReference: corev1.LocalObjectReference{
								Name: cmCACert1Name,
							},
							DefaultMode: &volumeDefaultMode,
						},
					},
				}) {
					certVolumeExist = true
				}
				if apiequality.Semantic.DeepEqual(volume, corev1.Volume{
					Name: CertBundleVolumeName,
					VolumeSource: corev1.VolumeSource{
						EmptyDir: &corev1.EmptyDirVolumeSource{},
					},
				}) {
					certBundleVolumeExist = true
				}

			}
			for _, volumeMount := range dep.Spec.Template.Spec.Containers[0].VolumeMounts {
				if apiequality.Semantic.DeepEqual(volumeMount, corev1.VolumeMount{
					Name:      AdditionalCAVolumeName,
					MountPath: path.Join(OLSAppCertsMountRoot, UserCACertDir),
					ReadOnly:  true,
				}) {
					certVolumeMountExist = true
				}
				if apiequality.Semantic.DeepEqual(volumeMount, corev1.VolumeMount{
					Name:      CertBundleVolumeName,
					MountPath: path.Join(OLSAppCertsMountRoot, CertBundleDir),
					ReadOnly:  false,
				}) {
					certBundleVolumeMountExist = true
				}
			}

			return certVolumeExist && certBundleVolumeExist && certVolumeMountExist && certBundleVolumeMountExist, nil
		})
		Expect(err).NotTo(HaveOccurred())
		generationBeforeSecondCert := deployment.Generation

		By("check the app deployment and OLS config adapted to modified CA cert configmap")
		err = client.Update(caCertConfigMap, func(obj ctrlclient.Object) error {
			cm := obj.(*corev1.ConfigMap)
			cm.Data[caCert2FileName] = TestCACert
			return nil
		})
		Expect(err).NotTo(HaveOccurred())
		err = client.WaitForConfigMapContainString(olsConfigMap, AppServerConfigMapKey, "/etc/certs/ols-user-ca/"+caCert2FileName)
		Expect(err).NotTo(HaveOccurred())
		err = client.WaitForDeploymentNextGeneration(deployment, generationBeforeSecondCert)
		Expect(err).NotTo(HaveOccurred())

	})

	It("should remove LLM secret annotation and propagate config when credentialHotReload is enabled", func() {
		llmSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      LLMTokenSecondSecretName,
				Namespace: OLSNameSpace,
			},
		}

		By("verify the LLM secret is annotated before enabling hot-reload")
		Eventually(func() bool {
			if err := client.Get(llmSecret); err != nil {
				return false
			}
			_, exists := llmSecret.Annotations[utils.WatcherAnnotationKey]
			return exists
		}, 30*time.Second, 2*time.Second).Should(BeTrue())

		By("capture deployment generation before enabling hot-reload")
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      AppServerDeploymentName,
				Namespace: OLSNameSpace,
			},
		}
		err = client.Get(deployment)
		Expect(err).NotTo(HaveOccurred())
		genBeforeHotReload := deployment.Generation

		By("enable credentialHotReload on the CR")
		err = client.Update(cr, func(obj ctrlclient.Object) error {
			config := obj.(*olsv1alpha1.OLSConfig)
			hotReload := true
			config.Spec.OLSConfig.CredentialHotReload = &hotReload
			// Defensive: clear any additional CA ref an earlier spec may have left.
			config.Spec.OLSConfig.AdditionalCAConfigMapRef = nil
			return nil
		})
		Expect(err).NotTo(HaveOccurred())

		By("verify the LLM secret annotation is removed")
		Eventually(func() bool {
			if err := client.Get(llmSecret); err != nil {
				return false
			}
			_, exists := llmSecret.Annotations[utils.WatcherAnnotationKey]
			return !exists
		}, 30*time.Second, 2*time.Second).Should(BeTrue())

		By("verify the olsconfig ConfigMap contains credential_hot_reload: true")
		configMap := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      AppServerConfigMapName,
				Namespace: OLSNameSpace,
			},
		}
		err = client.WaitForConfigMapContainString(configMap, AppServerConfigMapKey, "credential_hot_reload: true")
		Expect(err).NotTo(HaveOccurred())

		By("wait for deployment controller to process the config change (no full rollout needed)")
		err = client.WaitForDeploymentNextGeneration(deployment, genBeforeHotReload)
		Expect(err).NotTo(HaveOccurred())
		generationBeforeSecretUpdate := deployment.Generation

		By("update LLM secret data while hot-reload is enabled")
		err = client.Update(llmSecret, func(obj ctrlclient.Object) error {
			secret := obj.(*corev1.Secret)
			if secret.Data == nil {
				secret.Data = make(map[string][]byte)
			}
			secret.Data[LLMApiTokenFileName] = []byte("rotated-token-hot-reload") // #nosec G101
			return nil
		})
		Expect(err).NotTo(HaveOccurred())

		By("verify app-server is NOT restarted (generation stays the same)")
		Consistently(func() int64 {
			err := client.Get(deployment)
			if err != nil {
				return -1
			}
			return deployment.Generation
		}, 30*time.Second, 5*time.Second).Should(Equal(generationBeforeSecretUpdate))

		By("disable credentialHotReload to restore default behavior")
		err = client.Update(cr, func(obj ctrlclient.Object) error {
			config := obj.(*olsv1alpha1.OLSConfig)
			config.Spec.OLSConfig.CredentialHotReload = nil
			return nil
		})
		Expect(err).NotTo(HaveOccurred())

		By("verify the LLM secret annotation is restored")
		Eventually(func() bool {
			if err := client.Get(llmSecret); err != nil {
				return false
			}
			_, exists := llmSecret.Annotations[utils.WatcherAnnotationKey]
			return exists
		}, 30*time.Second, 2*time.Second).Should(BeTrue())

		By("wait for deployment controller to process the config change (no full rollout needed)")
		err = client.WaitForDeploymentNextGeneration(deployment, generationBeforeSecretUpdate)
		Expect(err).NotTo(HaveOccurred())
		generationAfterRestore := deployment.Generation

		By("update LLM secret data with hot-reload disabled")
		err = client.Update(llmSecret, func(obj ctrlclient.Object) error {
			secret := obj.(*corev1.Secret)
			if secret.Data == nil {
				secret.Data = make(map[string][]byte)
			}
			secret.Data[LLMApiTokenFileName] = []byte("rotated-token-restart") // #nosec G101
			return nil
		})
		Expect(err).NotTo(HaveOccurred())

		By("verify app-server IS restarted (generation increases)")
		Eventually(func() bool {
			err := client.Get(deployment)
			if err != nil {
				return false
			}
			return deployment.Generation > generationAfterRestore
		}, 60*time.Second, 5*time.Second).Should(BeTrue())
	})

	It("should mark OLSConfig NotReady when a referenced credential secret is deleted and Ready again after recreate", func() {
		const credentialSecretName = LLMTokenFirstSecretName
		deployment := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      AppServerDeploymentName,
				Namespace: OLSNameSpace,
			},
		}

		By("capturing the app-server deployment generation")
		err := client.Get(deployment)
		Expect(err).NotTo(HaveOccurred())
		generationBeforeUpdate := deployment.Generation

		By("pointing the CR at the first LLM credential secret")
		err = client.Update(cr, func(obj ctrlclient.Object) error {
			olsConfig := obj.(*olsv1alpha1.OLSConfig)
			olsConfig.Spec.LLMConfig.Providers[0].CredentialsSecretRef.Name = credentialSecretName
			olsConfig.Spec.OLSConfig.DefaultModel = originalDefaultModel
			return nil
		})
		Expect(err).NotTo(HaveOccurred())

		By("waiting for the app-server deployment rollout")
		err = client.WaitForDeploymentNextGeneration(deployment, generationBeforeUpdate)
		Expect(err).NotTo(HaveOccurred())
		err = client.WaitForDeploymentRollout(deployment)
		Expect(err).NotTo(HaveOccurred())

		By("waiting for OLSConfig to be Ready")
		err = client.WaitForOLSConfigOverallStatus(OLSCRName, olsv1alpha1.OverallStatusReady)
		Expect(err).NotTo(HaveOccurred())

		olsConfig := &olsv1alpha1.OLSConfig{
			ObjectMeta: metav1.ObjectMeta{Name: OLSCRName},
		}
		err = client.Get(olsConfig)
		Expect(err).NotTo(HaveOccurred())
		apiReadyBefore := apimeta.FindStatusCondition(olsConfig.Status.Conditions, "ApiReady")
		Expect(apiReadyBefore).NotTo(BeNil())
		Expect(apiReadyBefore.Status).To(Equal(metav1.ConditionTrue))

		credentialSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      credentialSecretName,
				Namespace: OLSNameSpace,
			},
		}
		err = client.Get(credentialSecret)
		Expect(err).NotTo(HaveOccurred())
		savedSecretData := make(map[string][]byte, len(credentialSecret.Data))
		for key, value := range credentialSecret.Data {
			savedSecretData[key] = append([]byte(nil), value...)
		}
		DeferCleanup(func() {
			currentSecret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      credentialSecretName,
					Namespace: OLSNameSpace,
				},
			}
			if err := client.Get(currentSecret); err == nil {
				return
			} else if !k8serrors.IsNotFound(err) {
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(client.Create(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      credentialSecretName,
					Namespace: OLSNameSpace,
				},
				Type: corev1.SecretTypeOpaque,
				Data: savedSecretData,
			})).To(Succeed())
		})

		By("deleting the referenced credential secret")
		err = client.Delete(credentialSecret)
		Expect(err).NotTo(HaveOccurred())

		By("waiting for OLSConfig to become NotReady")
		err = client.WaitForOLSConfigOverallStatus(OLSCRName, olsv1alpha1.OverallStatusNotReady)
		Expect(err).NotTo(HaveOccurred())

		err = client.Get(olsConfig)
		Expect(err).NotTo(HaveOccurred())
		reconcileCond := apimeta.FindStatusCondition(olsConfig.Status.Conditions, "ResourceReconciliation")
		Expect(reconcileCond).NotTo(BeNil())
		Expect(reconcileCond.Status).To(Equal(metav1.ConditionFalse))
		Expect(reconcileCond.Reason).To(Equal("Failed"))
		apiReadyAfter := apimeta.FindStatusCondition(olsConfig.Status.Conditions, "ApiReady")
		Expect(apiReadyAfter).NotTo(BeNil())
		Expect(apiReadyAfter.Status).To(Equal(metav1.ConditionTrue))

		By("recreating the credential secret")
		secret, err := generateLLMTokenSecret(credentialSecretName)
		Expect(err).NotTo(HaveOccurred())
		err = client.Create(secret)
		Expect(err).NotTo(HaveOccurred())

		By("waiting for OLSConfig to return to Ready")
		err = client.WaitForOLSConfigOverallStatus(OLSCRName, olsv1alpha1.OverallStatusReady)
		Expect(err).NotTo(HaveOccurred())
	})

})
