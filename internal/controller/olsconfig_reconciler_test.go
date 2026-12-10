package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	consolev1 "github.com/openshift/api/console/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	olsv1alpha1 "github.com/openshift/lightspeed-operator/api/v1alpha1"
	"github.com/openshift/lightspeed-operator/internal/controller/alertsadapter"
	"github.com/openshift/lightspeed-operator/internal/controller/utils"
)

var _ = Describe("OLSConfig Reconciler Helper Functions", Ordered, func() {
	var (
		reconciler *OLSConfigReconciler
		cr         *olsv1alpha1.OLSConfig
		namespace  string
		ctx        context.Context
	)

	BeforeAll(func() {
		ctx = context.Background()
		namespace = utils.OLSNamespaceDefault
		// Set LOCAL_DEV_MODE to skip ServiceMonitor in tests
		os.Setenv("LOCAL_DEV_MODE", "true")
	})

	AfterAll(func() {
		os.Unsetenv("LOCAL_DEV_MODE")
	})

	BeforeEach(func() {
		ctx = utils.WithAgenticVersion(context.Background(), utils.AgenticVersion{
			State: utils.AgenticGateEnabled, Major: "5", Minor: "0",
		})
		reconciler = &OLSConfigReconciler{
			Client:  k8sClient,
			Options: getDefaultReconcilerOptions(namespace),
			Logger:  logf.Log.WithName("test.reconciler"),
		}

		// Create test secret for LLM credentials
		testSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-secret",
				Namespace: namespace,
			},
			Data: map[string][]byte{
				"apitoken": []byte("test-token"),
			},
		}
		_ = k8sClient.Create(ctx, testSecret)

		cr = &olsv1alpha1.OLSConfig{
			ObjectMeta: metav1.ObjectMeta{
				Name: utils.OLSConfigName,
			},
			Spec: olsv1alpha1.OLSConfigSpec{
				LLMConfig: olsv1alpha1.LLMSpec{
					Providers: []olsv1alpha1.ProviderSpec{
						{
							Name: "test-provider",
							Type: "openai",
							Models: []olsv1alpha1.ModelSpec{
								{Name: "test-model"},
							},
							CredentialsSecretRef: corev1.LocalObjectReference{
								Name: "test-secret",
							},
						},
					},
				},
				OLSConfig: olsv1alpha1.OLSSpec{
					DefaultProvider: "test-provider",
					DefaultModel:    "test-model",
				},
			},
		}
	})

	AfterEach(func() {
		// Cleanup CR
		cleanupOLSConfig(ctx, cr)

		// Cleanup test secret
		testSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "test-secret",
				Namespace: namespace,
			},
		}
		_ = k8sClient.Delete(ctx, testSecret)
	})

	Describe("default provider and model admission validation", func() {
		DescribeTable("rejects defaults that are not configured", func(defaultProvider, defaultModel string) {
			cr.Spec.OLSConfig.DefaultProvider = defaultProvider
			cr.Spec.OLSConfig.DefaultModel = defaultModel

			err := k8sClient.Create(ctx, cr)
			Expect(apierrors.IsInvalid(err)).To(BeTrue(),
				"expected admission to reject provider=%q model=%q, got %v", defaultProvider, defaultModel, err)
		},
			Entry("unknown provider", "missing-provider", "test-model"),
			Entry("unknown model", "test-provider", "missing-model"),
		)
	})

	It("allows an empty provider configuration with empty defaults", func() {
		cr.Spec.LLMConfig.Providers = []olsv1alpha1.ProviderSpec{}
		cr.Spec.OLSConfig.DefaultProvider = ""
		cr.Spec.OLSConfig.DefaultModel = ""

		Expect(k8sClient.Create(ctx, cr)).To(Succeed())
	})

	It("rejects duplicate provider names", func() {
		cr.Spec.LLMConfig.Providers = append(cr.Spec.LLMConfig.Providers, cr.Spec.LLMConfig.Providers[0])

		err := k8sClient.Create(ctx, cr)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected duplicate provider names to be rejected, got %v", err)
	})

	It("rejects empty provider and model names", func() {
		cr.Spec.LLMConfig.Providers[0].Name = ""
		cr.Spec.LLMConfig.Providers[0].Models[0].Name = ""
		cr.Spec.OLSConfig.DefaultProvider = ""
		cr.Spec.OLSConfig.DefaultModel = ""

		err := k8sClient.Create(ctx, cr)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected empty provider and model names to be rejected, got %v", err)
	})

	It("rejects provider and model names longer than 253 characters", func() {
		cr.Spec.LLMConfig.Providers[0].Name = strings.Repeat("p", 254)
		cr.Spec.LLMConfig.Providers[0].Models[0].Name = strings.Repeat("m", 254)

		err := k8sClient.Create(ctx, cr)
		Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected long provider and model names to be rejected, got %v", err)
	})

	Describe("tool-output redaction CRD defaulting", func() {
		It("defaults an omitted value to true when persisted", func() {
			Expect(cr.Spec.OLSConfig.ToolOutputRedaction).To(BeNil())
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			stored := &olsv1alpha1.OLSConfig{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cr.Name}, stored)).To(Succeed())
			Expect(stored.Spec.OLSConfig.ToolOutputRedaction).NotTo(BeNil())
			Expect(*stored.Spec.OLSConfig.ToolOutputRedaction).To(BeTrue())
		})

		It("preserves an explicit false value when persisted", func() {
			cr.Spec.OLSConfig.ToolOutputRedaction = utils.BoolPtr(false)
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			stored := &olsv1alpha1.OLSConfig{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cr.Name}, stored)).To(Succeed())
			Expect(stored.Spec.OLSConfig.ToolOutputRedaction).NotTo(BeNil())
			Expect(*stored.Spec.OLSConfig.ToolOutputRedaction).To(BeFalse())
		})
	})

	DescribeTable("validates MCP metrics URL overrides at admission", func(prometheusURL, alertmanagerURL string, accepted bool) {
		cr.Spec.OLSConfig.MCPKubeServerConfig = &olsv1alpha1.MCPKubeServerConfiguration{
			PrometheusURL:   prometheusURL,
			AlertmanagerURL: alertmanagerURL,
		}
		err := k8sClient.Create(ctx, cr)
		if accepted {
			Expect(err).NotTo(HaveOccurred())
		} else {
			Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected admission to reject the URL, got %v", err)
		}
	},
		Entry("accepts HTTPS overrides", "https://thanos.example:9091/query", "https://alerts.example:9094", true),
		Entry("rejects HTTP for Prometheus", "http://thanos.example", "", false),
		Entry("rejects uppercase HTTPS for Prometheus", "HTTPS://thanos.example", "", false),
		Entry("rejects a space for Prometheus", "https://thanos.example/a b", "", false),
		Entry("rejects a quote for Prometheus", `https://thanos.example/a"b`, "", false),
		Entry("rejects a backslash for Prometheus", `https://thanos.example/a\b`, "", false),
		Entry("rejects HTTP for Alertmanager", "", "http://alerts.example", false),
		Entry("rejects uppercase HTTPS for Alertmanager", "", "HTTPS://alerts.example", false),
		Entry("rejects a space for Alertmanager", "", "https://alerts.example/a b", false),
		Entry("rejects a quote for Alertmanager", "", `https://alerts.example/a"b`, false),
		Entry("rejects a backslash for Alertmanager", "", `https://alerts.example/a\b`, false),
	)

	Describe("terminalTTL admission validation", func() {
		DescribeTable("accepts only positive whole days", func(days int32, accepted bool) {
			cr.Spec.AgenticOLS = &olsv1alpha1.AgenticOLSSpec{TerminalTTL: &days}
			err := k8sClient.Create(ctx, cr)
			if accepted {
				Expect(err).NotTo(HaveOccurred())
				stored := &olsv1alpha1.OLSConfig{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cr.Name}, stored)).To(Succeed())
				Expect(stored.Spec.AgenticOLS.TerminalTTL).NotTo(BeNil())
				Expect(*stored.Spec.AgenticOLS.TerminalTTL).To(Equal(days))
			} else {
				Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected admission to reject %d days, got %v", days, err)
			}
		},
			Entry("one day", int32(1), true),
			Entry("multiple days", int32(30), true),
			Entry("zero days", int32(0), false),
			Entry("negative days", int32(-1), false),
		)

		It("allows omission without applying a CRD default", func() {
			cr.Spec.AgenticOLS = &olsv1alpha1.AgenticOLSSpec{}
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			stored := &olsv1alpha1.OLSConfig{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cr.Name}, stored)).To(Succeed())
			Expect(stored.Spec.AgenticOLS.TerminalTTL).To(BeNil())
		})

		It("rejects fractional days", func() {
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			err := k8sClient.Patch(ctx, cr, client.RawPatch(types.MergePatchType,
				[]byte(`{"spec":{"agenticOLS":{"terminalTTL":1.5}}}`)))
			Expect(err).To(HaveOccurred())
			Expect(apierrors.IsInvalid(err) || apierrors.IsBadRequest(err)).To(BeTrue(),
				"expected admission to reject fractional days, got %v", err)
		})
	})

	Describe("model temperature admission validation", func() {
		DescribeTable("accepts non-negative temperatures", func(temperature float64, accepted bool) {
			cr.Spec.LLMConfig.Providers[0].Models[0].Parameters.Temperature = &temperature
			err := k8sClient.Create(ctx, cr)
			if !accepted {
				Expect(apierrors.IsInvalid(err)).To(BeTrue(), "expected admission to reject temperature %v, got %v", temperature, err)
				return
			}
			Expect(err).NotTo(HaveOccurred())
			stored := &olsv1alpha1.OLSConfig{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cr.Name}, stored)).To(Succeed())
			got := stored.Spec.LLMConfig.Providers[0].Models[0].Parameters.Temperature
			Expect(got).NotTo(BeNil())
			Expect(*got).To(Equal(temperature))
		},
			Entry("negative temperature", -0.1, false),
			Entry("explicit zero", 0.0, true),
			Entry("positive temperature", 0.7, true),
		)

		It("leaves temperature unset when omitted", func() {
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())
			stored := &olsv1alpha1.OLSConfig{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cr.Name}, stored)).To(Succeed())
			Expect(stored.Spec.LLMConfig.Providers[0].Models[0].Parameters.Temperature).To(BeNil())
		})
	})

	Describe("getAndValidateCR", func() {
		Context("with valid CR name", func() {
			It("should return CR when it exists", func() {
				err := k8sClient.Create(ctx, cr)
				Expect(err).NotTo(HaveOccurred())

				req := reconcile.Request{
					NamespacedName: types.NamespacedName{Name: utils.OLSConfigName},
				}

				fetchedCR, err := reconciler.getAndValidateCR(ctx, req)
				Expect(err).NotTo(HaveOccurred())
				Expect(fetchedCR).NotTo(BeNil())
				Expect(fetchedCR.Name).To(Equal(utils.OLSConfigName))
			})

			It("should return nil when CR doesn't exist", func() {
				req := reconcile.Request{
					NamespacedName: types.NamespacedName{Name: utils.OLSConfigName},
				}

				fetchedCR, err := reconciler.getAndValidateCR(ctx, req)
				Expect(err).NotTo(HaveOccurred())
				Expect(fetchedCR).To(BeNil())
			})
		})

		Context("with invalid CR name", func() {
			It("should return nil and not fetch CR", func() {
				req := reconcile.Request{
					NamespacedName: types.NamespacedName{Name: "wrong-name"},
				}

				fetchedCR, err := reconciler.getAndValidateCR(ctx, req)
				Expect(err).NotTo(HaveOccurred())
				Expect(fetchedCR).To(BeNil())
			})
		})
	})

	Describe("handleFinalizer", func() {
		var req reconcile.Request

		BeforeEach(func() {
			req = reconcile.Request{
				NamespacedName: types.NamespacedName{Name: utils.OLSConfigName},
			}
		})

		Context("when finalizer is missing", func() {
			It("should add finalizer and return early", func() {
				err := k8sClient.Create(ctx, cr)
				Expect(err).NotTo(HaveOccurred())

				// Fetch latest version
				err = k8sClient.Get(ctx, types.NamespacedName{Name: cr.Name}, cr)
				Expect(err).NotTo(HaveOccurred())

				result, err := reconciler.handleFinalizer(ctx, req, cr)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).NotTo(BeNil(), "should return non-nil to stop reconciliation")

				// Verify finalizer was added
				updatedCR := &olsv1alpha1.OLSConfig{}
				err = k8sClient.Get(ctx, types.NamespacedName{Name: cr.Name}, updatedCR)
				Expect(err).NotTo(HaveOccurred())
				Expect(controllerutil.ContainsFinalizer(updatedCR, utils.OLSConfigFinalizer)).To(BeTrue())
			})
		})

		Context("when finalizer exists and CR not being deleted", func() {
			It("should return nil to continue reconciliation", func() {
				controllerutil.AddFinalizer(cr, utils.OLSConfigFinalizer)
				err := k8sClient.Create(ctx, cr)
				Expect(err).NotTo(HaveOccurred())

				// Fetch latest version
				err = k8sClient.Get(ctx, types.NamespacedName{Name: cr.Name}, cr)
				Expect(err).NotTo(HaveOccurred())

				result, err := reconciler.handleFinalizer(ctx, req, cr)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(BeNil(), "should return nil to continue reconciliation")
			})
		})

		Context("when CR is being deleted", func() {
			It("should run cleanup and remove finalizer", func() {
				controllerutil.AddFinalizer(cr, utils.OLSConfigFinalizer)
				err := k8sClient.Create(ctx, cr)
				Expect(err).NotTo(HaveOccurred())

				// Delete CR (sets DeletionTimestamp)
				err = k8sClient.Delete(ctx, cr)
				Expect(err).NotTo(HaveOccurred())

				// Re-fetch to get DeletionTimestamp
				err = k8sClient.Get(ctx, types.NamespacedName{Name: cr.Name}, cr)
				Expect(err).NotTo(HaveOccurred())
				Expect(cr.DeletionTimestamp.IsZero()).To(BeFalse())

				result, err := reconciler.handleFinalizer(ctx, req, cr)
				Expect(err).NotTo(HaveOccurred())
				Expect(result).NotTo(BeNil(), "should return non-nil after cleanup")

				// Verify CR is eventually deleted (finalizer removed)
				Eventually(func() bool {
					err := k8sClient.Get(ctx, types.NamespacedName{Name: cr.Name}, cr)
					return apierrors.IsNotFound(err)
				}, "10s", "100ms").Should(BeTrue())
			})
		})
	})

	Describe("reconcileOperatorResources", func() {
		It("should not return errors", func() {
			err := reconciler.reconcileOperatorResources(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should be idempotent", func() {
			// First call
			err := reconciler.reconcileOperatorResources(ctx)
			Expect(err).NotTo(HaveOccurred())

			// Second call should not error
			err = reconciler.reconcileOperatorResources(ctx)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should skip ServiceMonitor in LOCAL_DEV_MODE", func() {
			os.Setenv("LOCAL_DEV_MODE", "true")
			defer os.Unsetenv("LOCAL_DEV_MODE")

			err := reconciler.reconcileOperatorResources(ctx)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Describe("reconcileIndependentResources", func() {
		BeforeEach(func() {
			err := k8sClient.Create(ctx, cr)
			Expect(err).NotTo(HaveOccurred())
		})

		It("should not panic and returns error or success", func() {
			err := reconciler.reconcileIndependentResources(ctx, cr)
			// May succeed or fail depending on test environment setup
			// The important part is it doesn't panic
			_ = err
		})

		It("preserves adapter cleanup state while pods are still terminating", func() {
			cr.Status.Conditions = []metav1.Condition{{
				Type:               utils.TypeAlertsAdapterReady,
				Status:             metav1.ConditionTrue,
				Reason:             "Ready",
				ObservedGeneration: cr.Generation,
				LastTransitionTime: metav1.Now(),
			}}
			Expect(k8sClient.Status().Update(ctx, cr)).To(Succeed())

			labels := utils.GenerateAlertsAdapterSelectorLabels()
			np := &networkingv1.NetworkPolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:      utils.AlertsAdapterEgressNetworkPolicyName,
					Namespace: namespace,
				},
				Spec: networkingv1.NetworkPolicySpec{
					PodSelector: metav1.LabelSelector{MatchLabels: labels},
					PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
				},
			}
			Expect(k8sClient.Create(ctx, np)).To(Succeed())
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "alerts-adapter-cleanup", Namespace: namespace, Labels: labels},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "adapter", Image: "test"}}},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())

			err := reconciler.reconcileIndependentResources(ctx, cr)
			Expect(errors.Is(err, alertsadapter.ErrAlertsAdapterCleanupPending)).To(BeTrue())

			updatedCR := &olsv1alpha1.OLSConfig{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cr.Name}, updatedCR)).To(Succeed())
			var adapterCondition *metav1.Condition
			for i := range updatedCR.Status.Conditions {
				if updatedCR.Status.Conditions[i].Type == utils.TypeAlertsAdapterReady {
					adapterCondition = &updatedCR.Status.Conditions[i]
					break
				}
			}
			Expect(adapterCondition).NotTo(BeNil())
			Expect(adapterCondition.Reason).To(Equal("CleanupPending"))
			Expect(wasComponentEnabled(updatedCR, utils.TypeAlertsAdapterReady)).To(BeTrue())

			Expect(k8sClient.Delete(ctx, pod)).To(Succeed())
			Expect(k8sClient.Delete(ctx, np)).To(Succeed())
		})
	})

	// reconcileDeploymentsAndStatus is too integration-heavy to test in isolation
	// It's extensively tested via the full reconciliation loop in other test files
	// Unit testing this function would require mocking entire subsystems
	PDescribe("reconcileDeploymentsAndStatus", func() {
		It("integration test - skipped in unit tests", func() {
			// This function is tested via integration/E2E tests
		})
	})

	Describe("agentic component gating", func() {
		var emptyImageReconciler *OLSConfigReconciler

		seedServiceCATLSSecrets := func() {
			for _, name := range []string{
				utils.ConsoleUIServiceCertSecretName,
				utils.OtelCollectorCertsSecretName,
				utils.OpenShiftMCPServerCertsSecretName,
				utils.RHOKPCertsSecretName,
			} {
				secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Data: map[string][]byte{
					"tls.crt": []byte("test-cert"),
					"tls.key": []byte("test-key"),
				}}
				Expect(k8sClient.Create(ctx, secret)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, secret) })
			}
		}

		BeforeEach(func() {
			opts := getDefaultReconcilerOptions(namespace)
			opts.AgenticConsoleUIImage = ""
			opts.AlertsAdapterImage = ""
			emptyImageReconciler = &OLSConfigReconciler{
				Client:    k8sClient,
				APIReader: k8sClient,
				Options:   opts,
				Logger:    logf.Log.WithName("test.reconciler.empty-images"),
			}

			err := k8sClient.Create(ctx, cr)
			Expect(err).NotTo(HaveOccurred())
		})

		Context("when the Version CR is unknown (Phase 1 - resources)", func() {
			It("preserves existing Agentic operands instead of cleaning them up", func() {
				seedSA := &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{
					Name: utils.AgenticConsoleUIServiceAccountName, Namespace: namespace,
				}}
				Expect(k8sClient.Create(ctx, seedSA)).To(Succeed())
				DeferCleanup(func() { _ = k8sClient.Delete(ctx, seedSA) })
				cr.Status.Conditions = []metav1.Condition{{
					Type: utils.TypeAgenticConsolePluginReady, Status: metav1.ConditionTrue,
					Reason: "Available", Message: "Ready", LastTransitionTime: metav1.Now(),
				}}
				Expect(k8sClient.Status().Update(ctx, cr)).To(Succeed())

				unknownCtx := utils.WithAgenticVersion(ctx, utils.AgenticVersion{State: utils.AgenticGateUnknown})
				_ = emptyImageReconciler.reconcileIndependentResources(unknownCtx, cr)

				remaining := &corev1.ServiceAccount{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{
					Name: utils.AgenticConsoleUIServiceAccountName, Namespace: namespace,
				}, remaining)).To(Succeed())

				// A known unsupported OCP 4.x version must also leave a pre-existing
				// Agentic operand untouched; it only prevents introducing new ones.
				disabledCtx := utils.WithAgenticVersion(ctx, utils.AgenticVersion{State: utils.AgenticGateDisabled, Major: "4", Minor: "23"})
				_ = emptyImageReconciler.reconcileIndependentResources(disabledCtx, cr)
				Expect(k8sClient.Get(ctx, types.NamespacedName{
					Name: utils.AgenticConsoleUIServiceAccountName, Namespace: namespace,
				}, remaining)).To(Succeed())
			})
		})

		Context("when AgenticConsoleUIImage is empty (Phase 1 - resources)", func() {
			It("should not create agentic console ServiceAccount", func() {
				_ = emptyImageReconciler.reconcileIndependentResources(ctx, cr)

				sa := &corev1.ServiceAccount{}
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.AgenticConsoleUIServiceAccountName,
					Namespace: namespace,
				}, sa)
				Expect(apierrors.IsNotFound(err)).To(BeTrue(),
					"agentic console ServiceAccount should not exist when image is empty")
			})
		})

		Context("when AlertsAdapterImage is empty (Phase 1 - resources)", func() {
			It("should not create alerts adapter ServiceAccount", func() {
				_ = emptyImageReconciler.reconcileIndependentResources(ctx, cr)

				sa := &corev1.ServiceAccount{}
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.AlertsAdapterServiceAccountName,
					Namespace: namespace,
				}, sa)
				Expect(apierrors.IsNotFound(err)).To(BeTrue(),
					"alerts adapter ServiceAccount should not exist when image is empty")
			})

			It("should not create alerts adapter Role", func() {
				_ = emptyImageReconciler.reconcileIndependentResources(ctx, cr)

				role := &rbacv1.Role{}
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.AlertsAdapterAgenticRunsRoleName,
					Namespace: namespace,
				}, role)
				Expect(apierrors.IsNotFound(err)).To(BeTrue(),
					"alerts adapter Role should not exist when image is empty")
			})
		})

		Context("Phase 2 gating: disabled components should not create deployments and should set Disabled status", func() {
			BeforeEach(func() {
				seedServiceCATLSSecrets()
			})

			It("preserves Agentic conditions and avoids UnsupportedOCPVersion when the gate is Unknown", func() {
				cr.Status.Conditions = []metav1.Condition{
					{Type: utils.TypeAgenticConsolePluginReady, Status: metav1.ConditionFalse, Reason: "Progressing", Message: "existing console status", LastTransitionTime: metav1.Now()},
					{Type: utils.TypeAlertsAdapterReady, Status: metav1.ConditionTrue, Reason: "Available", Message: "existing adapter status", LastTransitionTime: metav1.Now()},
				}
				Expect(k8sClient.Status().Update(ctx, cr)).To(Succeed())

				unknownCtx := utils.WithAgenticVersion(ctx, utils.AgenticVersion{State: utils.AgenticGateUnknown})
				_, _ = emptyImageReconciler.reconcileDeploymentsAndStatus(unknownCtx, cr)

				updatedCR := &olsv1alpha1.OLSConfig{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: cr.Name}, updatedCR)).To(Succeed())
				conditions := map[string]metav1.Condition{}
				for _, condition := range updatedCR.Status.Conditions {
					conditions[condition.Type] = condition
					Expect(condition.Reason).NotTo(Equal("UnsupportedOCPVersion"))
				}
				Expect(conditions[utils.TypeAgenticConsolePluginReady].Reason).To(Equal("Progressing"))
				Expect(conditions[utils.TypeAlertsAdapterReady].Reason).To(Equal("Available"))
			})

			It("should not create agentic console or alerts adapter Deployments and should set Disabled conditions", func() {
				_, _ = emptyImageReconciler.reconcileDeploymentsAndStatus(ctx, cr)

				By("verifying agentic console Deployment is absent")
				dep := &appsv1.Deployment{}
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.AgenticConsoleUIDeploymentName,
					Namespace: namespace,
				}, dep)
				Expect(apierrors.IsNotFound(err)).To(BeTrue(),
					"agentic console Deployment should not exist when image is empty")

				By("verifying agentic console ConsolePlugin is absent")
				plugin := &consolev1.ConsolePlugin{}
				err = k8sClient.Get(ctx, types.NamespacedName{
					Name: utils.AgenticConsoleUIPluginName,
				}, plugin)
				Expect(apierrors.IsNotFound(err)).To(BeTrue(),
					"agentic console ConsolePlugin should not exist when image is empty")

				By("verifying alerts adapter Deployment is absent")
				dep = &appsv1.Deployment{}
				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.AlertsAdapterDeploymentName,
					Namespace: namespace,
				}, dep)
				Expect(apierrors.IsNotFound(err)).To(BeTrue(),
					"alerts adapter Deployment should not exist when image is empty")

				By("verifying AgenticConsolePluginReady=False with reason Disabled")
				updatedCR := &olsv1alpha1.OLSConfig{}
				err = k8sClient.Get(ctx, types.NamespacedName{Name: cr.Name}, updatedCR)
				Expect(err).NotTo(HaveOccurred())

				agenticFound := false
				alertsFound := false
				for _, c := range updatedCR.Status.Conditions {
					if c.Type == utils.TypeAgenticConsolePluginReady {
						agenticFound = true
						Expect(string(c.Status)).To(Equal("False"))
						Expect(c.Reason).To(Equal("Disabled"))
					}
					if c.Type == utils.TypeAlertsAdapterReady {
						alertsFound = true
						Expect(string(c.Status)).To(Equal("False"))
						Expect(c.Reason).To(Equal("Disabled"))
					}
				}
				Expect(agenticFound).To(BeTrue(),
					"AgenticConsolePluginReady condition should be present")
				Expect(alertsFound).To(BeTrue(),
					"AlertsAdapterReady condition should be present")
			})
		})

		Context("when AlertsAdapterImage is set but configMapRef is absent", func() {
			var imageNoRefReconciler *OLSConfigReconciler

			BeforeEach(func() {
				seedServiceCATLSSecrets()
				opts := getDefaultReconcilerOptions(namespace)
				opts.AgenticConsoleUIImage = ""
				opts.AlertsAdapterImage = "alerts-adapter:latest"
				imageNoRefReconciler = &OLSConfigReconciler{
					Client:    k8sClient,
					APIReader: k8sClient,
					Options:   opts,
					Logger:    logf.Log.WithName("test.reconciler.image-no-ref"),
				}
			})

			It("Phase 1 should skip alerts adapter resources when configMapRef is absent", func() {
				_ = imageNoRefReconciler.reconcileIndependentResources(ctx, cr)

				sa := &corev1.ServiceAccount{}
				err := k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.AlertsAdapterServiceAccountName,
					Namespace: namespace,
				}, sa)
				Expect(apierrors.IsNotFound(err)).To(BeTrue(),
					"alerts adapter ServiceAccount should not exist when configMapRef is absent")
			})

			It("Phase 2 should set AlertsAdapterReady=Disabled when configMapRef is absent", func() {
				_, _ = imageNoRefReconciler.reconcileDeploymentsAndStatus(ctx, cr)

				updatedCR := &olsv1alpha1.OLSConfig{}
				err := k8sClient.Get(ctx, types.NamespacedName{Name: cr.Name}, updatedCR)
				Expect(err).NotTo(HaveOccurred())

				found := false
				for _, c := range updatedCR.Status.Conditions {
					if c.Type == utils.TypeAlertsAdapterReady {
						found = true
						Expect(string(c.Status)).To(Equal("False"))
						Expect(c.Reason).To(Equal("Disabled"))
						Expect(c.Message).To(ContainSubstring("configMapRef"))
					}
				}
				Expect(found).To(BeTrue(),
					"AlertsAdapterReady condition should be present with Disabled reason")
			})
		})

		Context("previously-enabled component cleanup", func() {
			It("Phase 1 should remove alerts adapter resources when image becomes empty and prior condition exists", func() {
				By("seeding a ServiceAccount as if the alerts adapter was previously enabled")
				seedSA := &corev1.ServiceAccount{
					ObjectMeta: metav1.ObjectMeta{
						Name:      utils.AlertsAdapterServiceAccountName,
						Namespace: namespace,
					},
				}
				err := k8sClient.Create(ctx, seedSA)
				Expect(err).NotTo(HaveOccurred())

				By("seeding a prior non-Disabled status condition on the CR")
				cr.Status.Conditions = []metav1.Condition{
					{
						Type:               utils.TypeAlertsAdapterReady,
						Status:             metav1.ConditionTrue,
						Reason:             "Available",
						Message:            "Ready",
						LastTransitionTime: metav1.Now(),
					},
				}
				err = k8sClient.Status().Update(ctx, cr)
				Expect(err).NotTo(HaveOccurred())

				By("running Phase 1 with empty alerts adapter image")
				_ = emptyImageReconciler.reconcileIndependentResources(ctx, cr)

				By("verifying the seeded ServiceAccount was removed by cleanup")
				sa := &corev1.ServiceAccount{}
				err = k8sClient.Get(ctx, types.NamespacedName{
					Name:      utils.AlertsAdapterServiceAccountName,
					Namespace: namespace,
				}, sa)
				Expect(apierrors.IsNotFound(err)).To(BeTrue(),
					"alerts adapter ServiceAccount should be removed during disabled-state cleanup")
			})
		})

		Context("reasoningConfig field preservation", func() {
			It("should preserve nested reasoningConfig values in model parameters", func() {
				By("fetching and updating CR with reasoningConfig containing nested values")
				var err error
				err = k8sClient.Get(ctx, types.NamespacedName{Name: utils.OLSConfigName}, cr)
				Expect(err).NotTo(HaveOccurred())

				cr.Spec.LLMConfig.Providers[0].Models[0].Parameters = olsv1alpha1.ModelParametersSpec{
					ReasoningConfig: map[string]runtime.RawExtension{
						"thinking_budget": {Raw: []byte("5000")},
						"effort":          {Raw: []byte(`"high"`)},
						"nested":          {Raw: []byte(`{"key":"value"}`)},
					},
				}

				By("updating the CR")
				err = k8sClient.Update(ctx, cr)
				Expect(err).NotTo(HaveOccurred())

				By("retrieving the CR and verifying reasoningConfig is preserved")
				retrievedCR := &olsv1alpha1.OLSConfig{}
				err = k8sClient.Get(ctx, types.NamespacedName{
					Name: utils.OLSConfigName,
				}, retrievedCR)
				Expect(err).NotTo(HaveOccurred())

				// Verify the nested reasoningConfig values are preserved
				config := retrievedCR.Spec.LLMConfig.Providers[0].Models[0].Parameters.ReasoningConfig
				Expect(config).NotTo(BeNil())
				Expect(config["thinking_budget"].Raw).To(MatchJSON("5000"))
				Expect(config["effort"].Raw).To(MatchJSON(`"high"`))
				Expect(config["nested"].Raw).To(MatchJSON(`{"key":"value"}`))
			})
		})
	})

	Describe("markNotReadyFromExternalValidation", func() {
		It("sets OverallStatus NotReady without wiping existing component conditions", func() {
			Expect(k8sClient.Create(ctx, cr)).To(Succeed())

			cr.Status = olsv1alpha1.OLSConfigStatus{
				OverallStatus: olsv1alpha1.OverallStatusReady,
				Conditions: []metav1.Condition{{
					Type:               utils.TypeApiReady,
					Status:             metav1.ConditionTrue,
					Reason:             "Available",
					Message:            "Ready",
					LastTransitionTime: metav1.Now(),
				}},
			}
			Expect(k8sClient.Status().Update(ctx, cr)).To(Succeed())

			reconciler.markNotReadyFromExternalValidation(ctx, cr, fmt.Errorf("LLM credentials validation failed: secret missing"))

			updated := &olsv1alpha1.OLSConfig{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: utils.OLSConfigName}, updated)).To(Succeed())
			Expect(updated.Status.OverallStatus).To(Equal(olsv1alpha1.OverallStatusNotReady))
			Expect(apimeta.IsStatusConditionFalse(updated.Status.Conditions, "ResourceReconciliation")).To(BeTrue())
			apiReady := apimeta.FindStatusCondition(updated.Status.Conditions, utils.TypeApiReady)
			Expect(apiReady).NotTo(BeNil())
			Expect(apiReady.Status).To(Equal(metav1.ConditionTrue))
		})
	})
})
