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
	"strings"
	"testing"
	"time"

	bootstrapv1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1alpha3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// mutateObject loads obj, applies mutate and stores it again.
func mutateObject[T client.Object](t *testing.T, f *machineIPFixture, obj T, mutate func(T)) {
	t.Helper()

	if err := f.reconciler.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Fatalf("get %T: %v", obj, err)
	}

	mutate(obj)

	if err := f.reconciler.Update(t.Context(), obj); err != nil {
		t.Fatalf("update %T: %v", obj, err)
	}
}

func (f *machineIPFixture) bootstrapHasAddress(t *testing.T) bool {
	t.Helper()

	secret := &corev1.Secret{}
	if err := f.reconciler.Get(t.Context(), client.ObjectKeyFromObject(f.secret), secret); err != nil {
		t.Fatalf("get bootstrap Secret: %v", err)
	}

	return strings.Contains(string(secret.Data["value"]), "address: "+f.role.cidr())
}

// TestClusterAPIMachineReconcileGuardRails covers the states a machine passes through
// before, or instead of, a successful repair. None of them may reach the Talos
// API, and each must leave the claim and the requeue as documented.
func TestClusterAPIMachineReconcileGuardRails(t *testing.T) {
	t.Parallel()

	forEachMachineIPRole(t, testClusterAPIMachineReconcileGuardRails)
}

func testClusterAPIMachineReconcileGuardRails(t *testing.T, role machineIPRole) {
	t.Helper()

	tests := map[string]struct {
		mutate func(*testing.T, *machineIPFixture)

		expectedRequeue time.Duration
		expectedError   string
		expectedPhase   string
		expectedReason  string
		// expectedBootstrapAddress is checked when set.
		expectedBootstrapAddress *bool
	}{
		"first boot, the machine has no node yet": {
			// The common path for every new machine: the address goes into the
			// bootstrap data it will boot with, and the node is not contacted.
			mutate: func(t *testing.T, f *machineIPFixture) {
				mutateObject(t, f, f.machine, func(m *clusterv1.Machine) { m.Status.NodeRef = clusterv1.MachineNodeReference{} })
			},
			expectedPhase:            ipamClaimPhaseReady,
			expectedReason:           "BootstrapConfigurationReady",
			expectedBootstrapAddress: ptr.To(true),
		},
		"bootstrap config is not a TalosConfig": {
			mutate: func(t *testing.T, f *machineIPFixture) {
				mutateObject(t, f, f.machine, func(m *clusterv1.Machine) { m.Spec.Bootstrap.ConfigRef.Kind = "KubeadmConfig" })
			},
			expectedPhase:            ipamClaimPhaseReady,
			expectedReason:           "AddressAllocated",
			expectedBootstrapAddress: ptr.To(false),
		},
		"TalosConfig does not exist": {
			mutate: func(t *testing.T, f *machineIPFixture) {
				if err := f.reconciler.Delete(t.Context(), f.talosConfig); err != nil {
					t.Fatal(err)
				}
			},
			expectedRequeue:          5 * time.Second,
			expectedBootstrapAddress: ptr.To(false),
		},
		"TalosConfig has no bootstrap data yet": {
			mutate: func(t *testing.T, f *machineIPFixture) {
				mutateObject(t, f, f.talosConfig, func(c *bootstrapv1.TalosConfig) { c.Status.DataSecretName = nil })
			},
			expectedRequeue:          5 * time.Second,
			expectedPhase:            ipamClaimPhasePending,
			expectedReason:           "WaitingForBootstrapData",
			expectedBootstrapAddress: ptr.To(false),
		},
		"bootstrap Secret does not exist": {
			mutate: func(t *testing.T, f *machineIPFixture) {
				if err := f.reconciler.Delete(t.Context(), f.secret); err != nil {
					t.Fatal(err)
				}
			},
			expectedRequeue: 5 * time.Second,
		},
		"bootstrap Secret is empty": {
			mutate: func(t *testing.T, f *machineIPFixture) {
				mutateObject(t, f, f.secret, func(s *corev1.Secret) { s.Data = map[string][]byte{"value": {}} })
			},
			expectedRequeue:          5 * time.Second,
			expectedBootstrapAddress: ptr.To(false),
		},
		"bootstrap Secret changed while patching": {
			// CABPT writes this Secret too. Losing the race must requeue quickly
			// instead of failing or overwriting CABPT's data.
			mutate: func(t *testing.T, f *machineIPFixture) {
				base, ok := f.reconciler.Client.(client.WithWatch)
				if !ok {
					t.Fatalf("expected a client with watch, got %T", f.reconciler.Client)
				}

				f.reconciler.Client = interceptor.NewClient(base, interceptor.Funcs{
					Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
						if _, isSecret := obj.(*corev1.Secret); isSecret {
							return apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, obj.GetName(), nil)
						}

						return c.Patch(ctx, obj, patch, opts...)
					},
				})
			},
			expectedRequeue:          time.Second,
			expectedBootstrapAddress: ptr.To(false),
		},
		"running machine has no address to reach": {
			mutate: func(t *testing.T, f *machineIPFixture) {
				mutateObject(t, f, f.machine, func(m *clusterv1.Machine) { m.Status.Addresses = nil })
			},
			expectedRequeue:          externalIPRetryInterval,
			expectedPhase:            ipamClaimPhasePending,
			expectedReason:           "WaitingForMachineAddress",
			expectedBootstrapAddress: ptr.To(true),
		},
		"cluster talosconfig Secret does not exist": {
			mutate: func(t *testing.T, f *machineIPFixture) {
				if err := f.reconciler.Delete(t.Context(), f.credentials); err != nil {
					t.Fatal(err)
				}
			},
			expectedError:            "get talosconfig secret",
			expectedPhase:            ipamClaimPhaseFailed,
			expectedReason:           "ConfigurationApplyFailed",
			expectedBootstrapAddress: ptr.To(true),
		},
		"cluster talosconfig Secret is empty": {
			mutate: func(t *testing.T, f *machineIPFixture) {
				mutateObject(t, f, f.credentials, func(s *corev1.Secret) { s.Data = map[string][]byte{"talosconfig": {}} })
			},
			expectedError:            "has no talosconfig data",
			expectedPhase:            ipamClaimPhaseFailed,
			expectedReason:           "ConfigurationApplyFailed",
			expectedBootstrapAddress: ptr.To(true),
		},
		"cluster talosconfig is not a talosconfig": {
			// Goes through the production client's parser, and must not be retried
			// as if the node were temporarily unreachable.
			mutate: func(t *testing.T, f *machineIPFixture) {
				mutateObject(t, f, f.credentials, func(s *corev1.Secret) { s.Data = map[string][]byte{"talosconfig": []byte("not a talosconfig")} })
			},
			expectedError:            "parse talosconfig",
			expectedPhase:            ipamClaimPhaseFailed,
			expectedReason:           "ConfigurationApplyFailed",
			expectedBootstrapAddress: ptr.To(true),
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newMachineIPFixtureFor(t, role)
			tc.mutate(t, f)

			result, err := f.reconcile(t.Context(), t)
			if tc.expectedError == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.expectedError) {
				t.Fatalf("expected an error containing %q, got %v", tc.expectedError, err)
			}

			if result.RequeueAfter != tc.expectedRequeue {
				t.Fatalf("expected a requeue after %s, got %s", tc.expectedRequeue, result.RequeueAfter)
			}

			if applied := f.node.applied(); len(applied) != 0 {
				t.Fatalf("the node must not be configured, got %d applies", len(applied))
			}

			claim := f.storedClaim(t)
			if claim.Status.Phase != tc.expectedPhase || claim.Status.Reason != tc.expectedReason {
				t.Fatalf("expected claim %q/%q, got %q/%q: %s", tc.expectedPhase, tc.expectedReason, claim.Status.Phase, claim.Status.Reason, claim.Status.Message)
			}

			if claim.Status.AppliedConfigHash != "" {
				t.Fatalf("nothing was applied, but a hash was recorded: %q", claim.Status.AppliedConfigHash)
			}

			if tc.expectedBootstrapAddress != nil && f.bootstrapHasAddress(t) != *tc.expectedBootstrapAddress {
				t.Fatalf("expected the bootstrap data to contain the address: %t", *tc.expectedBootstrapAddress)
			}
		})
	}
}

// TestApplyInPlaceConfigurationLeavesDeletingMachineAlone covers a machine that
// starts deleting between the cached read and the live read: it must not be
// configured, and is looked at again later.
func TestApplyInPlaceConfigurationLeavesDeletingMachineAlone(t *testing.T) {
	t.Parallel()

	forEachMachineIPRole(t, testApplyInPlaceConfigurationLeavesDeletingMachineAlone)
}

func testApplyInPlaceConfigurationLeavesDeletingMachineAlone(t *testing.T, role machineIPRole) {
	t.Helper()

	f := newMachineIPFixtureFor(t, role)

	mutateObject(t, f, f.machine, func(m *clusterv1.Machine) { m.Finalizers = []string{"test.dockyards.io/finalizer"} })

	if err := f.reconciler.Delete(t.Context(), f.machine); err != nil {
		t.Fatalf("delete machine: %v", err)
	}

	result, err := f.reconciler.applyInPlaceConfiguration(
		t.Context(), f.machine, f.talosConfig, f.secret, f.claim, f.secret.Data["value"],
		fakeNodeInterface, role.cidr(), types.NamespacedName{Namespace: "default", Name: "cluster-a"},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if result.RequeueAfter != 10*time.Second {
		t.Fatalf("expected a requeue after 10s, got %s", result.RequeueAfter)
	}

	if applied := f.node.applied(); len(applied) != 0 {
		t.Fatalf("a deleting machine must not be configured, got %d applies", len(applied))
	}
}
