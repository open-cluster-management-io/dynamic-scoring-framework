/*
Copyright 2025.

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

package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	addonapiv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"
	placementv1beta1 "open-cluster-management.io/api/cluster/v1beta1"
	workv1 "open-cluster-management.io/api/work/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	dynamicscoringv1alpha1 "open-cluster-management.io/dynamic-scoring/api/v1alpha1"
	"open-cluster-management.io/dynamic-scoring/pkg/common"
)

const hubNamespace = "hub"

var _ = Describe("DynamicScoringConfig helpers", func() {
	Context("namespace scope", func() {
		It("ignores DynamicScoringConfigs outside the controller namespace", func(ctx SpecContext) {
			scheme := runtime.NewScheme()
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			Expect(dynamicscoringv1alpha1.AddToScheme(scheme)).To(Succeed())

			config := &dynamicscoringv1alpha1.DynamicScoringConfig{
				ObjectMeta: metav1.ObjectMeta{Name: common.DynamicScoringConfigName, Namespace: "other-namespace"},
			}
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(config).Build()
			reconciler := &DynamicScoringConfigReconciler{
				Client: kubeClient, ManagedClusterReader: kubeClient, ManifestWorkReader: kubeClient, Namespace: "controller-namespace",
			}

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Name: config.Name, Namespace: config.Namespace,
			}})
			Expect(err).NotTo(HaveOccurred())

			actual := &dynamicscoringv1alpha1.DynamicScoringConfig{}
			Expect(kubeClient.Get(ctx, types.NamespacedName{Name: config.Name, Namespace: config.Namespace}, actual)).To(Succeed())
			Expect(actual.Finalizers).To(BeEmpty())
		})
	})

	Context("missing singleton dynamicscoringconfig", func() {
		It("waits for the ManagedClusterAddOn and its install namespace before distributing config", func(ctx SpecContext) {
			scheme := runtime.NewScheme()
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			Expect(clusterv1.Install(scheme)).To(Succeed())
			Expect(addonapiv1beta1.Install(scheme)).To(Succeed())
			Expect(workv1.Install(scheme)).To(Succeed())
			Expect(dynamicscoringv1alpha1.AddToScheme(scheme)).To(Succeed())
			cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-a"}}
			config := &dynamicscoringv1alpha1.DynamicScoringConfig{ObjectMeta: metav1.ObjectMeta{
				Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
			}}
			scorer := validSummaryScorer("wait-for-addon")
			scorer.Namespace = hubNamespace
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(cluster, config, &scorer).Build()
			reconciler := &DynamicScoringConfigReconciler{
				Client: kubeClient, ManagedClusterReader: kubeClient, ManifestWorkReader: kubeClient, Namespace: hubNamespace,
			}
			request := ctrl.Request{NamespacedName: types.NamespacedName{
				Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
			}}
			_, err := reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())

			workKey := types.NamespacedName{Name: common.ManifestWorkConfigMapName, Namespace: "cluster-a"}
			Expect(kubeClient.Get(ctx, workKey, &workv1.ManifestWork{})).To(HaveOccurred())

			addon := testManagedClusterAddon("cluster-a", "")
			Expect(kubeClient.Create(ctx, addon)).To(Succeed())
			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			Expect(kubeClient.Get(ctx, workKey, &workv1.ManifestWork{})).To(HaveOccurred())

			addon.Status.Namespace = "custom-addon-ns"
			Expect(kubeClient.Update(ctx, addon)).To(Succeed())
			_, err = reconciler.Reconcile(ctx, request)
			Expect(err).NotTo(HaveOccurred())
			actualWork := &workv1.ManifestWork{}
			Expect(kubeClient.Get(ctx, workKey, actualWork)).To(Succeed())
			Expect(actualWork.Spec.Workload.Manifests).To(HaveLen(1))
			var configMap corev1.ConfigMap
			Expect(json.Unmarshal(actualWork.Spec.Workload.Manifests[0].Raw, &configMap)).To(Succeed())
			Expect(configMap.Namespace).To(Equal("custom-addon-ns"))
			Expect(actualWork.OwnerReferences).To(ContainElement(HaveField("UID", addon.UID)))
			var summaries []common.ScorerSummary
			Expect(json.Unmarshal([]byte(configMap.Data["summaries"]), &summaries)).To(Succeed())
			Expect(summaries).To(HaveLen(1))
			Expect(summaries[0].Name).To(Equal(scorer.Name))
		})

		It("keeps placed scorers and drops legacy scorers without deleting their shared ManifestWork", func(ctx SpecContext) {
			scheme := runtime.NewScheme()
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			Expect(clusterv1.Install(scheme)).To(Succeed())
			Expect(placementv1beta1.Install(scheme)).To(Succeed())
			Expect(addonapiv1beta1.Install(scheme)).To(Succeed())
			Expect(workv1.Install(scheme)).To(Succeed())
			Expect(dynamicscoringv1alpha1.AddToScheme(scheme)).To(Succeed())
			cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-a"}}

			placement := &placementv1beta1.Placement{
				ObjectMeta: metav1.ObjectMeta{Name: "selected", Namespace: hubNamespace},
			}
			decision := &placementv1beta1.PlacementDecision{
				ObjectMeta: metav1.ObjectMeta{
					Name: "selected", Namespace: hubNamespace,
					Labels: map[string]string{placementv1beta1.PlacementLabel: "selected"},
				},
				Status: placementv1beta1.PlacementDecisionStatus{
					Decisions: []placementv1beta1.ClusterDecision{{ClusterName: "cluster-a"}},
				},
			}
			placed := validSummaryScorer("placed")
			placed.Namespace = hubNamespace
			placed.Spec.PlacementRef = &corev1.LocalObjectReference{Name: "selected"}
			legacy := validSummaryScorer("legacy")
			legacy.Namespace = hubNamespace
			addon := testManagedClusterAddon("cluster-a", "custom-addon-ns")
			existingWork := buildConfigManifestWorkForAddon("cluster-a", "custom-addon-ns", addon, nil)
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(cluster, addon, placement, decision, &placed, &legacy, &existingWork).Build()
			reconciler := &DynamicScoringConfigReconciler{
				Client: kubeClient, ManagedClusterReader: kubeClient, ManifestWorkReader: kubeClient, Namespace: hubNamespace,
			}
			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
			}})
			Expect(err).NotTo(HaveOccurred())

			actualWork := &workv1.ManifestWork{}
			Expect(kubeClient.Get(ctx, types.NamespacedName{
				Name: common.ManifestWorkConfigMapName, Namespace: "cluster-a",
			}, actualWork)).To(Succeed())
			Expect(actualWork.Spec.Workload.Manifests).To(HaveLen(1))
			var actualConfigMap corev1.ConfigMap
			Expect(json.Unmarshal(actualWork.Spec.Workload.Manifests[0].Raw, &actualConfigMap)).To(Succeed())
			Expect(actualConfigMap.Namespace).To(Equal("custom-addon-ns"))
			Expect(actualWork.OwnerReferences).To(ContainElement(HaveField("UID", addon.UID)))
			Expect(actualWork.OwnerReferences).To(HaveLen(1))
			Expect(actualWork.OwnerReferences[0].Name).To(Equal(common.DynamicScoringAddonName))
			Expect(*actualWork.OwnerReferences[0].BlockOwnerDeletion).To(BeFalse())
			var summaries []common.ScorerSummary
			Expect(json.Unmarshal([]byte(actualConfigMap.Data["summaries"]), &summaries)).To(Succeed())
			Expect(summaries).To(HaveLen(1))
			Expect(summaries[0].Name).To(Equal("placed"))
		})
	})

	Context("deleting singleton config", func() {
		It("releases its finalizer without waiting for an absent add-on's owned work to disappear", func(ctx SpecContext) {
			scheme := runtime.NewScheme()
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			Expect(clusterv1.Install(scheme)).To(Succeed())
			Expect(addonapiv1beta1.Install(scheme)).To(Succeed())
			Expect(workv1.Install(scheme)).To(Succeed())
			Expect(dynamicscoringv1alpha1.AddToScheme(scheme)).To(Succeed())

			deletingAt := metav1.NewTime(time.Now())
			config := &dynamicscoringv1alpha1.DynamicScoringConfig{ObjectMeta: metav1.ObjectMeta{
				Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
				Finalizers: []string{dsFinalizer}, DeletionTimestamp: &deletingAt,
			}}
			cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-a"}}
			owner := testManagedClusterAddon("cluster-a", "custom-addon-ns")
			existingWork := buildConfigManifestWorkForAddon("cluster-a", "custom-addon-ns", owner, nil)
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(config, cluster, &existingWork).Build()
			reconciler := &DynamicScoringConfigReconciler{
				Client: kubeClient, ManagedClusterReader: kubeClient, ManifestWorkReader: kubeClient, Namespace: hubNamespace,
			}

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
			}})
			Expect(err).NotTo(HaveOccurred())
			actualConfig := &dynamicscoringv1alpha1.DynamicScoringConfig{}
			err = kubeClient.Get(ctx, types.NamespacedName{
				Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
			}, actualConfig)
			if err == nil {
				Expect(actualConfig.Finalizers).NotTo(ContainElement(dsFinalizer))
			} else {
				Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}
			Expect(kubeClient.Get(ctx, types.NamespacedName{
				Name: common.ManifestWorkConfigMapName, Namespace: "cluster-a",
			}, &workv1.ManifestWork{})).To(Succeed())
		})

		It("does not retain the config finalizer when add-on garbage collection races a work update", func(ctx SpecContext) {
			scheme := runtime.NewScheme()
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			Expect(clusterv1.Install(scheme)).To(Succeed())
			Expect(addonapiv1beta1.Install(scheme)).To(Succeed())
			Expect(workv1.Install(scheme)).To(Succeed())
			Expect(dynamicscoringv1alpha1.AddToScheme(scheme)).To(Succeed())

			deletingAt := metav1.NewTime(time.Now())
			config := &dynamicscoringv1alpha1.DynamicScoringConfig{ObjectMeta: metav1.ObjectMeta{
				Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
				Finalizers: []string{dsFinalizer}, DeletionTimestamp: &deletingAt,
			}}
			cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-a"}}
			addon := testManagedClusterAddon("cluster-a", "custom-addon-ns")
			existingWork := buildConfigManifestWorkForAddon("cluster-a", "custom-addon-ns", addon, nil)
			baseClient := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(config, cluster, addon, &existingWork).Build()
			racingClient := &manifestWorkDeleteRaceClient{Client: baseClient}
			reconciler := &DynamicScoringConfigReconciler{
				Client: racingClient, ManagedClusterReader: baseClient, ManifestWorkReader: baseClient, Namespace: hubNamespace,
			}

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
			}})
			Expect(err).NotTo(HaveOccurred())
			Expect(racingClient.deleted).To(BeTrue())
			actualConfig := &dynamicscoringv1alpha1.DynamicScoringConfig{}
			err = baseClient.Get(ctx, types.NamespacedName{
				Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
			}, actualConfig)
			if err == nil {
				Expect(actualConfig.Finalizers).NotTo(ContainElement(dsFinalizer))
			} else {
				Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}
		})

		It("removes the finalizer and retains only placed scorers", func(ctx SpecContext) {
			scheme := runtime.NewScheme()
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			Expect(clusterv1.Install(scheme)).To(Succeed())
			Expect(placementv1beta1.Install(scheme)).To(Succeed())
			Expect(addonapiv1beta1.Install(scheme)).To(Succeed())
			Expect(workv1.Install(scheme)).To(Succeed())
			Expect(dynamicscoringv1alpha1.AddToScheme(scheme)).To(Succeed())

			deletingAt := metav1.NewTime(time.Now())
			config := &dynamicscoringv1alpha1.DynamicScoringConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
					Finalizers: []string{dsFinalizer}, DeletionTimestamp: &deletingAt,
				},
			}
			cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-a"}}
			placement := &placementv1beta1.Placement{
				ObjectMeta: metav1.ObjectMeta{Name: "selected", Namespace: hubNamespace},
			}
			decision := &placementv1beta1.PlacementDecision{
				ObjectMeta: metav1.ObjectMeta{
					Name: "selected", Namespace: hubNamespace,
					Labels: map[string]string{placementv1beta1.PlacementLabel: "selected"},
				},
				Status: placementv1beta1.PlacementDecisionStatus{
					Decisions: []placementv1beta1.ClusterDecision{{ClusterName: "cluster-a"}},
				},
			}
			placed := validSummaryScorer("placed")
			placed.Namespace = hubNamespace
			placed.Spec.PlacementRef = &corev1.LocalObjectReference{Name: "selected"}
			legacy := validSummaryScorer("legacy")
			legacy.Namespace = hubNamespace
			existingWork := buildConfigManifestWorkForAddon("cluster-a", "custom-addon-ns", testManagedClusterAddon("cluster-a", "custom-addon-ns"), []common.ScorerSummary{
				{Name: "legacy"}, {Name: "placed"},
			})
			kubeClient := fake.NewClientBuilder().WithScheme(scheme).
				WithObjects(config, cluster, testManagedClusterAddon("cluster-a", "custom-addon-ns"),
					placement, decision, &placed, &legacy, &existingWork).Build()
			reconciler := &DynamicScoringConfigReconciler{
				Client: kubeClient, ManagedClusterReader: kubeClient, ManifestWorkReader: kubeClient, Namespace: hubNamespace,
			}

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
			}})
			Expect(err).NotTo(HaveOccurred())

			actualConfig := &dynamicscoringv1alpha1.DynamicScoringConfig{}
			err = kubeClient.Get(ctx, types.NamespacedName{
				Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
			}, actualConfig)
			if err == nil {
				Expect(actualConfig.Finalizers).To(BeEmpty())
			} else {
				Expect(err).To(HaveOccurred())
			}

			actualWork := &workv1.ManifestWork{}
			Expect(kubeClient.Get(ctx, types.NamespacedName{
				Name: common.ManifestWorkConfigMapName, Namespace: "cluster-a",
			}, actualWork)).To(Succeed())
			var actualConfigMap corev1.ConfigMap
			Expect(json.Unmarshal(actualWork.Spec.Workload.Manifests[0].Raw, &actualConfigMap)).To(Succeed())
			var summaries []common.ScorerSummary
			Expect(json.Unmarshal([]byte(actualConfigMap.Data["summaries"]), &summaries)).To(Succeed())
			Expect(summaries).To(HaveLen(1))
			Expect(summaries[0].Name).To(Equal("placed"))
		})

		It("continues cleaning later clusters and retains the finalizer until a retry completes", func(ctx SpecContext) {
			scheme := runtime.NewScheme()
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			Expect(clusterv1.Install(scheme)).To(Succeed())
			Expect(placementv1beta1.Install(scheme)).To(Succeed())
			Expect(addonapiv1beta1.Install(scheme)).To(Succeed())
			Expect(workv1.Install(scheme)).To(Succeed())
			Expect(dynamicscoringv1alpha1.AddToScheme(scheme)).To(Succeed())

			deletingAt := metav1.NewTime(time.Now())
			config := &dynamicscoringv1alpha1.DynamicScoringConfig{
				ObjectMeta: metav1.ObjectMeta{
					Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
					Finalizers: []string{dsFinalizer}, DeletionTimestamp: &deletingAt,
				},
			}
			clusters := []runtime.Object{
				&clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-a"}},
				&clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-b"}},
			}
			placement := &placementv1beta1.Placement{
				ObjectMeta: metav1.ObjectMeta{Name: "selected", Namespace: hubNamespace},
			}
			decision := &placementv1beta1.PlacementDecision{
				ObjectMeta: metav1.ObjectMeta{
					Name: "selected", Namespace: hubNamespace,
					Labels: map[string]string{placementv1beta1.PlacementLabel: "selected"},
				},
				Status: placementv1beta1.PlacementDecisionStatus{Decisions: []placementv1beta1.ClusterDecision{
					{ClusterName: "cluster-a"}, {ClusterName: "cluster-b"},
				}},
			}
			placed := validSummaryScorer("placed")
			placed.Namespace = hubNamespace
			placed.Spec.PlacementRef = &corev1.LocalObjectReference{Name: "selected"}
			legacy := validSummaryScorer("legacy")
			legacy.Namespace = hubNamespace
			clusterAWork := buildConfigManifestWorkForAddon(
				"cluster-a", "dynamic-scoring", testManagedClusterAddon("cluster-a", "dynamic-scoring"),
				[]common.ScorerSummary{{Name: "legacy"}, {Name: "placed"}},
			)
			clusterBWork := buildConfigManifestWorkForAddon(
				"cluster-b", "dynamic-scoring", testManagedClusterAddon("cluster-b", "dynamic-scoring"),
				[]common.ScorerSummary{{Name: "legacy"}, {Name: "placed"}},
			)
			objects := []runtime.Object{
				config, placement, decision, placed.DeepCopy(), legacy.DeepCopy(),
				testManagedClusterAddon("cluster-a", "dynamic-scoring"),
				testManagedClusterAddon("cluster-b", "dynamic-scoring"),
				&clusterAWork, &clusterBWork,
			}
			objects = append(objects, clusters...)
			baseClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objects...).Build()
			failingClient := &manifestWorkUpdateFailureClient{
				Client: baseClient, failNamespace: "cluster-a", fail: true,
			}
			reconciler := &DynamicScoringConfigReconciler{
				Client: failingClient, ManagedClusterReader: baseClient, ManifestWorkReader: baseClient, Namespace: hubNamespace,
			}

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
			}})
			Expect(err).To(HaveOccurred())
			Expect(failingClient.manifestWorkUpdates).To(ContainElements("cluster-a", "cluster-b"))

			actualConfig := &dynamicscoringv1alpha1.DynamicScoringConfig{}
			Expect(baseClient.Get(ctx, types.NamespacedName{
				Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
			}, actualConfig)).To(Succeed())
			Expect(actualConfig.Finalizers).To(ContainElement(dsFinalizer))
			expectScorerNamesInManifestWork(ctx, baseClient, "cluster-a", "legacy", "placed")
			expectScorerNamesInManifestWork(ctx, baseClient, "cluster-b", "placed")

			failingClient.fail = false
			failingClient.manifestWorkUpdates = nil
			_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
			}})
			Expect(err).NotTo(HaveOccurred())
			Expect(failingClient.manifestWorkUpdates).To(ContainElement("cluster-a"))
			actualConfig = &dynamicscoringv1alpha1.DynamicScoringConfig{}
			err = baseClient.Get(ctx, types.NamespacedName{
				Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
			}, actualConfig)
			if err == nil {
				Expect(actualConfig.Finalizers).NotTo(ContainElement(dsFinalizer))
			} else {
				Expect(apierrors.IsNotFound(err)).To(BeTrue())
			}
			expectScorerNamesInManifestWork(ctx, baseClient, "cluster-a", "placed")
			expectScorerNamesInManifestWork(ctx, baseClient, "cluster-b", "placed")
		})
	})

	Context("mask helpers", func() {
		It("builds and checks mask map", func() {
			maskMap := buildMaskMap([]common.Mask{{ClusterName: "cluster-a", ScoreName: "latency"}})
			Expect(isMasked(maskMap, "cluster-a", "latency")).To(BeTrue())
			Expect(isMasked(maskMap, "cluster-a", "power")).To(BeFalse())
		})
	})

	Context("URL helpers", func() {
		It("validates URLs", func() {
			Expect(isValidURL("http://example.com/path")).To(BeTrue())
			Expect(isValidURL("://bad-url")).To(BeFalse())
		})
	})

	Context("manifest work builder", func() {
		It("matches an Object-form desired manifest to equivalent serialized Raw and detects ConfigMap changes", func() {
			desired := buildConfigManifestWorkForAddon(
				"cluster-a", "custom-addon-ns", testManagedClusterAddon("cluster-a", "custom-addon-ns"),
				[]common.ScorerSummary{{Name: "scorer-a"}},
			)
			existing := desired.DeepCopy()
			existingRaw, err := json.Marshal(existing.Spec.Workload.Manifests[0].Object)
			Expect(err).NotTo(HaveOccurred())
			existing.Spec.Workload.Manifests[0].Raw = existingRaw
			existing.Spec.Workload.Manifests[0].Object = nil

			Expect(manifestWorkMatches(*existing, desired)).To(BeTrue())

			changed := desired.DeepCopy()
			changedCM := changed.Spec.Workload.Manifests[0].Object.(*corev1.ConfigMap).DeepCopy()
			changedCM.Data["changed"] = "value"
			changed.Spec.Workload.Manifests[0].Object = changedCM
			Expect(manifestWorkMatches(*existing, *changed)).To(BeFalse())
		})

		It("does not update an unchanged ManifestWork with serialized Raw manifests", func(ctx SpecContext) {
			scheme := runtime.NewScheme()
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			Expect(clusterv1.Install(scheme)).To(Succeed())
			Expect(addonapiv1beta1.Install(scheme)).To(Succeed())
			Expect(workv1.Install(scheme)).To(Succeed())
			Expect(dynamicscoringv1alpha1.AddToScheme(scheme)).To(Succeed())
			cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-a"}}
			addon := testManagedClusterAddon("cluster-a", "custom-addon-ns")
			existing := buildConfigManifestWorkForAddon("cluster-a", "custom-addon-ns", addon, []common.ScorerSummary{})
			existing.Spec.Workload.Manifests[0].Raw, _ = json.Marshal(existing.Spec.Workload.Manifests[0].Object)
			existing.Spec.Workload.Manifests[0].Object = nil
			config := &dynamicscoringv1alpha1.DynamicScoringConfig{ObjectMeta: metav1.ObjectMeta{
				Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
			}}
			baseClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cluster, addon, config, &existing).Build()
			storedWork := &workv1.ManifestWork{}
			Expect(baseClient.Get(ctx, types.NamespacedName{
				Name: common.ManifestWorkConfigMapName, Namespace: "cluster-a",
			}, storedWork)).To(Succeed())
			Expect(manifestWorkMatches(*storedWork, buildConfigManifestWorkForAddon(
				"cluster-a", "custom-addon-ns", addon, []common.ScorerSummary{},
			))).To(BeTrue(), "the fake client should preserve the equivalent serialized manifest")
			trackingClient := &manifestWorkUpdateTrackingClient{Client: baseClient}
			reconciler := &DynamicScoringConfigReconciler{
				Client: trackingClient, ManagedClusterReader: baseClient, ManifestWorkReader: baseClient, Namespace: hubNamespace,
			}

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
			}})
			Expect(err).NotTo(HaveOccurred())
			Expect(trackingClient.manifestWorkUpdates).To(BeZero())
		})

		It("embeds summaries in the add-on install namespace and sets the owner", func() {
			summaries := []common.ScorerSummary{{Name: "scorer-a", ScoreName: "latency"}}
			addon := testManagedClusterAddon("cluster-a", "custom-addon-ns")
			manifest := buildConfigManifestWorkForAddon("cluster-a", addon.Status.Namespace, addon, summaries)
			Expect(manifest.Name).To(Equal(common.ManifestWorkConfigMapName))
			Expect(manifest.Namespace).To(Equal("cluster-a"))
			Expect(manifest.Spec.Workload.Manifests).To(HaveLen(1))
			Expect(manifest.OwnerReferences).To(ContainElement(HaveField("UID", addon.UID)))

			cm, ok := manifest.Spec.Workload.Manifests[0].Object.(*corev1.ConfigMap)
			Expect(ok).To(BeTrue())
			Expect(cm.Name).To(Equal(common.DynamicScoringConfigName))
			Expect(cm.Namespace).To(Equal("custom-addon-ns"))
			Expect(cm.Data).To(HaveKey("summaries"))
		})
	})

	Context("Placement-based distribution", func() {
		It("isolates malformed placement references from legacy and valid placed scorers", func(ctx SpecContext) {
			scheme := runtime.NewScheme()
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			Expect(clusterv1.Install(scheme)).To(Succeed())
			Expect(placementv1beta1.Install(scheme)).To(Succeed())
			Expect(addonapiv1beta1.Install(scheme)).To(Succeed())
			Expect(workv1.Install(scheme)).To(Succeed())
			Expect(dynamicscoringv1alpha1.AddToScheme(scheme)).To(Succeed())

			cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-a"}}
			placement := &placementv1beta1.Placement{
				ObjectMeta: metav1.ObjectMeta{Name: "selected", Namespace: hubNamespace},
			}
			decision := &placementv1beta1.PlacementDecision{
				ObjectMeta: metav1.ObjectMeta{
					Name: "selected", Namespace: hubNamespace,
					Labels: map[string]string{placementv1beta1.PlacementLabel: "selected"},
				},
				Status: placementv1beta1.PlacementDecisionStatus{
					Decisions: []placementv1beta1.ClusterDecision{{ClusterName: "cluster-a"}},
				},
			}
			validPlaced := validSummaryScorer("valid-placed")
			validPlaced.Namespace = hubNamespace
			validPlaced.Spec.PlacementRef = &corev1.LocalObjectReference{Name: "selected"}
			malformed := validSummaryScorer("malformed")
			malformed.Namespace = hubNamespace
			malformed.Spec.PlacementRef = &corev1.LocalObjectReference{Name: "/"}
			legacy := validSummaryScorer("legacy")
			legacy.Namespace = hubNamespace
			config := &dynamicscoringv1alpha1.DynamicScoringConfig{
				ObjectMeta: metav1.ObjectMeta{Name: common.DynamicScoringConfigName, Namespace: hubNamespace},
			}
			baseClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
				cluster, testManagedClusterAddon("cluster-a", "custom-addon-ns"),
				placement, decision, &validPlaced, &malformed, &legacy, config,
			).Build()
			cachedClient := rejectManagedClusterListClient{Client: rejectMalformedPlacementClient{Client: baseClient}}
			managedClusterReader := managedClusterListOnlyReader{Reader: baseClient}
			reconciler := &DynamicScoringConfigReconciler{
				Client: cachedClient, ManagedClusterReader: &managedClusterReader, ManifestWorkReader: baseClient, Namespace: hubNamespace,
			}

			_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
			}})
			Expect(err).NotTo(HaveOccurred())
			Expect(managedClusterReader.managedClusterLists).To(Equal(1))
			expectScorerNamesInManifestWork(ctx, baseClient, "cluster-a", "legacy", "valid-placed")
		})

		It("combines decisions from multiple PlacementDecision objects and skips masks", func() {
			ctx := context.Background()
			scheme := runtime.NewScheme()
			Expect(corev1.AddToScheme(scheme)).To(Succeed())
			Expect(clusterv1.Install(scheme)).To(Succeed())
			Expect(placementv1beta1.Install(scheme)).To(Succeed())
			Expect(addonapiv1beta1.Install(scheme)).To(Succeed())
			Expect(workv1.Install(scheme)).To(Succeed())
			Expect(dynamicscoringv1alpha1.AddToScheme(scheme)).To(Succeed())

			placement := &placementv1beta1.Placement{
				ObjectMeta: metav1.ObjectMeta{Name: "selected", Namespace: hubNamespace},
			}
			decisions := []*placementv1beta1.PlacementDecision{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "selected-1", Namespace: hubNamespace,
						Labels: map[string]string{placementv1beta1.PlacementLabel: "selected"},
					},
					Status: placementv1beta1.PlacementDecisionStatus{Decisions: []placementv1beta1.ClusterDecision{
						{ClusterName: "cluster-a"}, {ClusterName: "cluster-b"},
					}},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name: "selected-2", Namespace: hubNamespace,
						Labels: map[string]string{placementv1beta1.PlacementLabel: "selected"},
					},
					Status: placementv1beta1.PlacementDecisionStatus{Decisions: []placementv1beta1.ClusterDecision{
						{ClusterName: "cluster-c"},
					}},
				},
			}
			clusters := []runtime.Object{
				&clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-a"}},
				&clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-b"}},
				&clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-c"}},
			}
			placed := validSummaryScorer("placement-scorer")
			placed.Namespace = hubNamespace
			placed.Spec.PlacementRef = &corev1.LocalObjectReference{Name: "selected"}
			legacy := validSummaryScorer("legacy-scorer")
			legacy.Namespace = hubNamespace
			config := &dynamicscoringv1alpha1.DynamicScoringConfig{
				ObjectMeta: metav1.ObjectMeta{Name: common.DynamicScoringConfigName, Namespace: hubNamespace},
			}
			objects := []runtime.Object{placement}
			for _, decision := range decisions {
				objects = append(objects, decision)
			}
			objects = append(objects, clusters...)
			objects = append(objects,
				testManagedClusterAddon("cluster-a", "custom-addon-ns"),
				testManagedClusterAddon("cluster-b", "custom-addon-ns"),
				testManagedClusterAddon("cluster-c", "custom-addon-ns"),
			)
			objects = append(objects, placed.DeepCopy(), legacy.DeepCopy(), config)
			reader := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(objects...).Build()

			selected, err := readSelectedClusters(ctx, reader, hubNamespace, "selected")
			Expect(err).NotTo(HaveOccurred())
			Expect(selected).To(HaveLen(3))
			Expect(selected).To(HaveKey("cluster-a"))
			Expect(selected).To(HaveKey("cluster-b"))
			Expect(selected).To(HaveKey("cluster-c"))

			reconciler := &DynamicScoringConfigReconciler{
				Client: reader, ManagedClusterReader: reader, ManifestWorkReader: reader, Namespace: hubNamespace,
			}
			_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
			}})
			Expect(err).NotTo(HaveOccurred())
			expectScorerNamesInManifestWork(ctx, reader, "cluster-a", "placement-scorer", "legacy-scorer")
			expectScorerNamesInManifestWork(ctx, reader, "cluster-b", "placement-scorer", "legacy-scorer")
			expectScorerNamesInManifestWork(ctx, reader, "cluster-c", "placement-scorer", "legacy-scorer")

			decisions[1].Status.Decisions = nil
			Expect(reader.Update(ctx, decisions[1])).To(Succeed())
			selectedAfterRemoval, err := readSelectedClusters(ctx, reader, hubNamespace, "selected")
			Expect(err).NotTo(HaveOccurred())
			Expect(selectedAfterRemoval).To(HaveLen(2))
			_, err = reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{
				Name: common.DynamicScoringConfigName, Namespace: hubNamespace,
			}})
			Expect(err).NotTo(HaveOccurred())
			expectScorerNamesInManifestWork(ctx, reader, "cluster-a", "placement-scorer", "legacy-scorer")
			expectScorerNamesInManifestWork(ctx, reader, "cluster-b", "placement-scorer", "legacy-scorer")
			expectScorerNamesInManifestWork(ctx, reader, "cluster-c", "legacy-scorer")

			missing, err := readSelectedClusters(ctx, reader, hubNamespace, "missing")
			Expect(err).NotTo(HaveOccurred())
			Expect(missing).To(BeEmpty())
		})

		It("maps selected scorers without applying masks while preserving legacy masks", func() {
			selectedScorer := validSummaryScorer("placement-scorer")
			selectedScorer.Spec.PlacementRef = &corev1.LocalObjectReference{Name: "selected"}
			legacyScorer := validSummaryScorer("legacy-scorer")
			clusters := []clusterv1.ManagedCluster{
				{ObjectMeta: metav1.ObjectMeta{Name: "cluster-a"}},
				{ObjectMeta: metav1.ObjectMeta{Name: "cluster-b"}},
			}
			result := buildClusterToSummariesWithPlacements(
				clusters,
				[]dynamicscoringv1alpha1.DynamicScorer{selectedScorer, legacyScorer},
				buildMaskMap([]common.Mask{{ClusterName: "cluster-a", ScoreName: "score"}}),
				map[string]selectedClusters{"selected": {"cluster-a": {}}},
				true,
			)

			Expect(result["cluster-a"]).To(HaveLen(1))
			Expect(result["cluster-a"][0].Name).To(Equal("placement-scorer"))
			Expect(result["cluster-b"]).To(HaveLen(1))
			Expect(result["cluster-b"][0].Name).To(Equal("legacy-scorer"))

			updatedPlacement := map[string]selectedClusters{"selected": {"cluster-b": {}}}
			afterDecisionChange := buildClusterToSummariesWithPlacements(
				clusters, []dynamicscoringv1alpha1.DynamicScorer{selectedScorer},
				map[string]struct{}{}, updatedPlacement,
				true,
			)
			Expect(afterDecisionChange["cluster-a"]).To(BeEmpty())
			Expect(afterDecisionChange["cluster-b"]).To(HaveLen(1))
			Expect(afterDecisionChange["cluster-b"][0].Name).To(Equal("placement-scorer"))

			withoutConfig := buildClusterToSummariesWithPlacements(
				clusters, []dynamicscoringv1alpha1.DynamicScorer{selectedScorer, legacyScorer},
				map[string]struct{}{}, map[string]selectedClusters{"selected": {"cluster-a": {}}}, false,
			)
			Expect(withoutConfig["cluster-a"]).To(HaveLen(1))
			Expect(withoutConfig["cluster-a"][0].Name).To(Equal("placement-scorer"))
			Expect(withoutConfig["cluster-b"]).To(BeEmpty())
		})
	})

	Context("endpoint helpers", func() {
		It("builds source endpoint from config URL", func() {
			scorer := dynamicscoringv1alpha1.DynamicScorer{
				Spec: dynamicscoringv1alpha1.DynamicScorerSpec{
					ConfigURL: "http://config.example.com/config",
					Source: dynamicscoringv1alpha1.SourceConfigWithAuth{
						Path: "/api/v1/query_range",
					},
				},
			}
			endpoint, err := getValidSourceFullEndpoint(scorer)
			Expect(err).NotTo(HaveOccurred())
			Expect(endpoint).To(Equal("http://config.example.com/api/v1/query_range"))
		})

		It("builds scoring endpoint from scoring host", func() {
			scorer := dynamicscoringv1alpha1.DynamicScorer{
				Spec: dynamicscoringv1alpha1.DynamicScorerSpec{
					ConfigURL: "http://config.example.com/config",
					Scoring: dynamicscoringv1alpha1.ScoringConfigWithAuth{
						Host: "http://score.example.com",
						Path: "/api/v1/score",
					},
				},
			}
			endpoint, err := getValidScoringFullEndpoint(scorer)
			Expect(err).NotTo(HaveOccurred())
			Expect(endpoint).To(Equal("http://score.example.com/api/v1/score"))
		})

		It("builds source and scoring endpoints from synced config when source and scoring hosts differ", func() {
			scorer := dynamicscoringv1alpha1.DynamicScorer{
				Spec: dynamicscoringv1alpha1.DynamicScorerSpec{
					ConfigURL: "http://config.example.com/config",
				},
				Status: dynamicscoringv1alpha1.DynamicScorerStatus{
					LastSyncedConfig: &common.Config{
						Source: common.SourceConfig{
							Host: "http://prometheus.monitoring.svc:9090",
							Path: "/api/v1/query_range",
						},
						Scoring: common.ScoringConfig{
							Host: "http://scorer-service.scoring.svc:8080",
							Path: "/api/v1/score",
						},
					},
				},
			}
			sourceEndpoint, err := getValidSourceFullEndpoint(scorer)
			Expect(err).NotTo(HaveOccurred())
			Expect(sourceEndpoint).To(Equal("http://prometheus.monitoring.svc:9090/api/v1/query_range"))

			scoringEndpoint, err := getValidScoringFullEndpoint(scorer)
			Expect(err).NotTo(HaveOccurred())
			Expect(scoringEndpoint).To(Equal("http://scorer-service.scoring.svc:8080/api/v1/score"))
		})
	})

	Context("cluster name config helper", func() {
		It("prefers a value from /config, falls back to the CR, and defaults false", func() {
			scorer := dynamicscoringv1alpha1.DynamicScorer{
				Spec: dynamicscoringv1alpha1.DynamicScorerSpec{
					IncludeClusterName: new(true),
				},
				Status: dynamicscoringv1alpha1.DynamicScorerStatus{
					LastSyncedConfig: &common.Config{IncludeClusterName: new(false)},
				},
			}
			Expect(getValidIncludeClusterName(scorer)).To(BeFalse())

			scorer.Status.LastSyncedConfig.IncludeClusterName = nil
			Expect(getValidIncludeClusterName(scorer)).To(BeTrue())

			scorer.Spec.IncludeClusterName = nil
			Expect(getValidIncludeClusterName(scorer)).To(BeFalse())
		})
	})

	Context("dimension format helper", func() {
		It("defaults when format is empty", func() {
			scorer := dynamicscoringv1alpha1.DynamicScorer{}
			format := getValidScoreDimentionFormat(scorer)
			Expect(format).To(Equal("${scoreName}"))
		})
	})
})

func expectScorerNamesInManifestWork(
	ctx context.Context,
	reader client.Reader,
	clusterName string,
	expectedNames ...string,
) {
	work := &workv1.ManifestWork{}
	Expect(reader.Get(ctx, types.NamespacedName{
		Name: common.ManifestWorkConfigMapName, Namespace: clusterName,
	}, work)).To(Succeed())
	Expect(work.Spec.Workload.Manifests).To(HaveLen(1))
	var configMap corev1.ConfigMap
	Expect(json.Unmarshal(work.Spec.Workload.Manifests[0].Raw, &configMap)).To(Succeed())
	var summaries []common.ScorerSummary
	Expect(json.Unmarshal([]byte(configMap.Data["summaries"]), &summaries)).To(Succeed())
	names := make([]string, 0, len(summaries))
	for _, summary := range summaries {
		names = append(names, summary.Name)
	}
	Expect(names).To(ConsistOf(expectedNames))
}

func validSummaryScorer(name string) dynamicscoringv1alpha1.DynamicScorer {
	return dynamicscoringv1alpha1.DynamicScorer{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: dynamicscoringv1alpha1.DynamicScorerSpec{
			ConfigURL:        "http://scorer.example.com/config",
			ConfigSyncMode:   common.ConfigSyncModeNone,
			Location:         common.LocationInternal,
			ScoreDestination: common.ScoreDestinationAddOnPlacementScore,
			Source: dynamicscoringv1alpha1.SourceConfigWithAuth{
				Type: common.SourceTypeNone,
			},
			Scoring: dynamicscoringv1alpha1.ScoringConfigWithAuth{
				Host:   "http://scorer.example.com",
				Path:   "/score",
				Params: &common.ScoringParams{Name: "score", Interval: 30},
			},
		},
		Status: dynamicscoringv1alpha1.DynamicScorerStatus{HealthStatus: common.ScorerHealthStatusActive},
	}
}

func testManagedClusterAddon(clusterName, addonNamespace string) *addonapiv1beta1.ManagedClusterAddOn {
	return &addonapiv1beta1.ManagedClusterAddOn{
		ObjectMeta: metav1.ObjectMeta{
			Name: common.DynamicScoringAddonName, Namespace: clusterName,
			UID: types.UID("uid-" + clusterName),
		},
		Status: addonapiv1beta1.ManagedClusterAddOnStatus{Namespace: addonNamespace},
	}
}

type manifestWorkUpdateFailureClient struct {
	client.Client
	failNamespace       string
	fail                bool
	manifestWorkUpdates []string
}

type manifestWorkDeleteRaceClient struct {
	client.Client
	deleted bool
}

type manifestWorkUpdateTrackingClient struct {
	client.Client
	manifestWorkUpdates int
}

func (c *manifestWorkUpdateTrackingClient) Update(
	ctx context.Context,
	obj client.Object,
	opts ...client.UpdateOption,
) error {
	if _, ok := obj.(*workv1.ManifestWork); ok {
		c.manifestWorkUpdates++
	}
	return c.Client.Update(ctx, obj, opts...)
}

func (c *manifestWorkDeleteRaceClient) Update(
	ctx context.Context,
	obj client.Object,
	opts ...client.UpdateOption,
) error {
	if _, ok := obj.(*workv1.ManifestWork); ok {
		c.deleted = true
		if err := c.Delete(ctx, obj); err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		return apierrors.NewNotFound(workv1.Resource("manifestworks"), obj.GetName())
	}
	return c.Client.Update(ctx, obj, opts...)
}

func (c *manifestWorkUpdateFailureClient) Update(
	ctx context.Context,
	obj client.Object,
	opts ...client.UpdateOption,
) error {
	if manifestWork, ok := obj.(*workv1.ManifestWork); ok {
		c.manifestWorkUpdates = append(c.manifestWorkUpdates, manifestWork.Namespace)
		if c.fail && manifestWork.Namespace == c.failNamespace {
			return fmt.Errorf("injected ManifestWork update failure for %s", manifestWork.Namespace)
		}
	}
	return c.Client.Update(ctx, obj, opts...)
}

type rejectMalformedPlacementClient struct {
	client.Client
}

type rejectManagedClusterListClient struct {
	client.Client
}

func (c rejectManagedClusterListClient) List(
	ctx context.Context,
	list client.ObjectList,
	opts ...client.ListOption,
) error {
	if _, ok := list.(*clusterv1.ManagedClusterList); ok {
		return fmt.Errorf("ManagedClusterList must use ManagedClusterReader")
	}
	return c.Client.List(ctx, list, opts...)
}

type managedClusterListOnlyReader struct {
	client.Reader
	managedClusterLists int
}

func (r *managedClusterListOnlyReader) List(
	ctx context.Context,
	list client.ObjectList,
	opts ...client.ListOption,
) error {
	if _, ok := list.(*clusterv1.ManagedClusterList); !ok {
		return fmt.Errorf("unexpected direct API List for %T", list)
	}
	r.managedClusterLists++
	return r.Reader.List(ctx, list, opts...)
}

func (r *managedClusterListOnlyReader) Get(
	context.Context,
	client.ObjectKey,
	client.Object,
	...client.GetOption,
) error {
	return fmt.Errorf("unexpected direct API Get")
}

func (c rejectMalformedPlacementClient) Get(
	ctx context.Context,
	key client.ObjectKey,
	obj client.Object,
	opts ...client.GetOption,
) error {
	if key.Name == "/" {
		return fmt.Errorf("invalid Placement name %q", key.Name)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}
