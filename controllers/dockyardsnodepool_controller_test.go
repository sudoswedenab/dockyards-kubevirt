// Copyright 2025 Sudo Sweden AB
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controllers

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/fluxcd/pkg/runtime/conditions"
	"github.com/go-logr/logr"
	"github.com/google/go-cmp/cmp"
	networkv1 "github.com/k8snetworkplumbingwg/network-attachment-definition-client/pkg/apis/k8s.cni.cncf.io/v1"
	bootstrapv1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1beta1"
	controlplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1beta1"
	dyconfig "github.com/sudoswedenab/dockyards-backend/api/config"
	dockyardsv1 "github.com/sudoswedenab/dockyards-backend/api/v1alpha3"
	talospatchv1 "github.com/sudoswedenab/dockyards-kubevirt/internal/talospatch/v1alpha1"
	"github.com/sudoswedenab/dockyards-kubevirt/test/mockcrds"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	apiserverv1 "k8s.io/apiserver/pkg/apis/apiserver/v1beta1"
	"k8s.io/utils/ptr"
	kubevirtv1 "kubevirt.io/api/core/v1"
	cdiv1 "kubevirt.io/containerized-data-importer-api/pkg/apis/core/v1beta1"
	providerv1 "sigs.k8s.io/cluster-api-provider-kubevirt/api/v1alpha1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	sigsyaml "sigs.k8s.io/yaml"
)

func TestMarshalAuthenticationConfigUsesTopLevelTypeMeta(t *testing.T) {
	prefix := "oidc:"
	config := &apiserverv1.AuthenticationConfiguration{
		JWT: []apiserverv1.JWTAuthenticator{{
			Issuer: apiserverv1.Issuer{
				Audiences:            []string{"otaddev"},
				CertificateAuthority: "-----BEGIN CERTIFICATE-----\ncertificate\n-----END CERTIFICATE-----\n",
				URL:                  "https://issuer.example.test",
			},
			ClaimMappings: apiserverv1.ClaimMappings{
				Groups:   apiserverv1.PrefixedClaimOrExpression{Claim: "groups", Prefix: &prefix},
				Username: apiserverv1.PrefixedClaimOrExpression{Claim: "email", Prefix: &prefix},
			},
		}},
	}

	content, err := marshalAuthenticationConfig(config)
	if err != nil {
		t.Fatalf("marshalAuthenticationConfig returned error: %v", err)
	}

	decoded := map[string]any{}
	if err := sigsyaml.Unmarshal(content, &decoded); err != nil {
		t.Fatalf("unmarshal generated YAML: %v", err)
	}

	if got, want := decoded["apiVersion"], "apiserver.config.k8s.io/v1"; got != want {
		t.Fatalf("unexpected apiVersion: got %v, want %v", got, want)
	}
	if got, want := decoded["kind"], "AuthenticationConfiguration"; got != want {
		t.Fatalf("unexpected kind: got %v, want %v", got, want)
	}
	if _, found := decoded["typemeta"]; found {
		t.Fatal("generated YAML must not contain nested typemeta")
	}

	if _, err := json.Marshal(decoded); err != nil {
		t.Fatalf("generated YAML is not JSON-compatible: %v", err)
	}

	text := string(content)
	for _, want := range []string{
		"jwt:\n    - claimMappings:",
		"audiences:\n            - otaddev",
		"certificateAuthority: |\n            -----BEGIN CERTIFICATE-----",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("generated YAML missing expected formatting %q:\n%s", want, text)
		}
	}
}

func TestNodePoolConfigPatchHelpers(t *testing.T) {
	nodePool := &dockyardsv1.NodePool{}
	strategicPatches := StrategicPatches{}

	nodePool.Spec.NodeLabels = map[string]string{"role": "control-plane"}
	if err := (&DockyardsNodePoolReconciler{}).addNodePoolNodeLabelsConfigPatch(nodePool, &strategicPatches); err != nil {
		t.Fatalf("addNodePoolNodeLabelsConfigPatch returned error: %v", err)
	}

	nodePool.Spec.NodeTaints = map[string]string{"dedicated": "control-plane:NoSchedule"}
	if err := (&DockyardsNodePoolReconciler{}).addNodePoolNodeTaintsConfigPatch(nodePool, &strategicPatches); err != nil {
		t.Fatalf("addNodePoolNodeTaintsConfigPatch returned error: %v", err)
	}

	if got, want := len(strategicPatches), 2; got != want {
		t.Fatalf("unexpected strategic patch count: got %d, want %d", got, want)
	}
}

func TestSetMachineDeploymentRolloutStrategy(t *testing.T) {
	t.Parallel()

	rolloutAfter := metav1.NewTime(time.Date(2026, time.October, 6, 12, 0, 0, 0, time.UTC))
	md := &clusterv1.MachineDeployment{
		Spec: clusterv1.MachineDeploymentSpec{
			Rollout: clusterv1.MachineDeploymentRolloutSpec{After: rolloutAfter},
		},
	}

	setMachineDeploymentRolloutStrategy(md, true)
	if got, want := md.Spec.Rollout.Strategy.Type, clusterv1.RollingUpdateMachineDeploymentStrategyType; got != want {
		t.Fatalf("unexpected enabled rollout strategy type: got %q, want %q", got, want)
	}
	if got, want := md.Spec.Rollout.Strategy.RollingUpdate.MaxSurge, ptr.To(intstr.FromInt32(0)); got == nil || *got != *want {
		t.Fatalf("unexpected enabled maxSurge: got %v, want %v", got, want)
	}
	if got, want := md.Spec.Rollout.Strategy.RollingUpdate.MaxUnavailable, ptr.To(intstr.FromInt32(1)); got == nil || *got != *want {
		t.Fatalf("unexpected enabled maxUnavailable: got %v, want %v", got, want)
	}
	if !md.Spec.Rollout.After.Equal(&rolloutAfter) {
		t.Fatal("setting rollout strategy changed rollout.after")
	}

	setMachineDeploymentRolloutStrategy(md, false)
	if got, want := md.Spec.Rollout.Strategy.RollingUpdate.MaxSurge, ptr.To(intstr.FromInt32(1)); got == nil || *got != *want {
		t.Fatalf("unexpected default maxSurge: got %v, want %v", got, want)
	}
	if got, want := md.Spec.Rollout.Strategy.RollingUpdate.MaxUnavailable, ptr.To(intstr.FromInt32(0)); got == nil || *got != *want {
		t.Fatalf("unexpected default maxUnavailable: got %v, want %v", got, want)
	}
	if !md.Spec.Rollout.After.Equal(&rolloutAfter) {
		t.Fatal("restoring default rollout strategy changed rollout.after")
	}
}

func TestNormalizeAndValidateTalosVersion(t *testing.T) {
	t.Parallel()

	t.Run("valid version with prefix", func(t *testing.T) {
		got, err := NormalizeAndValidateTalosVersion("v1.12.9")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if got != "v1.12.9" {
			t.Fatalf("expected normalized version v1.12.9, got %q", got)
		}
	})

	t.Run("valid version without prefix", func(t *testing.T) {
		got, err := NormalizeAndValidateTalosVersion("1.13.2")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if got != "v1.13.2" {
			t.Fatalf("expected normalized version v1.13.2, got %q", got)
		}
	})

	t.Run("empty version", func(t *testing.T) {
		_, err := NormalizeAndValidateTalosVersion(" ")
		if err == nil {
			t.Fatal("expected error for empty Talos version")
		}
	})

	t.Run("invalid version", func(t *testing.T) {
		_, err := NormalizeAndValidateTalosVersion("banana")
		if err == nil {
			t.Fatal("expected error for invalid Talos version")
		}
	})
}

func TestResolveTalosVersionFromAnnotation(t *testing.T) {
	t.Parallel()

	reconciler := DockyardsNodePoolReconciler{TalosVersionDefault: "1.12.4"}

	t.Run("uses annotation override", func(t *testing.T) {
		got, err := reconciler.resolveTalosVersion(&dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{AnnotationTalosVersion: "1.13.2"}},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "v1.13.2" {
			t.Fatalf("unexpected Talos version: got %q, want %q", got, "v1.13.2")
		}
	})

	t.Run("uses configured default when annotation is absent or empty", func(t *testing.T) {
		for _, annotations := range []map[string]string{
			nil,
			{AnnotationTalosVersion: "  "},
		} {
			got, err := reconciler.resolveTalosVersion(&dockyardsv1.Cluster{ObjectMeta: metav1.ObjectMeta{Annotations: annotations}})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != "v1.12.4" {
				t.Fatalf("unexpected Talos version: got %q, want %q", got, "v1.12.4")
			}
		}
	})

	t.Run("rejects invalid annotation", func(t *testing.T) {
		_, err := reconciler.resolveTalosVersion(&dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{AnnotationTalosVersion: "banana"}},
		})
		if err == nil {
			t.Fatal("expected invalid Talos version annotation to fail")
		}
		if !strings.Contains(err.Error(), AnnotationTalosVersion) {
			t.Fatalf("expected error to identify annotation %q, got %v", AnnotationTalosVersion, err)
		}
	})
}

func TestReconcileTalosConfigTemplateMarksConditionFalseOnInvalidAnnotation(t *testing.T) {
	t.Parallel()

	for name, annotations := range map[string]map[string]string{
		"invalid talos version":   {AnnotationTalosVersion: "banana"},
		"invalid installer image": {AnnotationUpgradeInstallerImage: "factory.talos.dev/installer:latest"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// Validation fails before any API access, so no client is needed.
			reconciler := DockyardsNodePoolReconciler{TalosVersionDefault: "v1.12"}
			nodePool := &dockyardsv1.NodePool{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "testing"}}
			cluster := &dockyardsv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "test", Namespace: "testing", Annotations: annotations}}

			_, _, err := reconciler.reconcileTalosConfigTemplate(t.Context(), nodePool, cluster)
			if err == nil {
				t.Fatal("expected an error for the invalid annotation")
			}

			if !conditions.IsFalse(nodePool, TalosConfigTemplateReconciledCondition) {
				t.Fatalf("expected %s to be False, got %v", TalosConfigTemplateReconciledCondition, nodePool.Status.Conditions)
			}

			condition := conditions.Get(nodePool, TalosConfigTemplateReconciledCondition)
			if condition == nil || condition.Reason != ErrorReconcilingReason || condition.Message != err.Error() {
				t.Fatalf("expected reason %q and message %q, got %+v", ErrorReconcilingReason, err.Error(), condition)
			}
		})
	}
}

func TestResolveUpgradeInstallerImage(t *testing.T) {
	t.Parallel()

	t.Run("optional annotation", func(t *testing.T) {
		for _, cluster := range []*dockyardsv1.Cluster{
			nil,
			{},
			{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{AnnotationUpgradeInstallerImage: "  "}}},
		} {
			got, err := resolveUpgradeInstallerImage(cluster)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != "" {
				t.Fatalf("expected empty image when annotation is absent, got %q", got)
			}
		}
	})

	t.Run("accepts Image Factory reference with full Talos version tag", func(t *testing.T) {
		image := "factory.talos.dev/metal-installer/abc123:v1.13.0"
		got, err := resolveUpgradeInstallerImage(&dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{AnnotationUpgradeInstallerImage: image}},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != image {
			t.Fatalf("unexpected installer image: got %q, want %q", got, image)
		}
	})

	t.Run("rejects invalid and unversioned image references", func(t *testing.T) {
		for _, image := range []string{"not an image", "ghcr.io/siderolabs/installer:latest", "ghcr.io/siderolabs/installer:v1.13"} {
			_, err := resolveUpgradeInstallerImage(&dockyardsv1.Cluster{
				ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{AnnotationUpgradeInstallerImage: image}},
			})
			if err == nil {
				t.Errorf("expected image %q to be rejected", image)
				continue
			}
			if !strings.Contains(err.Error(), AnnotationUpgradeInstallerImage) {
				t.Errorf("expected error to identify annotation %q, got %v", AnnotationUpgradeInstallerImage, err)
			}
		}
	})

	t.Run("adds authoritative machine install image patch", func(t *testing.T) {
		const image = "factory.talos.dev/metal-installer/abc123:v1.13.0"
		patches := StrategicPatches{"machine:\n  install:\n    image: old-image:v1.12.0\n"}
		err := addUpgradeInstallerImagePatch(&dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{AnnotationUpgradeInstallerImage: image}},
		}, &patches)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(patches) != 2 {
			t.Fatalf("expected image patch appended after existing patches, got %d patches", len(patches))
		}

		var actual map[string]any
		if err := yaml.Unmarshal([]byte(patches[len(patches)-1]), &actual); err != nil {
			t.Fatalf("unmarshal installer image patch: %v", err)
		}
		machine := actual["machine"].(map[string]any)
		install := machine["install"].(map[string]any)
		if got := install["image"]; got != image {
			t.Fatalf("unexpected installer image patch: got %v, want %q", got, image)
		}
	})
}

func TestDockyardsNodePoolReconciler_ReconcileMachineTemplate(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("no kubebuilder assets configured")
	}

	env := envtest.Environment{
		CRDs: mockcrds.CRDs,
	}

	textHandler := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError})
	slogr := logr.FromSlogHandler(textHandler)

	ctrl.SetLogger(slogr)

	ctx, cancel := context.WithCancel(context.Background())

	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		cancel()
		err := env.Stop()
		if err != nil {
			panic(err)
		}
	})

	scheme := runtime.NewScheme()

	_ = cdiv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = dockyardsv1.AddToScheme(scheme)
	_ = providerv1.AddToScheme(scheme)

	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}

	systemNamespace := corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "system-",
		},
	}

	err = c.Create(ctx, &systemNamespace)
	if err != nil {
		t.Fatal(err)
	}

	release := dockyardsv1.Release{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				dockyardsv1.AnnotationDefaultRelease: "true",
			},
			GenerateName: "talos-",
			Namespace:    systemNamespace.Name,
		},
		Spec: dockyardsv1.ReleaseSpec{
			Type: dockyardsv1.ReleaseTypeTalosInstaller,
		},
	}

	err = c.Create(ctx, &release)
	if err != nil {
		t.Fatal(err)
	}

	dataVolumeStorageClassName := "test-block"
	publicNamespaceName := "dockyards-public"

	dataSource := cdiv1.DataSource{
		ObjectMeta: metav1.ObjectMeta{
			Name:      release.Name,
			Namespace: release.Namespace,
		},
		Spec: cdiv1.DataSourceSpec{
			Source: cdiv1.DataSourceSource{
				PVC: &cdiv1.DataVolumeSourcePVC{
					Name:      release.Name,
					Namespace: release.Namespace,
				},
			},
		},
	}

	err = c.Create(ctx, &dataSource)
	if err != nil {
		t.Fatal(err)
	}

	namespace := corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "test-",
		},
	}

	err = c.Create(ctx, &namespace)
	if err != nil {
		t.Fatal(err)
	}

	publicNamespace := corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: publicNamespaceName,
		},
	}

	err = c.Create(ctx, &publicNamespace)
	if err != nil {
		t.Fatal(err)
	}

	mgr, err := manager.New(cfg, manager.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}})
	if err != nil {
		t.Fatal(err)
	}

	go func() {
		err := mgr.Start(ctx)
		if err != nil {
			panic(err)
		}
	}()

	reconciler := DockyardsNodePoolReconciler{
		Client:                     c,
		DataVolumeStorageClassName: &dataVolumeStorageClassName,
		UseBlockStorage:            true,
		DockyardsConfig:            dyconfig.NewFakeConfigManager(map[dyconfig.Key]string{dyconfig.KeyPublicNamespace: publicNamespaceName}),
		NetworkInterfaceMultiQueue: true,
	}

	assertNonBlockVolumeMode := func(t *testing.T, volumeMode *corev1.PersistentVolumeMode) {
		t.Helper()

		if volumeMode == nil {
			return
		}

		if *volumeMode == corev1.PersistentVolumeBlock {
			t.Fatalf("expected non-block storage, got %q", *volumeMode)
		}

		if *volumeMode != corev1.PersistentVolumeFilesystem {
			t.Fatalf("expected %q or nil, got %q", corev1.PersistentVolumeFilesystem, *volumeMode)
		}
	}

	newOwnedNodePool := func(t *testing.T, owner dockyardsv1.Cluster) dockyardsv1.NodePool {
		t.Helper()

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-owned-",
				Namespace:    owner.Namespace,
				Labels: map[string]string{
					dockyardsv1.LabelClusterName: owner.Name,
				},
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: dockyardsv1.GroupVersion.String(),
						Kind:       dockyardsv1.ClusterKind,
						Name:       owner.Name,
						UID:        owner.UID,
					},
				},
			},
			Spec: dockyardsv1.NodePoolSpec{
				Resources: corev1.ResourceList{
					corev1.ResourceCPU:     resource.MustParse("2"),
					corev1.ResourceMemory:  resource.MustParse("2Gi"),
					corev1.ResourceStorage: resource.MustParse("8G"),
				},
			},
		}

		err := c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		return nodePool
	}

	setClusterStorageClassOverride := func(t *testing.T, owner dockyardsv1.Cluster, value string) {
		t.Helper()

		dockyardsCluster := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      owner.Name,
				Namespace: owner.Namespace,
			},
		}

		err := c.Get(ctx, client.ObjectKeyFromObject(&dockyardsCluster), &dockyardsCluster)
		if err != nil {
			t.Fatal(err)
		}

		patch := client.MergeFrom(dockyardsCluster.DeepCopy())
		dockyardsCluster.Spec.Advanced.Kubevirt.DataVolumeStorageClassName = value

		err = c.Patch(ctx, &dockyardsCluster, patch)
		if err != nil {
			t.Fatal(err)
		}
	}

	setClusterTalosInstallerURLOverride := func(t *testing.T, owner dockyardsv1.Cluster, value string) {
		t.Helper()

		dockyardsCluster := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      owner.Name,
				Namespace: owner.Namespace,
			},
		}

		err := c.Get(ctx, client.ObjectKeyFromObject(&dockyardsCluster), &dockyardsCluster)
		if err != nil {
			t.Fatal(err)
		}

		patch := client.MergeFrom(dockyardsCluster.DeepCopy())
		dockyardsCluster.Spec.Advanced.Kubevirt.Talos.InstallImage.URL = value

		err = c.Patch(ctx, &dockyardsCluster, patch)
		if err != nil {
			t.Fatal(err)
		}
	}

	setClusterTalosInstallerSizeOverride := func(t *testing.T, owner dockyardsv1.Cluster, value string) {
		t.Helper()

		dockyardsCluster := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      owner.Name,
				Namespace: owner.Namespace,
			},
		}

		err := c.Get(ctx, client.ObjectKeyFromObject(&dockyardsCluster), &dockyardsCluster)
		if err != nil {
			t.Fatal(err)
		}

		patch := client.MergeFrom(dockyardsCluster.DeepCopy())
		dockyardsCluster.Spec.Advanced.Kubevirt.Talos.InstallImage.Size = value

		err = c.Patch(ctx, &dockyardsCluster, patch)
		if err != nil {
			t.Fatal(err)
		}
	}

	setClusterNetworkInterfaceMultiqueueOverride := func(t *testing.T, owner dockyardsv1.Cluster, value bool) {
		t.Helper()

		u := unstructured.Unstructured{
			Object: map[string]any{
				"apiVersion": dockyardsv1.GroupVersion.String(),
				"kind":       dockyardsv1.ClusterKind,
				"metadata": map[string]any{
					"name":      owner.Name,
					"namespace": owner.Namespace,
				},
			},
		}

		err := c.Get(ctx, client.ObjectKeyFromObject(&u), &u)
		if err != nil {
			t.Fatal(err)
		}

		patch := client.MergeFrom(u.DeepCopy())
		err = unstructured.SetNestedField(u.Object, value, "spec", "advanced", "kubevirt", clusterNetworkInterfaceMultiqueueKey)
		if err != nil {
			t.Fatal(err)
		}

		err = c.Patch(ctx, &u, patch)
		if err != nil {
			t.Fatal(err)
		}
	}

	t.Run("test machine template resources", func(t *testing.T) {
		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-",
				Namespace:    namespace.Name,
			},
			Spec: dockyardsv1.NodePoolSpec{
				Resources: corev1.ResourceList{
					corev1.ResourceCPU:     resource.MustParse("2"),
					corev1.ResourceMemory:  resource.MustParse("2Gi"),
					corev1.ResourceStorage: resource.MustParse("8G"),
				},
			},
		}

		err := c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = reconciler.reconcileMachineTemplate(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		var actual providerv1.KubevirtMachineTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		expected := providerv1.KubevirtMachineTemplate{
			ObjectMeta: metav1.ObjectMeta{
				Name:      nodePool.Name,
				Namespace: nodePool.Namespace,
				UID:       actual.UID,
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: dockyardsv1.GroupVersion.String(),
						Kind:       dockyardsv1.NodePoolKind,
						Name:       nodePool.Name,
						UID:        nodePool.UID,
					},
				},
				//
				CreationTimestamp: actual.CreationTimestamp,
				Generation:        actual.Generation,
				ManagedFields:     actual.ManagedFields,
				ResourceVersion:   actual.ResourceVersion,
			},
			Spec: providerv1.KubevirtMachineTemplateSpec{
				Template: providerv1.KubevirtMachineTemplateResource{
					Spec: providerv1.KubevirtMachineSpec{
						VirtualMachineTemplate: providerv1.VirtualMachineTemplateSpec{
							Spec: kubevirtv1.VirtualMachineSpec{
								RunStrategy: ptr.To(kubevirtv1.RunStrategyAlways),
								Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
									Spec: kubevirtv1.VirtualMachineInstanceSpec{
										Domain: kubevirtv1.DomainSpec{
											CPU: &kubevirtv1.CPU{
												Cores: 2,
											},
											Devices: kubevirtv1.Devices{
												Disks: []kubevirtv1.Disk{
													{
														DiskDevice: kubevirtv1.DiskDevice{
															Disk: &kubevirtv1.DiskTarget{
																Bus: kubevirtv1.DiskBusVirtio,
															},
														},
														Name: "boot",
													},
												},
												Interfaces: []kubevirtv1.Interface{
													{
														Name: "default",
														InterfaceBindingMethod: kubevirtv1.InterfaceBindingMethod{
															Bridge: &kubevirtv1.InterfaceBridge{},
														},
													},
												},
												NetworkInterfaceMultiQueue: ptr.To(true),
											},
											Memory: &kubevirtv1.Memory{
												Guest: ptr.To(resource.MustParse("2Gi")),
											},
										},
										EvictionStrategy: ptr.To(kubevirtv1.EvictionStrategyLiveMigrate),
										Volumes: []kubevirtv1.Volume{
											{
												Name: "boot",
												VolumeSource: kubevirtv1.VolumeSource{
													DataVolume: &kubevirtv1.DataVolumeSource{
														Name: "boot",
													},
												},
											},
										},
										Networks: []kubevirtv1.Network{
											{
												Name: "default",
												NetworkSource: kubevirtv1.NetworkSource{
													Pod: &kubevirtv1.PodNetwork{},
												},
											},
										},
									},
								},
								DataVolumeTemplates: []kubevirtv1.DataVolumeTemplateSpec{
									{
										ObjectMeta: metav1.ObjectMeta{
											Name: "boot",
										},
										Spec: cdiv1.DataVolumeSpec{
											SourceRef: &cdiv1.DataVolumeSourceRef{
												Kind:      "DataSource",
												Name:      dataSource.Name,
												Namespace: &dataSource.Namespace,
											},
											PVC: &corev1.PersistentVolumeClaimSpec{
												AccessModes: []corev1.PersistentVolumeAccessMode{
													corev1.ReadWriteMany,
												},
												Resources: corev1.VolumeResourceRequirements{
													Requests: corev1.ResourceList{
														corev1.ResourceStorage: resource.MustParse("8G"),
													},
												},
												StorageClassName: &dataVolumeStorageClassName,
												VolumeMode:       ptr.To(corev1.PersistentVolumeBlock),
											},
										},
									},
								},
							},
						},
						BootstrapCheckSpec: providerv1.VirtualMachineBootstrapCheckSpec{
							CheckStrategy: "none",
						},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})

	t.Run("test machine template resources without block storage", func(t *testing.T) {
		nonBlockReconciler := DockyardsNodePoolReconciler{
			Client:                     c,
			DataVolumeStorageClassName: &dataVolumeStorageClassName,
			UseBlockStorage:            false,
			DockyardsConfig:            dyconfig.NewFakeConfigManager(map[dyconfig.Key]string{}),
			NetworkInterfaceMultiQueue: true,
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-nonblock-",
				Namespace:    namespace.Name,
			},
			Spec: dockyardsv1.NodePoolSpec{
				Resources: corev1.ResourceList{
					corev1.ResourceCPU:     resource.MustParse("2"),
					corev1.ResourceMemory:  resource.MustParse("2Gi"),
					corev1.ResourceStorage: resource.MustParse("8G"),
				},
			},
		}

		err := c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = nonBlockReconciler.reconcileMachineTemplate(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		var actual providerv1.KubevirtMachineTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		for _, dvt := range actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.DataVolumeTemplates {
			if dvt.Spec.PVC == nil {
				t.Fatalf("expected data volume template %q to have pvc", dvt.Name)
			}
			assertNonBlockVolumeMode(t, dvt.Spec.PVC.VolumeMode)
		}
	})

	t.Run("test machine template resources with cluster storage class override", func(t *testing.T) {
		overriddenStorageClassName := "cluster-fast"

		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "owner-",
				Namespace:    namespace.Name,
			},
		}
		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		setClusterStorageClassOverride(t, owner, overriddenStorageClassName)

		nodePool := newOwnedNodePool(t, owner)

		_, err = reconciler.reconcileMachineTemplate(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		var actual providerv1.KubevirtMachineTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		for _, dvt := range actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.DataVolumeTemplates {
			if dvt.Spec.PVC == nil {
				t.Fatalf("expected data volume template %q to have pvc", dvt.Name)
			}

			if dvt.Spec.PVC.StorageClassName == nil {
				t.Fatalf("expected data volume template %q to have storage class", dvt.Name)
			}

			if *dvt.Spec.PVC.StorageClassName != overriddenStorageClassName {
				t.Fatalf("expected storage class %q, got %q", overriddenStorageClassName, *dvt.Spec.PVC.StorageClassName)
			}
		}
	})

	t.Run("test machine template resources fallback storage class without override", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "owner-",
				Namespace:    namespace.Name,
			},
		}
		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := newOwnedNodePool(t, owner)

		_, err = reconciler.reconcileMachineTemplate(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		var actual providerv1.KubevirtMachineTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		for _, dvt := range actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.DataVolumeTemplates {
			if dvt.Spec.PVC == nil {
				t.Fatalf("expected data volume template %q to have pvc", dvt.Name)
			}

			if dvt.Spec.PVC.StorageClassName == nil {
				t.Fatalf("expected data volume template %q to have storage class", dvt.Name)
			}

			if *dvt.Spec.PVC.StorageClassName != dataVolumeStorageClassName {
				t.Fatalf("expected storage class %q, got %q", dataVolumeStorageClassName, *dvt.Spec.PVC.StorageClassName)
			}
		}
	})

	t.Run("test machine template resources fallback storage class with empty override", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "owner-",
				Namespace:    namespace.Name,
			},
		}
		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		setClusterStorageClassOverride(t, owner, "")

		nodePool := newOwnedNodePool(t, owner)

		_, err = reconciler.reconcileMachineTemplate(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		var actual providerv1.KubevirtMachineTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		for _, dvt := range actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.DataVolumeTemplates {
			if dvt.Spec.PVC == nil {
				t.Fatalf("expected data volume template %q to have pvc", dvt.Name)
			}

			if dvt.Spec.PVC.StorageClassName == nil {
				t.Fatalf("expected data volume template %q to have storage class", dvt.Name)
			}

			if *dvt.Spec.PVC.StorageClassName != dataVolumeStorageClassName {
				t.Fatalf("expected storage class %q, got %q", dataVolumeStorageClassName, *dvt.Spec.PVC.StorageClassName)
			}
		}
	})

	t.Run("test machine template uses cluster talos installer URL override", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "owner-",
				Namespace:    namespace.Name,
			},
		}
		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		customTalosInstallerURL := "https://example.invalid/talos/openstack-amd64.raw.xz"
		setClusterTalosInstallerURLOverride(t, owner, customTalosInstallerURL)

		nodePool := newOwnedNodePool(t, owner)

		_, err = reconciler.reconcileMachineTemplate(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		dataSourceName := clusterTalosInstallerDataSourceName(owner.Name)
		talosInstaller := talosInstallerOverride{URL: customTalosInstallerURL, Size: resource.MustParse(defaultTalosInstallerDataVolumeSize)}
		dataVolumeName := clusterTalosInstallerDataVolumeName(owner.Name, talosInstaller)
		var actual providerv1.KubevirtMachineTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		foundBootDataSourceRef := false
		for _, dvt := range actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.DataVolumeTemplates {
			if dvt.Name != "boot" {
				continue
			}

			if dvt.Spec.SourceRef == nil {
				t.Fatalf("expected boot data volume template to have sourceRef")
			}

			if dvt.Spec.SourceRef.Name != dataSourceName {
				t.Fatalf("expected boot data source %q, got %q", dataSourceName, dvt.Spec.SourceRef.Name)
			}

			foundBootDataSourceRef = true
		}

		if !foundBootDataSourceRef {
			t.Fatalf("expected boot data volume template")
		}

		var dataSource cdiv1.DataSource
		err = c.Get(ctx, client.ObjectKey{Name: dataSourceName, Namespace: owner.Namespace}, &dataSource)
		if err != nil {
			t.Fatal(err)
		}

		if dataSource.Spec.Source.PVC == nil {
			t.Fatalf("expected custom talos installer data source to reference a pvc")
		}

		if dataSource.Spec.Source.PVC.Name != dataVolumeName {
			t.Fatalf("expected custom talos installer data source pvc %q, got %q", dataVolumeName, dataSource.Spec.Source.PVC.Name)
		}

		var dataVolume cdiv1.DataVolume
		err = c.Get(ctx, client.ObjectKey{Name: dataVolumeName, Namespace: owner.Namespace}, &dataVolume)
		if err != nil {
			t.Fatal(err)
		}

		if dataVolume.Spec.Source == nil || dataVolume.Spec.Source.HTTP == nil {
			t.Fatalf("expected custom talos installer data volume HTTP source")
		}

		if dataVolume.Spec.Source.HTTP.URL != customTalosInstallerURL {
			t.Fatalf("expected custom talos installer URL %q, got %q", customTalosInstallerURL, dataVolume.Spec.Source.HTTP.URL)
		}

		if dataVolume.Spec.Storage == nil {
			t.Fatalf("expected custom talos installer data volume storage")
		}

		actualSize, found := dataVolume.Spec.Storage.Resources.Requests[corev1.ResourceStorage]
		if !found {
			t.Fatalf("expected custom talos installer data volume storage request")
		}

		if actualSize.Cmp(talosInstaller.Size) != 0 {
			t.Fatalf("expected custom talos installer size %q, got %q", talosInstaller.Size.String(), actualSize.String())
		}
	})

	t.Run("test machine template rotates data volume when cluster talos installer URL changes", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "owner-",
				Namespace:    namespace.Name,
			},
		}
		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		initialURL := "https://example.invalid/talos/initial.raw.xz"
		updatedURL := "https://example.invalid/talos/updated.raw.xz"

		nodePool := newOwnedNodePool(t, owner)

		setClusterTalosInstallerURLOverride(t, owner, initialURL)
		_, err = reconciler.reconcileMachineTemplate(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		setClusterTalosInstallerURLOverride(t, owner, updatedURL)
		_, err = reconciler.reconcileMachineTemplate(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		initialDataVolumeName := clusterTalosInstallerDataVolumeName(owner.Name, talosInstallerOverride{URL: initialURL, Size: resource.MustParse(defaultTalosInstallerDataVolumeSize)})
		updatedDataVolumeName := clusterTalosInstallerDataVolumeName(owner.Name, talosInstallerOverride{URL: updatedURL, Size: resource.MustParse(defaultTalosInstallerDataVolumeSize)})
		if initialDataVolumeName == updatedDataVolumeName {
			t.Fatalf("expected data volume names to differ for different URLs")
		}

		var dataSource cdiv1.DataSource
		err = c.Get(ctx, client.ObjectKey{Name: clusterTalosInstallerDataSourceName(owner.Name), Namespace: owner.Namespace}, &dataSource)
		if err != nil {
			t.Fatal(err)
		}

		if dataSource.Spec.Source.PVC == nil {
			t.Fatalf("expected custom talos installer data source to reference a pvc")
		}

		if dataSource.Spec.Source.PVC.Name != updatedDataVolumeName {
			t.Fatalf("expected data source to reference %q, got %q", updatedDataVolumeName, dataSource.Spec.Source.PVC.Name)
		}

		var updatedDataVolume cdiv1.DataVolume
		err = c.Get(ctx, client.ObjectKey{Name: updatedDataVolumeName, Namespace: owner.Namespace}, &updatedDataVolume)
		if err != nil {
			t.Fatal(err)
		}
	})

	t.Run("test machine template uses custom talos installer size override", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "owner-",
				Namespace:    namespace.Name,
			},
		}
		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		customTalosInstallerURL := "https://example.invalid/talos/openstack-amd64.raw.xz"
		customTalosInstallerSize := "45Gi"

		setClusterTalosInstallerURLOverride(t, owner, customTalosInstallerURL)
		setClusterTalosInstallerSizeOverride(t, owner, customTalosInstallerSize)

		nodePool := newOwnedNodePool(t, owner)
		_, err = reconciler.reconcileMachineTemplate(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		dataVolumeName := clusterTalosInstallerDataVolumeName(owner.Name, talosInstallerOverride{URL: customTalosInstallerURL, Size: resource.MustParse(customTalosInstallerSize)})

		var dataVolume cdiv1.DataVolume
		err = c.Get(ctx, client.ObjectKey{Name: dataVolumeName, Namespace: owner.Namespace}, &dataVolume)
		if err != nil {
			t.Fatal(err)
		}

		if dataVolume.Spec.Storage == nil {
			t.Fatalf("expected custom talos installer data volume storage")
		}

		actualSize, found := dataVolume.Spec.Storage.Resources.Requests[corev1.ResourceStorage]
		if !found {
			t.Fatalf("expected custom talos installer data volume storage request")
		}

		expectedSize := resource.MustParse(customTalosInstallerSize)
		if actualSize.Cmp(expectedSize) != 0 {
			t.Fatalf("expected custom talos installer size %q, got %q", expectedSize.String(), actualSize.String())
		}
	})

	t.Run("test machine template resources with cluster network interface multiqueue override true", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "owner-",
				Namespace:    namespace.Name,
			},
		}
		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		setClusterNetworkInterfaceMultiqueueOverride(t, owner, true)

		nodePool := newOwnedNodePool(t, owner)

		_, err = reconciler.reconcileMachineTemplate(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		var actual providerv1.KubevirtMachineTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		got := actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.Template.Spec.Domain.Devices.NetworkInterfaceMultiQueue
		if got == nil {
			t.Fatal("expected networkInterfaceMultiqueue to be set")
		}

		if !*got {
			t.Fatal("expected networkInterfaceMultiqueue=true")
		}
	})

	t.Run("test machine template resources with cluster network interface multiqueue override false", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "owner-",
				Namespace:    namespace.Name,
			},
		}
		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		setClusterNetworkInterfaceMultiqueueOverride(t, owner, false)

		nodePool := newOwnedNodePool(t, owner)

		_, err = reconciler.reconcileMachineTemplate(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		var actual providerv1.KubevirtMachineTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		got := actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.Template.Spec.Domain.Devices.NetworkInterfaceMultiQueue
		if got == nil {
			t.Fatal("expected networkInterfaceMultiqueue to be set")
		}

		if *got {
			t.Fatal("expected networkInterfaceMultiqueue=false")
		}
	})

	t.Run("test machine template resources fallback network interface multiqueue without override", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "owner-",
				Namespace:    namespace.Name,
			},
		}
		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := newOwnedNodePool(t, owner)

		_, err = reconciler.reconcileMachineTemplate(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		var actual providerv1.KubevirtMachineTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		got := actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.Template.Spec.Domain.Devices.NetworkInterfaceMultiQueue
		if got == nil {
			t.Fatal("expected networkInterfaceMultiqueue to be set from default")
		}

		if !*got {
			t.Fatal("expected networkInterfaceMultiqueue=true from default")
		}
	})

	t.Run("test machine template applies node class settings", func(t *testing.T) {
		nodeClass := dockyardsv1.NodeClass{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-nodeclass-",
				Namespace:    publicNamespaceName,
			},
			Spec: dockyardsv1.NodeClassSpec{
				NodeSelector: map[string]string{
					"kubernetes.io/arch": "amd64",
				},
				NodeAffinity: &corev1.NodeAffinity{
					RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
						NodeSelectorTerms: []corev1.NodeSelectorTerm{
							{
								MatchExpressions: []corev1.NodeSelectorRequirement{
									{
										Key:      "topology.kubernetes.io/zone",
										Operator: corev1.NodeSelectorOpIn,
										Values:   []string{"eu-north-1a"},
									},
								},
							},
						},
					},
				},
				Tolerations: []corev1.Toleration{
					{
						Key:      "dedicated",
						Operator: corev1.TolerationOpEqual,
						Value:    "control-plane",
						Effect:   corev1.TaintEffectNoSchedule,
					},
				},
			},
		}

		err := c.Create(ctx, &nodeClass)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-nodeclass-pool-",
				Namespace:    namespace.Name,
			},
			Spec: dockyardsv1.NodePoolSpec{
				Resources: corev1.ResourceList{
					corev1.ResourceCPU:     resource.MustParse("2"),
					corev1.ResourceMemory:  resource.MustParse("2Gi"),
					corev1.ResourceStorage: resource.MustParse("8G"),
				},
				NodeClassRef: &corev1.TypedObjectReference{
					APIGroup: ptr.To(dockyardsv1.GroupVersion.Group),
					Kind:     dockyardsv1.NodeClassKind,
					Name:     nodeClass.Name,
				},
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = reconciler.reconcileMachineTemplate(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		var actual providerv1.KubevirtMachineTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		vmSpec := actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.Template.Spec

		if !cmp.Equal(vmSpec.NodeSelector, nodeClass.Spec.NodeSelector) {
			t.Fatalf("unexpected node selector diff: %s", cmp.Diff(nodeClass.Spec.NodeSelector, vmSpec.NodeSelector))
		}

		if vmSpec.Affinity == nil {
			t.Fatal("expected affinity to be set")
		}

		if !cmp.Equal(vmSpec.Affinity.NodeAffinity, nodeClass.Spec.NodeAffinity) {
			t.Fatalf("unexpected node affinity diff: %s", cmp.Diff(nodeClass.Spec.NodeAffinity, vmSpec.Affinity.NodeAffinity))
		}

		if !cmp.Equal(vmSpec.Tolerations, nodeClass.Spec.Tolerations) {
			t.Fatalf("unexpected tolerations diff: %s", cmp.Diff(nodeClass.Spec.Tolerations, vmSpec.Tolerations))
		}
	})

	t.Run("test machine template fails on missing node class", func(t *testing.T) {
		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-missing-nodeclass-pool-",
				Namespace:    namespace.Name,
			},
			Spec: dockyardsv1.NodePoolSpec{
				Resources: corev1.ResourceList{
					corev1.ResourceCPU:     resource.MustParse("2"),
					corev1.ResourceMemory:  resource.MustParse("2Gi"),
					corev1.ResourceStorage: resource.MustParse("8G"),
				},
				NodeClassRef: &corev1.TypedObjectReference{
					APIGroup: ptr.To(dockyardsv1.GroupVersion.Group),
					Kind:     dockyardsv1.NodeClassKind,
					Name:     "missing-nodeclass",
				},
			},
		}

		err := c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = reconciler.reconcileMachineTemplate(ctx, &nodePool)
		if err == nil {
			t.Fatal("expected missing NodeClass error")
		}

		if !apierrors.IsNotFound(err) {
			t.Fatalf("expected not found error, got: %v", err)
		}

		var actual providerv1.KubevirtMachineTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err == nil {
			t.Fatal("expected machine template to not be created")
		}

		if !apierrors.IsNotFound(err) {
			t.Fatalf("expected machine template lookup to return not found, got: %v", err)
		}
	})

	t.Run("test machine template storage resources", func(t *testing.T) {
		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-",
				Namespace:    namespace.Name,
			},
			Spec: dockyardsv1.NodePoolSpec{
				Resources: corev1.ResourceList{
					corev1.ResourceCPU:     resource.MustParse("2"),
					corev1.ResourceMemory:  resource.MustParse("2Gi"),
					corev1.ResourceStorage: resource.MustParse("8G"),
				},
				StorageResources: []dockyardsv1.NodePoolStorageResource{
					{
						Name:     "test",
						Quantity: resource.MustParse("10Gi"),
					},
				},
			},
		}

		err := c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = reconciler.reconcileMachineTemplate(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		var actual providerv1.KubevirtMachineTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		disks := []kubevirtv1.Disk{
			{
				DiskDevice: kubevirtv1.DiskDevice{
					Disk: &kubevirtv1.DiskTarget{
						Bus: kubevirtv1.DiskBusVirtio,
					},
				},
				Name: "boot",
			},
			{
				DiskDevice: kubevirtv1.DiskDevice{
					Disk: &kubevirtv1.DiskTarget{
						Bus: kubevirtv1.DiskBusVirtio,
					},
				},
				Name: "test",
			},
		}

		volumes := []kubevirtv1.Volume{
			{
				Name: "boot",
				VolumeSource: kubevirtv1.VolumeSource{
					DataVolume: &kubevirtv1.DataVolumeSource{
						Name: "boot",
					},
				},
			},
			{
				Name: "test",
				VolumeSource: kubevirtv1.VolumeSource{
					DataVolume: &kubevirtv1.DataVolumeSource{
						Name: "test",
					},
				},
			},
		}

		dataVolumeTemplates := []kubevirtv1.DataVolumeTemplateSpec{
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "boot",
				},
				Spec: cdiv1.DataVolumeSpec{
					SourceRef: &cdiv1.DataVolumeSourceRef{
						Kind:      "DataSource",
						Name:      dataSource.Name,
						Namespace: &dataSource.Namespace,
					},
					PVC: &corev1.PersistentVolumeClaimSpec{
						AccessModes: []corev1.PersistentVolumeAccessMode{
							corev1.ReadWriteMany,
						},
						Resources: corev1.VolumeResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceStorage: resource.MustParse("8G"),
							},
						},
						StorageClassName: &dataVolumeStorageClassName,
						VolumeMode:       ptr.To(corev1.PersistentVolumeBlock),
					},
				},
			},
			{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
				Spec: cdiv1.DataVolumeSpec{
					Source: &cdiv1.DataVolumeSource{
						Blank: &cdiv1.DataVolumeBlankImage{},
					},
					PVC: &corev1.PersistentVolumeClaimSpec{
						AccessModes: []corev1.PersistentVolumeAccessMode{
							corev1.ReadWriteMany,
						},
						Resources: corev1.VolumeResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceStorage: resource.MustParse("10Gi"),
							},
						},
						StorageClassName: &dataVolumeStorageClassName,
						VolumeMode:       ptr.To(corev1.PersistentVolumeBlock),
					},
				},
			},
		}

		expected := providerv1.KubevirtMachineTemplate{
			ObjectMeta: metav1.ObjectMeta{
				Name:      nodePool.Name,
				Namespace: nodePool.Namespace,
				UID:       actual.UID,
				OwnerReferences: []metav1.OwnerReference{
					{
						APIVersion: dockyardsv1.GroupVersion.String(),
						Kind:       dockyardsv1.NodePoolKind,
						Name:       nodePool.Name,
						UID:        nodePool.UID,
					},
				},
				//
				CreationTimestamp: actual.CreationTimestamp,
				Generation:        actual.Generation,
				ManagedFields:     actual.ManagedFields,
				ResourceVersion:   actual.ResourceVersion,
			},
			Spec: providerv1.KubevirtMachineTemplateSpec{
				Template: providerv1.KubevirtMachineTemplateResource{
					Spec: providerv1.KubevirtMachineSpec{
						VirtualMachineTemplate: providerv1.VirtualMachineTemplateSpec{
							Spec: kubevirtv1.VirtualMachineSpec{
								RunStrategy: ptr.To(kubevirtv1.RunStrategyAlways),
								Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
									Spec: kubevirtv1.VirtualMachineInstanceSpec{
										Domain: kubevirtv1.DomainSpec{
											CPU: &kubevirtv1.CPU{
												Cores: 2,
											},
											Devices: kubevirtv1.Devices{
												Disks: disks,
												Interfaces: []kubevirtv1.Interface{
													{
														Name: "default",
														InterfaceBindingMethod: kubevirtv1.InterfaceBindingMethod{
															Bridge: &kubevirtv1.InterfaceBridge{},
														},
													},
												},
												NetworkInterfaceMultiQueue: ptr.To(true),
											},
											Memory: &kubevirtv1.Memory{
												Guest: ptr.To(resource.MustParse("2Gi")),
											},
										},
										EvictionStrategy: ptr.To(kubevirtv1.EvictionStrategyLiveMigrate),
										Volumes:          volumes,
										Networks: []kubevirtv1.Network{
											{
												Name: "default",
												NetworkSource: kubevirtv1.NetworkSource{
													Pod: &kubevirtv1.PodNetwork{},
												},
											},
										},
									},
								},
								DataVolumeTemplates: dataVolumeTemplates,
							},
						},
						BootstrapCheckSpec: providerv1.VirtualMachineBootstrapCheckSpec{
							CheckStrategy: "none",
						},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})

	t.Run("test machine template storage resources without block storage", func(t *testing.T) {
		nonBlockReconciler := DockyardsNodePoolReconciler{
			Client:                     mgr.GetClient(),
			DataVolumeStorageClassName: &dataVolumeStorageClassName,
			UseBlockStorage:            false,
			DockyardsConfig:            dyconfig.NewFakeConfigManager(map[dyconfig.Key]string{}),
			NetworkInterfaceMultiQueue: true,
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-nonblock-storage-",
				Namespace:    namespace.Name,
			},
			Spec: dockyardsv1.NodePoolSpec{
				Resources: corev1.ResourceList{
					corev1.ResourceCPU:     resource.MustParse("2"),
					corev1.ResourceMemory:  resource.MustParse("2Gi"),
					corev1.ResourceStorage: resource.MustParse("8G"),
				},
				StorageResources: []dockyardsv1.NodePoolStorageResource{
					{
						Name:     "test",
						Quantity: resource.MustParse("10Gi"),
					},
				},
			},
		}

		err := c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = nonBlockReconciler.reconcileMachineTemplate(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		var actual providerv1.KubevirtMachineTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		for _, dvt := range actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.DataVolumeTemplates {
			if dvt.Spec.PVC == nil {
				t.Fatalf("expected data volume template %q to have pvc", dvt.Name)
			}
			assertNonBlockVolumeMode(t, dvt.Spec.PVC.VolumeMode)
		}
	})
}

func TestDockyardsNodePoolReconciler_ReconcileTalosControlPlane(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("no kubebuilder assets configured")
	}

	env := envtest.Environment{
		CRDs: mockcrds.CRDs,
	}

	textHandler := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError})
	slogr := logr.FromSlogHandler(textHandler)

	ctrl.SetLogger(slogr)

	ctx := t.Context()

	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		err := env.Stop()
		if err != nil {
			panic(err)
		}
	})

	scheme := runtime.NewScheme()

	_ = clusterv1.AddToScheme(scheme)
	_ = controlplanev1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = dockyardsv1.AddToScheme(scheme)

	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}

	namespace := corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "test-",
		},
	}

	err = c.Create(ctx, &namespace)
	if err != nil {
		t.Fatal(err)
	}

	mgr, err := manager.New(cfg, manager.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}})
	if err != nil {
		t.Fatal(err)
	}

	go func() {
		err := mgr.Start(ctx)
		if err != nil {
			panic(err)
		}
	}()

	reconciler := DockyardsNodePoolReconciler{
		Client:          mgr.GetClient(),
		DockyardsConfig: dyconfig.NewFakeConfigManager(map[dyconfig.Key]string{}),
	}

	t.Run("test talos control plane reconcile does not require capi cluster", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-",
				Namespace:    namespace.Name,
				Labels: map[string]string{
					dockyardsv1.LabelOrganizationName: "org-a",
				},
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		patch := client.MergeFrom(owner.DeepCopy())
		owner.Status.APIEndpoint = dockyardsv1.ClusterAPIEndpoint{
			Host: "localhost",
			Port: 6443,
		}
		err = c.Status().Patch(ctx, &owner, patch)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}
		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = reconciler.reconcileTalosControlPlane(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		var actual controlplanev1.TalosControlPlane
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		if actual.Labels[dockyardsv1.LabelClusterName] != owner.Name {
			t.Fatalf("expected %s label %q, got %q", dockyardsv1.LabelClusterName, owner.Name, actual.Labels[dockyardsv1.LabelClusterName])
		}

		if actual.Labels[dockyardsv1.LabelOrganizationName] != owner.Labels[dockyardsv1.LabelOrganizationName] {
			t.Fatalf("expected %s label %q, got %q", dockyardsv1.LabelOrganizationName, owner.Labels[dockyardsv1.LabelOrganizationName], actual.Labels[dockyardsv1.LabelOrganizationName])
		}

		configPatch, err := yaml.Marshal(talospatchv1.Config{
			Version: talospatchv1.ConfigVersion,
			Cluster: talospatchv1.ClusterConfig{
				APIServer: talospatchv1.APIServerConfig{
					CertSANs: []string{owner.Status.APIEndpoint.Host},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		expected := controlplanev1.TalosControlPlane{
			ObjectMeta: actual.ObjectMeta,
			Spec: controlplanev1.TalosControlPlaneSpec{
				ControlPlaneConfig: controlplanev1.ControlPlaneConfig{
					ControlPlaneConfig: bootstrapv1.TalosConfigSpec{
						GenerateType:     "controlplane",
						TalosVersion:     "v1.12",
						StrategicPatches: []string{string(configPatch)},
					},
				},
				MachineTemplate: controlplanev1.TalosControlPlaneMachineTemplate{
					Spec: controlplanev1.TalosControlPlaneMachineTemplateSpec{
						InfrastructureRef: clusterv1.ContractVersionedObjectReference{
							APIGroup: providerv1.GroupVersion.Group,
							Kind:     "KubevirtMachineTemplate",
							Name:     nodePool.Name,
						},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})

	t.Run("test talos control plane uses configured default talos version", func(t *testing.T) {
		reconcilerWithVersionDefault := reconciler
		reconcilerWithVersionDefault.TalosVersionDefault = "v1.12.9"

		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		patch := client.MergeFrom(owner.DeepCopy())
		owner.Status.APIEndpoint = dockyardsv1.ClusterAPIEndpoint{
			Host: "localhost",
			Port: 6443,
		}
		err = c.Status().Patch(ctx, &owner, patch)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}
		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = reconcilerWithVersionDefault.reconcileTalosControlPlane(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		var actual controlplanev1.TalosControlPlane
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		if got, want := actual.Spec.ControlPlaneConfig.ControlPlaneConfig.TalosVersion, "v1.12.9"; got != want {
			t.Fatalf("unexpected talos version: got %q, want %q", got, want)
		}
	})

	t.Run("test talos control plane cluster annotations override version and installer image", func(t *testing.T) {
		reconcilerWithVersionDefault := reconciler
		reconcilerWithVersionDefault.TalosVersionDefault = "v1.12.9"

		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		patch := client.MergeFrom(owner.DeepCopy())
		owner.Status.APIEndpoint = dockyardsv1.ClusterAPIEndpoint{
			Host: "localhost",
			Port: 6443,
		}
		err = c.Status().Patch(ctx, &owner, patch)
		if err != nil {
			t.Fatal(err)
		}

		setClusterTalosVersionOverride(ctx, t, c, &owner, "1.13.2")
		setClusterAnnotation(ctx, t, c, &owner, AnnotationUpgradeInstallerImage, "factory.talos.dev/metal-installer/abc123:v1.13.0")

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}
		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = reconcilerWithVersionDefault.reconcileTalosControlPlane(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		var actual controlplanev1.TalosControlPlane
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		if got, want := actual.Spec.ControlPlaneConfig.ControlPlaneConfig.TalosVersion, "v1.13.2"; got != want {
			t.Fatalf("unexpected talos version: got %q, want %q", got, want)
		}
		if !strategicPatchesContainInstallerImage(actual.Spec.ControlPlaneConfig.ControlPlaneConfig.StrategicPatches, "factory.talos.dev/metal-installer/abc123:v1.13.0") {
			t.Fatalf("expected TalosControlPlane strategic patches to include upgrade installer image, got %v", actual.Spec.ControlPlaneConfig.ControlPlaneConfig.StrategicPatches)
		}
	})

	t.Run("test talos control plane invalid cluster talos version returns error", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		patch := client.MergeFrom(owner.DeepCopy())
		owner.Status.APIEndpoint = dockyardsv1.ClusterAPIEndpoint{
			Host: "localhost",
			Port: 6443,
		}
		err = c.Status().Patch(ctx, &owner, patch)
		if err != nil {
			t.Fatal(err)
		}

		setClusterTalosVersionOverride(ctx, t, c, &owner, "banana")

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}
		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = reconciler.reconcileTalosControlPlane(ctx, &nodePool, &owner)
		if err == nil {
			t.Fatal("expected reconcileTalosControlPlane to return an error")
		}
	})

	t.Run("test controlplane node labels", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		patch := client.MergeFrom(owner.DeepCopy())
		owner.Status.APIEndpoint = dockyardsv1.ClusterAPIEndpoint{
			Host: "localhost",
			Port: 6443,
		}
		err = c.Status().Patch(ctx, &owner, patch)
		if err != nil {
			t.Fatal(err)
		}

		cluster := clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      owner.Name,
				Namespace: owner.Namespace,
			},
		}
		err = c.Create(ctx, &cluster)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
			Spec: dockyardsv1.NodePoolSpec{
				NodeLabels: map[string]string{"node-role.kubernetes.io/control-plane": ""},
			},
		}
		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = reconciler.reconcileTalosControlPlane(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		var actual controlplanev1.TalosControlPlane
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		labelsPatch, err := yaml.Marshal(talospatchv1.Config{
			Version: talospatchv1.ConfigVersion,
			Machine: talospatchv1.MachineConfig{
				NodeLabels: map[string]string{"node-role.kubernetes.io/control-plane": ""},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		configPatch, err := yaml.Marshal(talospatchv1.Config{
			Version: talospatchv1.ConfigVersion,
			Cluster: talospatchv1.ClusterConfig{
				APIServer: talospatchv1.APIServerConfig{
					CertSANs: []string{owner.Status.APIEndpoint.Host},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		expected := controlplanev1.TalosControlPlane{
			ObjectMeta: actual.ObjectMeta,
			Spec: controlplanev1.TalosControlPlaneSpec{
				ControlPlaneConfig: controlplanev1.ControlPlaneConfig{
					ControlPlaneConfig: bootstrapv1.TalosConfigSpec{
						GenerateType:     "controlplane",
						TalosVersion:     "v1.12",
						StrategicPatches: []string{string(labelsPatch), string(configPatch)},
					},
				},
				MachineTemplate: controlplanev1.TalosControlPlaneMachineTemplate{
					Spec: controlplanev1.TalosControlPlaneMachineTemplateSpec{
						InfrastructureRef: clusterv1.ContractVersionedObjectReference{
							APIGroup: providerv1.GroupVersion.Group,
							Kind:     "KubevirtMachineTemplate",
							Name:     nodePool.Name,
						},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})

	t.Run("test controlplane node taints", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		patch := client.MergeFrom(owner.DeepCopy())
		owner.Status.APIEndpoint = dockyardsv1.ClusterAPIEndpoint{
			Host: "localhost",
			Port: 6443,
		}
		err = c.Status().Patch(ctx, &owner, patch)
		if err != nil {
			t.Fatal(err)
		}

		cluster := clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      owner.Name,
				Namespace: owner.Namespace,
			},
		}
		err = c.Create(ctx, &cluster)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
			Spec: dockyardsv1.NodePoolSpec{
				NodeTaints: map[string]string{"node-role.kubernetes.io/control-plane": "hz:NoSchedule"},
			},
		}
		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = reconciler.reconcileTalosControlPlane(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		var actual controlplanev1.TalosControlPlane
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		taintsPatch, err := yaml.Marshal(talospatchv1.Config{
			Version: talospatchv1.ConfigVersion,
			Machine: talospatchv1.MachineConfig{
				NodeTaints: map[string]string{"node-role.kubernetes.io/control-plane": "hz:NoSchedule"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		configPatch, err := yaml.Marshal(talospatchv1.Config{
			Version: talospatchv1.ConfigVersion,
			Cluster: talospatchv1.ClusterConfig{
				APIServer: talospatchv1.APIServerConfig{
					CertSANs: []string{owner.Status.APIEndpoint.Host},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		expected := controlplanev1.TalosControlPlane{
			ObjectMeta: actual.ObjectMeta,
			Spec: controlplanev1.TalosControlPlaneSpec{
				ControlPlaneConfig: controlplanev1.ControlPlaneConfig{
					ControlPlaneConfig: bootstrapv1.TalosConfigSpec{
						GenerateType:     "controlplane",
						TalosVersion:     "v1.12",
						StrategicPatches: []string{string(taintsPatch), string(configPatch)},
					},
				},
				MachineTemplate: controlplanev1.TalosControlPlaneMachineTemplate{
					Spec: controlplanev1.TalosControlPlaneMachineTemplateSpec{
						InfrastructureRef: clusterv1.ContractVersionedObjectReference{
							APIGroup: providerv1.GroupVersion.Group,
							Kind:     "KubevirtMachineTemplate",
							Name:     nodePool.Name,
						},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})

	t.Run("test controlplane node taints with invalid effect returns error", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		patch := client.MergeFrom(owner.DeepCopy())
		owner.Status.APIEndpoint = dockyardsv1.ClusterAPIEndpoint{
			Host: "localhost",
			Port: 6443,
		}
		err = c.Status().Patch(ctx, &owner, patch)
		if err != nil {
			t.Fatal(err)
		}

		cluster := clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      owner.Name,
				Namespace: owner.Namespace,
			},
		}
		err = c.Create(ctx, &cluster)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
			Spec: dockyardsv1.NodePoolSpec{
				NodeTaints: map[string]string{"node-role.kubernetes.io/control-plane": "hz:NeverSchedule"},
			},
		}
		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = reconciler.reconcileTalosControlPlane(ctx, &nodePool, &owner)
		if err == nil {
			t.Fatal("expected reconcileTalosControlPlane to return an error")
		}
	})

	t.Run("test controlplane node taints with invalid format returns error", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		patch := client.MergeFrom(owner.DeepCopy())
		owner.Status.APIEndpoint = dockyardsv1.ClusterAPIEndpoint{
			Host: "localhost",
			Port: 6443,
		}
		err = c.Status().Patch(ctx, &owner, patch)
		if err != nil {
			t.Fatal(err)
		}

		cluster := clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      owner.Name,
				Namespace: owner.Namespace,
			},
		}
		err = c.Create(ctx, &cluster)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
			Spec: dockyardsv1.NodePoolSpec{
				NodeTaints: map[string]string{"node-role.kubernetes.io/control-plane": "hz"},
			},
		}
		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = reconciler.reconcileTalosControlPlane(ctx, &nodePool, &owner)
		if err == nil {
			t.Fatal("expected reconcileTalosControlPlane to return an error")
		}
	})

	t.Run("test controlplane network plugin", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-",
				Namespace:    namespace.Name,
			},
			Spec: dockyardsv1.ClusterSpec{
				NoDefaultNetworkPlugin: true,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		patch := client.MergeFrom(owner.DeepCopy())

		owner.Status.APIEndpoint = dockyardsv1.ClusterAPIEndpoint{
			Host: "localhost",
			Port: 6443,
		}

		err = c.Status().Patch(ctx, &owner, patch)
		if err != nil {
			t.Fatal(err)
		}

		cluster := clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      owner.Name,
				Namespace: owner.Namespace,
			},
		}

		err = c.Create(ctx, &cluster)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = reconciler.reconcileTalosControlPlane(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		var actual controlplanev1.TalosControlPlane
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		configPatch, err := yaml.Marshal(talospatchv1.Config{
			Version: talospatchv1.ConfigVersion,
			Cluster: talospatchv1.ClusterConfig{
				APIServer: talospatchv1.APIServerConfig{
					CertSANs: []string{owner.Status.APIEndpoint.Host},
				},
				Network: talospatchv1.ClusterNetworkConfig{
					CNI: talospatchv1.CNIConfig{Name: ptr.To("none")},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		expected := controlplanev1.TalosControlPlane{
			ObjectMeta: actual.ObjectMeta,
			Spec: controlplanev1.TalosControlPlaneSpec{
				ControlPlaneConfig: controlplanev1.ControlPlaneConfig{
					ControlPlaneConfig: bootstrapv1.TalosConfigSpec{
						GenerateType:     "controlplane",
						StrategicPatches: []string{string(configPatch)},
						TalosVersion:     "v1.12",
					},
				},
				MachineTemplate: controlplanev1.TalosControlPlaneMachineTemplate{
					Spec: controlplanev1.TalosControlPlaneMachineTemplateSpec{
						InfrastructureRef: clusterv1.ContractVersionedObjectReference{
							APIGroup: providerv1.GroupVersion.Group,
							Kind:     "KubevirtMachineTemplate",
							Name:     nodePool.Name,
						},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})

	t.Run("test controlplane custom subnets", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-",
				Namespace:    namespace.Name,
			},
			Spec: dockyardsv1.ClusterSpec{
				PodSubnets: []string{
					"192.168.0.0/16",
				},
				ServiceSubnets: []string{
					"172.16.0.0/12",
				},
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		patch := client.MergeFrom(owner.DeepCopy())

		owner.Status.APIEndpoint = dockyardsv1.ClusterAPIEndpoint{
			Host: "localhost",
			Port: 6443,
		}

		err = c.Status().Patch(ctx, &owner, patch)
		if err != nil {
			t.Fatal(err)
		}

		cluster := clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      owner.Name,
				Namespace: owner.Namespace,
			},
		}

		err = c.Create(ctx, &cluster)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = reconciler.reconcileTalosControlPlane(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		var actual controlplanev1.TalosControlPlane
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		configPatch, err := yaml.Marshal(talospatchv1.Config{
			Version: talospatchv1.ConfigVersion,
			Cluster: talospatchv1.ClusterConfig{
				APIServer: talospatchv1.APIServerConfig{
					CertSANs: []string{owner.Status.APIEndpoint.Host},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		subnetsPatch, err := yaml.Marshal(talospatchv1.Config{
			Version: talospatchv1.ConfigVersion,
			Cluster: talospatchv1.ClusterConfig{
				Network: talospatchv1.ClusterNetworkConfig{
					PodSubnets:     owner.Spec.PodSubnets,
					ServiceSubnets: owner.Spec.ServiceSubnets,
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		expected := controlplanev1.TalosControlPlane{
			ObjectMeta: actual.ObjectMeta,
			Spec: controlplanev1.TalosControlPlaneSpec{
				ControlPlaneConfig: controlplanev1.ControlPlaneConfig{
					ControlPlaneConfig: bootstrapv1.TalosConfigSpec{
						GenerateType: "controlplane",
						StrategicPatches: []string{
							string(subnetsPatch),
							string(configPatch),
						},
						TalosVersion: "v1.12",
					},
				},
				MachineTemplate: controlplanev1.TalosControlPlaneMachineTemplate{
					Spec: controlplanev1.TalosControlPlaneMachineTemplateSpec{
						InfrastructureRef: clusterv1.ContractVersionedObjectReference{
							APIGroup: providerv1.GroupVersion.Group,
							Kind:     "KubevirtMachineTemplate",
							Name:     nodePool.Name,
						},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})

	t.Run("test controlplane valid node ip subnets", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		patch := client.MergeFrom(owner.DeepCopy())

		owner.Status.APIEndpoint = dockyardsv1.ClusterAPIEndpoint{
			Host: "localhost",
			Port: 6443,
		}

		err = c.Status().Patch(ctx, &owner, patch)
		if err != nil {
			t.Fatal(err)
		}

		cluster := clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      owner.Name,
				Namespace: owner.Namespace,
			},
		}

		err = c.Create(ctx, &cluster)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		r := DockyardsNodePoolReconciler{
			Client: mgr.GetClient(),
			ValidNodeIPSubnets: []string{
				"192.168.0.0/16",
				"fd00:192:168::/56",
			},
			DockyardsConfig: dyconfig.NewFakeConfigManager(map[dyconfig.Key]string{}),
		}

		_, err = r.reconcileTalosControlPlane(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		var actual controlplanev1.TalosControlPlane
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		configPatch, err := yaml.Marshal(talospatchv1.Config{
			Version: talospatchv1.ConfigVersion,
			Cluster: talospatchv1.ClusterConfig{
				APIServer: talospatchv1.APIServerConfig{
					CertSANs: []string{owner.Status.APIEndpoint.Host},
				},
				ETCD: talospatchv1.ETCDConfig{
					AdvertisedSubnets: r.ValidNodeIPSubnets,
					ListenSubnets:     r.ValidNodeIPSubnets,
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		sharedPatch := talospatchv1.Config{
			Version: talospatchv1.ConfigVersion,
			Machine: talospatchv1.MachineConfig{
				Kubelet: talospatchv1.KubeletConfig{
					NodeIP: talospatchv1.KubeletNodeIPConfig{
						ValidSubnets: r.ValidNodeIPSubnets,
					},
				},
			},
		}

		if len(owner.Spec.PodSubnets) > 0 {
			sharedPatch.Cluster.Network.PodSubnets = owner.Spec.PodSubnets
		}

		if len(owner.Spec.ServiceSubnets) > 0 {
			sharedPatch.Cluster.Network.ServiceSubnets = owner.Spec.ServiceSubnets
		}

		nodeIPPatch, err := yaml.Marshal(sharedPatch)
		if err != nil {
			t.Fatal(err)
		}

		expected := controlplanev1.TalosControlPlane{
			ObjectMeta: actual.ObjectMeta,
			Spec: controlplanev1.TalosControlPlaneSpec{
				ControlPlaneConfig: controlplanev1.ControlPlaneConfig{
					ControlPlaneConfig: bootstrapv1.TalosConfigSpec{
						GenerateType: "controlplane",
						StrategicPatches: []string{
							string(nodeIPPatch),
							string(configPatch),
						},
						TalosVersion: "v1.12",
					},
				},
				MachineTemplate: controlplanev1.TalosControlPlaneMachineTemplate{
					Spec: controlplanev1.TalosControlPlaneMachineTemplateSpec{
						InfrastructureRef: clusterv1.ContractVersionedObjectReference{
							APIGroup: providerv1.GroupVersion.Group,
							Kind:     "KubevirtMachineTemplate",
							Name:     nodePool.Name,
						},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})

	t.Run("test controlplane ntp servers", func(t *testing.T) {
		reconcilerWithNTP := reconciler
		reconcilerWithNTP.DockyardsConfig = dyconfig.NewFakeConfigManager(map[dyconfig.Key]string{
			KeyNtpServers: " 193.41.26.2, time.cloudflare.com,193.41.26.2, ",
		})

		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		patch := client.MergeFrom(owner.DeepCopy())

		owner.Status.APIEndpoint = dockyardsv1.ClusterAPIEndpoint{
			Host: "localhost",
			Port: 6443,
		}

		err = c.Status().Patch(ctx, &owner, patch)
		if err != nil {
			t.Fatal(err)
		}

		cluster := clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      owner.Name,
				Namespace: owner.Namespace,
			},
		}

		err = c.Create(ctx, &cluster)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = reconcilerWithNTP.reconcileTalosControlPlane(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		var actual controlplanev1.TalosControlPlane
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		configPatch, err := yaml.Marshal(talospatchv1.Config{
			Version: talospatchv1.ConfigVersion,
			Cluster: talospatchv1.ClusterConfig{
				APIServer: talospatchv1.APIServerConfig{
					CertSANs: []string{owner.Status.APIEndpoint.Host},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		ntpPatch, err := yaml.Marshal(talospatchv1.TimeSyncConfig{
			Meta: talospatchv1.Meta{
				APIVersion: talospatchv1.TimeSyncConfigAPIVersion,
				Kind:       talospatchv1.TimeSyncConfigKind,
			},
			NTP: talospatchv1.NTPConfig{
				Servers: []string{"193.41.26.2", "time.cloudflare.com"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		expected := controlplanev1.TalosControlPlane{
			ObjectMeta: actual.ObjectMeta,
			Spec: controlplanev1.TalosControlPlaneSpec{
				ControlPlaneConfig: controlplanev1.ControlPlaneConfig{
					ControlPlaneConfig: bootstrapv1.TalosConfigSpec{
						GenerateType: "controlplane",
						StrategicPatches: []string{
							string(ntpPatch),
							string(configPatch),
						},
						TalosVersion: "v1.12",
					},
				},
				MachineTemplate: controlplanev1.TalosControlPlaneMachineTemplate{
					Spec: controlplanev1.TalosControlPlaneMachineTemplateSpec{
						InfrastructureRef: clusterv1.ContractVersionedObjectReference{
							APIGroup: providerv1.GroupVersion.Group,
							Kind:     "KubevirtMachineTemplate",
							Name:     nodePool.Name,
						},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})

	t.Run("test controlplane ptp devices", func(t *testing.T) {
		reconcilerWithPTP := reconciler
		reconcilerWithPTP.DockyardsConfig = dyconfig.NewFakeConfigManager(map[dyconfig.Key]string{
			KeyPtpDevices: " eth0, ens1f0, eth0, ",
		})

		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		patch := client.MergeFrom(owner.DeepCopy())

		owner.Status.APIEndpoint = dockyardsv1.ClusterAPIEndpoint{
			Host: "localhost",
			Port: 6443,
		}

		err = c.Status().Patch(ctx, &owner, patch)
		if err != nil {
			t.Fatal(err)
		}

		cluster := clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      owner.Name,
				Namespace: owner.Namespace,
			},
		}

		err = c.Create(ctx, &cluster)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = reconcilerWithPTP.reconcileTalosControlPlane(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		var actual controlplanev1.TalosControlPlane
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		configPatch, err := yaml.Marshal(talospatchv1.Config{
			Version: talospatchv1.ConfigVersion,
			Cluster: talospatchv1.ClusterConfig{
				APIServer: talospatchv1.APIServerConfig{
					CertSANs: []string{owner.Status.APIEndpoint.Host},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		ptpPatch, err := yaml.Marshal(talospatchv1.TimeSyncConfig{
			Meta: talospatchv1.Meta{
				APIVersion: talospatchv1.TimeSyncConfigAPIVersion,
				Kind:       talospatchv1.TimeSyncConfigKind,
			},
			PTP: talospatchv1.PTPConfig{
				Devices: []string{"eth0", "ens1f0"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		expected := controlplanev1.TalosControlPlane{
			ObjectMeta: actual.ObjectMeta,
			Spec: controlplanev1.TalosControlPlaneSpec{
				ControlPlaneConfig: controlplanev1.ControlPlaneConfig{
					ControlPlaneConfig: bootstrapv1.TalosConfigSpec{
						GenerateType: "controlplane",
						StrategicPatches: []string{
							string(ptpPatch),
							string(configPatch),
						},
						TalosVersion: "v1.12",
					},
				},
				MachineTemplate: controlplanev1.TalosControlPlaneMachineTemplate{
					Spec: controlplanev1.TalosControlPlaneMachineTemplateSpec{
						InfrastructureRef: clusterv1.ContractVersionedObjectReference{
							APIGroup: providerv1.GroupVersion.Group,
							Kind:     "KubevirtMachineTemplate",
							Name:     nodePool.Name,
						},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})

	t.Run("test controlplane ntp servers and ptp devices", func(t *testing.T) {
		reconcilerWithTimeSync := reconciler
		reconcilerWithTimeSync.DockyardsConfig = dyconfig.NewFakeConfigManager(map[dyconfig.Key]string{
			KeyNtpServers: "193.41.26.2,time.cloudflare.com",
			KeyPtpDevices: "eth0,ens1f0",
		})

		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		patch := client.MergeFrom(owner.DeepCopy())

		owner.Status.APIEndpoint = dockyardsv1.ClusterAPIEndpoint{
			Host: "localhost",
			Port: 6443,
		}

		err = c.Status().Patch(ctx, &owner, patch)
		if err != nil {
			t.Fatal(err)
		}

		cluster := clusterv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				Name:      owner.Name,
				Namespace: owner.Namespace,
			},
		}

		err = c.Create(ctx, &cluster)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = reconcilerWithTimeSync.reconcileTalosControlPlane(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		var actual controlplanev1.TalosControlPlane
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		configPatch, err := yaml.Marshal(talospatchv1.Config{
			Version: talospatchv1.ConfigVersion,
			Cluster: talospatchv1.ClusterConfig{
				APIServer: talospatchv1.APIServerConfig{
					CertSANs: []string{owner.Status.APIEndpoint.Host},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		timeSyncPatch, err := yaml.Marshal(talospatchv1.TimeSyncConfig{
			Meta: talospatchv1.Meta{
				APIVersion: talospatchv1.TimeSyncConfigAPIVersion,
				Kind:       talospatchv1.TimeSyncConfigKind,
			},
			NTP: talospatchv1.NTPConfig{
				Servers: []string{"193.41.26.2", "time.cloudflare.com"},
			},
			PTP: talospatchv1.PTPConfig{
				Devices: []string{"eth0", "ens1f0"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		expected := controlplanev1.TalosControlPlane{
			ObjectMeta: actual.ObjectMeta,
			Spec: controlplanev1.TalosControlPlaneSpec{
				ControlPlaneConfig: controlplanev1.ControlPlaneConfig{
					ControlPlaneConfig: bootstrapv1.TalosConfigSpec{
						GenerateType: "controlplane",
						StrategicPatches: []string{
							string(timeSyncPatch),
							string(configPatch),
						},
						TalosVersion: "v1.12",
					},
				},
				MachineTemplate: controlplanev1.TalosControlPlaneMachineTemplate{
					Spec: controlplanev1.TalosControlPlaneMachineTemplateSpec{
						InfrastructureRef: clusterv1.ContractVersionedObjectReference{
							APIGroup: providerv1.GroupVersion.Group,
							Kind:     "KubevirtMachineTemplate",
							Name:     nodePool.Name,
						},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})
}

func TestDockyardsNodePoolReconciler_ReconcileTalosConfigTemplate(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("no kubebuilder assets configured")
	}

	env := envtest.Environment{
		CRDs: mockcrds.CRDs,
	}

	textHandler := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError})
	slogr := logr.FromSlogHandler(textHandler)

	ctrl.SetLogger(slogr)

	ctx := t.Context()

	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		err := env.Stop()
		if err != nil {
			panic(err)
		}
	})

	scheme := runtime.NewScheme()

	_ = clusterv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = dockyardsv1.AddToScheme(scheme)
	_ = bootstrapv1.AddToScheme(scheme)

	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}

	namespace := corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "test-",
		},
	}

	err = c.Create(ctx, &namespace)
	if err != nil {
		t.Fatal(err)
	}

	mgr, err := manager.New(cfg, manager.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}})
	if err != nil {
		t.Fatal(err)
	}

	go func() {
		err := mgr.Start(ctx)
		if err != nil {
			panic(err)
		}
	}()

	reconciler := DockyardsNodePoolReconciler{
		Client:          mgr.GetClient(),
		DockyardsConfig: dyconfig.NewFakeConfigManager(map[dyconfig.Key]string{}),
	}

	t.Run("test config template empty owner", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, _, err = reconciler.reconcileTalosConfigTemplate(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		var actual bootstrapv1.TalosConfigTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		expected := bootstrapv1.TalosConfigTemplate{
			ObjectMeta: actual.ObjectMeta,
			Spec: bootstrapv1.TalosConfigTemplateSpec{
				Template: bootstrapv1.TalosConfigTemplateResource{
					Spec: bootstrapv1.TalosConfigSpec{
						GenerateType: "worker",
						TalosVersion: "v1.12",
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})

	t.Run("test config template uses configured default talos version", func(t *testing.T) {
		reconcilerWithVersionDefault := reconciler
		reconcilerWithVersionDefault.TalosVersionDefault = "1.13.2"

		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, talosConfigTemplateName, err := reconcilerWithVersionDefault.reconcileTalosConfigTemplate(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		if got, want := talosConfigTemplateName, nodePool.Name; got != want {
			t.Fatalf("unexpected template name: got %q, want %q", got, want)
		}

		var actual bootstrapv1.TalosConfigTemplate
		err = c.Get(ctx, client.ObjectKey{Namespace: nodePool.Namespace, Name: talosConfigTemplateName}, &actual)
		if err != nil {
			t.Fatal(err)
		}

		if got, want := actual.Spec.Template.Spec.TalosVersion, "v1.13.2"; got != want {
			t.Fatalf("unexpected TalosVersion: got %q, want %q", got, want)
		}
	})

	t.Run("test config template cluster annotations override version and installer image", func(t *testing.T) {
		reconcilerWithVersionDefault := reconciler
		reconcilerWithVersionDefault.TalosVersionDefault = "v1.12.9"

		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		setClusterTalosVersionOverride(ctx, t, c, &owner, "1.13.4")
		setClusterAnnotation(ctx, t, c, &owner, AnnotationUpgradeInstallerImage, "factory.talos.dev/metal-installer/abc123:v1.13.0")

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, talosConfigTemplateName, err := reconcilerWithVersionDefault.reconcileTalosConfigTemplate(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		var actual bootstrapv1.TalosConfigTemplate
		err = c.Get(ctx, client.ObjectKey{Namespace: nodePool.Namespace, Name: talosConfigTemplateName}, &actual)
		if err != nil {
			t.Fatal(err)
		}

		if got, want := actual.Spec.Template.Spec.TalosVersion, "v1.13.4"; got != want {
			t.Fatalf("unexpected TalosVersion: got %q, want %q", got, want)
		}
		if !strategicPatchesContainInstallerImage(actual.Spec.Template.Spec.StrategicPatches, "factory.talos.dev/metal-installer/abc123:v1.13.0") {
			t.Fatalf("expected TalosConfigTemplate strategic patches to include upgrade installer image, got %v", actual.Spec.Template.Spec.StrategicPatches)
		}
	})

	t.Run("test config template invalid cluster talos version returns error", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		setClusterTalosVersionOverride(ctx, t, c, &owner, "banana")

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, _, err = reconciler.reconcileTalosConfigTemplate(ctx, &nodePool, &owner)
		if err == nil {
			t.Fatal("expected reconcileTalosConfigTemplate to return an error")
		}
	})

	t.Run("test config template invalid talos version default returns error", func(t *testing.T) {
		reconcilerWithInvalidDefault := reconciler
		reconcilerWithInvalidDefault.TalosVersionDefault = "banana"

		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, _, err = reconcilerWithInvalidDefault.reconcileTalosConfigTemplate(ctx, &nodePool, &owner)
		if err == nil {
			t.Fatal("expected reconcileTalosConfigTemplate to return an error")
		}
	})

	t.Run("test config template annotation changes create new immutable revision", func(t *testing.T) {
		reconcilerWithVersionDefault := reconciler
		reconcilerWithVersionDefault.TalosVersionDefault = "v1.12"
		reconcilerWithVersionDefault.EnableInPlaceUpdates = true

		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		statusPatch := client.MergeFrom(owner.DeepCopy())
		owner.Status.APIEndpoint = dockyardsv1.ClusterAPIEndpoint{
			Host: "localhost",
			Port: 6443,
		}
		err = c.Status().Patch(ctx, &owner, statusPatch)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, initialTemplateName, err := reconcilerWithVersionDefault.reconcileTalosConfigTemplate(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		if got, want := initialTemplateName, nodePool.Name; got != want {
			t.Fatalf("unexpected initial template name: got %q, want %q", got, want)
		}

		_, err = reconcilerWithVersionDefault.reconcileMachineDeployment(ctx, &nodePool, &owner, initialTemplateName)
		if err != nil {
			t.Fatal(err)
		}

		_, secondTemplateName, err := reconcilerWithVersionDefault.reconcileTalosConfigTemplate(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		if got, want := secondTemplateName, initialTemplateName; got != want {
			t.Fatalf("template name changed without config changes: got %q, want %q", got, want)
		}

		setClusterAnnotation(ctx, t, c, &owner, AnnotationUpgradeInstallerImage, "ghcr.io/siderolabs/installer:v1.13.0")

		_, upgradedTemplateName, err := reconcilerWithVersionDefault.reconcileTalosConfigTemplate(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		if upgradedTemplateName == initialTemplateName {
			t.Fatalf("expected new template revision after Talos version change, got %q", upgradedTemplateName)
		}

		_, err = reconcilerWithVersionDefault.reconcileMachineDeployment(ctx, &nodePool, &owner, upgradedTemplateName)
		if err != nil {
			t.Fatal(err)
		}

		_, stabilizedTemplateName, err := reconcilerWithVersionDefault.reconcileTalosConfigTemplate(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		if got, want := stabilizedTemplateName, upgradedTemplateName; got != want {
			t.Fatalf("unexpected stabilized template name: got %q, want %q", got, want)
		}

		var machineDeployment clusterv1.MachineDeployment
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &machineDeployment)
		if err != nil {
			t.Fatal(err)
		}

		if got, want := machineDeployment.Spec.Template.Spec.Bootstrap.ConfigRef.Name, upgradedTemplateName; got != want {
			t.Fatalf("unexpected MachineDeployment bootstrap ref: got %q, want %q", got, want)
		}

		var upgradedTemplate bootstrapv1.TalosConfigTemplate
		err = c.Get(ctx, client.ObjectKey{Namespace: nodePool.Namespace, Name: upgradedTemplateName}, &upgradedTemplate)
		if err != nil {
			t.Fatal(err)
		}

		if got, want := upgradedTemplate.Spec.Template.Spec.TalosVersion, "v1.12"; got != want {
			t.Fatalf("unexpected upgraded template TalosVersion: got %q, want %q", got, want)
		}
		if !strategicPatchesContainInstallerImage(upgradedTemplate.Spec.Template.Spec.StrategicPatches, "ghcr.io/siderolabs/installer:v1.13.0") {
			t.Fatalf("expected upgraded template to include installer image annotation, got %v", upgradedTemplate.Spec.Template.Spec.StrategicPatches)
		}
	})

	t.Run("test config template node labels", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
			Spec: dockyardsv1.NodePoolSpec{
				NodeLabels: map[string]string{"node-role.kubernetes.io/worker": ""},
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, _, err = reconciler.reconcileTalosConfigTemplate(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		var actual bootstrapv1.TalosConfigTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		labelsPatch, err := yaml.Marshal(talospatchv1.Config{
			Version: talospatchv1.ConfigVersion,
			Machine: talospatchv1.MachineConfig{
				NodeLabels: map[string]string{"node-role.kubernetes.io/worker": ""},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		expected := bootstrapv1.TalosConfigTemplate{
			ObjectMeta: actual.ObjectMeta,
			Spec: bootstrapv1.TalosConfigTemplateSpec{
				Template: bootstrapv1.TalosConfigTemplateResource{
					Spec: bootstrapv1.TalosConfigSpec{
						GenerateType:     "worker",
						TalosVersion:     "v1.12",
						StrategicPatches: []string{string(labelsPatch)},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})

	t.Run("test config template node taints", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
			Spec: dockyardsv1.NodePoolSpec{
				NodeTaints: map[string]string{"node-role.kubernetes.io/worker": "hz:NoSchedule"},
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, _, err = reconciler.reconcileTalosConfigTemplate(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		var actual bootstrapv1.TalosConfigTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		taintsPatch, err := yaml.Marshal(talospatchv1.Config{
			Version: talospatchv1.ConfigVersion,
			Machine: talospatchv1.MachineConfig{
				NodeTaints: map[string]string{"node-role.kubernetes.io/worker": "hz:NoSchedule"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		expected := bootstrapv1.TalosConfigTemplate{
			ObjectMeta: actual.ObjectMeta,
			Spec: bootstrapv1.TalosConfigTemplateSpec{
				Template: bootstrapv1.TalosConfigTemplateResource{
					Spec: bootstrapv1.TalosConfigSpec{
						GenerateType:     "worker",
						TalosVersion:     "v1.12",
						StrategicPatches: []string{string(taintsPatch)},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})

	t.Run("test config template node taints with invalid effect returns error", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
			Spec: dockyardsv1.NodePoolSpec{
				NodeTaints: map[string]string{"node-role.kubernetes.io/worker": "hz:NeverSchedule"},
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, _, err = reconciler.reconcileTalosConfigTemplate(ctx, &nodePool, &owner)
		if err == nil {
			t.Fatal("expected reconcileTalosConfigTemplate to return an error")
		}
	})

	t.Run("test config template custom subnets", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test",
				Namespace:    namespace.Name,
			},
			Spec: dockyardsv1.ClusterSpec{
				PodSubnets: []string{
					"10.128.0.0/16",
				},
				ServiceSubnets: []string{
					"10.112.0.0/12",
				},
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, _, err = reconciler.reconcileTalosConfigTemplate(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		var actual bootstrapv1.TalosConfigTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		subnetsPatch, err := yaml.Marshal(talospatchv1.Config{
			Version: talospatchv1.ConfigVersion,
			Cluster: talospatchv1.ClusterConfig{
				Network: talospatchv1.ClusterNetworkConfig{
					PodSubnets:     owner.Spec.PodSubnets,
					ServiceSubnets: owner.Spec.ServiceSubnets,
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		expected := bootstrapv1.TalosConfigTemplate{
			ObjectMeta: actual.ObjectMeta,
			Spec: bootstrapv1.TalosConfigTemplateSpec{
				Template: bootstrapv1.TalosConfigTemplateResource{
					Spec: bootstrapv1.TalosConfigSpec{
						GenerateType:     "worker",
						TalosVersion:     "v1.12",
						StrategicPatches: []string{string(subnetsPatch)},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})

	t.Run("test config template proxy env vars", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		r := DockyardsNodePoolReconciler{
			Client: mgr.GetClient(),
			DockyardsConfig: dyconfig.NewFakeConfigManager(map[dyconfig.Key]string{
				KeyHTTPProxy:  "http://proxy.example.com:3128",
				KeyHTTPSProxy: "http://proxy.example.com:3128",
				KeyNoProxy:    "localhost,127.0.0.1,.cluster.local",
			}),
		}

		_, _, err = r.reconcileTalosConfigTemplate(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		var actual bootstrapv1.TalosConfigTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		envPatch, err := yaml.Marshal(talospatchv1.Config{
			Version: "v1alpha1",
			Machine: talospatchv1.MachineConfig{
				Env: talospatchv1.Env{
					"http_proxy":  "http://proxy.example.com:3128",
					"https_proxy": "http://proxy.example.com:3128",
					"no_proxy":    "localhost,127.0.0.1,.cluster.local",
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		expected := bootstrapv1.TalosConfigTemplate{
			ObjectMeta: actual.ObjectMeta,
			Spec: bootstrapv1.TalosConfigTemplateSpec{
				Template: bootstrapv1.TalosConfigTemplateResource{
					Spec: bootstrapv1.TalosConfigSpec{
						GenerateType:     "worker",
						TalosVersion:     "v1.12",
						StrategicPatches: []string{string(envPatch)},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})

	t.Run("test config template ntp servers", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		r := DockyardsNodePoolReconciler{
			Client: mgr.GetClient(),
			DockyardsConfig: dyconfig.NewFakeConfigManager(map[dyconfig.Key]string{
				KeyNtpServers: "193.41.26.2,time.cloudflare.com",
			}),
		}

		_, _, err = r.reconcileTalosConfigTemplate(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		var actual bootstrapv1.TalosConfigTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		ntpPatch, err := yaml.Marshal(talospatchv1.TimeSyncConfig{
			Meta: talospatchv1.Meta{
				APIVersion: talospatchv1.TimeSyncConfigAPIVersion,
				Kind:       talospatchv1.TimeSyncConfigKind,
			},
			NTP: talospatchv1.NTPConfig{
				Servers: []string{"193.41.26.2", "time.cloudflare.com"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		expected := bootstrapv1.TalosConfigTemplate{
			ObjectMeta: actual.ObjectMeta,
			Spec: bootstrapv1.TalosConfigTemplateSpec{
				Template: bootstrapv1.TalosConfigTemplateResource{
					Spec: bootstrapv1.TalosConfigSpec{
						GenerateType: "worker",
						TalosVersion: "v1.12",
						StrategicPatches: []string{
							string(ntpPatch),
						},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})

	t.Run("test config template ptp devices", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		r := DockyardsNodePoolReconciler{
			Client: mgr.GetClient(),
			DockyardsConfig: dyconfig.NewFakeConfigManager(map[dyconfig.Key]string{
				KeyPtpDevices: " eth0, ens1f0, eth0,",
			}),
		}

		_, _, err = r.reconcileTalosConfigTemplate(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		var actual bootstrapv1.TalosConfigTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		ptpPatch, err := yaml.Marshal(talospatchv1.TimeSyncConfig{
			Meta: talospatchv1.Meta{
				APIVersion: talospatchv1.TimeSyncConfigAPIVersion,
				Kind:       talospatchv1.TimeSyncConfigKind,
			},
			PTP: talospatchv1.PTPConfig{
				Devices: []string{"eth0", "ens1f0"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		expected := bootstrapv1.TalosConfigTemplate{
			ObjectMeta: actual.ObjectMeta,
			Spec: bootstrapv1.TalosConfigTemplateSpec{
				Template: bootstrapv1.TalosConfigTemplateResource{
					Spec: bootstrapv1.TalosConfigSpec{
						GenerateType: "worker",
						TalosVersion: "v1.12",
						StrategicPatches: []string{
							string(ptpPatch),
						},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})

	t.Run("test setting discovery service applies discovery service patch", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		r := DockyardsNodePoolReconciler{
			Client:                               mgr.GetClient(),
			TalosClusterDiscoveryServiceEndpoint: "https://dockyards-talos-discovery.dockyards-system.svc.cluster.local",
			DockyardsConfig:                      dyconfig.NewFakeConfigManager(nil),
		}

		_, _, err = r.reconcileTalosConfigTemplate(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		var actual bootstrapv1.TalosConfigTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		patch, err := yaml.Marshal(talospatchv1.Config{
			Version: talospatchv1.ConfigVersion,
			Cluster: talospatchv1.ClusterConfig{
				Discovery: talospatchv1.ClusterDiscoveryConfig{
					Registries: talospatchv1.DiscoveryRegistriesConfig{
						Service: talospatchv1.RegistryServiceConfig{
							Endpoint: r.TalosClusterDiscoveryServiceEndpoint,
						},
					},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		expected := bootstrapv1.TalosConfigTemplate{
			ObjectMeta: actual.ObjectMeta,
			Spec: bootstrapv1.TalosConfigTemplateSpec{
				Template: bootstrapv1.TalosConfigTemplateResource{
					Spec: bootstrapv1.TalosConfigSpec{
						GenerateType: "worker",
						TalosVersion: "v1.12",
						StrategicPatches: []string{
							string(patch),
						},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})

	t.Run("test setting discovery service to 0 adds disabled discovery service patch", func(t *testing.T) {
		owner := dockyardsv1.Cluster{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test",
				Namespace:    namespace.Name,
			},
		}

		err := c.Create(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: owner.Name + "-test-",
				Namespace:    owner.Namespace,
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		r := DockyardsNodePoolReconciler{
			Client:                               mgr.GetClient(),
			TalosClusterDiscoveryServiceEndpoint: "0",
			DockyardsConfig:                      dyconfig.NewFakeConfigManager(nil),
		}

		_, _, err = r.reconcileTalosConfigTemplate(ctx, &nodePool, &owner)
		if err != nil {
			t.Fatal(err)
		}

		var actual bootstrapv1.TalosConfigTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		patch, err := yaml.Marshal(talospatchv1.Config{
			Version: talospatchv1.ConfigVersion,
			Cluster: talospatchv1.ClusterConfig{
				Discovery: talospatchv1.ClusterDiscoveryConfig{
					Registries: talospatchv1.DiscoveryRegistriesConfig{
						Service: talospatchv1.RegistryServiceConfig{
							Disabled: ptr.To(true),
						},
					},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		expected := bootstrapv1.TalosConfigTemplate{
			ObjectMeta: actual.ObjectMeta,
			Spec: bootstrapv1.TalosConfigTemplateSpec{
				Template: bootstrapv1.TalosConfigTemplateResource{
					Spec: bootstrapv1.TalosConfigSpec{
						GenerateType: "worker",
						TalosVersion: "v1.12",
						StrategicPatches: []string{
							string(patch),
						},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})
}

func TestDockyardsNodePoolReconciler_ReconcileMachineTemplateMultus(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("no kubebuilder assets configured")
	}

	env := envtest.Environment{
		CRDs: append(mockcrds.CRDs, mockcrds.MultusCRDs...),
	}

	textHandler := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelError})
	slogr := logr.FromSlogHandler(textHandler)

	ctrl.SetLogger(slogr)

	ctx := t.Context()

	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		err := env.Stop()
		if err != nil {
			panic(err)
		}
	})

	scheme := runtime.NewScheme()

	_ = cdiv1.AddToScheme(scheme)
	_ = clusterv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = dockyardsv1.AddToScheme(scheme)
	_ = networkv1.AddToScheme(scheme)
	_ = providerv1.AddToScheme(scheme)

	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}

	systemNamespace := corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "system-",
		},
	}

	err = c.Create(ctx, &systemNamespace)
	if err != nil {
		t.Fatal(err)
	}

	release := dockyardsv1.Release{
		ObjectMeta: metav1.ObjectMeta{
			Annotations: map[string]string{
				dockyardsv1.AnnotationDefaultRelease: "true",
			},
			GenerateName: "talos-",
			Namespace:    systemNamespace.Name,
		},
		Spec: dockyardsv1.ReleaseSpec{
			Type: dockyardsv1.ReleaseTypeTalosInstaller,
		},
	}

	err = c.Create(ctx, &release)
	if err != nil {
		t.Fatal(err)
	}

	dataSource := cdiv1.DataSource{
		ObjectMeta: metav1.ObjectMeta{
			Name:      release.Name,
			Namespace: release.Namespace,
		},
		Spec: cdiv1.DataSourceSpec{
			Source: cdiv1.DataSourceSource{
				PVC: &cdiv1.DataVolumeSourcePVC{
					Name:      release.Name,
					Namespace: release.Namespace,
				},
			},
		},
	}

	err = c.Create(ctx, &dataSource)
	if err != nil {
		t.Fatal(err)
	}

	reconciler := DockyardsNodePoolReconciler{
		Client:                     c,
		EnableMultus:               true,
		NetworkInterfaceMultiQueue: true,
	}

	t.Run("test machine template namespace without network attachment definitions", func(t *testing.T) {
		namespace := corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "multus-",
			},
		}

		err := c.Create(ctx, &namespace)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "test-",
				Namespace:    namespace.Name,
			},
			Spec: dockyardsv1.NodePoolSpec{},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = reconciler.reconcileMachineTemplate(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		var actual providerv1.KubevirtMachineTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		expected := providerv1.KubevirtMachineTemplate{
			ObjectMeta: actual.ObjectMeta,
			Spec: providerv1.KubevirtMachineTemplateSpec{
				Template: providerv1.KubevirtMachineTemplateResource{
					Spec: providerv1.KubevirtMachineSpec{
						BootstrapCheckSpec: actual.Spec.Template.Spec.BootstrapCheckSpec,
						VirtualMachineTemplate: providerv1.VirtualMachineTemplateSpec{
							Spec: kubevirtv1.VirtualMachineSpec{
								DataVolumeTemplates: actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.DataVolumeTemplates,
								RunStrategy:         actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.RunStrategy,
								Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
									Spec: kubevirtv1.VirtualMachineInstanceSpec{
										Domain: kubevirtv1.DomainSpec{
											CPU: actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.Template.Spec.Domain.CPU,
											Devices: kubevirtv1.Devices{
												Disks: actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.Template.Spec.Domain.Devices.Disks,
												Interfaces: []kubevirtv1.Interface{
													{
														Name: "default",
														InterfaceBindingMethod: kubevirtv1.InterfaceBindingMethod{
															Bridge: &kubevirtv1.InterfaceBridge{},
														},
													},
												},
												NetworkInterfaceMultiQueue: ptr.To(true),
											},
											Memory: actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.Template.Spec.Domain.Memory,
										},
										EvictionStrategy: actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.Template.Spec.EvictionStrategy,
										Networks: []kubevirtv1.Network{
											{
												Name:          "default",
												NetworkSource: kubevirtv1.DefaultPodNetwork().NetworkSource,
											},
										},
										Volumes: actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.Template.Spec.Volumes,
									},
								},
							},
						},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})

	t.Run("test machine template namespace with network attachment definition", func(t *testing.T) {
		namespace := corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "multus-",
			},
		}

		err := c.Create(ctx, &namespace)
		if err != nil {
			t.Fatal(err)
		}

		networkAttachmentDefinition := networkv1.NetworkAttachmentDefinition{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "multus-",
				Namespace:    namespace.Name,
			},
			Spec: networkv1.NetworkAttachmentDefinitionSpec{
				Config: "{}",
			},
		}

		err = c.Create(ctx, &networkAttachmentDefinition)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "multus-",
				Namespace:    namespace.Name,
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = reconciler.reconcileMachineTemplate(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		var actual providerv1.KubevirtMachineTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		expected := providerv1.KubevirtMachineTemplate{
			ObjectMeta: actual.ObjectMeta,
			Spec: providerv1.KubevirtMachineTemplateSpec{
				Template: providerv1.KubevirtMachineTemplateResource{
					Spec: providerv1.KubevirtMachineSpec{
						BootstrapCheckSpec: actual.Spec.Template.Spec.BootstrapCheckSpec,
						VirtualMachineTemplate: providerv1.VirtualMachineTemplateSpec{
							Spec: kubevirtv1.VirtualMachineSpec{
								DataVolumeTemplates: actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.DataVolumeTemplates,
								RunStrategy:         actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.RunStrategy,
								Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
									Spec: kubevirtv1.VirtualMachineInstanceSpec{
										Domain: kubevirtv1.DomainSpec{
											CPU: actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.Template.Spec.Domain.CPU,
											Devices: kubevirtv1.Devices{
												Disks: actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.Template.Spec.Domain.Devices.Disks,
												Interfaces: []kubevirtv1.Interface{
													{
														Name: "default",
														InterfaceBindingMethod: kubevirtv1.InterfaceBindingMethod{
															Bridge: &kubevirtv1.InterfaceBridge{},
														},
													},
													{
														Name: networkAttachmentDefinition.Name,
														InterfaceBindingMethod: kubevirtv1.InterfaceBindingMethod{
															Bridge: &kubevirtv1.InterfaceBridge{},
														},
													},
												},
												NetworkInterfaceMultiQueue: ptr.To(true),
											},
											Memory: actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.Template.Spec.Domain.Memory,
										},
										EvictionStrategy: actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.Template.Spec.EvictionStrategy,
										Networks: []kubevirtv1.Network{
											{
												Name:          "default",
												NetworkSource: kubevirtv1.DefaultPodNetwork().NetworkSource,
											},
											{
												Name: networkAttachmentDefinition.Name,
												NetworkSource: kubevirtv1.NetworkSource{
													Multus: &kubevirtv1.MultusNetwork{
														NetworkName: networkAttachmentDefinition.Namespace + "/" + networkAttachmentDefinition.Name,
													},
												},
											},
										},
										Volumes: actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.Template.Spec.Volumes,
									},
								},
							},
						},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})

	t.Run("test machine template network attachment definition with default label", func(t *testing.T) {
		namespace := corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "multus-",
			},
		}

		err := c.Create(ctx, &namespace)
		if err != nil {
			t.Fatal(err)
		}

		networkAttachmentDefinition := networkv1.NetworkAttachmentDefinition{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "multus-",
				Namespace:    namespace.Name,
				Labels: map[string]string{
					LabelNetworkAsDefault: "true",
				},
			},
			Spec: networkv1.NetworkAttachmentDefinitionSpec{
				Config: "{}",
			},
		}

		err = c.Create(ctx, &networkAttachmentDefinition)
		if err != nil {
			t.Fatal(err)
		}

		nodePool := dockyardsv1.NodePool{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: "multus-",
				Namespace:    namespace.Name,
			},
		}

		err = c.Create(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		_, err = reconciler.reconcileMachineTemplate(ctx, &nodePool)
		if err != nil {
			t.Fatal(err)
		}

		var actual providerv1.KubevirtMachineTemplate
		err = c.Get(ctx, client.ObjectKeyFromObject(&nodePool), &actual)
		if err != nil {
			t.Fatal(err)
		}

		expected := providerv1.KubevirtMachineTemplate{
			ObjectMeta: actual.ObjectMeta,
			Spec: providerv1.KubevirtMachineTemplateSpec{
				Template: providerv1.KubevirtMachineTemplateResource{
					Spec: providerv1.KubevirtMachineSpec{
						BootstrapCheckSpec: actual.Spec.Template.Spec.BootstrapCheckSpec,
						VirtualMachineTemplate: providerv1.VirtualMachineTemplateSpec{
							Spec: kubevirtv1.VirtualMachineSpec{
								DataVolumeTemplates: actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.DataVolumeTemplates,
								RunStrategy:         actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.RunStrategy,
								Template: &kubevirtv1.VirtualMachineInstanceTemplateSpec{
									Spec: kubevirtv1.VirtualMachineInstanceSpec{
										Domain: kubevirtv1.DomainSpec{
											CPU: actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.Template.Spec.Domain.CPU,
											Devices: kubevirtv1.Devices{
												Disks: actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.Template.Spec.Domain.Devices.Disks,
												Interfaces: []kubevirtv1.Interface{
													{
														Name: networkAttachmentDefinition.Name,
														InterfaceBindingMethod: kubevirtv1.InterfaceBindingMethod{
															Bridge: &kubevirtv1.InterfaceBridge{},
														},
													},
												},
												NetworkInterfaceMultiQueue: ptr.To(true),
											},
											Memory: actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.Template.Spec.Domain.Memory,
										},
										EvictionStrategy: actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.Template.Spec.EvictionStrategy,
										Networks: []kubevirtv1.Network{
											{
												Name: networkAttachmentDefinition.Name,
												NetworkSource: kubevirtv1.NetworkSource{
													Multus: &kubevirtv1.MultusNetwork{
														Default:     true,
														NetworkName: networkAttachmentDefinition.Namespace + "/" + networkAttachmentDefinition.Name,
													},
												},
											},
										},
										Volumes: actual.Spec.Template.Spec.VirtualMachineTemplate.Spec.Template.Spec.Volumes,
									},
								},
							},
						},
					},
				},
			},
		}

		if !cmp.Equal(actual, expected) {
			t.Errorf("diff: %s", cmp.Diff(expected, actual))
			showYamlExpectedAndActual(t, expected.Spec, actual.Spec)
		}
	})
}

func setClusterTalosVersionOverride(ctx context.Context, t *testing.T, c client.Client, owner *dockyardsv1.Cluster, value string) {
	t.Helper()
	setClusterAnnotation(ctx, t, c, owner, AnnotationTalosVersion, value)
}

func setClusterAnnotation(ctx context.Context, t *testing.T, c client.Client, owner *dockyardsv1.Cluster, key, value string) {
	t.Helper()

	var current dockyardsv1.Cluster
	err := c.Get(ctx, client.ObjectKeyFromObject(owner), &current)
	if err != nil {
		t.Fatal(err)
	}

	patch := client.MergeFrom(current.DeepCopy())
	if current.Annotations == nil {
		current.Annotations = map[string]string{}
	}
	current.Annotations[key] = value

	err = c.Patch(ctx, &current, patch)
	if err != nil {
		t.Fatal(err)
	}

	*owner = current
}

func strategicPatchesContainInstallerImage(patches []string, image string) bool {
	for _, patch := range patches {
		var document map[string]any
		if err := yaml.Unmarshal([]byte(patch), &document); err != nil {
			continue
		}

		machine, ok := document["machine"].(map[string]any)
		if !ok {
			continue
		}

		install, ok := machine["install"].(map[string]any)
		if !ok {
			continue
		}

		if install["image"] == image {
			return true
		}
	}

	return false
}

func showYamlExpectedAndActual(t *testing.T, expected any, actual any) {
	expectedBytes, err := yaml.Marshal(expected)
	if err != nil {
		return
	}
	actualBytes, err := yaml.Marshal(actual)
	if err != nil {
		return
	}

	t.Errorf("Expected:\n%s\n", string(expectedBytes))
	t.Errorf("Actual:\n%s\n", string(actualBytes))
}

// TestSetMachineDeploymentRolloutStrategyOnlyWhenRelevant checks the rollout
// budget is only touched for in-place updates. Without them it is left alone,
// except to undo the budget they set.
func TestSetMachineDeploymentRolloutStrategyOnlyWhenRelevant(t *testing.T) {
	t.Parallel()

	strategy := func(maxSurge, maxUnavailable int32) clusterv1.MachineDeploymentRolloutStrategy {
		return clusterv1.MachineDeploymentRolloutStrategy{
			Type: clusterv1.RollingUpdateMachineDeploymentStrategyType,
			RollingUpdate: clusterv1.MachineDeploymentRolloutStrategyRollingUpdate{
				MaxSurge:       ptr.To(intstr.FromInt32(maxSurge)),
				MaxUnavailable: ptr.To(intstr.FromInt32(maxUnavailable)),
			},
		}
	}

	tests := map[string]struct {
		enabled  bool
		current  clusterv1.MachineDeploymentRolloutStrategy
		expected clusterv1.MachineDeploymentRolloutStrategy
	}{
		"disabled leaves an unset strategy alone": {
			current:  clusterv1.MachineDeploymentRolloutStrategy{},
			expected: clusterv1.MachineDeploymentRolloutStrategy{},
		},
		"disabled leaves a custom budget alone": {
			current:  strategy(2, 1),
			expected: strategy(2, 1),
		},
		"disabled leaves a budget that only partly matches alone": {
			current:  strategy(0, 2),
			expected: strategy(0, 2),
		},
		"disabled undoes the in-place budget": {
			current:  strategy(0, 1),
			expected: strategy(1, 0),
		},
		"enabled sets the in-place budget on an unset strategy": {
			enabled:  true,
			current:  clusterv1.MachineDeploymentRolloutStrategy{},
			expected: strategy(0, 1),
		},
		"enabled replaces a custom budget": {
			enabled:  true,
			current:  strategy(2, 1),
			expected: strategy(0, 1),
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			machineDeployment := &clusterv1.MachineDeployment{}
			machineDeployment.Spec.Rollout.Strategy = tc.current

			setMachineDeploymentRolloutStrategy(machineDeployment, tc.enabled)

			if diff := cmp.Diff(tc.expected, machineDeployment.Spec.Rollout.Strategy); diff != "" {
				t.Fatalf("unexpected strategy (-want +got):\n%s", diff)
			}
		})
	}
}
