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
	"encoding/json"
	"reflect"
	"testing"

	bootstrapv1alpha3 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1alpha3"
	bootstrapv1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1beta1"
	controlplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1beta1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	runtimehooksv1 "sigs.k8s.io/cluster-api/api/runtime/hooks/v1alpha1"
	runtimev1 "sigs.k8s.io/cluster-api/api/runtime/v1beta2"
	runtimecatalog "sigs.k8s.io/cluster-api/exp/runtime/catalog"
)

// These tests pin the names and conventions the external IP repair shares with
// Cluster API, CABPT (the bootstrap provider) and CACPPT (the control plane
// provider), against the versions pinned in go.mod. They fail when a dependency
// bump changes something we depend on, instead of the repair silently going
// quiet during an in-place update.
//
// Constants that the providers export are compared directly. A few values are
// unexported in the providers and can only be documented here; those are listed
// at the end of this file.

// TestContractCAPIRuntimeHooks pins the markers Cluster API uses to say a Machine
// is being updated in place. CACPPT sets UpdateMachine pending on the Machine
// with these same exported values.
func TestContractCAPIRuntimeHooks(t *testing.T) {
	t.Parallel()

	if pendingHooksAnnotation != runtimev1.PendingHooksAnnotation {
		t.Errorf("pending hooks annotation: ours %q, Cluster API %q", pendingHooksAnnotation, runtimev1.PendingHooksAnnotation)
	}

	if hookName := runtimecatalog.HookName(runtimehooksv1.UpdateMachine); updateMachineHookName != hookName {
		t.Errorf("UpdateMachine hook name: ours %q, Cluster API %q", updateMachineHookName, hookName)
	}

	if clusterv1.UpdateInProgressAnnotation == "" {
		t.Error("Cluster API no longer exports UpdateInProgressAnnotation")
	}
}

// TestContractCABPTConfigHashAnnotation pins the annotation CABPT stamps on a
// bootstrap data Secret it regenerates. We include it in our applied config hash
// so that a regeneration is noticed.
func TestContractCABPTConfigHashAnnotation(t *testing.T) {
	t.Parallel()

	if talosInPlaceConfigHashAnnotation != bootstrapv1.InPlaceConfigHashAnnotation {
		t.Errorf("config hash annotation: ours %q, CABPT %q", talosInPlaceConfigHashAnnotation, bootstrapv1.InPlaceConfigHashAnnotation)
	}
}

// TestContractUpdateInProgressDetection checks hasCAPIUpdateInProgress against the
// shapes the providers actually write. CACPPT stamps UpdateInProgressAnnotation on
// the Machine, InfraMachine and TalosConfig, and marks the UpdateMachine hook
// pending on the Machine, as an entry in a comma separated list.
func TestContractUpdateInProgressDetection(t *testing.T) {
	t.Parallel()

	updateMachine := runtimecatalog.HookName(runtimehooksv1.UpdateMachine)

	tests := map[string]struct {
		annotations map[string]string
		expected    bool
	}{
		"no annotations": {
			expected: false,
		},
		"update in progress": {
			annotations: map[string]string{clusterv1.UpdateInProgressAnnotation: ""},
			expected:    true,
		},
		"only UpdateMachine pending": {
			annotations: map[string]string{runtimev1.PendingHooksAnnotation: updateMachine},
			expected:    true,
		},
		"UpdateMachine pending among other hooks": {
			annotations: map[string]string{runtimev1.PendingHooksAnnotation: "AfterControlPlaneUpgrade," + updateMachine},
			expected:    true,
		},
		"other hooks pending": {
			annotations: map[string]string{runtimev1.PendingHooksAnnotation: "AfterControlPlaneUpgrade,AfterClusterUpgrade"},
			expected:    false,
		},
		"a hook that only starts with the name": {
			annotations: map[string]string{runtimev1.PendingHooksAnnotation: updateMachine + "Extra"},
			expected:    false,
		},
		"empty pending hooks": {
			annotations: map[string]string{runtimev1.PendingHooksAnnotation: ""},
			expected:    false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			object := &metav1.ObjectMeta{Annotations: tc.annotations}

			if actual := hasCAPIUpdateInProgress(object); actual != tc.expected {
				t.Fatalf("expected %t, got %t", tc.expected, actual)
			}

			// Whatever CABPT treats as an in-place update, we must as well, since
			// CABPT regenerates the bootstrap data in exactly that case.
			if bootstrapv1.IsInPlaceUpdate(object) && !hasCAPIUpdateInProgress(object) {
				t.Fatal("CABPT sees an in-place update that the repair does not")
			}
		})
	}

	t.Run("either object is enough", func(t *testing.T) {
		t.Parallel()

		quiet := &clusterv1.Machine{}
		updating := &bootstrapv1.TalosConfig{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{clusterv1.UpdateInProgressAnnotation: ""}}}

		if !hasCAPIUpdateInProgress(quiet, updating) || !hasCAPIUpdateInProgress(updating, quiet) {
			t.Fatal("an update marked on either the Machine or the TalosConfig must be detected")
		}

		if hasCAPIUpdateInProgress(quiet, nil, &clusterv1.Machine{}) {
			t.Fatal("expected no update without annotations")
		}
	})
}

// TestContractProviderTypes pins the API versions, groups and kinds we read and
// write the providers' objects in. We use v1beta1: every CABPT and CACPPT release
// from v0.9 to v0.13 serves it, while v0.13 no longer serves v1alpha3. The repair
// matches the bootstrap config reference and the control plane reference on
// these kinds.
func TestContractProviderTypes(t *testing.T) {
	t.Parallel()

	versions := []struct {
		description string
		actual      string
		expected    string
	}{
		{"CABPT", bootstrapv1.GroupVersion.String(), "bootstrap.cluster.x-k8s.io/v1beta1"},
		{"CACPPT", controlplanev1.GroupVersion.String(), "controlplane.cluster.x-k8s.io/v1beta1"},
	}

	for _, version := range versions {
		if version.actual != version.expected {
			t.Errorf("%s: expected API version %q, compiled against %q", version.description, version.expected, version.actual)
		}
	}

	kinds := []struct {
		description string
		actual      reflect.Type
		expected    string
	}{
		{"CABPT", reflect.TypeFor[bootstrapv1.TalosConfig](), "TalosConfig"},
		{"CABPT", reflect.TypeFor[bootstrapv1.TalosConfigTemplate](), "TalosConfigTemplate"},
		{"CACPPT", reflect.TypeFor[controlplanev1.TalosControlPlane](), "TalosControlPlane"},
	}

	for _, kind := range kinds {
		if kind.actual.Name() != kind.expected {
			t.Errorf("%s: expected kind %q, the type is named %q", kind.description, kind.expected, kind.actual.Name())
		}
	}
}

// TestContractWorkerTalosConfigTemplateNamesKept pins the names of worker
// TalosConfigTemplate revisions, which are a hash of the JSON of their spec.
// Revisions were created while we wrote the spec as v1alpha3, and a MachineDeployment
// refers to its revision by name: if the v1beta1 spec encoded differently, every
// worker MachineDeployment would get a new revision and roll its machines.
func TestContractWorkerTalosConfigTemplateNamesKept(t *testing.T) {
	t.Parallel()

	// Computed with the v1alpha3 TalosConfigSpec, before the move to v1beta1.
	const revisionNameBeforeV1beta1 = "worker-pool-talos-config-e430139ee772"

	patches := []string{"machine:\n  nodeLabels:\n    pool: worker\n"}

	name, err := workerTalosConfigTemplateRevisionName("worker-pool", bootstrapv1.TalosConfigSpec{
		GenerateType:     "worker",
		TalosVersion:     "v1.12",
		StrategicPatches: patches,
	})
	if err != nil {
		t.Fatal(err)
	}

	if name != revisionNameBeforeV1beta1 {
		t.Errorf("revision name changed: was %q, now %q", revisionNameBeforeV1beta1, name)
	}

	// Every field the two versions share encodes the same, set or not.
	value := apiextensionsv1.JSON{Raw: []byte(`{"key":"value"}`)}

	specs := map[string]struct {
		v1alpha3 bootstrapv1alpha3.TalosConfigSpec
		v1beta1  bootstrapv1.TalosConfigSpec
	}{
		"empty": {},
		"as we write it": {
			v1alpha3: bootstrapv1alpha3.TalosConfigSpec{GenerateType: "worker", TalosVersion: "v1.12", StrategicPatches: patches},
			v1beta1:  bootstrapv1.TalosConfigSpec{GenerateType: "worker", TalosVersion: "v1.12", StrategicPatches: patches},
		},
		"every shared field": {
			v1alpha3: bootstrapv1alpha3.TalosConfigSpec{
				TalosVersion:     "v1.12",
				GenerateType:     "worker",
				Data:             "data",
				ConfigPatches:    []bootstrapv1alpha3.ConfigPatches{{Op: "add", Path: "/machine/foo", Value: value}},
				StrategicPatches: patches,
				Hostname:         bootstrapv1alpha3.HostnameSpec{Source: bootstrapv1alpha3.HostnameSourceMachineName},
			},
			v1beta1: bootstrapv1.TalosConfigSpec{
				TalosVersion:     "v1.12",
				GenerateType:     "worker",
				Data:             "data",
				ConfigPatches:    []bootstrapv1.ConfigPatches{{Op: "add", Path: "/machine/foo", Value: value}},
				StrategicPatches: patches,
				Hostname:         bootstrapv1.HostnameSpec{Source: bootstrapv1.HostnameSourceMachineName},
			},
		},
	}

	for name, spec := range specs {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			before, err := json.Marshal(spec.v1alpha3)
			if err != nil {
				t.Fatal(err)
			}

			after, err := json.Marshal(spec.v1beta1)
			if err != nil {
				t.Fatal(err)
			}

			if string(before) != string(after) {
				t.Errorf("the spec encodes differently:\nv1alpha3 %s\nv1beta1  %s", before, after)
			}
		})
	}
}

// TestInPlaceAppliedConfigHashTracksBootstrapRegeneration checks that the hash we
// record on the IPAM claim changes whenever CABPT regenerates the bootstrap data
// or the claimed address changes, so a stale record is never mistaken for a
// current one.
func TestInPlaceAppliedConfigHashTracksBootstrapRegeneration(t *testing.T) {
	t.Parallel()

	base := inPlaceAppliedConfigHash("eth1", "10.71.22.164/27", "cabpt-hash", []byte("config"))

	if again := inPlaceAppliedConfigHash("eth1", "10.71.22.164/27", "cabpt-hash", []byte("config")); again != base {
		t.Fatal("the hash must be deterministic")
	}

	changes := map[string]string{
		"interface":          inPlaceAppliedConfigHash("eth2", "10.71.22.164/27", "cabpt-hash", []byte("config")),
		"address":            inPlaceAppliedConfigHash("eth1", "10.71.22.165/27", "cabpt-hash", []byte("config")),
		"CABPT config hash":  inPlaceAppliedConfigHash("eth1", "10.71.22.164/27", "regenerated", []byte("config")),
		"bootstrap data":     inPlaceAppliedConfigHash("eth1", "10.71.22.164/27", "cabpt-hash", []byte("other config")),
		"missing CABPT hash": inPlaceAppliedConfigHash("eth1", "10.71.22.164/27", "", []byte("config")),
	}

	for name, changed := range changes {
		if changed == base {
			t.Errorf("changing the %s must change the hash", name)
		}
	}

	// Fields are separated, so moving a boundary between them cannot collide.
	if inPlaceAppliedConfigHash("eth1", "a", "b", nil) == inPlaceAppliedConfigHash("eth1a", "", "b", nil) {
		t.Error("field boundaries must be part of the hash")
	}
}

// Values the providers use but do not export, so they cannot be compared. They
// are covered by the fixtures in this package instead, which name objects the
// way the providers do. Check these by hand when bumping CABPT or CACPPT:
//
//   - the bootstrap data Secret holds the machine configuration under the key
//     "value" (CABPT, controllers/secrets.go)
//   - the talosconfig Secret is named "<cluster>-talosconfig" and holds the
//     client configuration under the key "talosconfig" (CABPT, controllers/secrets.go;
//     CACPPT, controllers/configs.go)
