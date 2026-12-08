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
	"net/netip"
	"strings"
	"sync"
	"testing"

	bootstrapv1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1alpha3"
	dockyardskubevirtv1 "github.com/sudoswedenab/dockyards-kubevirt/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// writeCounter records every write the reconciler makes to the API server.
type writeCounter struct {
	mu     sync.Mutex
	writes map[string]int
}

func (w *writeCounter) record(verb string, obj client.Object) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.writes == nil {
		w.writes = map[string]int{}
	}

	w.writes[fmt.Sprintf("%s %T", verb, obj)]++
}

func (w *writeCounter) snapshot() map[string]int {
	w.mu.Lock()
	defer w.mu.Unlock()

	snapshot := map[string]int{}
	for key, count := range w.writes {
		snapshot[key] = count
	}

	return snapshot
}

func (w *writeCounter) reset() {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.writes = nil
}

// countWrites makes the fixture's reconciler count the writes it makes.
func (f *machineIPFixture) countWrites(t *testing.T) *writeCounter {
	t.Helper()

	base, ok := f.reconciler.Client.(client.WithWatch)
	if !ok {
		t.Fatalf("expected a client with watch, got %T", f.reconciler.Client)
	}

	counter := &writeCounter{}

	f.reconciler.Client = interceptor.NewClient(base, interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			counter.record("create", obj)

			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			counter.record("update", obj)

			return c.Update(ctx, obj, opts...)
		},
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			counter.record("patch", obj)

			return c.Patch(ctx, obj, patch, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			counter.record("delete", obj)

			return c.Delete(ctx, obj, opts...)
		},
		SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			counter.record("patch "+subResourceName+" of", obj)

			return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			counter.record("update "+subResourceName+" of", obj)

			return c.SubResource(subResourceName).Update(ctx, obj, opts...)
		},
	})

	return counter
}

// setUpdateInProgress marks the machine and its TalosConfig the way CACPPT and
// Cluster API do while a Machine is being updated in place, or clears the marks
// when the update has finished.
func (f *machineIPFixture) setUpdateInProgress(t *testing.T, updating bool) {
	t.Helper()

	set := func(annotations map[string]string) map[string]string {
		if annotations == nil {
			annotations = map[string]string{}
		}

		if updating {
			annotations[clusterv1.UpdateInProgressAnnotation] = ""
			annotations[pendingHooksAnnotation] = updateMachineHookName
		} else {
			delete(annotations, clusterv1.UpdateInProgressAnnotation)
			delete(annotations, pendingHooksAnnotation)
		}

		return annotations
	}

	mutateObject(t, f, f.machine, func(m *clusterv1.Machine) { m.Annotations = set(m.Annotations) })
	mutateObject(t, f, f.talosConfig, func(c *bootstrapv1.TalosConfig) { c.Annotations = set(c.Annotations) })
}

// cabptRegeneratesBootstrapData stands in for CABPT writing a freshly rendered
// configuration, which has no external address, and stamping its hash.
func (f *machineIPFixture) cabptRegeneratesBootstrapData(t *testing.T, hash string, rendered []byte) {
	t.Helper()

	mutateObject(t, f, f.secret, func(s *corev1.Secret) {
		s.Data = map[string][]byte{"value": rendered}

		if s.Annotations == nil {
			s.Annotations = map[string]string{}
		}
		s.Annotations[talosInPlaceConfigHashAnnotation] = hash
	})
}

// cabptAppliesBootstrapData stands in for the UpdateMachine hook applying the
// bootstrap data Secret to the node, as it does once the hash matches.
func (f *machineIPFixture) cabptAppliesBootstrapData(t *testing.T) {
	t.Helper()

	secret := &corev1.Secret{}
	if err := f.reconciler.Get(t.Context(), client.ObjectKeyFromObject(f.secret), secret); err != nil {
		t.Fatal(err)
	}

	f.node.setActiveConfig(t, secret.Data["value"])
}

func (f *machineIPFixture) nodeHasAddress(t *testing.T, cidr string) bool {
	t.Helper()

	return strings.Contains(string(f.node.activeConfig(t)), "address: "+cidr)
}

func (f *machineIPFixture) bootstrapHash(t *testing.T) string {
	t.Helper()

	secret := &corev1.Secret{}
	if err := f.reconciler.Get(t.Context(), client.ObjectKeyFromObject(f.secret), secret); err != nil {
		t.Fatal(err)
	}

	return secret.Annotations[talosInPlaceConfigHashAnnotation]
}

// TestClusterAPIMachineRepairThroughAnInPlaceUpdate follows one Machine through an
// in-place update as CABPT and Cluster API drive it, with the reconcile that runs
// at each step:
//
//  1. the update starts and the node gets its address back
//  2. CABPT regenerates the bootstrap data, which drops the address, and applies it
//  3. the address is restored on the node and in the Secret, without losing the
//     hash CABPT waits for
//  4. an apply of the bootstrap data now keeps the address, so nothing is repaired
//  5. a second regeneration is repaired again
//  6. the update ends, and the controller stops polling
func TestClusterAPIMachineRepairThroughAnInPlaceUpdate(t *testing.T) {
	t.Parallel()

	forEachMachineIPRole(t, testClusterAPIMachineRepairThroughAnInPlaceUpdate)
}

func testClusterAPIMachineRepairThroughAnInPlaceUpdate(t *testing.T, role machineIPRole) {
	t.Helper()

	f := newMachineIPFixtureFor(t, role)
	rendered := generateTalosMachineConfig(t, role.machineType)

	reconcile := func(step string) {
		t.Helper()

		result, err := f.reconcile(t.Context(), t)
		if err != nil {
			t.Fatalf("%s: reconcile: %v", step, err)
		}

		updating := hasCAPIUpdateInProgress(f.currentMachine(t))
		want := externalIPRepairInterval
		if !updating {
			want = 0
		}
		if result.RequeueAfter != want {
			t.Fatalf("%s: expected a requeue after %s, got %s", step, want, result.RequeueAfter)
		}
	}

	// 1. The update starts. The node has lost its address, as it does when the
	// regenerated configuration is applied before the repair has run.
	f.setUpdateInProgress(t, true)
	reconcile("update starts")

	if !f.nodeHasAddress(t, role.cidr()) || len(f.node.applied()) != 1 {
		t.Fatalf("expected the address to be restored with one apply, applies=%d", len(f.node.applied()))
	}
	firstHash := f.storedClaim(t).Status.AppliedConfigHash
	if firstHash == "" {
		t.Fatal("expected the repair to be recorded on the claim")
	}

	// 2. CABPT regenerates the bootstrap data and applies it to the node.
	f.cabptRegeneratesBootstrapData(t, "cabpt-hash-2", rendered)
	f.node.setActiveConfig(t, rendered)

	if f.nodeHasAddress(t, role.cidr()) {
		t.Fatal("test setup: the regenerated configuration must not have the address")
	}

	// 3. The next reconcile restores the address everywhere.
	reconcile("after the first regeneration")

	if !f.nodeHasAddress(t, role.cidr()) || len(f.node.applied()) != 2 {
		t.Fatalf("expected the address to be restored again, applies=%d", len(f.node.applied()))
	}
	if !f.bootstrapHasAddress(t) {
		t.Fatal("expected the regenerated bootstrap data to get the address back")
	}
	if got := f.bootstrapHash(t); got != "cabpt-hash-2" {
		t.Fatalf("CABPT waits for its hash on the Secret, but it is now %q", got)
	}
	secondHash := f.storedClaim(t).Status.AppliedConfigHash
	if secondHash == firstHash {
		t.Fatal("the recorded hash must change when the bootstrap data is regenerated")
	}

	// 4. CABPT applies the Secret, which now holds the address.
	f.cabptAppliesBootstrapData(t)
	reconcile("after CABPT applied the repaired data")

	if len(f.node.applied()) != 2 {
		t.Fatalf("the address survived CABPT's apply, but the node was configured again: %d applies", len(f.node.applied()))
	}

	// 5. A second regeneration is repaired the same way.
	f.cabptRegeneratesBootstrapData(t, "cabpt-hash-3", rendered)
	f.node.setActiveConfig(t, rendered)
	reconcile("after the second regeneration")

	if !f.nodeHasAddress(t, role.cidr()) || len(f.node.applied()) != 3 {
		t.Fatalf("expected a third repair, applies=%d", len(f.node.applied()))
	}
	if f.storedClaim(t).Status.AppliedConfigHash == secondHash {
		t.Fatal("the recorded hash must follow the second regeneration")
	}

	// 6. The update ends.
	f.setUpdateInProgress(t, false)
	reconcile("update finished")

	if len(f.node.applied()) != 3 {
		t.Fatalf("nothing needed repairing, but the node was configured again: %d applies", len(f.node.applied()))
	}

	f.requireClaimApplied(t)
}

func (f *machineIPFixture) currentMachine(t *testing.T) *clusterv1.Machine {
	t.Helper()

	machine := &clusterv1.Machine{}
	if err := f.reconciler.Get(t.Context(), client.ObjectKeyFromObject(f.machine), machine); err != nil {
		t.Fatal(err)
	}

	return machine
}

// TestClusterAPIMachineReconcileOfAnUpToDateMachineDoesNoWork checks what a converged
// machine costs. During an update every machine is looked at every few seconds,
// so a pass that finds nothing to do must not write to the API server or
// configure the node.
func TestClusterAPIMachineReconcileOfAnUpToDateMachineDoesNoWork(t *testing.T) {
	t.Parallel()

	forEachMachineIPRole(t, testClusterAPIMachineReconcileOfAnUpToDateMachineDoesNoWork)
}

func testClusterAPIMachineReconcileOfAnUpToDateMachineDoesNoWork(t *testing.T, role machineIPRole) {
	t.Helper()

	for name, updating := range map[string]bool{"during an update": true, "outside an update": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newMachineIPFixtureFor(t, role)
			f.setUpdateInProgress(t, updating)

			if _, err := f.reconcile(t.Context(), t); err != nil {
				t.Fatalf("first reconcile: %v", err)
			}
			f.requireClaimApplied(t)

			counter := f.countWrites(t)

			for i := range 5 {
				result, err := f.reconcile(t.Context(), t)
				if err != nil {
					t.Fatalf("reconcile %d: %v", i+2, err)
				}

				wantRequeue := externalIPRepairInterval
				if !updating {
					wantRequeue = 0
				}
				if result.RequeueAfter != wantRequeue {
					t.Fatalf("reconcile %d: expected a requeue after %s, got %s", i+2, wantRequeue, result.RequeueAfter)
				}
			}

			if writes := counter.snapshot(); len(writes) != 0 {
				t.Fatalf("expected no writes to the API server once converged, got %v", writes)
			}

			if got := len(f.node.applied()); got != 1 {
				t.Fatalf("expected the node to be configured once, got %d applies", got)
			}
		})
	}
}

// TestClusterAPIMachineReconcileMovesAClaimToANewAddress changes the address a running
// machine is claimed to have. The old managed address must go, and what the node
// has configured for itself on the same interface must stay.
func TestClusterAPIMachineReconcileMovesAClaimToANewAddress(t *testing.T) {
	t.Parallel()

	forEachMachineIPRole(t, testClusterAPIMachineReconcileMovesAClaimToANewAddress)
}

func testClusterAPIMachineReconcileMovesAClaimToANewAddress(t *testing.T, role machineIPRole) {
	t.Helper()

	newAddress := role.movedAddress
	newCIDR := role.movedCIDR()

	const unmanaged = "192.0.2.10/24"

	f := newMachineIPFixtureFor(t, role)

	// The node also has an address and a route on the interface that are not ours.
	rendered := generateTalosMachineConfig(t, role.machineType)
	own := append(append([]byte(nil), rendered...), []byte(`---
apiVersion: v1alpha1
kind: LinkConfig
name: `+fakeNodeInterface+`
addresses:
  - address: `+unmanaged+`
routes:
  - destination: 198.51.100.0/24
    gateway: 192.0.2.1
`)...)
	f.node.setActiveConfig(t, own)
	f.cabptRegeneratesBootstrapData(t, "cabpt-hash-1", own)

	if _, err := f.reconcile(t.Context(), t); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	if !f.nodeHasAddress(t, role.cidr()) || !f.nodeHasAddress(t, unmanaged) {
		t.Fatal("expected the node to have both the managed and its own address")
	}
	firstHash := f.storedClaim(t).Status.AppliedConfigHash

	mutateObject(t, f, f.claim, func(c *dockyardskubevirtv1.DockyardsIPAMClaim) { c.Spec.Address = newAddress })

	if _, err := f.reconcile(t.Context(), t); err != nil {
		t.Fatalf("reconcile after the claim moved: %v", err)
	}

	active := string(f.node.activeConfig(t))
	if !strings.Contains(active, "address: "+newCIDR) {
		t.Fatalf("expected the new address on the node:\n%s", active)
	}
	if strings.Contains(active, "address: "+role.cidr()) {
		t.Fatalf("the old managed address must be removed:\n%s", active)
	}
	if !strings.Contains(active, "address: "+unmanaged) || !strings.Contains(active, "gateway: 192.0.2.1") {
		t.Fatalf("the node's own address and route must be kept:\n%s", active)
	}

	bootstrap := string(f.currentBootstrap(t))
	if !strings.Contains(bootstrap, "address: "+newCIDR) || strings.Contains(bootstrap, "address: "+role.cidr()) {
		t.Fatalf("expected the bootstrap data to follow the claim:\n%s", bootstrap)
	}
	if got := f.storedClaim(t).Status.AppliedConfigHash; got == firstHash || got == "" {
		t.Fatalf("expected a new recorded hash, got %q", got)
	}
}

func (f *machineIPFixture) currentBootstrap(t *testing.T) []byte {
	t.Helper()

	secret := &corev1.Secret{}
	if err := f.reconciler.Get(t.Context(), client.ObjectKeyFromObject(f.secret), secret); err != nil {
		t.Fatal(err)
	}

	return secret.Data["value"]
}

// TestClusterAPIMachineReconcileAllocatesFromTheRolesRangeAndRepairs starts without a
// claim. The controller must create it for the machine's role, allocate an
// address from that role's range, and then configure the node with it. Control
// plane and worker machines draw from separate ranges, so a worker must never get
// one of the addresses held back for the control plane.
func TestClusterAPIMachineReconcileAllocatesFromTheRolesRangeAndRepairs(t *testing.T) {
	t.Parallel()

	forEachMachineIPRole(t, testClusterAPIMachineReconcileAllocatesFromTheRolesRangeAndRepairs)
}

func testClusterAPIMachineReconcileAllocatesFromTheRolesRangeAndRepairs(t *testing.T, role machineIPRole) {
	t.Helper()

	f := newMachineIPFixtureFor(t, role)

	if err := f.reconciler.Delete(t.Context(), f.claim); err != nil {
		t.Fatalf("delete the claim: %v", err)
	}

	if _, err := f.reconcile(t.Context(), t); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	claim := f.storedClaim(t)
	if claim.Spec.ControlPlane != role.controlPlane {
		t.Fatalf("expected the claim to be for a control plane machine: %t, got %t", role.controlPlane, claim.Spec.ControlPlane)
	}

	address, err := netip.ParseAddr(claim.Spec.Address)
	if err != nil {
		t.Fatalf("expected an allocated address, got %q: %v", claim.Spec.Address, err)
	}

	start, end := netip.MustParseAddr(role.rangeStart), netip.MustParseAddr(role.rangeEnd)
	if address.Less(start) || end.Less(address) {
		t.Fatalf("expected an address from %s to %s for a %s machine, got %s", start, end, role.name, address)
	}

	cidr := claim.Spec.Address + "/27"
	if !f.nodeHasAddress(t, cidr) {
		t.Fatalf("expected the node to be configured with %s", cidr)
	}
	if !strings.Contains(string(f.currentBootstrap(t)), "address: "+cidr) {
		t.Fatalf("expected the bootstrap data to hold %s", cidr)
	}

	f.requireClaimApplied(t)
}
