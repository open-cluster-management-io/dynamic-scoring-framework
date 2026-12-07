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
	stderrors "errors"
	"fmt"
	"net/url"
	"reflect"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	addonapiv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	placementv1beta1 "open-cluster-management.io/api/cluster/v1beta1"
	workv1 "open-cluster-management.io/api/work/v1"
	dynamicscoringv1alpha1 "open-cluster-management.io/dynamic-scoring/api/v1alpha1"
	"open-cluster-management.io/dynamic-scoring/pkg/common"
)

// DynamicScoringConfigReconciler reconciles a DynamicScoringConfig object
type DynamicScoringConfigReconciler struct {
	client.Client
	Scheme    *runtime.Scheme
	Namespace string
	// ManifestWorkReader intentionally bypasses the manager cache for targeted
	// ManifestWork lookups. ManifestWorks are not watched/cached, and the
	// controller is not granted cluster-wide list/watch RBAC for them.
	ManifestWorkReader client.Reader
}

const dsFinalizer = "dynamic-scoring.open-cluster-management.io/dynamic-scoring-config-finalizer"

type selectedClusters map[string]struct{}

// scorerPlacementRefIndex is the cache field index used to find DynamicScorers
// that reference a given Placement, so Placement/PlacementDecision event
// handling does not list and scan every DynamicScorer.
const scorerPlacementRefIndex = "spec.placementRef.name"

// +kubebuilder:rbac:groups=work.open-cluster-management.io,resources=manifestworks,verbs=create
// +kubebuilder:rbac:groups=work.open-cluster-management.io,resources=manifestworks,resourceNames=dynamic-scoring-config-manifestwork,verbs=get;update;delete
// +kubebuilder:rbac:groups=addon.open-cluster-management.io,resources=managedclusteraddons,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=placements,verbs=get;list;watch,namespace=system
// +kubebuilder:rbac:groups=cluster.open-cluster-management.io,resources=placementdecisions,verbs=list;watch,namespace=system
// +kubebuilder:rbac:groups=dynamic-scoring.open-cluster-management.io,resources=dynamicscoringconfigs,verbs=get;list;watch;update,namespace=system
// +kubebuilder:rbac:groups=dynamic-scoring.open-cluster-management.io,resources=dynamicscoringconfigs/finalizers,verbs=update,namespace=system

// nolint:gocyclo
func (r *DynamicScoringConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	_ = logf.FromContext(ctx)
	if req.Namespace != r.Namespace {
		klog.InfoS("Ignoring DynamicScoringConfig outside controller namespace", "namespace", req.Namespace, "name", req.Name)
		return ctrl.Result{}, nil
	}

	klog.Infof("Reconciling DynamicScoringConfig: %s", req.Name)

	var config dynamicscoringv1alpha1.DynamicScoringConfig
	configExists := true
	configDeleting := false
	if err := r.Get(ctx, req.NamespacedName, &config); err != nil {
		if !errors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		configExists = false
	}

	// ignore if not the singleton config
	if req.Name != common.DynamicScoringConfigName {
		klog.InfoS("Ignoring DynamicScoringConfig with unexpected name", "name", req.Name)
		return ctrl.Result{}, nil
	}

	// add finalizer if not present
	if configExists && config.DeletionTimestamp.IsZero() && !controllerutil.ContainsFinalizer(&config, dsFinalizer) {
		klog.InfoS("Adding Finalizer for DynamicScoringConfig", "name", config.Name)
		controllerutil.AddFinalizer(&config, dsFinalizer)
		if err := r.Update(ctx, &config); err != nil {
			if errors.IsNotFound(err) {
				configExists = false
			} else {
				return ctrl.Result{}, err
			}
		}
	}

	if configExists && !config.DeletionTimestamp.IsZero() {
		configDeleting = true
		configExists = false
	}

	// build mask map for quick lookup
	maskMap := map[string]struct{}{}
	if configExists {
		maskMap = buildMaskMap(config.Spec.Masks)
	}

	// list all DynamicScorers in the namespace
	var scorerList dynamicscoringv1alpha1.DynamicScorerList
	if err := r.List(ctx, &scorerList, client.InNamespace(r.Namespace)); err != nil {
		klog.ErrorS(err, "Failed to list DynamicScorers", "namespace", r.Namespace)
		return ctrl.Result{}, err
	}

	// The installed DSF add-ons are the cluster inventory. Each add-on lives
	// in its managed cluster namespace and reports the agent install
	// namespace in status.namespace. ManagedClusters are not read at all, so
	// the controller needs no ManagedCluster RBAC, and add-on events requeue
	// the config whenever the inventory or an install namespace changes.
	var addonList addonapiv1beta1.ManagedClusterAddOnList
	if err := r.List(ctx, &addonList); err != nil {
		klog.ErrorS(err, "Failed to list ManagedClusterAddOns")
		return ctrl.Result{}, err
	}
	installedDSFAddons := make([]addonapiv1beta1.ManagedClusterAddOn, 0, len(addonList.Items))
	for _, addon := range addonList.Items {
		// Defensive only: the manager cache is already scoped to this add-on
		// name (see the cache.ByObject Field selector in cmd/main.go), so the
		// cached List normally returns DSF add-ons exclusively. This keeps the
		// reconciler correct if it is ever wired to an unscoped client, such as
		// the fake clients used in tests.
		if addon.Name != common.DynamicScoringAddonName {
			continue
		}
		if !addon.DeletionTimestamp.IsZero() {
			// The add-on is terminating, so garbage collection will remove its
			// owned ManifestWork: writing or recreating the work now would only
			// churn. A reinstalled add-on has no deletion timestamp, and the
			// add-on watch requeues the config so the next reconcile recreates
			// the work for it.
			continue
		}
		installedDSFAddons = append(installedDSFAddons, addon)
	}
	clusterNames := make([]string, 0, len(installedDSFAddons))
	for _, addon := range installedDSFAddons {
		clusterNames = append(clusterNames, addon.Namespace)
	}

	// Build Placement membership separately for each referenced placement. Missing placements
	// deliberately produce an empty membership set so their scorers are removed from every spoke.
	selectedClustersByPlacement := make(map[string]selectedClusters)
	for _, scorer := range scorerList.Items {
		if scorer.Spec.PlacementRef == nil {
			continue
		}
		placementName := scorer.Spec.PlacementRef.Name
		if problems := validation.IsDNS1123Subdomain(placementName); len(problems) > 0 {
			klog.ErrorS(nil, "Skipping scorer with invalid Placement reference name",
				"scorer", scorer.Name, "placement", placementName, "problems", problems)
			continue
		}
		if _, loaded := selectedClustersByPlacement[placementName]; loaded {
			continue
		}
		selectedClusters, err := readSelectedClusters(
			ctx, r.Client, r.Namespace, placementName,
		)
		if err != nil {
			return ctrl.Result{}, err
		}
		selectedClustersByPlacement[placementName] = selectedClusters
	}

	// Build summary per cluster from legacy configuration or scorer-specific Placement decisions.
	clusterToSummaries := buildClusterToSummariesWithPlacements(
		clusterNames, scorerList.Items, maskMap, selectedClustersByPlacement, configExists,
	)
	klog.InfoS("Cluster to Summaries Mapping", "mapping", clusterToSummaries)

	// update or create ManifestWork per installed add-on. The add-on namespace
	// is the managed cluster name and status.namespace is the agent install
	// (ConfigMap) namespace.
	var reconcileErrors []error
	for i := range installedDSFAddons {
		addon := installedDSFAddons[i]
		clusterName := addon.Namespace
		if addon.Status.Namespace == "" {
			// The agent install namespace is not known until the add-on reports
			// it. Skip the cluster; the add-on watch requeues the config once
			// status.namespace is set.
			continue
		}
		currentSummaries := clusterToSummaries[clusterName]
		err := updateConfigManifestWork(ctx, r.Client, r.ManifestWorkReader, clusterName, addon, addon.Status.Namespace, currentSummaries, !configDeleting)
		if err != nil {
			klog.ErrorS(err, "Failed to update ManifestWork for cluster", "cluster", clusterName)
			reconcileErrors = append(reconcileErrors, fmt.Errorf("failed to update ManifestWork for cluster %s: %w", clusterName, err))
		}
	}
	if len(reconcileErrors) > 0 {
		return ctrl.Result{}, joinErrors(reconcileErrors)
	}

	// Keep the finalizer until every cluster has been reconciled. If any write failed,
	// the returned error retries cleanup while preserving the config finalizer.
	if configDeleting && controllerutil.ContainsFinalizer(&config, dsFinalizer) {
		controllerutil.RemoveFinalizer(&config, dsFinalizer)
		if err := r.Update(ctx, &config); err != nil && !errors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
	}
	return ctrl.Result{}, nil
}

func joinErrors(errs []error) error {
	return stderrors.Join(errs...)
}

// SetupWithManager sets up the controller with the Manager.
func (r *DynamicScoringConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Namespace == "" {
		return fmt.Errorf("controller namespace must be set")
	}
	if r.ManifestWorkReader == nil {
		return fmt.Errorf("ManifestWork reader must be set")
	}
	// Register the placementRef index on the manager's DynamicScorer cache so
	// Placement/PlacementDecision event handling can look up only the scorers
	// that reference the event's Placement instead of listing them all.
	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(),
		&dynamicscoringv1alpha1.DynamicScorer{},
		scorerPlacementRefIndex,
		dynamicScorerPlacementRefIndex,
	); err != nil {
		return fmt.Errorf("registering %q index on DynamicScorer: %w", scorerPlacementRefIndex, err)
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&dynamicscoringv1alpha1.DynamicScoringConfig{}).
		Named("dynamicscoringconfig").
		Watches(
			&dynamicscoringv1alpha1.DynamicScorer{}, // Watch for changes in DynamicScorer
			r.enqueueConfigForNamespacedObject(),
		).
		Watches(
			&placementv1beta1.Placement{},
			r.enqueueConfigForPlacement(),
		).
		Watches(
			&placementv1beta1.PlacementDecision{},
			r.enqueueConfigForPlacementDecision(),
		).
		Watches(
			&addonapiv1beta1.ManagedClusterAddOn{},
			r.enqueueConfigForManagedClusterAddOn(),
		).
		Complete(r)
}

func (r *DynamicScoringConfigReconciler) enqueueConfigForManagedClusterAddOn() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(r.mapConfigRequestForAddon)
}

// mapConfigRequestForAddon maps add-on events to the singleton config request.
// Add-ons with other names are ignored. Events fire for every add-on change,
// including status updates that set status.namespace, so Reconcile retries
// clusters it previously skipped for lacking an install namespace.
func (r *DynamicScoringConfigReconciler) mapConfigRequestForAddon(_ context.Context, obj client.Object) []ctrl.Request {
	if obj.GetName() != common.DynamicScoringAddonName {
		return nil
	}
	return []ctrl.Request{r.configRequest()}
}

func (r *DynamicScoringConfigReconciler) enqueueConfigForNamespacedObject() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(
		func(_ context.Context, obj client.Object) []ctrl.Request {
			if obj.GetNamespace() != r.Namespace {
				return nil
			}
			return []ctrl.Request{r.configRequest()}
		},
	)
}

func (r *DynamicScoringConfigReconciler) enqueueConfigForPlacement() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(r.mapConfigRequestForPlacement)
}

// mapConfigRequestForPlacement maps Placement events to the singleton config
// request, but only when a DynamicScorer references the Placement and the
// event is in the controller namespace.
func (r *DynamicScoringConfigReconciler) mapConfigRequestForPlacement(ctx context.Context, obj client.Object) []ctrl.Request {
	if obj.GetNamespace() != r.Namespace {
		return nil
	}
	if r.hasScorerReferencingPlacement(ctx, obj.GetName()) {
		return []ctrl.Request{r.configRequest()}
	}
	return nil
}

func (r *DynamicScoringConfigReconciler) enqueueConfigForPlacementDecision() handler.EventHandler {
	return handler.EnqueueRequestsFromMapFunc(r.mapConfigRequestForPlacementDecision)
}

// mapConfigRequestForPlacementDecision maps PlacementDecision events to the
// singleton config request, but only when a DynamicScorer references the
// Placement named by the decision's label and the event is in the controller
// namespace.
func (r *DynamicScoringConfigReconciler) mapConfigRequestForPlacementDecision(ctx context.Context, obj client.Object) []ctrl.Request {
	if obj.GetNamespace() != r.Namespace {
		return nil
	}
	placementName := obj.GetLabels()[placementv1beta1.PlacementLabel]
	if placementName == "" {
		return nil
	}
	if r.hasScorerReferencingPlacement(ctx, placementName) {
		return []ctrl.Request{r.configRequest()}
	}
	return nil
}

// dynamicScorerPlacementRefIndex extracts the referenced Placement name from a
// DynamicScorer for the scorerPlacementRefIndex cache field index.
func dynamicScorerPlacementRefIndex(obj client.Object) []string {
	scorer, ok := obj.(*dynamicscoringv1alpha1.DynamicScorer)
	if !ok || scorer.Spec.PlacementRef == nil {
		return nil
	}
	return []string{scorer.Spec.PlacementRef.Name}
}

// hasScorerReferencingPlacement reports whether any DynamicScorer in the
// controller namespace references the named Placement, using the
// scorerPlacementRefIndex cache field index so only matching scorers are
// returned.
func (r *DynamicScoringConfigReconciler) hasScorerReferencingPlacement(ctx context.Context, placementName string) bool {
	if placementName == "" {
		return false
	}
	var scorers dynamicscoringv1alpha1.DynamicScorerList
	if err := r.List(ctx, &scorers,
		client.InNamespace(r.Namespace),
		client.MatchingFields{scorerPlacementRefIndex: placementName},
	); err != nil {
		klog.ErrorS(err, "Failed to list DynamicScorers for Placement", "namespace", r.Namespace)
		// Fail-safe: reconcile anyway so the controller surfaces and retries
		// transient read/index errors instead of silently missing updates.
		return true
	}
	return len(scorers.Items) > 0
}

func (r *DynamicScoringConfigReconciler) configRequest() ctrl.Request {
	return ctrl.Request{NamespacedName: client.ObjectKey{
		Name:      common.DynamicScoringConfigName,
		Namespace: r.Namespace,
	}}
}

func readSelectedClusters(ctx context.Context, reader client.Reader, namespace, placementName string) (selectedClusters, error) {
	clusters := make(selectedClusters)
	var placement placementv1beta1.Placement
	if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: placementName}, &placement); err != nil {
		if errors.IsNotFound(err) {
			return clusters, nil
		}
		return nil, fmt.Errorf("failed to get Placement %s/%s: %w", namespace, placementName, err)
	}

	var decisions placementv1beta1.PlacementDecisionList
	if err := reader.List(ctx, &decisions,
		client.InNamespace(namespace),
		client.MatchingLabels{placementv1beta1.PlacementLabel: placementName},
	); err != nil {
		return nil, fmt.Errorf("failed to list PlacementDecisions for %s/%s: %w", namespace, placementName, err)
	}
	for _, decision := range decisions.Items {
		for _, clusterDecision := range decision.Status.Decisions {
			if clusterDecision.ClusterName != "" {
				clusters[clusterDecision.ClusterName] = struct{}{}
			}
		}
	}
	return clusters, nil
}

func buildMaskMap(masks []common.Mask) map[string]struct{} {
	m := make(map[string]struct{}, len(masks))
	for _, mask := range masks {
		key := mask.ClusterName + "/" + mask.ScoreName
		m[key] = struct{}{}
	}
	return m
}

func isMasked(maskMap map[string]struct{}, clusterName, scoreName string) bool {
	key := clusterName + "/" + scoreName
	_, exists := maskMap[key]
	return exists
}

func isValidURL(s string) bool {
	parsed, err := url.ParseRequestURI(s)
	return err == nil && parsed.Scheme != "" && parsed.Host != ""
}

func buildClusterToSummariesWithPlacements(
	clusterNames []string,
	scorers []dynamicscoringv1alpha1.DynamicScorer,
	maskMap map[string]struct{},
	selectedClustersByPlacement map[string]selectedClusters,
	configExists bool,
) map[string][]common.ScorerSummary {
	clusterToSummaries := make(map[string][]common.ScorerSummary, len(clusterNames))
	for _, clusterName := range clusterNames {
		currentSummaries := []common.ScorerSummary{}

		// build summaries for the cluster
		// each element represents one scorer's summary
		for _, scorer := range scorers {
			if !configExists && scorer.Spec.PlacementRef == nil {
				continue
			}
			if scorer.Spec.PlacementRef != nil {
				if _, selected := selectedClustersByPlacement[scorer.Spec.PlacementRef.Name][clusterName]; !selected {
					continue
				}
			}
			// validate required fields
			scoreName, err := getValidScoreName(scorer)
			if err != nil {
				klog.ErrorS(err, "Failed to get valid Score Name", "scorer", scorer.Name)
				continue
			}

			if scorer.Spec.PlacementRef == nil && isMasked(maskMap, clusterName, scoreName) {
				continue
			}

			if scorer.Status.HealthStatus != common.ScorerHealthStatusActive {
				continue
			}

			if scorer.Status.LastSyncedConfig == nil && scorer.Spec.ConfigSyncMode == common.ConfigSyncModeFull {
				klog.ErrorS(nil, "LastSyncedConfig is nil for scorer", "scorer", scorer.Name)
				continue
			}

			sourceType, err := getValidSourceType(scorer)
			if err != nil {
				klog.ErrorS(err, "Failed to get valid Source Type", "scorer", scorer.Name)
				continue
			}

			sourceFullEndpoint, err := getValidSourceFullEndpoint(scorer)
			if err != nil {
				klog.ErrorS(err, "Failed to get valid Source Full Endpoint", "scorer", scorer.Name)
				if sourceType != common.SourceTypeNone {
					continue
				}
			}
			sourceEndpointAuthName, sourceEndpointAuthKey, err := getValidSourceAuthSecretRef(scorer)
			if err != nil {
				klog.ErrorS(err, "Failed to get valid Source Auth Secret Ref", "scorer", scorer.Name)
				if sourceType != common.SourceTypeNone {
					continue
				}
			}

			scoringFullEndpoint, err := getValidScoringFullEndpoint(scorer)
			if err != nil {
				klog.ErrorS(err, "Failed to get valid Source Full Endpoint", "scorer", scorer.Name)
				continue
			}
			scoringEndpointAuthName, scoringEndpointAuthKey, err := getValidScoringAuthSecretRef(scorer)
			if err != nil {
				klog.ErrorS(err, "Failed to get valid Scoring Auth Secret Ref", "scorer", scorer.Name)
				continue
			}

			sourceQuery, err := getValidSourceQuery(scorer)
			if err != nil {
				klog.ErrorS(err, "Failed to get valid Source Query", "scorer", scorer.Name)
				if sourceType != common.SourceTypeNone {
					continue
				}
			}

			sourceRange, err := getValidSourceRange(scorer)
			if err != nil {
				klog.ErrorS(err, "Failed to get valid Source Range", "scorer", scorer.Name)
				if sourceType != common.SourceTypeNone {
					continue
				}
			}

			sourceStep, err := getValidSourceStep(scorer)
			if err != nil {
				klog.ErrorS(err, "Failed to get valid Source Step", "scorer", scorer.Name)
				if sourceType != common.SourceTypeNone {
					continue
				}
			}

			scoringInterval, err := getValidScoringInterval(scorer)
			if err != nil {
				klog.ErrorS(err, "Failed to get valid Scoring Interval", "scorer", scorer.Name)
				continue
			}

			location, err := getValidLocation(scorer)
			if err != nil {
				klog.ErrorS(err, "Failed to get valid Location", "scorer", scorer.Name)
				continue
			}

			scoreDestination, err := getValidScoreDestination(scorer)
			if err != nil {
				klog.ErrorS(err, "Failed to get valid Score Destination", "scorer", scorer.Name)
				continue
			}

			scoreDimensionFormat := getValidScoreDimentionFormat(scorer)

			// build summary
			summary := common.ScorerSummary{
				Name:                    scorer.Name,
				ScoreName:               scoreName,
				IncludeClusterName:      getValidIncludeClusterName(scorer),
				SourceType:              sourceType,
				SourceEndpoint:          sourceFullEndpoint,
				SourceEndpointAuthName:  sourceEndpointAuthName,
				SourceEndpointAuthKey:   sourceEndpointAuthKey,
				SourceQuery:             sourceQuery,
				SourceRange:             sourceRange,
				SourceStep:              sourceStep,
				ScoringEndpoint:         scoringFullEndpoint,
				ScoringEndpointAuthName: scoringEndpointAuthName,
				ScoringEndpointAuthKey:  scoringEndpointAuthKey,
				ScoringInterval:         scoringInterval,
				Location:                location,
				ScoreDestination:        scoreDestination,
				ScoreDimensionFormat:    scoreDimensionFormat,
			}
			currentSummaries = append(currentSummaries, summary)
			klog.InfoS("Scorer Summary", "summary", summary)
		}
		clusterToSummaries[clusterName] = currentSummaries
	}
	return clusterToSummaries
}

func buildConfigManifestWorkForAddon(
	clusterName string,
	addonNamespace string,
	addon *addonapiv1beta1.ManagedClusterAddOn,
	scorerSummaryList []common.ScorerSummary,
) workv1.ManifestWork {
	summaryJSON, err := json.Marshal(scorerSummaryList)
	if err != nil {
		klog.ErrorS(err, "Failed to marshal summaries", "cluster", clusterName)
		return workv1.ManifestWork{} // Return empty ManifestWork on error
	}

	cm := &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{
			Kind:       "ConfigMap",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      common.DynamicScoringConfigName,
			Namespace: addonNamespace,
		},
		Data: map[string]string{
			"summaries": string(summaryJSON),
		},
	}

	manifest := workv1.ManifestWork{
		ObjectMeta: metav1.ObjectMeta{
			Name:      common.ManifestWorkConfigMapName,
			Namespace: clusterName,
		},
		Spec: workv1.ManifestWorkSpec{
			Workload: workv1.ManifestsTemplate{
				Manifests: []workv1.Manifest{
					{
						RawExtension: runtime.RawExtension{
							Object: cm,
						},
					},
				},
			},
		},
	}
	if addon != nil {
		ownerReference := metav1.NewControllerRef(addon, schema.GroupVersionKind{
			Group: addonapiv1beta1.GroupName, Version: addonapiv1beta1.GroupVersion.Version, Kind: "ManagedClusterAddOn",
		})
		// The add-on must be able to delete without waiting for ManifestWork
		// finalizers; garbage collection can remove the dependent work afterward.
		ownerReference.BlockOwnerDeletion = new(false)
		manifest.OwnerReferences = []metav1.OwnerReference{
			*ownerReference,
		}
	}
	return manifest
}

func updateConfigManifestWork(
	ctx context.Context,
	c client.Client,
	manifestWorkReader client.Reader,
	clusterName string,
	addon addonapiv1beta1.ManagedClusterAddOn,
	addonNamespace string,
	currentSummaries []common.ScorerSummary,
	createIfMissing bool,
) error {
	manifest := buildConfigManifestWorkForAddon(clusterName, addonNamespace, &addon, currentSummaries)
	var existing workv1.ManifestWork
	err := manifestWorkReader.Get(ctx, client.ObjectKeyFromObject(&manifest), &existing)
	if errors.IsNotFound(err) {
		if !createIfMissing {
			return nil
		}
		return c.Create(ctx, &manifest)
	}
	if err != nil {
		return err
	}
	if !existing.DeletionTimestamp.IsZero() {
		return fmt.Errorf("ManifestWork %s/%s is terminating; retrying after deletion", existing.Namespace, existing.Name)
	}
	if manifestWorkMatches(existing, manifest) {
		klog.InfoS("No change in scorer config ManifestWork, skipping update", "cluster", clusterName)
		return nil
	}

	// Update the fetched object in place so we preserve finalizers and any
	// metadata/spec fields added by the work controllers; only the fields
	// this controller owns are overwritten.
	existing.OwnerReferences = manifest.OwnerReferences
	existing.Spec.Workload = manifest.Spec.Workload
	return c.Update(ctx, &existing)
}

func manifestWorkMatches(existing, desired workv1.ManifestWork) bool {
	if !reflect.DeepEqual(existing.OwnerReferences, desired.OwnerReferences) ||
		len(existing.Spec.Workload.Manifests) != len(desired.Spec.Workload.Manifests) {
		return false
	}
	for i := range existing.Spec.Workload.Manifests {
		existingObject, err := configMapFromManifest(existing.Spec.Workload.Manifests[i].RawExtension)
		if err != nil {
			return false
		}
		desiredObject, err := configMapFromManifest(desired.Spec.Workload.Manifests[i].RawExtension)
		if err != nil {
			return false
		}
		if !reflect.DeepEqual(existingObject, desiredObject) {
			return false
		}
	}
	return true
}

func configMapFromManifest(manifest runtime.RawExtension) (corev1.ConfigMap, error) {
	var configMap corev1.ConfigMap
	if manifest.Object != nil {
		serialized, err := json.Marshal(manifest.Object)
		if err != nil {
			return configMap, err
		}
		// Assign before returning: the combined form relies on unspecified
		// operand evaluation order.
		err = json.Unmarshal(serialized, &configMap)
		return configMap, err
	}
	if len(manifest.Raw) == 0 {
		return configMap, fmt.Errorf("manifest has neither Object nor Raw content")
	}
	err := json.Unmarshal(manifest.Raw, &configMap)
	return configMap, err
}

func getValidIncludeClusterName(scorer dynamicscoringv1alpha1.DynamicScorer) bool {
	if scorer.Status.LastSyncedConfig != nil && scorer.Status.LastSyncedConfig.IncludeClusterName != nil {
		return *scorer.Status.LastSyncedConfig.IncludeClusterName
	}
	if scorer.Spec.IncludeClusterName != nil {
		return *scorer.Spec.IncludeClusterName
	}
	return false
}

func getValidSourceType(scorer dynamicscoringv1alpha1.DynamicScorer) (common.SourceType, error) {
	if scorer.Status.LastSyncedConfig != nil && scorer.Status.LastSyncedConfig.Source.Type != "" {
		return scorer.Status.LastSyncedConfig.Source.Type, nil
	} else if scorer.Spec.Source.Type != "" {
		return scorer.Spec.Source.Type, nil
	}
	return "", fmt.Errorf("failed to fetch valid sourceType")
}

func getValidSourceFullEndpoint(scorer dynamicscoringv1alpha1.DynamicScorer) (string, error) {
	parsedConfigURL, err := url.Parse(scorer.Spec.ConfigURL)
	if err != nil {
		return "", fmt.Errorf("failed to parse Config URL: %w", err)
	}

	var sourceHost, sourcePath string
	if scorer.Status.LastSyncedConfig != nil && scorer.Status.LastSyncedConfig.Source.Host != "" {
		sourceHost = scorer.Status.LastSyncedConfig.Source.Host
	} else if scorer.Spec.Source.Host != "" {
		sourceHost = scorer.Spec.Source.Host
	} else {
		sourceHost = parsedConfigURL.Scheme + "://" + parsedConfigURL.Host
	}

	if scorer.Status.LastSyncedConfig != nil && scorer.Status.LastSyncedConfig.Source.Path != "" {
		sourcePath = scorer.Status.LastSyncedConfig.Source.Path
	} else {
		sourcePath = scorer.Spec.Source.Path
	}

	fullEndpoint, err := url.JoinPath(sourceHost, sourcePath)
	if err != nil {
		return "", fmt.Errorf("failed to join source URL path: %w", err)
	}
	if !isValidURL(fullEndpoint) {
		return "", fmt.Errorf("invalid Source Full URL: %s", fullEndpoint)
	}
	return fullEndpoint, nil
}

func getValidScoringFullEndpoint(scorer dynamicscoringv1alpha1.DynamicScorer) (string, error) {
	parsedConfigURL, err := url.Parse(scorer.Spec.ConfigURL)
	if err != nil {
		return "", fmt.Errorf("failed to parse Config URL: %w", err)
	}

	var scoringHost, scoringPath string
	if scorer.Status.LastSyncedConfig != nil && scorer.Status.LastSyncedConfig.Scoring.Host != "" {
		scoringHost = scorer.Status.LastSyncedConfig.Scoring.Host
	} else if scorer.Spec.Scoring.Host != "" {
		scoringHost = scorer.Spec.Scoring.Host
	} else {
		scoringHost = parsedConfigURL.Scheme + "://" + parsedConfigURL.Host
	}

	if scorer.Status.LastSyncedConfig != nil && scorer.Status.LastSyncedConfig.Scoring.Path != "" {
		scoringPath = scorer.Status.LastSyncedConfig.Scoring.Path
	} else {
		scoringPath = scorer.Spec.Scoring.Path
	}

	fullEndpoint, err := url.JoinPath(scoringHost, scoringPath)
	if err != nil {
		return "", fmt.Errorf("failed to join scoring URL path: %w", err)
	}
	if !isValidURL(fullEndpoint) {
		return "", fmt.Errorf("invalid Scoring Full URL: %s", fullEndpoint)
	}
	return fullEndpoint, nil
}

func getValidSourceAuthSecretRef(scorer dynamicscoringv1alpha1.DynamicScorer) (string, string, error) {
	if scorer.Spec.Source.Auth == nil {
		return "", "", nil
	} else if scorer.Spec.Source.Auth.TokenSecretRef.Name == "" {
		return "", "", fmt.Errorf("source auth secret ref name is empty")
	} else if scorer.Spec.Source.Auth.TokenSecretRef.Key == "" {
		return "", "", fmt.Errorf("source auth secret ref key is empty")
	}
	return scorer.Spec.Source.Auth.TokenSecretRef.Name, scorer.Spec.Source.Auth.TokenSecretRef.Key, nil
}
func getValidScoringAuthSecretRef(scorer dynamicscoringv1alpha1.DynamicScorer) (string, string, error) {
	if scorer.Spec.Scoring.Auth == nil {
		return "", "", nil
	} else if scorer.Spec.Scoring.Auth.TokenSecretRef.Name == "" {
		return "", "", fmt.Errorf("scoring auth secret ref name is empty")
	} else if scorer.Spec.Scoring.Auth.TokenSecretRef.Key == "" {
		return "", "", fmt.Errorf("scoring auth secret ref key is empty")
	}
	return scorer.Spec.Scoring.Auth.TokenSecretRef.Name, scorer.Spec.Scoring.Auth.TokenSecretRef.Key, nil
}

func getValidScoreName(scorer dynamicscoringv1alpha1.DynamicScorer) (string, error) {
	if scorer.Status.LastSyncedConfig != nil && scorer.Status.LastSyncedConfig.Scoring.Params.Name != "" {
		return scorer.Status.LastSyncedConfig.Scoring.Params.Name, nil
	} else if scorer.Spec.Scoring.Params != nil && scorer.Spec.Scoring.Params.Name != "" {
		return scorer.Spec.Scoring.Params.Name, nil
	}
	return "", fmt.Errorf("failed to fetch valid scoreName")
}

func getValidSourceQuery(scorer dynamicscoringv1alpha1.DynamicScorer) (string, error) {
	if scorer.Status.LastSyncedConfig != nil && scorer.Status.LastSyncedConfig.Source.Params.Query != "" {
		return scorer.Status.LastSyncedConfig.Source.Params.Query, nil
	} else if scorer.Spec.Source.Params != nil && scorer.Spec.Source.Params.Query != "" {
		return scorer.Spec.Source.Params.Query, nil
	}
	return "", fmt.Errorf("failed to fetch valid sourceQuery")
}

func getValidSourceRange(scorer dynamicscoringv1alpha1.DynamicScorer) (int, error) {
	if scorer.Status.LastSyncedConfig != nil && scorer.Status.LastSyncedConfig.Source.Params.Range > 0 {
		return scorer.Status.LastSyncedConfig.Source.Params.Range, nil
	} else if scorer.Spec.Source.Params != nil && scorer.Spec.Source.Params.Range > 0 {
		return scorer.Spec.Source.Params.Range, nil
	}
	return 0, fmt.Errorf("failed to fetch valid sourceRange")
}

func getValidSourceStep(scorer dynamicscoringv1alpha1.DynamicScorer) (int, error) {
	if scorer.Status.LastSyncedConfig != nil && scorer.Status.LastSyncedConfig.Source.Params.Step > 0 {
		return scorer.Status.LastSyncedConfig.Source.Params.Step, nil
	} else if scorer.Spec.Source.Params != nil && scorer.Spec.Source.Params.Step > 0 {
		return scorer.Spec.Source.Params.Step, nil
	}
	return 0, fmt.Errorf("failed to fetch valid sourceStep")
}

func getValidScoringInterval(scorer dynamicscoringv1alpha1.DynamicScorer) (int, error) {
	if scorer.Status.LastSyncedConfig != nil && scorer.Status.LastSyncedConfig.Scoring.Params.Interval > 0 {
		return scorer.Status.LastSyncedConfig.Scoring.Params.Interval, nil
	} else if scorer.Spec.Scoring.Params != nil && scorer.Spec.Scoring.Params.Interval > 0 {
		return scorer.Spec.Scoring.Params.Interval, nil
	}
	return 0, fmt.Errorf("failed to fetch valid scoringInterval")
}

func getValidLocation(scorer dynamicscoringv1alpha1.DynamicScorer) (common.Location, error) {
	if scorer.Spec.Location != "" {
		return scorer.Spec.Location, nil
	}
	return "", fmt.Errorf("failed to fetch valid location")
}

func getValidScoreDestination(scorer dynamicscoringv1alpha1.DynamicScorer) (common.ScoreDestination, error) {
	if scorer.Spec.ScoreDestination != "" {
		return scorer.Spec.ScoreDestination, nil
	}
	return "", fmt.Errorf("failed to fetch valid scoreDestination")
}

func getValidScoreDimentionFormat(scorer dynamicscoringv1alpha1.DynamicScorer) string {
	if scorer.Spec.ScoreDimensionFormat != "" {
		return scorer.Spec.ScoreDimensionFormat
	}
	return "${scoreName}"
}
