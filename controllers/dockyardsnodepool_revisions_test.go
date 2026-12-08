// Copyright 2026 Sudo Sweden AB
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
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/fluxcd/pkg/runtime/conditions"
	bootstrapv1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1alpha3"
	controlplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1alpha3"
	dyconfig "github.com/sudoswedenab/dockyards-backend/api/config"
	dockyardsv1 "github.com/sudoswedenab/dockyards-backend/api/v1alpha3"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	apiserverv1 "k8s.io/apiserver/pkg/apis/apiserver/v1beta1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// nodePoolFixture is a node pool, its cluster and a fake API server. It runs the
// reconcile steps directly, which is much faster than starting envtest.
type nodePoolFixture struct {
	reconciler *DockyardsNodePoolReconciler
	nodePool   *dockyardsv1.NodePool
	cluster    *dockyardsv1.Cluster
}

func newNodePoolFixture(t *testing.T) *nodePoolFixture {
	t.Helper()

	scheme := runtime.NewScheme()
	for _, addToScheme := range []func(*runtime.Scheme) error{
		corev1.AddToScheme,
		clusterv1.AddToScheme,
		bootstrapv1.AddToScheme,
		controlplanev1.AddToScheme,
		dockyardsv1.AddToScheme,
	} {
		if err := addToScheme(scheme); err != nil {
			t.Fatalf("add test API types: %v", err)
		}
	}

	nodePool := &dockyardsv1.NodePool{ObjectMeta: metav1.ObjectMeta{Name: "pool-a", Namespace: "testing", UID: "pool-uid"}}
	cluster := &dockyardsv1.Cluster{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-a", Namespace: "testing", Labels: map[string]string{dockyardsv1.LabelOrganizationName: "org-a"}},
		Status:     dockyardsv1.ClusterStatus{APIEndpoint: dockyardsv1.ClusterAPIEndpoint{Host: "localhost", Port: 6443}},
	}

	// A real API server stamps creationTimestamp on create, and the template
	// reconcile uses it to tell an existing object from a new one. The fake client
	// does not, so do it here.
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(nodePool, cluster).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if timestamp := obj.GetCreationTimestamp(); timestamp.IsZero() {
					obj.SetCreationTimestamp(metav1.Now())
				}

				return c.Create(ctx, obj, opts...)
			},
		}).
		Build()

	return &nodePoolFixture{
		reconciler: &DockyardsNodePoolReconciler{
			Client:          c,
			DockyardsConfig: dyconfig.NewFakeConfigManager(map[dyconfig.Key]string{}),
		},
		nodePool: nodePool,
		cluster:  cluster,
	}
}

func (f *nodePoolFixture) setClusterAnnotation(t *testing.T, key, value string) {
	t.Helper()

	if f.cluster.Annotations == nil {
		f.cluster.Annotations = map[string]string{}
	}

	if value == "" {
		delete(f.cluster.Annotations, key)
	} else {
		f.cluster.Annotations[key] = value
	}
}

// reconcileTemplate runs the worker template reconcile and returns the name of
// the template the MachineDeployment should now reference.
func (f *nodePoolFixture) reconcileTemplate(t *testing.T) (string, error) {
	t.Helper()

	_, name, err := f.reconciler.reconcileTalosConfigTemplate(t.Context(), f.nodePool, f.cluster)

	return name, err
}

// pointMachineDeployment makes the MachineDeployment reference the template, as
// reconcileMachineDeployment does after the template step.
func (f *nodePoolFixture) pointMachineDeployment(t *testing.T, templateName string) {
	t.Helper()

	machineDeployment := &clusterv1.MachineDeployment{ObjectMeta: metav1.ObjectMeta{Name: f.nodePool.Name, Namespace: f.nodePool.Namespace}}

	err := f.reconciler.Get(t.Context(), client.ObjectKeyFromObject(machineDeployment), machineDeployment)
	create := err != nil

	machineDeployment.Spec.Template.Spec.Bootstrap.ConfigRef = clusterv1.ContractVersionedObjectReference{
		APIGroup: bootstrapv1.GroupVersion.Group,
		Kind:     "TalosConfigTemplate",
		Name:     templateName,
	}

	if create {
		err = f.reconciler.Create(t.Context(), machineDeployment)
	} else {
		err = f.reconciler.Update(t.Context(), machineDeployment)
	}
	if err != nil {
		t.Fatalf("point MachineDeployment at %s: %v", templateName, err)
	}
}

func (f *nodePoolFixture) templates(t *testing.T) map[string]bootstrapv1.TalosConfigTemplate {
	t.Helper()

	var list bootstrapv1.TalosConfigTemplateList
	if err := f.reconciler.List(t.Context(), &list, client.InNamespace(f.nodePool.Namespace)); err != nil {
		t.Fatalf("list TalosConfigTemplates: %v", err)
	}

	templates := map[string]bootstrapv1.TalosConfigTemplate{}
	for _, template := range list.Items {
		templates[template.Name] = template
	}

	return templates
}

func (f *nodePoolFixture) desiredSpec(t *testing.T) bootstrapv1.TalosConfigSpec {
	t.Helper()

	spec, err := f.reconciler.desiredWorkerTalosConfigSpec(f.nodePool, f.cluster)
	if err != nil {
		t.Fatalf("desired worker spec: %v", err)
	}

	return spec
}

const testInstallerImage = "factory.talos.dev/metal-installer/abc123:v1.13.0"

// TestWorkerTalosConfigTemplateRevisions walks a node pool through spec changes.
// TalosConfigTemplates are immutable, so every change must produce a new
// revision for the MachineDeployment to move to, and repeating a step must not
// create anything new.
func TestWorkerTalosConfigTemplateRevisions(t *testing.T) {
	t.Parallel()

	f := newNodePoolFixture(t)
	f.reconciler.EnableInPlaceUpdates = true

	// The first reconcile creates the template named after the node pool.
	baseName, err := f.reconcileTemplate(t)
	if err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	if baseName != f.nodePool.Name {
		t.Fatalf("expected the first template to be named %q, got %q", f.nodePool.Name, baseName)
	}

	base, ok := f.templates(t)[baseName]
	if !ok {
		t.Fatal("expected the template to exist")
	}
	if len(base.OwnerReferences) != 1 || base.OwnerReferences[0].UID != f.nodePool.UID {
		t.Fatalf("expected the template to be owned by the node pool, got %v", base.OwnerReferences)
	}
	f.pointMachineDeployment(t, baseName)

	// Reconciling again changes nothing.
	again, err := f.reconcileTemplate(t)
	if err != nil || again != baseName || len(f.templates(t)) != 1 {
		t.Fatalf("expected an unchanged reconcile, got name=%q templates=%d err=%v", again, len(f.templates(t)), err)
	}

	// A spec change creates a revision and leaves the template in use untouched.
	f.setClusterAnnotation(t, AnnotationUpgradeInstallerImage, testInstallerImage)
	upgradedSpec := f.desiredSpec(t)

	revisionName, err := f.reconcileTemplate(t)
	if err != nil {
		t.Fatalf("reconcile after the spec change: %v", err)
	}
	if revisionName == baseName || !strings.HasPrefix(revisionName, f.nodePool.Name+"-talos-config-") {
		t.Fatalf("expected a new revision, got %q", revisionName)
	}

	templates := f.templates(t)
	if len(templates) != 2 {
		t.Fatalf("expected the original and one revision, got %d templates", len(templates))
	}
	if !strategicPatchesContainInstallerImage(templates[revisionName].Spec.Template.Spec.StrategicPatches, testInstallerImage) {
		t.Fatal("expected the revision to carry the installer image")
	}
	if strategicPatchesContainInstallerImage(templates[baseName].Spec.Template.Spec.StrategicPatches, testInstallerImage) {
		t.Fatal("the template in use must not be modified")
	}

	// The MachineDeployment has not moved yet, for example because updating it
	// failed. Retrying must find the revision and reuse it.
	retried, err := f.reconcileTemplate(t)
	if err != nil || retried != revisionName || len(f.templates(t)) != 2 {
		t.Fatalf("expected the retry to reuse %q, got name=%q templates=%d err=%v", revisionName, retried, len(f.templates(t)), err)
	}
	f.pointMachineDeployment(t, revisionName)

	// Going back creates one more revision, and going forward again reuses the
	// existing one.
	f.setClusterAnnotation(t, AnnotationUpgradeInstallerImage, "")
	backName, err := f.reconcileTemplate(t)
	if err != nil || backName == revisionName || len(f.templates(t)) != 3 {
		t.Fatalf("expected a revision for the original spec, got name=%q templates=%d err=%v", backName, len(f.templates(t)), err)
	}
	f.pointMachineDeployment(t, backName)

	f.setClusterAnnotation(t, AnnotationUpgradeInstallerImage, testInstallerImage)
	forwardName, err := f.reconcileTemplate(t)
	if err != nil || forwardName != revisionName || len(f.templates(t)) != 3 {
		t.Fatalf("expected the existing revision %q to be reused, got name=%q templates=%d err=%v", revisionName, forwardName, len(f.templates(t)), err)
	}

	// Every revision is named after its spec.
	wantName, err := workerTalosConfigTemplateRevisionName(f.nodePool.Name, upgradedSpec)
	if err != nil || wantName != revisionName {
		t.Fatalf("expected the revision name to follow the spec, got %q want %q err=%v", revisionName, wantName, err)
	}

	if !conditions.IsTrue(f.nodePool, TalosConfigTemplateReconciledCondition) {
		t.Fatalf("expected the condition to be True, got %v", f.nodePool.Status.Conditions)
	}
}

// TestWorkerTalosConfigTemplateRefusesToChangeARevision covers a revision that
// exists with a different spec than its name says. It must be reported, never
// modified, and the node pool must say so.
func TestWorkerTalosConfigTemplateRefusesToChangeARevision(t *testing.T) {
	t.Parallel()

	f := newNodePoolFixture(t)
	f.reconciler.EnableInPlaceUpdates = true

	baseName, err := f.reconcileTemplate(t)
	if err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	f.pointMachineDeployment(t, baseName)

	f.setClusterAnnotation(t, AnnotationUpgradeInstallerImage, testInstallerImage)
	desired := f.desiredSpec(t)

	revisionName, err := workerTalosConfigTemplateRevisionName(f.nodePool.Name, desired)
	if err != nil {
		t.Fatal(err)
	}

	tampered := &bootstrapv1.TalosConfigTemplate{ObjectMeta: metav1.ObjectMeta{Name: revisionName, Namespace: f.nodePool.Namespace}}
	tampered.Spec.Template.Spec = bootstrapv1.TalosConfigSpec{GenerateType: "worker", TalosVersion: "v1.0"}
	if err := f.reconciler.Create(t.Context(), tampered); err != nil {
		t.Fatal(err)
	}

	_, err = f.reconcileTemplate(t)
	if err == nil || !strings.Contains(err.Error(), "different immutable spec") {
		t.Fatalf("expected an immutable spec error, got %v", err)
	}

	condition := conditions.Get(f.nodePool, TalosConfigTemplateReconciledCondition)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != ErrorReconcilingReason || !strings.Contains(condition.Message, "different immutable spec") {
		t.Fatalf("expected the condition to report the error, got %+v", condition)
	}

	stored := f.templates(t)[revisionName]
	if stored.Spec.Template.Spec.TalosVersion != "v1.0" {
		t.Fatal("the existing revision must not be modified")
	}
}

// TestCurrentWorkerTalosConfigTemplateName checks which template the node pool
// starts from, and that anything that is not a Talos template is ignored.
func TestCurrentWorkerTalosConfigTemplateName(t *testing.T) {
	t.Parallel()

	reference := func(group, kind, name string) *clusterv1.MachineDeployment {
		machineDeployment := &clusterv1.MachineDeployment{ObjectMeta: metav1.ObjectMeta{Name: "pool-a", Namespace: "testing"}}
		machineDeployment.Spec.Template.Spec.Bootstrap.ConfigRef = clusterv1.ContractVersionedObjectReference{APIGroup: group, Kind: kind, Name: name}

		return machineDeployment
	}

	tests := map[string]struct {
		machineDeployment *clusterv1.MachineDeployment
		expected          string
	}{
		"no MachineDeployment yet": {
			expected: "pool-a",
		},
		"no bootstrap reference": {
			machineDeployment: &clusterv1.MachineDeployment{ObjectMeta: metav1.ObjectMeta{Name: "pool-a", Namespace: "testing"}},
			expected:          "pool-a",
		},
		"references a Talos template": {
			machineDeployment: reference(bootstrapv1.GroupVersion.Group, "TalosConfigTemplate", "pool-a-talos-config-abc"),
			expected:          "pool-a-talos-config-abc",
		},
		"references another API group": {
			machineDeployment: reference("bootstrap.example.com", "TalosConfigTemplate", "other"),
			expected:          "pool-a",
		},
		"references another kind": {
			machineDeployment: reference(bootstrapv1.GroupVersion.Group, "KubeadmConfigTemplate", "other"),
			expected:          "pool-a",
		},
		"references a blank name": {
			machineDeployment: reference(bootstrapv1.GroupVersion.Group, "TalosConfigTemplate", "  "),
			expected:          "pool-a",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newNodePoolFixture(t)
			if tc.machineDeployment != nil {
				if err := f.reconciler.Create(t.Context(), tc.machineDeployment); err != nil {
					t.Fatal(err)
				}
			}

			actual, err := f.reconciler.currentWorkerTalosConfigTemplateName(t.Context(), f.nodePool)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if actual != tc.expected {
				t.Fatalf("expected %q, got %q", tc.expected, actual)
			}
		})
	}
}

// TestReconcileTalosControlPlaneAuthenticationConfig checks the whole route from
// the cluster's authentication configuration to the control plane: the file, the
// API server flag that points at it and the volume that makes it visible to the
// API server. Marshalling is tested on its own, but a mistake here would leave
// the API server without its authentication configuration.
func TestReconcileTalosControlPlaneAuthenticationConfig(t *testing.T) {
	t.Parallel()

	f := newNodePoolFixture(t)

	prefix := "oidc:"
	f.cluster.Spec.AuthenticationConfig = &apiserverv1.AuthenticationConfiguration{
		JWT: []apiserverv1.JWTAuthenticator{{
			Issuer: apiserverv1.Issuer{URL: "https://issuer.example.test", Audiences: []string{"dockyards"}},
			ClaimMappings: apiserverv1.ClaimMappings{
				Username: apiserverv1.PrefixedClaimOrExpression{Claim: "email", Prefix: &prefix},
			},
		}},
	}

	if _, err := f.reconciler.reconcileTalosControlPlane(t.Context(), f.nodePool, f.cluster); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	var controlPlane controlplanev1.TalosControlPlane
	if err := f.reconciler.Get(t.Context(), client.ObjectKeyFromObject(f.nodePool), &controlPlane); err != nil {
		t.Fatalf("get TalosControlPlane: %v", err)
	}

	const path = "/var/manifests/authentication.yaml"

	var patch map[string]any
	for _, strategicPatch := range controlPlane.Spec.ControlPlaneConfig.ControlPlaneConfig.StrategicPatches {
		if !strings.Contains(strategicPatch, path) {
			continue
		}

		if err := yaml.Unmarshal([]byte(strategicPatch), &patch); err != nil {
			t.Fatalf("decode patch: %v", err)
		}
	}
	if patch == nil {
		t.Fatalf("no strategic patch mentions %s: %v", path, controlPlane.Spec.ControlPlaneConfig.ControlPlaneConfig.StrategicPatches)
	}

	machine, _ := patch["machine"].(map[string]any)
	files, _ := machine["files"].([]any)
	if len(files) != 1 {
		t.Fatalf("expected one file, got %v", machine["files"])
	}

	file, _ := files[0].(map[string]any)
	if file["path"] != path || file["op"] != "create" {
		t.Fatalf("unexpected file: %v", file)
	}

	content := map[string]any{}
	if err := yaml.Unmarshal([]byte(fmt.Sprint(file["content"])), &content); err != nil {
		t.Fatalf("the file content is not YAML: %v", err)
	}
	if content["apiVersion"] != "apiserver.config.k8s.io/v1" || content["kind"] != "AuthenticationConfiguration" {
		t.Fatalf("the file is not an AuthenticationConfiguration: %v", content)
	}
	if !strings.Contains(fmt.Sprint(content["jwt"]), "https://issuer.example.test") {
		t.Fatalf("the file lost the issuer: %v", content)
	}

	cluster, _ := patch["cluster"].(map[string]any)
	apiServer, _ := cluster["apiServer"].(map[string]any)

	if !strings.Contains(fmt.Sprint(apiServer["extraArgs"]), "authentication-config") || !strings.Contains(fmt.Sprint(apiServer["extraArgs"]), path) {
		t.Fatalf("expected the API server to be pointed at the file, got %v", apiServer["extraArgs"])
	}

	volumes, _ := apiServer["extraVolumes"].([]any)
	if len(volumes) != 1 {
		t.Fatalf("expected one extra volume, got %v", apiServer["extraVolumes"])
	}

	volume, _ := volumes[0].(map[string]any)
	if volume["hostPath"] != path || volume["mountPath"] != path || volume["readonly"] != true {
		t.Fatalf("expected a read-only mount of %s, got %v", path, volume)
	}
}

// TestReconcileTalosControlPlaneWithoutAuthenticationConfig is the counterpart:
// nothing about authentication is added unless it is configured.
func TestReconcileTalosControlPlaneWithoutAuthenticationConfig(t *testing.T) {
	t.Parallel()

	f := newNodePoolFixture(t)

	if _, err := f.reconciler.reconcileTalosControlPlane(t.Context(), f.nodePool, f.cluster); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	var controlPlane controlplanev1.TalosControlPlane
	if err := f.reconciler.Get(t.Context(), client.ObjectKeyFromObject(f.nodePool), &controlPlane); err != nil {
		t.Fatalf("get TalosControlPlane: %v", err)
	}

	for _, strategicPatch := range controlPlane.Spec.ControlPlaneConfig.ControlPlaneConfig.StrategicPatches {
		if strings.Contains(strategicPatch, "authentication") {
			t.Fatalf("unexpected authentication configuration: %s", strategicPatch)
		}
	}
}

// TestReconcileTalosControlPlaneRejectsInvalidInstallerImage covers the control
// plane side of the upgrade installer image annotation: an invalid value must
// stop the reconcile and be visible on the node pool, not be ignored.
func TestReconcileTalosControlPlaneRejectsInvalidInstallerImage(t *testing.T) {
	t.Parallel()

	f := newNodePoolFixture(t)
	f.setClusterAnnotation(t, AnnotationUpgradeInstallerImage, "factory.talos.dev/installer:latest")

	_, err := f.reconciler.reconcileTalosControlPlane(t.Context(), f.nodePool, f.cluster)
	if err == nil || !strings.Contains(err.Error(), AnnotationUpgradeInstallerImage) {
		t.Fatalf("expected an error naming the annotation, got %v", err)
	}

	condition := conditions.Get(f.nodePool, TalosControlPlaneReconciledCondition)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != ErrorReconcilingReason {
		t.Fatalf("expected the condition to be False, got %+v", condition)
	}

	var controlPlane controlplanev1.TalosControlPlane
	if err := f.reconciler.Get(t.Context(), client.ObjectKeyFromObject(f.nodePool), &controlPlane); err == nil {
		t.Fatal("no TalosControlPlane may be written for an invalid annotation")
	}
}

// TestWorkerTalosConfigTemplateWithoutInPlaceUpdates checks the worker template
// is handled exactly as it was before in-place updates: one template, named after
// the node pool, updated in place with no owner reference and no revisions.
func TestWorkerTalosConfigTemplateWithoutInPlaceUpdates(t *testing.T) {
	t.Parallel()

	f := newNodePoolFixture(t)

	name, err := f.reconcileTemplate(t)
	if err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	if name != f.nodePool.Name {
		t.Fatalf("expected the template to be named after the node pool, got %q", name)
	}

	templates := f.templates(t)
	if len(templates) != 1 {
		t.Fatalf("expected one template, got %d", len(templates))
	}

	template := templates[name]
	if len(template.OwnerReferences) != 0 {
		t.Fatalf("the template had no owner before in-place updates, got %v", template.OwnerReferences)
	}

	spec := template.Spec.Template.Spec
	if spec.GenerateType != "worker" || spec.TalosVersion != DefaultTalosVersion {
		t.Fatalf("unexpected template spec: generateType=%q talosVersion=%q", spec.GenerateType, spec.TalosVersion)
	}

	desired := f.desiredSpec(t)
	if !reflect.DeepEqual(spec.StrategicPatches, desired.StrategicPatches) {
		t.Fatal("expected the template to carry the strategic patches")
	}

	f.pointMachineDeployment(t, name)

	// A change to the configuration updates the template in place. It does not
	// create a revision, so the MachineDeployment is never moved and no rollout
	// starts.
	f.setClusterAnnotation(t, AnnotationUpgradeInstallerImage, testInstallerImage)

	again, err := f.reconcileTemplate(t)
	if err != nil || again != name {
		t.Fatalf("expected the same template after a change, got name=%q err=%v", again, err)
	}

	templates = f.templates(t)
	if len(templates) != 1 {
		t.Fatalf("expected a change to update the template and not create another, got %d templates", len(templates))
	}
	if !strategicPatchesContainInstallerImage(templates[name].Spec.Template.Spec.StrategicPatches, testInstallerImage) {
		t.Fatal("expected the existing template to be updated in place")
	}
}

// TestWorkerTalosConfigTemplateAfterTurningInPlaceUpdatesOff covers a node pool
// that moved to a revision while in-place updates were enabled. Turning them off
// must update the template the MachineDeployment uses, in place, and must not move
// the MachineDeployment: that would roll every worker because a flag changed.
func TestWorkerTalosConfigTemplateAfterTurningInPlaceUpdatesOff(t *testing.T) {
	t.Parallel()

	f := newNodePoolFixture(t)
	f.reconciler.EnableInPlaceUpdates = true

	baseName, err := f.reconcileTemplate(t)
	if err != nil {
		t.Fatal(err)
	}
	f.pointMachineDeployment(t, baseName)

	f.setClusterAnnotation(t, AnnotationUpgradeInstallerImage, testInstallerImage)

	revisionName, err := f.reconcileTemplate(t)
	if err != nil || revisionName == baseName {
		t.Fatalf("expected a revision, got name=%q err=%v", revisionName, err)
	}
	f.pointMachineDeployment(t, revisionName)

	// Turn the flag off and change the configuration again.
	f.reconciler.EnableInPlaceUpdates = false
	f.setClusterAnnotation(t, AnnotationUpgradeInstallerImage, "factory.talos.dev/metal-installer/abc123:v1.14.0")

	name, err := f.reconcileTemplate(t)
	if err != nil {
		t.Fatalf("reconcile after turning the flag off: %v", err)
	}
	if name != revisionName {
		t.Fatalf("expected the MachineDeployment to stay on %q, got %q", revisionName, name)
	}

	templates := f.templates(t)
	if len(templates) != 2 {
		t.Fatalf("expected no new template, got %d", len(templates))
	}
	if !strategicPatchesContainInstallerImage(templates[revisionName].Spec.Template.Spec.StrategicPatches, "factory.talos.dev/metal-installer/abc123:v1.14.0") {
		t.Fatal("expected the template in use to be updated in place")
	}
	if strategicPatchesContainInstallerImage(templates[baseName].Spec.Template.Spec.StrategicPatches, "factory.talos.dev/metal-installer/abc123:v1.14.0") {
		t.Fatal("the template that is not in use must not change")
	}

	// Turning the flag back on finds the template already matches.
	f.reconciler.EnableInPlaceUpdates = true

	back, err := f.reconcileTemplate(t)
	if err != nil || back != revisionName || len(f.templates(t)) != 2 {
		t.Fatalf("expected no new revision, got name=%q templates=%d err=%v", back, len(f.templates(t)), err)
	}
}
