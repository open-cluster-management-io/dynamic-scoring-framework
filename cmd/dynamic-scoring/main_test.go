package main

import (
	"encoding/base64"
	"reflect"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"open-cluster-management.io/addon-framework/pkg/addonfactory"
	addonapiv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	clusterv1 "open-cluster-management.io/api/cluster/v1"

	"open-cluster-management.io/dynamic-scoring/pkg/dynamic_scoring"
)

func TestAddOnDeploymentConfigOverridesEnvironmentDefaults(t *testing.T) {
	t.Setenv(dynamic_scoring.AddonImageEnvVar, "registry.example.com/env/agent:latest")
	t.Setenv(dynamic_scoring.AddonImagePullSecretsEnvVar, `["env-pull-secret"]`)

	cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-a"}}
	addon := &addonapiv1beta1.ManagedClusterAddOn{ObjectMeta: metav1.ObjectMeta{Name: "dynamic-scoring"}}
	defaults, err := dynamic_scoring.GetDefaultValues(cluster, addon)
	if err != nil {
		t.Fatalf("get environment defaults: %v", err)
	}

	config := addonapiv1beta1.AddOnDeploymentConfig{
		Spec: addonapiv1beta1.AddOnDeploymentConfigSpec{
			CustomizedVariables: []addonapiv1beta1.CustomizedVariable{
				{Name: "Image", Value: "registry.example.com/config/agent:v1"},
				{Name: "ImagePullSecrets", Value: `["config-pull-secret"]`},
			},
		},
	}
	configValues, err := normalizeAddOnDeploymentConfigValuesFunc()(config)
	if err != nil {
		t.Fatalf("normalize AddOnDeploymentConfig values: %v", err)
	}
	values := addonfactory.MergeValues(defaults, configValues)

	if got, want := values["Image"], "registry.example.com/config/agent:v1"; got != want {
		t.Errorf("Image=%v; want %v", got, want)
	}
	if got, want := values["ImagePullSecrets"], []string{"config-pull-secret"}; !reflect.DeepEqual(got, want) {
		t.Errorf("ImagePullSecrets=%v; want %v", got, want)
	}
}

func TestAddOnDeploymentConfigWithoutPullSecretsKeepsEnvironmentDefault(t *testing.T) {
	t.Setenv(dynamic_scoring.AddonImageEnvVar, "registry.example.com/env/agent:latest")
	t.Setenv(dynamic_scoring.AddonImagePullSecretsEnvVar, `["env-pull-secret"]`)

	cluster := &clusterv1.ManagedCluster{ObjectMeta: metav1.ObjectMeta{Name: "cluster-a"}}
	addon := &addonapiv1beta1.ManagedClusterAddOn{ObjectMeta: metav1.ObjectMeta{Name: "dynamic-scoring"}}
	defaults, err := dynamic_scoring.GetDefaultValues(cluster, addon)
	if err != nil {
		t.Fatalf("get environment defaults: %v", err)
	}

	config := addonapiv1beta1.AddOnDeploymentConfig{
		Spec: addonapiv1beta1.AddOnDeploymentConfigSpec{
			CustomizedVariables: []addonapiv1beta1.CustomizedVariable{
				{Name: "Image", Value: "registry.example.com/config/agent:v1"},
			},
		},
	}
	configValues, err := normalizeAddOnDeploymentConfigValuesFunc()(config)
	if err != nil {
		t.Fatalf("normalize AddOnDeploymentConfig values: %v", err)
	}
	values := addonfactory.MergeValues(defaults, configValues)

	if got, want := values["ImagePullSecrets"], []string{"env-pull-secret"}; !reflect.DeepEqual(got, want) {
		t.Errorf("ImagePullSecrets=%v; want %v", got, want)
	}
}

func TestHubPullSecretValuesFunc(t *testing.T) {
	dockerConfigJSON := []byte(`{"auths":{"registry.example.com":{"auth":"dXNlcjpwYXNz"}}}`)

	const installNamespace = "custom-install"
	validSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: hubPullSecretName, Namespace: installNamespace},
		Type:       corev1.SecretTypeDockerConfigJson,
		Data:       map[string][]byte{corev1.DockerConfigJsonKey: dockerConfigJSON},
	}

	for _, tc := range []struct {
		name      string
		namespace string
		objects   []runtime.Object
		wantNil   bool
	}{
		{
			name:      "valid secret in installation namespace",
			namespace: installNamespace,
			objects:   []runtime.Object{validSecret},
		},
		{
			name:      "missing secret is non-fatal",
			namespace: installNamespace,
			wantNil:   true,
		},
		{
			name:      "secret in another namespace is ignored",
			namespace: installNamespace,
			objects: []runtime.Object{&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: hubPullSecretName, Namespace: "other-namespace"},
				Type:       corev1.SecretTypeDockerConfigJson,
				Data:       map[string][]byte{corev1.DockerConfigJsonKey: dockerConfigJSON},
			}},
			wantNil: true,
		},
		{
			name:      "empty namespace skips lookup",
			namespace: "",
			objects:   []runtime.Object{validSecret},
			wantNil:   true,
		},
		{
			name:      "wrong secret type is non-fatal",
			namespace: installNamespace,
			objects: []runtime.Object{&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: hubPullSecretName, Namespace: installNamespace},
				Type:       corev1.SecretTypeOpaque,
				Data:       map[string][]byte{corev1.DockerConfigJsonKey: dockerConfigJSON},
			}},
			wantNil: true,
		},
		{
			name:      "missing dockerconfigjson key is non-fatal",
			namespace: installNamespace,
			objects: []runtime.Object{&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: hubPullSecretName, Namespace: installNamespace},
				Type:       corev1.SecretTypeDockerConfigJson,
			}},
			wantNil: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kubeClient := fake.NewSimpleClientset(tc.objects...)
			values, err := hubPullSecretValuesFunc(kubeClient, tc.namespace)(nil, nil)
			if err != nil {
				t.Fatalf("values func must not fail the addon: %v", err)
			}
			if tc.wantNil {
				if values != nil {
					t.Errorf("values=%v; want nil", values)
				}
				return
			}
			if values == nil {
				t.Fatal("values=nil; want pull secret values")
			}
			if got, ok := values["PullSecretName"].(string); !ok || got != managedPullSecretName {
				t.Errorf("PullSecretName=%v; want %q", values["PullSecretName"], managedPullSecretName)
			}
			if got, ok := values["PullSecretDockerConfigJson"].(string); !ok ||
				got != base64.StdEncoding.EncodeToString(dockerConfigJSON) {
				t.Errorf("PullSecretDockerConfigJson=%v; want encoded docker config", values["PullSecretDockerConfigJson"])
			}
		})
	}
}
