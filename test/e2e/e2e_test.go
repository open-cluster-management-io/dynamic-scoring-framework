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

package e2e

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"open-cluster-management.io/dynamic-scoring/test/utils"
)

const (
	loopbackClusterName  = "loopback"
	hubNamespace         = "open-cluster-management"
	addonNamespace       = "dynamic-scoring"
	customAddonNamespace = "custom-dynamic-scoring"
	scorerNamespace      = "dsf-e2e-scorer"
	addonName            = "dynamic-scoring-framework"
	helmReleaseName      = "dynamic-scoring-framework-e2e"
)

var _ = Describe("Dynamic Scoring Framework chart", Ordered, func() {
	BeforeAll(func() {
		By("bootstrapping an OCM hub and registering it as a loopback managed cluster")
		Expect(bootstrapOCM()).To(Succeed())

		By("creating the shared mock scorer outside the add-on install namespaces")
		_, err := utils.Run(exec.Command("kubectl", "create", "namespace", scorerNamespace))
		Expect(err).NotTo(HaveOccurred(), "mock scorer namespace should be created")
		DeferCleanup(func() {
			_, err := utils.Run(exec.Command(
				"kubectl", "delete", "namespace", scorerNamespace,
				"--ignore-not-found", "--wait=true", "--timeout=2m",
			))
			Expect(err).NotTo(HaveOccurred(), "mock scorer namespace should be deleted")
		})
		response := `{"results":[{"metric":{},"score":42}]}`
		_, err = utils.Run(exec.Command(
			"kubectl", "create", "deployment", "dsf-e2e-scorer",
			"--namespace", scorerNamespace, "--image", e2eMockScorerImage(),
			"--", "/http-echo", "-listen=:8080", "-text="+response,
		))
		Expect(err).NotTo(HaveOccurred(), "mock scorer Deployment should be created")
		_, err = utils.Run(exec.Command(
			"kubectl", "expose", "deployment", "dsf-e2e-scorer", "--namespace", scorerNamespace,
			"--name", "dsf-e2e-scorer", "--port=8080", "--target-port=8080",
		))
		Expect(err).NotTo(HaveOccurred(), "mock scorer Service should be created")
		_, err = utils.Run(exec.Command(
			"kubectl", "rollout", "status", "deployment/dsf-e2e-scorer",
			"--namespace", scorerNamespace, "--timeout=5m",
		))
		Expect(err).NotTo(HaveOccurred(), "mock scorer should become ready")

		By("creating the optional hub registry pull secret used by the spoke agent defaults")
		Expect(createHubPullSecret()).To(Succeed())

		By("installing the chart with the locally built controller images")
		Expect(installChart()).To(Succeed())
	})

	AfterAll(func() {
		By("uninstalling the Dynamic Scoring Framework chart")
		helm := os.Getenv("HELM")
		if helm == "" {
			helm = "helm"
		}
		if _, err := utils.Run(exec.Command(
			helm, "uninstall", helmReleaseName, "--namespace", hubNamespace,
		)); err != nil {
			_, _ = fmt.Fprintf(GinkgoWriter, "warning: failed to uninstall chart: %v\n", err)
		}
	})

	AfterEach(func() {
		if !CurrentSpecReport().Failed() {
			return
		}

		By("collecting cluster state for debugging")
		for _, args := range [][]string{
			{"get", "pods", "--all-namespaces", "-o", "wide"},
			{"get", "managedclusters"},
			{"get", "managedclusteraddons", "--all-namespaces"},
			{"get", "manifestworks", "--all-namespaces"},
			{"get", "dynamicscorers", "--all-namespaces"},
			{"get", "dynamicscoringconfigs", "--all-namespaces"},
			{"get", "addonplacementscores", "--all-namespaces"},
			{"get", "events", "--all-namespaces", "--sort-by=.lastTimestamp"},
		} {
			output, err := utils.Run(exec.Command("kubectl", args...))
			if err != nil {
				_, _ = fmt.Fprintf(GinkgoWriter, "debug command %q failed: %v\n", args, err)
				continue
			}
			_, _ = fmt.Fprintf(GinkgoWriter, "$ kubectl %s\n%s\n", strings.Join(args, " "), output)
		}
	})

	It("starts both hub controllers", func() {
		for _, deployment := range []string{
			"dynamic-scoring-framework-controller",
			"dynamic-scoring-addon-controller",
		} {
			_, err := utils.Run(exec.Command(
				"kubectl", "rollout", "status", "deployment/"+deployment,
				"--namespace", hubNamespace, "--timeout=5m",
			))
			Expect(err).NotTo(HaveOccurred(), "deployment %s should become available", deployment)
		}
	})

	It("deploys the spoke agent without an AddOnDeploymentConfig", func() {
		By("waiting for OCM to enable the add-on on the loopback managed cluster")
		_, err := utils.Run(exec.Command(
			"kubectl", "wait", "--for=condition=Available",
			"managedclusteraddon/"+addonName, "--namespace", loopbackClusterName, "--timeout=5m",
		))
		Expect(err).NotTo(HaveOccurred(), "ManagedClusterAddOn should become available")

		By("waiting for the agent deployment in its default namespace")
		_, err = utils.Run(exec.Command(
			"kubectl", "rollout", "status", "deployment/dynamic-scoring-agent",
			"--namespace", addonNamespace, "--timeout=5m",
		))
		Expect(err).NotTo(HaveOccurred(), "spoke agent Deployment should become available")

		By("checking that the agent uses the environment-default image")
		image, err := utils.Run(exec.Command(
			"kubectl", "get", "deployment", "dynamic-scoring-agent", "--namespace", addonNamespace,
			"-o", "jsonpath={.spec.template.spec.containers[0].image}",
		))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(image)).To(Equal(e2eAddonImage()))

		By("checking that OCM did not attach any AddOnDeploymentConfig")
		configs, err := utils.Run(exec.Command(
			"kubectl", "get", "managedclusteraddon", addonName, "--namespace", loopbackClusterName,
			"-o", "jsonpath={.spec.configs}",
		))
		Expect(err).NotTo(HaveOccurred())
		Expect(strings.TrimSpace(configs)).To(BeEmpty())
	})

	It("sends a score from a mock scorer without Prometheus", func() {
		By("registering a scorer with no source data and an AddOnPlacementScore destination")
		manifest := fmt.Sprintf(`apiVersion: dynamic-scoring.open-cluster-management.io/v1alpha1
kind: DynamicScoringConfig
metadata:
  name: dynamic-scoring-config
  namespace: %s
spec:
  masks: []
---
apiVersion: dynamic-scoring.open-cluster-management.io/v1alpha1
kind: DynamicScorer
metadata:
  name: e2e-static-scorer
  namespace: %s
spec:
  description: Static scorer used by the e2e test
  configURL: http://dsf-e2e-scorer.%s.svc.cluster.local:8080/config
  configSyncMode: None
  location: Internal
  scoreDestination: AddOnPlacementScore
  scoreDimensionFormat: "${scoreName}"
  source:
    type: None
  scoring:
    host: http://dsf-e2e-scorer.%s.svc.cluster.local:8080
    path: /scoring
    params:
      name: e2e-static-score
      interval: 2
`, hubNamespace, hubNamespace, scorerNamespace, scorerNamespace)
		apply := exec.Command("kubectl", "apply", "-f", "-")
		apply.Stdin = strings.NewReader(manifest)
		_, err := utils.Run(apply)
		Expect(err).NotTo(HaveOccurred(), "DynamicScorer should be applied")

		By("waiting for the hub to mark the scorer active")
		Eventually(func() string {
			return kubectlJSONPath(
				"get", "dynamicscorer", "e2e-static-scorer", "--namespace", hubNamespace,
				"-o", "jsonpath={.status.healthStatus}",
			)
		}).WithTimeout(3 * time.Minute).WithPolling(2 * time.Second).Should(Equal("Active"))

		By("waiting for the static score to reach the managed cluster")
		Eventually(func() string {
			return kubectlJSONPath(
				"get", "addonplacementscores", "e2e-static-score", "--namespace", loopbackClusterName,
				"-o", "jsonpath={.status.scores[0].value}",
			)
		}).WithTimeout(3 * time.Minute).WithPolling(2 * time.Second).Should(Equal("42"))
	})

	It("sends a placement-backed scorer only to its Placement decisions", func() {
		By("ensuring this test starts without the singleton distribution config")
		_, err := utils.Run(exec.Command(
			"kubectl", "delete", "dynamicscoringconfig", "dynamic-scoring-config",
			"--namespace", hubNamespace, "--ignore-not-found",
		))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() string {
			return kubectlJSONPath(
				"get", "dynamicscoringconfig", "dynamic-scoring-config", "--namespace", hubNamespace,
				"-o", "jsonpath={.metadata.name}",
			)
		}).WithTimeout(time.Minute).WithPolling(time.Second).Should(BeEmpty())

		defer func() {
			for _, args := range [][]string{
				{"delete", "dynamicscorer", "e2e-placement-scorer", "--namespace", hubNamespace, "--ignore-not-found"},
				{"delete", "placement", "e2e-score-placement", "--namespace", hubNamespace, "--ignore-not-found"},
				{
					"delete", "placementdecision", "-l",
					"cluster.open-cluster-management.io/placement=e2e-score-placement",
					"--namespace", hubNamespace, "--ignore-not-found",
				},
				{"delete", "addonplacementscores", "e2e-placement-score", "--namespace", loopbackClusterName, "--ignore-not-found"},
			} {
				_, _ = utils.Run(exec.Command("kubectl", args...))
			}
		}()

		By("creating a Placement and its managed-cluster decision")
		manifest := fmt.Sprintf(`apiVersion: cluster.open-cluster-management.io/v1beta1
kind: Placement
metadata:
  name: e2e-score-placement
  namespace: %s
spec: {}
---
apiVersion: dynamic-scoring.open-cluster-management.io/v1alpha1
kind: DynamicScorer
metadata:
  name: e2e-placement-scorer
  namespace: %s
spec:
  description: Placement-backed scorer used by the e2e test
  configURL: http://dsf-e2e-scorer.%s.svc.cluster.local:8080/config
  configSyncMode: None
  placementRef:
    name: e2e-score-placement
  location: Internal
  scoreDestination: AddOnPlacementScore
  source:
    type: None
  scoring:
    host: http://dsf-e2e-scorer.%s.svc.cluster.local:8080
    path: /scoring
    params:
      name: e2e-placement-score
      interval: 2
`, hubNamespace, hubNamespace, scorerNamespace, scorerNamespace)
		apply := exec.Command("kubectl", "apply", "-f", "-")
		apply.Stdin = strings.NewReader(manifest)
		_, err = utils.Run(apply)
		Expect(err).NotTo(HaveOccurred())

		By("waiting for the score to reach the selected managed cluster")
		Eventually(func() string {
			return kubectlJSONPath(
				"get", "addonplacementscores", "e2e-placement-score", "--namespace", loopbackClusterName,
				"-o", "jsonpath={.status.scores[0].value}",
			)
		}).WithTimeout(3 * time.Minute).WithPolling(2 * time.Second).Should(Equal("42"))

		By("removing the Placement and verifying the scorer worker stops")
		stopsBeforeRemoval := strings.Count(agentLogs(), "Stopped scoring worker for e2e-placement-score")
		_, err = utils.Run(exec.Command(
			"kubectl", "get", "managedclustersetbinding", "global", "--namespace", hubNamespace,
		))
		Expect(err).NotTo(HaveOccurred(), "the test namespace should have the global ManagedClusterSetBinding")
		_, err = utils.Run(exec.Command(
			"kubectl", "delete", "placement", "e2e-score-placement", "--namespace", hubNamespace,
		))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() int {
			return strings.Count(agentLogs(), "Stopped scoring worker for e2e-placement-score")
		}).WithTimeout(60 * time.Second).WithPolling(time.Second).
			Should(BeNumerically(">", stopsBeforeRemoval))
	})

	It("combines legacy and placement-backed scorers in one ManifestWork", func() {
		defer func() {
			for _, args := range [][]string{
				{
					"delete", "dynamicscorer", "e2e-mixed-legacy", "e2e-mixed-placed",
					"--namespace", hubNamespace, "--ignore-not-found",
				},
				{"delete", "dynamicscoringconfig", "dynamic-scoring-config", "--namespace", hubNamespace, "--ignore-not-found"},
				{"delete", "placement", "e2e-mixed-placement", "--namespace", hubNamespace, "--ignore-not-found"},
				{
					"delete", "placementdecision", "-l",
					"cluster.open-cluster-management.io/placement=e2e-mixed-placement",
					"--namespace", hubNamespace, "--ignore-not-found",
				},
				{
					"delete", "addonplacementscores", "e2e-mixed-legacy-score", "e2e-mixed-placed-score",
					"--namespace", loopbackClusterName, "--ignore-not-found",
				},
			} {
				_, _ = utils.Run(exec.Command("kubectl", args...))
			}
		}()

		By("creating a legacy config with a mask for the legacy scorer")
		legacyManifest := fmt.Sprintf(`apiVersion: dynamic-scoring.open-cluster-management.io/v1alpha1
kind: DynamicScoringConfig
metadata:
  name: dynamic-scoring-config
  namespace: %s
spec:
  masks:
  - clusterName: %s
    scoreName: e2e-mixed-legacy-score
`, hubNamespace, loopbackClusterName)
		apply := exec.Command("kubectl", "apply", "-f", "-")
		apply.Stdin = strings.NewReader(legacyManifest)
		_, err := utils.Run(apply)
		Expect(err).NotTo(HaveOccurred())

		By("creating a Placement and one scorer in each targeting mode")
		scorersManifest := fmt.Sprintf(`apiVersion: cluster.open-cluster-management.io/v1beta1
kind: Placement
metadata:
  name: e2e-mixed-placement
  namespace: %s
spec: {}
---
apiVersion: dynamic-scoring.open-cluster-management.io/v1alpha1
kind: DynamicScorer
metadata:
  name: e2e-mixed-legacy
  namespace: %s
spec:
  description: Legacy scorer in mixed-mode e2e test
  configURL: http://dsf-e2e-scorer.%s.svc.cluster.local:8080/config
  configSyncMode: None
  location: Internal
  scoreDestination: AddOnPlacementScore
  source:
    type: None
  scoring:
    host: http://dsf-e2e-scorer.%s.svc.cluster.local:8080
    path: /scoring
    params:
      name: e2e-mixed-legacy-score
      interval: 2
---
apiVersion: dynamic-scoring.open-cluster-management.io/v1alpha1
kind: DynamicScorer
metadata:
  name: e2e-mixed-placed
  namespace: %s
spec:
  description: Placement-backed scorer in mixed-mode e2e test
  configURL: http://dsf-e2e-scorer.%s.svc.cluster.local:8080/config
  configSyncMode: None
  placementRef:
    name: e2e-mixed-placement
  location: Internal
  scoreDestination: AddOnPlacementScore
  source:
    type: None
  scoring:
    host: http://dsf-e2e-scorer.%s.svc.cluster.local:8080
    path: /scoring
    params:
      name: e2e-mixed-placed-score
      interval: 2
`, hubNamespace, hubNamespace, scorerNamespace, scorerNamespace,
			hubNamespace, scorerNamespace, scorerNamespace)
		apply = exec.Command("kubectl", "apply", "-f", "-")
		apply.Stdin = strings.NewReader(scorersManifest)
		_, err = utils.Run(apply)
		Expect(err).NotTo(HaveOccurred())

		By("waiting for the placed scorer to run while the legacy scorer stays masked")
		Eventually(func() string {
			return kubectlJSONPath(
				"get", "addonplacementscores", "e2e-mixed-placed-score", "--namespace", loopbackClusterName,
				"-o", "jsonpath={.status.scores[0].value}",
			)
		}).WithTimeout(3 * time.Minute).WithPolling(2 * time.Second).Should(Equal("42"))
		Eventually(func() string {
			return kubectlJSONPath(
				"get", "addonplacementscores", "e2e-mixed-legacy-score", "--namespace", loopbackClusterName,
				"-o", "jsonpath={.metadata.name}",
			)
		}).WithTimeout(30 * time.Second).WithPolling(time.Second).Should(BeEmpty())

		By("checking that both targeting modes share one ManifestWork when the legacy scorer is unmasked")
		legacyManifest = fmt.Sprintf(`apiVersion: dynamic-scoring.open-cluster-management.io/v1alpha1
kind: DynamicScoringConfig
metadata:
  name: dynamic-scoring-config
  namespace: %s
spec:
  masks: []
`, hubNamespace)
		apply = exec.Command("kubectl", "apply", "-f", "-")
		apply.Stdin = strings.NewReader(legacyManifest)
		_, err = utils.Run(apply)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() []string {
			return manifestWorkScorerNames()
		}).WithTimeout(time.Minute).WithPolling(time.Second).
			Should(ConsistOf("e2e-static-scorer", "e2e-mixed-legacy", "e2e-mixed-placed"))

		By("confirming both scorers are running before deleting the singleton")
		Eventually(func() string {
			return kubectlJSONPath(
				"get", "addonplacementscores", "e2e-mixed-legacy-score", "--namespace", loopbackClusterName,
				"-o", "jsonpath={.status.scores[0].value}",
			)
		}).WithTimeout(30 * time.Second).WithPolling(time.Second).Should(Equal("42"))

		By("checking that a mask removes only the legacy scorer from the shared work")
		legacyManifest = fmt.Sprintf(`apiVersion: dynamic-scoring.open-cluster-management.io/v1alpha1
kind: DynamicScoringConfig
metadata:
  name: dynamic-scoring-config
  namespace: %s
spec:
  masks:
  - clusterName: %s
    scoreName: e2e-mixed-legacy-score
`, hubNamespace, loopbackClusterName)
		apply = exec.Command("kubectl", "apply", "-f", "-")
		apply.Stdin = strings.NewReader(legacyManifest)
		_, err = utils.Run(apply)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() string {
			return kubectlJSONPath(
				"get", "addonplacementscores", "e2e-mixed-legacy-score", "--namespace", loopbackClusterName,
				"-o", "jsonpath={.status.scores[0].value}",
			)
		}).WithTimeout(30 * time.Second).WithPolling(time.Second).Should(Equal("42"))
		Eventually(func() []string {
			return manifestWorkScorerNames()
		}).WithTimeout(time.Minute).WithPolling(time.Second).
			Should(ConsistOf("e2e-static-scorer", "e2e-mixed-placed"))

		By("deleting the singleton and confirming the placed scorer remains")
		_, err = utils.Run(exec.Command(
			"kubectl", "delete", "dynamicscoringconfig", "dynamic-scoring-config",
			"--namespace", hubNamespace,
		))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() []string {
			return manifestWorkScorerNames()
		}).WithTimeout(time.Minute).WithPolling(time.Second).
			Should(ConsistOf("e2e-mixed-placed"))
		_, err = utils.Run(exec.Command(
			"kubectl", "delete", "addonplacementscores", "e2e-mixed-placed-score",
			"--namespace", loopbackClusterName, "--ignore-not-found",
		))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() string {
			return kubectlJSONPath(
				"get", "addonplacementscores", "e2e-mixed-placed-score", "--namespace", loopbackClusterName,
				"-o", "jsonpath={.status.scores[0].value}",
			)
		}).WithTimeout(30 * time.Second).WithPolling(time.Second).Should(Equal("42"))
	})

	It("refreshes auth from referenced Secret events and stops when a Secret is invalid", func() {
		By("deploying an HTTP test server that records source and scoring authorization headers")
		_, err := utils.Run(exec.Command(
			"kubectl", "create", "deployment", "dsf-e2e-auth-server",
			"--namespace", addonNamespace, "--image", e2eAuthServerImage(),
		))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command(
			"kubectl", "expose", "deployment", "dsf-e2e-auth-server", "--namespace", addonNamespace,
			"--name", "dsf-e2e-auth-server", "--port=8080", "--target-port=8080",
		))
		Expect(err).NotTo(HaveOccurred())
		_, err = utils.Run(exec.Command(
			"kubectl", "rollout", "status", "deployment/dsf-e2e-auth-server",
			"--namespace", addonNamespace, "--timeout=5m",
		))
		Expect(err).NotTo(HaveOccurred())

		defer func() {
			for _, args := range [][]string{
				{"delete", "dynamicscorer", "e2e-secret-scorer", "--namespace", hubNamespace, "--ignore-not-found"},
				{"delete", "addonplacementscores", "e2e-secret-score", "--namespace", loopbackClusterName, "--ignore-not-found"},
				{"delete", "secret", "e2e-source-auth", "e2e-scoring-auth", "e2e-unrelated-secret",
					"--namespace", addonNamespace, "--ignore-not-found"},
				{"delete", "service", "dsf-e2e-auth-server", "--namespace", addonNamespace, "--ignore-not-found"},
				{"delete", "deployment", "dsf-e2e-auth-server", "--namespace", addonNamespace, "--ignore-not-found"},
			} {
				_, _ = utils.Run(exec.Command("kubectl", args...))
			}
		}()

		By("registering a scorer before its auth Secrets exist")
		Expect(applySecretAuthScorer(true, true)).To(Succeed())
		Eventually(agentLogs).WithTimeout(2 * time.Minute).WithPolling(time.Second).
			Should(ContainSubstring("Failed to fetch source auth"))

		By("creating the referenced Secrets and waiting for scoring to begin")
		Expect(applyE2ESecret("e2e-source-auth", "source-v1")).To(Succeed())
		Expect(applyE2ESecret("e2e-scoring-auth", "scoring-v1")).To(Succeed())
		Eventually(authServerLogs).WithTimeout(45 * time.Second).WithPolling(time.Second).
			Should(ContainSubstring(authObservation("source", "Bearer source-v1")))
		Eventually(authServerLogs).WithTimeout(45 * time.Second).WithPolling(time.Second).
			Should(ContainSubstring(authObservation("scoring", "Bearer scoring-v1")))
		Eventually(func() string {
			return kubectlJSONPath(
				"get", "addonplacementscores", "e2e-secret-score", "--namespace", loopbackClusterName,
				"-o", "jsonpath={.status.scores[0].value}",
			)
		}).WithTimeout(45 * time.Second).WithPolling(time.Second).Should(Equal("42"))

		By("ignoring an unrelated Secret update")
		beforeUnrelatedUpdate := configMapReconcileCount()
		Expect(applyE2ESecret("e2e-unrelated-secret", "unrelated-token")).To(Succeed())
		Consistently(configMapReconcileCount).WithTimeout(5 * time.Second).WithPolling(time.Second).
			Should(Equal(beforeUnrelatedUpdate))

		By("refreshing both tokens before the ConfigMap resync fallback")
		Expect(applyE2ESecret("e2e-source-auth", "source-v2")).To(Succeed())
		Expect(applyE2ESecret("e2e-scoring-auth", "scoring-v2")).To(Succeed())
		Eventually(authServerLogs).WithTimeout(45 * time.Second).WithPolling(time.Second).
			Should(ContainSubstring(authObservation("source", "Bearer source-v2")))
		Eventually(authServerLogs).WithTimeout(45 * time.Second).WithPolling(time.Second).
			Should(ContainSubstring(authObservation("scoring", "Bearer scoring-v2")))

		By("stopping the scorer after its source Secret is deleted")
		stopsBeforeDelete := strings.Count(agentLogs(), "Stopped scoring worker for e2e-secret-score")
		_, err = utils.Run(exec.Command(
			"kubectl", "delete", "secret", "e2e-source-auth", "--namespace", addonNamespace,
		))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() int {
			return strings.Count(agentLogs(), "Stopped scoring worker for e2e-secret-score")
		}).WithTimeout(45 * time.Second).WithPolling(time.Second).
			Should(BeNumerically(">", stopsBeforeDelete))
		stoppedRequestCount := authRequestCount()
		Consistently(authRequestCount).WithTimeout(5 * time.Second).WithPolling(time.Second).
			Should(Equal(stoppedRequestCount))

		By("restarting scoring when the Secret is restored")
		beforeScoringAfterRestore := authObservationCount("scoring")
		Expect(applyE2ESecret("e2e-source-auth", "source-v3")).To(Succeed())
		Eventually(authServerLogs).WithTimeout(45 * time.Second).WithPolling(time.Second).
			Should(ContainSubstring(authObservation("source", "Bearer source-v3")))
		Eventually(func() int { return authObservationCount("scoring") }).
			WithTimeout(45 * time.Second).WithPolling(time.Second).
			Should(BeNumerically(">", beforeScoringAfterRestore))
		Eventually(lastAuthObservation).WithArguments("scoring").WithTimeout(45 * time.Second).WithPolling(time.Second).
			Should(ContainSubstring(authObservation("scoring", "Bearer scoring-v2")))

		By("stopping scoring when the Secret no longer contains the configured key")
		stopsBeforeMissingKey := strings.Count(agentLogs(), "Stopped scoring worker for e2e-secret-score")
		Expect(replaceE2ESecretData("e2e-source-auth", "other", "value-without-token")).To(Succeed())
		Eventually(func() int {
			return strings.Count(agentLogs(), "Stopped scoring worker for e2e-secret-score")
		}).WithTimeout(45 * time.Second).WithPolling(time.Second).
			Should(BeNumerically(">", stopsBeforeMissingKey))

		By("clearing the cached token when the scorer config removes its Secret reference")
		beforeSourceAfterRefRemoval := authObservationCount("source")
		beforeScoringAfterRefRemoval := authObservationCount("scoring")
		Expect(applySecretAuthScorer(false, true)).To(Succeed())
		Eventually(func() int { return authObservationCount("source") }).
			WithTimeout(45 * time.Second).WithPolling(time.Second).
			Should(BeNumerically(">", beforeSourceAfterRefRemoval))
		Eventually(lastAuthObservation).WithArguments("source").WithTimeout(45 * time.Second).WithPolling(time.Second).
			Should(ContainSubstring(authObservation("source", "")))
		Eventually(func() int { return authObservationCount("scoring") }).
			WithTimeout(45 * time.Second).WithPolling(time.Second).
			Should(BeNumerically(">", beforeScoringAfterRefRemoval))
		Eventually(lastAuthObservation).WithArguments("scoring").WithTimeout(45 * time.Second).WithPolling(time.Second).
			Should(ContainSubstring(authObservation("scoring", "Bearer scoring-v2")))

		By("clearing the scoring token when its Secret reference is removed")
		beforeScoringAfterScoringRefRemoval := authObservationCount("scoring")
		Expect(applySecretAuthScorer(false, false)).To(Succeed())
		Eventually(func() int { return authObservationCount("scoring") }).
			WithTimeout(45 * time.Second).WithPolling(time.Second).
			Should(BeNumerically(">", beforeScoringAfterScoringRefRemoval))
		Eventually(lastAuthObservation).WithArguments("scoring").WithTimeout(45 * time.Second).WithPolling(time.Second).
			Should(ContainSubstring(authObservation("scoring", "")))
	})

	It("distributes config to a custom AddOnDeploymentConfig namespace and garbage-collects add-on work", func() {
		defer func() {
			for _, args := range [][]string{
				{"delete", "dynamicscorer", "e2e-custom-namespace-scorer", "--namespace", hubNamespace, "--ignore-not-found"},
				{"delete", "addondeploymentconfig", "e2e-custom-agent-config", "--namespace", hubNamespace, "--ignore-not-found"},
			} {
				_, _ = utils.Run(exec.Command("kubectl", args...))
			}
		}()

		By("creating an AddOnDeploymentConfig that selects a custom agent namespace")
		config := fmt.Sprintf(`apiVersion: addon.open-cluster-management.io/v1beta1
kind: AddOnDeploymentConfig
metadata:
  name: e2e-custom-agent-config
  namespace: %s
spec:
  agentInstallNamespace: %s
`, hubNamespace, customAddonNamespace)
		apply := exec.Command("kubectl", "apply", "-f", "-")
		apply.Stdin = strings.NewReader(config)
		_, err := utils.Run(apply)
		Expect(err).NotTo(HaveOccurred())
		patch := fmt.Sprintf(
			`{"spec":{"configs":[{"group":"addon.open-cluster-management.io",`+
				`"resource":"addondeploymentconfigs","namespace":%q,"name":"e2e-custom-agent-config"}]}}`,
			hubNamespace,
		)
		_, err = utils.Run(exec.Command(
			"kubectl", "patch", "managedclusteraddon", addonName, "--namespace", loopbackClusterName,
			"--type=merge", "--patch", patch,
		))
		Expect(err).NotTo(HaveOccurred())

		By("waiting for OCM and the add-on controller to install the agent in that namespace")
		Eventually(func() string {
			return kubectlJSONPath(
				"get", "managedclusteraddon", addonName, "--namespace", loopbackClusterName,
				"-o", "jsonpath={.status.namespace}",
			)
		}).WithTimeout(3 * time.Minute).WithPolling(2 * time.Second).Should(Equal(customAddonNamespace))
		Eventually(func() string {
			return kubectlJSONPath(
				"get", "namespace", customAddonNamespace,
				"-o", "jsonpath={.metadata.name}",
			)
		}).WithTimeout(3 * time.Minute).WithPolling(2 * time.Second).Should(Equal(customAddonNamespace))
		_, err = utils.Run(exec.Command(
			"kubectl", "rollout", "status", "deployment/dynamic-scoring-agent",
			"--namespace", customAddonNamespace, "--timeout=5m",
		))
		Expect(err).NotTo(HaveOccurred())

		By("registering a scorer that uses the existing mock scorer")
		scorer := fmt.Sprintf(`apiVersion: dynamic-scoring.open-cluster-management.io/v1alpha1
kind: DynamicScorer
metadata:
  name: e2e-custom-namespace-scorer
  namespace: %s
spec:
  description: Scorer used to verify custom add-on namespace distribution
  configURL: http://dsf-e2e-scorer.%s.svc.cluster.local:8080/config
  configSyncMode: None
  location: Internal
  scoreDestination: AddOnPlacementScore
  source:
    type: None
  scoring:
    host: http://dsf-e2e-scorer.%s.svc.cluster.local:8080
    path: /scoring
    params:
      name: e2e-custom-namespace-score
      interval: 2
`, hubNamespace, scorerNamespace, scorerNamespace)
		apply = exec.Command("kubectl", "apply", "-f", "-")
		apply.Stdin = strings.NewReader(scorer)
		_, err = utils.Run(apply)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() string {
			return kubectlJSONPath(
				"get", "dynamicscorer", "e2e-custom-namespace-scorer", "--namespace", hubNamespace,
				"-o", "jsonpath={.status.healthStatus}",
			)
		}).WithTimeout(3 * time.Minute).WithPolling(2 * time.Second).Should(Equal("Active"))
		Eventually(func() string {
			return manifestWorkConfigMapNamespace(loopbackClusterName)
		}).WithTimeout(time.Minute).WithPolling(time.Second).Should(Equal(customAddonNamespace))
		Eventually(func() []string {
			return manifestWorkScorerNames()
		}).WithTimeout(time.Minute).WithPolling(time.Second).
			Should(ContainElement("e2e-custom-namespace-scorer"))
		Eventually(func() string {
			return kubectlJSONPath(
				"get", "addonplacementscores", "e2e-custom-namespace-score", "--namespace", loopbackClusterName,
				"-o", "jsonpath={.status.scores[0].value}",
			)
		}).WithTimeout(3 * time.Minute).WithPolling(2 * time.Second).Should(Equal("42"))

		By("disabling placement-driven reinstall so the deleted add-on is not recreated")
		_, err = utils.Run(exec.Command(
			"kubectl", "patch", "clustermanagementaddon", addonName,
			"--type=merge", "--patch", `{"spec":{"installStrategy":{"type":"Manual","placements":[]}}}`,
		))
		Expect(err).NotTo(HaveOccurred())

		By("deleting the ManagedClusterAddOn and verifying its owned hub ManifestWork is garbage-collected")
		_, err = utils.Run(exec.Command(
			"kubectl", "delete", "managedclusteraddon", addonName, "--namespace", loopbackClusterName,
		))
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() (string, error) {
			return kubectlJSONPathChecked(
				"get", "managedclusteraddon", addonName, "--namespace", loopbackClusterName,
				"--ignore-not-found", "-o", "jsonpath={.metadata.uid}",
			)
		}).WithTimeout(time.Minute).WithPolling(2 * time.Second).Should(BeEmpty())
		Eventually(func() (string, error) {
			return kubectlJSONPathChecked(
				"get", "manifestwork", "dynamic-scoring-config-manifestwork", "--namespace", loopbackClusterName,
				"--ignore-not-found", "-o", "jsonpath={.metadata.name}",
			)
		}).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(BeEmpty())
	})
})

func applySecretAuthScorer(sourceAuth, scoringAuth bool) error {
	sourceAuthYAML := ""
	if sourceAuth {
		sourceAuthYAML = "    auth:\n" +
			"      tokenSecretRef:\n" +
			"        name: e2e-source-auth\n" +
			"        key: token\n"
	}
	scoringAuthYAML := ""
	if scoringAuth {
		scoringAuthYAML = "    auth:\n" +
			"      tokenSecretRef:\n" +
			"        name: e2e-scoring-auth\n" +
			"        key: token\n"
	}
	manifest := fmt.Sprintf(`apiVersion: dynamic-scoring.open-cluster-management.io/v1alpha1
kind: DynamicScoringConfig
metadata:
  name: dynamic-scoring-config
  namespace: %s
spec:
  masks: []
---
apiVersion: dynamic-scoring.open-cluster-management.io/v1alpha1
kind: DynamicScorer
metadata:
  name: e2e-secret-scorer
  namespace: %s
spec:
  description: Scorer used to test Secret refresh behavior
  configURL: http://dsf-e2e-auth-server.%s.svc.cluster.local:8080/config
  configSyncMode: None
  location: Internal
  scoreDestination: AddOnPlacementScore
  scoreDimensionFormat: "${scoreName}"
  source:
    type: Prometheus
    host: http://dsf-e2e-auth-server.%s.svc.cluster.local:8080
    path: /api/v1/query_range
    params:
      query: up
      range: 60
      step: 15
%s  scoring:
    host: http://dsf-e2e-auth-server.%s.svc.cluster.local:8080
    path: /scoring
    params:
      name: e2e-secret-score
      interval: 2
%s`, hubNamespace, hubNamespace, addonNamespace, addonNamespace, sourceAuthYAML, addonNamespace, scoringAuthYAML)
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	_, err := utils.Run(cmd)
	return err
}

func applyE2ESecret(name, token string) error {
	return applyE2ESecretWithKey(name, "token", token)
}

func applyE2ESecretWithKey(name, key, value string) error {
	manifest := fmt.Sprintf(`apiVersion: v1
kind: Secret
metadata:
  name: %s
  namespace: %s
type: Opaque
stringData:
  %s: %s
`, name, addonNamespace, key, value)
	cmd := exec.Command("kubectl", "apply", "-f", "-")
	cmd.Stdin = strings.NewReader(manifest)
	_, err := utils.Run(cmd)
	return err
}

func replaceE2ESecretData(name, key, value string) error {
	patch := fmt.Sprintf(
		`{"data":{"token":null,%q:%q}}`, key, base64.StdEncoding.EncodeToString([]byte(value)),
	)
	_, err := utils.Run(exec.Command(
		"kubectl", "patch", "secret", name, "--namespace", addonNamespace,
		"--type=merge", "--patch", patch,
	))
	return err
}

func authServerLogs() string {
	output, err := utils.Run(exec.Command(
		"kubectl", "logs", "deployment/dsf-e2e-auth-server", "--namespace", addonNamespace,
	))
	if err != nil {
		return ""
	}
	return output
}

func agentLogs() string {
	output, err := utils.Run(exec.Command(
		"kubectl", "logs", "deployment/dynamic-scoring-agent", "--namespace", addonNamespace,
	))
	if err != nil {
		return ""
	}
	return output
}

func authObservation(endpoint, token string) string {
	return fmt.Sprintf("e2e-auth path=%s authorization=%q", endpoint, token)
}

func authRequestCount() int {
	return strings.Count(authServerLogs(), "e2e-auth path=")
}

func authObservationCount(endpoint string) int {
	return strings.Count(authServerLogs(), "e2e-auth path="+endpoint+" ")
}

func configMapReconcileCount() int {
	return strings.Count(agentLogs(), "Reconciling ConfigMap: dynamic-scoring/dynamic-scoring-config")
}

func lastAuthObservation(endpoint string) string {
	lines := strings.Split(authServerLogs(), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.Contains(lines[i], "e2e-auth path="+endpoint+" ") {
			return lines[i]
		}
	}
	return ""
}

func bootstrapOCM() error {
	joinFile, err := os.CreateTemp("", "dsf-e2e-join-*.sh")
	if err != nil {
		return fmt.Errorf("create clusteradm join command file: %w", err)
	}
	joinPath := joinFile.Name()
	if err := joinFile.Close(); err != nil {
		_ = os.Remove(joinPath)
		return fmt.Errorf("close clusteradm join command file: %w", err)
	}
	defer func() { _ = os.Remove(joinPath) }()

	bundleVersion := e2eOCMBundleVersion()
	if err := runClusteradm(
		"init", "--bundle-version", bundleVersion, "--output-join-command-file", joinPath, "--wait",
	); err != nil {
		return err
	}
	if _, err := utils.Run(exec.Command(
		"kubectl", "wait", "--for=condition=Available", "deployment", "--all", "--all-namespaces", "--timeout=5m",
	)); err != nil {
		return fmt.Errorf("wait for OCM hub deployments: %w", err)
	}

	credentials, err := os.CreateTemp("", "dsf-e2e-pull-credentials-*.json")
	if err != nil {
		return fmt.Errorf("create test pull-credential file: %w", err)
	}
	credentialsPath := credentials.Name()
	defer func() { _ = os.Remove(credentialsPath) }()
	if _, err := credentials.WriteString(`{"auths":{}}`); err != nil {
		_ = credentials.Close()
		return fmt.Errorf("write test pull-credential file: %w", err)
	}
	if err := credentials.Close(); err != nil {
		return fmt.Errorf("close test pull-credential file: %w", err)
	}

	joinCommand, err := os.ReadFile(joinPath)
	if err != nil {
		return fmt.Errorf("read clusteradm join command: %w", err)
	}
	joinWrapper, err := os.CreateTemp("", "dsf-e2e-join-wrapper-*.sh")
	if err != nil {
		return fmt.Errorf("create clusteradm join wrapper: %w", err)
	}
	joinWrapperPath := joinWrapper.Name()
	defer func() { _ = os.Remove(joinWrapperPath) }()
	wrapper := strings.TrimSpace(string(joinCommand)) +
		fmt.Sprintf(" loopback --force-internal-endpoint-lookup --bundle-version=%q --image-pull-credential-file=%q\n",
			bundleVersion, credentialsPath)
	if _, err := joinWrapper.WriteString(wrapper); err != nil {
		_ = joinWrapper.Close()
		return fmt.Errorf("write clusteradm join wrapper: %w", err)
	}
	if err := joinWrapper.Close(); err != nil {
		return fmt.Errorf("close clusteradm join wrapper: %w", err)
	}
	if _, err := utils.Run(exec.Command("sh", joinWrapperPath)); err != nil {
		return fmt.Errorf("join loopback managed cluster: %w", err)
	}
	if err := runClusteradm("accept", "--clusters", loopbackClusterName, "--wait"); err != nil {
		return err
	}
	if _, err := utils.Run(exec.Command(
		"kubectl", "wait", "--for=condition=ManagedClusterConditionAvailable",
		"managedcluster/"+loopbackClusterName, "--timeout=5m",
	)); err != nil {
		return fmt.Errorf("wait for loopback ManagedCluster: %w", err)
	}

	return nil
}

func runClusteradm(args ...string) error {
	cmd := exec.Command("clusteradm", args...)
	if _, err := cmd.CombinedOutput(); err != nil {
		// Avoid including clusteradm output in logs because init output can contain bootstrap tokens.
		return fmt.Errorf("clusteradm %s failed: %w", args[0], err)
	}
	return nil
}

func createHubPullSecret() error {
	config, err := os.CreateTemp("", "dsf-e2e-hub-pull-*.json")
	if err != nil {
		return fmt.Errorf("create hub pull-secret config: %w", err)
	}
	configPath := config.Name()
	defer func() { _ = os.Remove(configPath) }()
	if _, err := config.WriteString(`{"auths":{}}`); err != nil {
		_ = config.Close()
		return fmt.Errorf("write hub pull-secret config: %w", err)
	}
	if err := config.Close(); err != nil {
		return fmt.Errorf("close hub pull-secret config: %w", err)
	}
	_, err = utils.Run(exec.Command(
		"kubectl", "create", "secret", "generic", "dynamic-scoring-addon-pull-secret",
		"--namespace", hubNamespace,
		"--from-file=.dockerconfigjson="+configPath,
		"--type=kubernetes.io/dockerconfigjson",
	))
	if err != nil {
		return fmt.Errorf("create DSF hub pull secret: %w", err)
	}
	return nil
}

func installChart() error {
	helm := os.Getenv("HELM")
	if helm == "" {
		helm = "helm"
	}
	chartPath := os.Getenv("E2E_CHART_PATH")
	if chartPath == "" {
		var err error
		chartPath, err = filepath.Abs("../../charts/dynamic-scoring-framework")
		if err != nil {
			return fmt.Errorf("resolve chart path: %w", err)
		}
	}
	controllerName, controllerTag, err := imageNameAndTag(e2eControllerImage())
	if err != nil {
		return fmt.Errorf("parse e2e controller image: %w", err)
	}
	addonNameImage, addonTag, err := imageNameAndTag(e2eAddonImage())
	if err != nil {
		return fmt.Errorf("parse e2e add-on image: %w", err)
	}
	args := []string{
		"upgrade", "--install", helmReleaseName, chartPath,
		"--namespace", hubNamespace, "--create-namespace",
		"--set-string", "hubSetting.resourceController.image.name=" + controllerName,
		"--set-string", "hubSetting.resourceController.image.tag=" + controllerTag,
		"--set-string", "hubSetting.addonController.image.name=" + addonNameImage,
		"--set-string", "hubSetting.addonController.image.tag=" + addonTag,
		"--set-string", "spokeSetting.agent.image.name=" + addonNameImage,
		"--set-string", "spokeSetting.agent.image.tag=" + addonTag,
	}
	if _, err := utils.Run(exec.Command(helm, args...)); err != nil {
		return fmt.Errorf("install DSF Helm chart: %w", err)
	}
	return nil
}

func e2eControllerImage() string {
	if image := os.Getenv("E2E_CONTROLLER_IMAGE"); image != "" {
		return image
	}
	return "quay.io/open-cluster-management/dynamic-scoring-controller:e2e"
}

func e2eAddonImage() string {
	if image := os.Getenv("E2E_ADDON_IMAGE"); image != "" {
		return image
	}
	return "quay.io/open-cluster-management/dynamic-scoring-addon:e2e"
}

func e2eMockScorerImage() string {
	if image := os.Getenv("E2E_MOCK_SCORER_IMAGE"); image != "" {
		return image
	}
	return "hashicorp/http-echo:1.0"
}

func e2eAuthServerImage() string {
	if image := os.Getenv("E2E_AUTH_SERVER_IMAGE"); image != "" {
		return image
	}
	return "dynamic-scoring-framework-e2e-auth-server:e2e"
}

func kubectlJSONPath(args ...string) string {
	output, err := exec.Command("kubectl", args...).CombinedOutput()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(output))
}

func kubectlJSONPathChecked(args ...string) (string, error) {
	output, err := exec.Command("kubectl", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("kubectl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return strings.TrimSpace(string(output)), nil
}

func manifestWorkScorerNames() []string {
	workJSON := kubectlJSONPath(
		"get", "manifestwork", "dynamic-scoring-config-manifestwork",
		"--namespace", loopbackClusterName,
		"-o", "json",
	)
	if workJSON == "" {
		return nil
	}
	var work struct {
		Spec struct {
			Workload struct {
				Manifests []json.RawMessage `json:"manifests"`
			} `json:"workload"`
		} `json:"spec"`
	}
	if err := json.Unmarshal([]byte(workJSON), &work); err != nil || len(work.Spec.Workload.Manifests) == 0 {
		return nil
	}
	var configMap struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(work.Spec.Workload.Manifests[0], &configMap); err != nil {
		return nil
	}
	var summaries []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(configMap.Data["summaries"]), &summaries); err != nil {
		return nil
	}
	names := make([]string, 0, len(summaries))
	for _, summary := range summaries {
		names = append(names, summary.Name)
	}
	return names
}

func manifestWorkConfigMapNamespace(clusterName string) string {
	workJSON := kubectlJSONPath(
		"get", "manifestwork", "dynamic-scoring-config-manifestwork",
		"--namespace", clusterName, "-o", "json",
	)
	var work struct {
		Spec struct {
			Workload struct {
				Manifests []json.RawMessage `json:"manifests"`
			} `json:"workload"`
		} `json:"spec"`
	}
	if workJSON == "" || json.Unmarshal([]byte(workJSON), &work) != nil || len(work.Spec.Workload.Manifests) == 0 {
		return ""
	}
	var configMap struct {
		Metadata struct {
			Namespace string `json:"namespace"`
		} `json:"metadata"`
	}
	if json.Unmarshal(work.Spec.Workload.Manifests[0], &configMap) != nil {
		return ""
	}
	return configMap.Metadata.Namespace
}

func e2eOCMBundleVersion() string {
	if version := os.Getenv("E2E_OCM_BUNDLE_VERSION"); version != "" {
		return version
	}
	return "v1.4.0"
}

func imageNameAndTag(image string) (string, string, error) {
	separator := strings.LastIndex(image, ":")
	if separator <= strings.LastIndex(image, "/") || separator == len(image)-1 {
		return "", "", fmt.Errorf("image %q must include a tag", image)
	}
	return image[:separator], image[separator+1:], nil
}
