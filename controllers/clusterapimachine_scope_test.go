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

	dockyardskubevirtv1 "github.com/sudoswedenab/dockyards-kubevirt/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// The repair of a running machine's address is for in-place updates. These tests
// check it is used only for them, and that everything else behaves as it did
// before.

func (f *machineIPFixture) requireNodeContacts(t *testing.T, expected int, when string) {
	t.Helper()

	if got := f.nodeContacts(); got != expected {
		t.Fatalf("%s: expected the node to have been contacted %d times, got %d", when, expected, got)
	}
}

// ---- with in-place updates enabled ----

func TestClusterAPIMachineReconcileContactsTheNodeOnlyWhenRelevant(t *testing.T) {
	t.Parallel()

	forEachMachineIPRole(t, testClusterAPIMachineReconcileContactsTheNodeOnlyWhenRelevant)
}

func testClusterAPIMachineReconcileContactsTheNodeOnlyWhenRelevant(t *testing.T, role machineIPRole) {
	t.Helper()

	f := newMachineIPFixtureFor(t, role)

	// The first pass applies the address and records it.
	if _, err := f.reconcile(t.Context(), t); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	f.requireClaimApplied(t)
	f.requireNodeContacts(t, 1, "after the first reconcile")

	// Outside an update, with the configuration recorded as applied, nothing is
	// needed: the node is not contacted and no live read is made.
	reads := f.countLiveReads()
	counter := f.countWrites(t)

	for i := range 5 {
		result, err := f.reconcile(t.Context(), t)
		if err != nil || result.RequeueAfter != 0 {
			t.Fatalf("reconcile %d: expected nothing to do, got result=%v err=%v", i+2, result, err)
		}
	}

	f.requireNodeContacts(t, 1, "outside an update")

	if got := reads.reads.Load(); got != 0 {
		t.Fatalf("expected no live reads for a machine that needs nothing, got %d", got)
	}
	if writes := counter.snapshot(); len(writes) != 0 {
		t.Fatalf("expected no writes, got %v", writes)
	}

	// During an update the node is checked on every pass.
	f.setUpdateInProgress(t, true)

	for i := range 3 {
		result, err := f.reconcile(t.Context(), t)
		if err != nil || result.RequeueAfter != externalIPRepairInterval {
			t.Fatalf("update pass %d: got result=%v err=%v", i+1, result, err)
		}
	}

	f.requireNodeContacts(t, 4, "during an update")

	if got := len(f.node.applied()); got != 1 {
		t.Fatalf("nothing needed repairing, but the node was configured again: %d applies", got)
	}
}

// TestClusterAPIMachineReconcileRepairsConfigurationThatChangedAfterTheUpdate covers the
// end of an update. CABPT's last regeneration can land after the markers are gone,
// and the repair must still happen once, because the recorded configuration is no
// longer the current one.
func TestClusterAPIMachineReconcileRepairsConfigurationThatChangedAfterTheUpdate(t *testing.T) {
	t.Parallel()

	forEachMachineIPRole(t, testClusterAPIMachineReconcileRepairsConfigurationThatChangedAfterTheUpdate)
}

func testClusterAPIMachineReconcileRepairsConfigurationThatChangedAfterTheUpdate(t *testing.T, role machineIPRole) {
	t.Helper()

	f := newMachineIPFixtureFor(t, role)
	rendered := generateTalosMachineConfig(t, role.machineType)

	f.setUpdateInProgress(t, true)

	if _, err := f.reconcile(t.Context(), t); err != nil {
		t.Fatal(err)
	}
	f.requireClaimApplied(t)

	// The update ends, and the last regeneration drops the address.
	f.setUpdateInProgress(t, false)
	f.cabptRegeneratesBootstrapData(t, "cabpt-hash-final", rendered)
	f.node.setActiveConfig(t, rendered)

	before := f.nodeContacts()

	result, err := f.reconcile(t.Context(), t)
	if err != nil || result.RequeueAfter != 0 {
		t.Fatalf("expected a clean reconcile, got result=%v err=%v", result, err)
	}

	if !f.nodeHasAddress(t, role.cidr()) || len(f.node.applied()) != 2 {
		t.Fatalf("expected the address to be restored once, applies=%d", len(f.node.applied()))
	}
	f.requireNodeContacts(t, before+1, "for the repair")
	f.requireClaimApplied(t)

	// Once it is recorded, the machine is left alone again.
	if _, err := f.reconcile(t.Context(), t); err != nil {
		t.Fatal(err)
	}
	f.requireNodeContacts(t, before+1, "after the repair")
}

// TestClusterAPIMachineReconcileChecksAMachineOnceThatWasRecordedByAnOlderVersion covers a
// running machine whose claim has no recorded hash, as claims made before it was
// recorded do. It is checked once, and then left alone.
func TestClusterAPIMachineReconcileChecksAMachineOnceThatWasRecordedByAnOlderVersion(t *testing.T) {
	t.Parallel()

	forEachMachineIPRole(t, testClusterAPIMachineReconcileChecksAMachineOnceThatWasRecordedByAnOlderVersion)
}

func testClusterAPIMachineReconcileChecksAMachineOnceThatWasRecordedByAnOlderVersion(t *testing.T, role machineIPRole) {
	t.Helper()

	f := newMachineIPFixtureFor(t, role)

	if _, err := f.reconcile(t.Context(), t); err != nil {
		t.Fatal(err)
	}

	claim := f.storedClaim(t)
	claim.Status.AppliedConfigHash = ""
	if err := f.reconciler.Status().Update(t.Context(), claim); err != nil {
		t.Fatalf("clear the recorded hash: %v", err)
	}

	for pass := 1; pass <= 3; pass++ {
		if _, err := f.reconcile(t.Context(), t); err != nil {
			t.Fatalf("reconcile %d: %v", pass, err)
		}
	}

	f.requireNodeContacts(t, 2, "for the one check")

	if got := len(f.node.applied()); got != 1 {
		t.Fatalf("the address was already there, but the node was configured again: %d applies", got)
	}

	f.requireClaimApplied(t)
}

// TestClusterAPIMachineReconcileDoesNotSkipAClaimThatIsStillRetrying covers a repair that
// failed during an update, leaving the claim Pending with the hash of the last
// good apply. When the update ends the claim must be looked at again and not be
// taken for current just because the hash still matches.
func TestClusterAPIMachineReconcileDoesNotSkipAClaimThatIsStillRetrying(t *testing.T) {
	t.Parallel()

	forEachMachineIPRole(t, testClusterAPIMachineReconcileDoesNotSkipAClaimThatIsStillRetrying)
}

func testClusterAPIMachineReconcileDoesNotSkipAClaimThatIsStillRetrying(t *testing.T, role machineIPRole) {
	t.Helper()

	f := newMachineIPFixtureFor(t, role)

	if _, err := f.reconcile(t.Context(), t); err != nil {
		t.Fatal(err)
	}
	f.requireClaimApplied(t)

	f.setUpdateInProgress(t, true)
	f.node.stop()

	if result, err := f.reconcile(t.Context(), t); err != nil || result.RequeueAfter != externalIPRepairInterval {
		t.Fatalf("expected a retry during the update, got result=%v err=%v", result, err)
	}

	claim := f.storedClaim(t)
	if claim.Status.Phase != ipamClaimPhasePending || claim.Status.AppliedConfigHash == "" {
		t.Fatalf("expected a Pending claim that keeps the last good hash, got %+v", claim.Status)
	}

	f.setUpdateInProgress(t, false)

	before := f.nodeContacts()

	if _, err := f.reconcile(t.Context(), t); err != nil {
		t.Fatal(err)
	}

	if f.nodeContacts() != before+1 {
		t.Fatal("a claim that is still Pending must be checked again after the update, not skipped")
	}
}

// ---- with in-place updates disabled ----

// newMachineIPFixtureWithoutInPlaceUpdates is a running machine whose bootstrap
// data does not have its address yet, with in-place updates turned off.
func newMachineIPFixtureWithoutInPlaceUpdates(t *testing.T, role machineIPRole) *machineIPFixture {
	t.Helper()

	f := newMachineIPFixtureFor(t, role)
	f.reconciler.EnableInPlaceUpdates = false

	return f
}

func (f *machineIPFixture) machineExists(t *testing.T) bool {
	t.Helper()

	err := f.reconciler.Get(t.Context(), client.ObjectKeyFromObject(f.machine), &clusterv1.Machine{})
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}

	return true
}

// TestClusterAPIMachineReconcileReplacesARunningMachineWithoutInPlaceUpdates is how a
// machine whose address is allocated late is handled without in-place updates: the
// bootstrap data gets the address and the machine is deleted, so that the one that
// replaces it boots with it. The node is never contacted.
func TestClusterAPIMachineReconcileReplacesARunningMachineWithoutInPlaceUpdates(t *testing.T) {
	t.Parallel()

	forEachMachineIPRole(t, testClusterAPIMachineReconcileReplacesARunningMachineWithoutInPlaceUpdates)
}

func testClusterAPIMachineReconcileReplacesARunningMachineWithoutInPlaceUpdates(t *testing.T, role machineIPRole) {
	t.Helper()

	f := newMachineIPFixtureWithoutInPlaceUpdates(t, role)
	reads := f.countLiveReads()

	result, err := f.reconcile(t.Context(), t)
	if err != nil || result.RequeueAfter != 10*time.Second {
		t.Fatalf("expected a requeue after 10s, got result=%v err=%v", result, err)
	}

	if !f.bootstrapHasAddress(t) {
		t.Fatal("expected the bootstrap data to get the address")
	}
	if f.machineExists(t) {
		t.Fatal("expected the running machine to be deleted so that it is replaced")
	}

	claim := f.storedClaim(t)
	if claim.Status.Phase != ipamClaimPhaseReady || claim.Status.Reason != "AddressAllocated" || claim.Status.AppliedConfigHash != "" {
		t.Fatalf("expected the claim as it was, Ready/AddressAllocated without a hash, got %+v", claim.Status)
	}

	f.requireNodeContacts(t, 0, "without in-place updates")

	if got := len(f.node.applied()); got != 0 {
		t.Fatalf("the node must not be configured, got %d applies", got)
	}
	if got := reads.reads.Load(); got != 0 {
		t.Fatalf("expected the cache to be used, got %d live reads", got)
	}
}

// TestClusterAPIMachineReconcileWaitsForAMachineOfTheSameRoleThatIsDeleting keeps the old
// rule that one machine of a role is replaced at a time.
func TestClusterAPIMachineReconcileWaitsForAMachineOfTheSameRoleThatIsDeleting(t *testing.T) {
	t.Parallel()

	forEachMachineIPRole(t, testClusterAPIMachineReconcileWaitsForAMachineOfTheSameRoleThatIsDeleting)
}

func testClusterAPIMachineReconcileWaitsForAMachineOfTheSameRoleThatIsDeleting(t *testing.T, role machineIPRole) {
	t.Helper()

	for name, sameRole := range map[string]bool{"same role": true, "other role": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			f := newMachineIPFixtureWithoutInPlaceUpdates(t, role)

			labels := map[string]string{clusterv1.ClusterNameLabel: "cluster-a"}
			if role.controlPlane == sameRole {
				labels[clusterv1.MachineControlPlaneLabel] = ""
			}

			other := &clusterv1.Machine{
				ObjectMeta: metav1.ObjectMeta{
					Name: "machine-b", Namespace: "default", Labels: labels,
					Finalizers: []string{"test.dockyards.io/finalizer"},
				},
				Spec: clusterv1.MachineSpec{ClusterName: "cluster-a"},
			}
			if err := f.reconciler.Create(t.Context(), other); err != nil {
				t.Fatal(err)
			}
			if err := f.reconciler.Delete(t.Context(), other); err != nil {
				t.Fatal(err)
			}

			if _, err := f.reconcile(t.Context(), t); err != nil {
				t.Fatalf("reconcile: %v", err)
			}

			if !f.bootstrapHasAddress(t) {
				t.Fatal("the bootstrap data must get the address either way")
			}

			if exists := f.machineExists(t); exists != sameRole {
				t.Fatalf("expected the machine to be kept while a machine of its role is deleting: %t, exists: %t", sameRole, exists)
			}
		})
	}
}

// TestClusterAPIMachineReconcileOnlyPatchesAMachineThatHasNotStarted is the normal case:
// a machine that is not running yet is not deleted, it simply boots with the
// address.
func TestClusterAPIMachineReconcileOnlyPatchesAMachineThatHasNotStarted(t *testing.T) {
	t.Parallel()

	forEachMachineIPRole(t, testClusterAPIMachineReconcileOnlyPatchesAMachineThatHasNotStarted)
}

func testClusterAPIMachineReconcileOnlyPatchesAMachineThatHasNotStarted(t *testing.T, role machineIPRole) {
	t.Helper()

	f := newMachineIPFixtureWithoutInPlaceUpdates(t, role)
	mutateObject(t, f, f.machine, func(m *clusterv1.Machine) { m.Status.NodeRef = clusterv1.MachineNodeReference{} })

	result, err := f.reconcile(t.Context(), t)
	if err != nil || result.RequeueAfter != 0 {
		t.Fatalf("expected a clean reconcile, got result=%v err=%v", result, err)
	}

	if !f.bootstrapHasAddress(t) || !f.machineExists(t) {
		t.Fatal("expected the bootstrap data to get the address and the machine to be kept")
	}

	f.requireNodeContacts(t, 0, "for a machine that has not started")
}

// TestClusterAPIMachineReconcileLeavesAMachineAloneThatAlreadyHasItsAddress covers the
// steady state without in-place updates: nothing is patched, deleted or contacted.
func TestClusterAPIMachineReconcileLeavesAMachineAloneThatAlreadyHasItsAddress(t *testing.T) {
	t.Parallel()

	forEachMachineIPRole(t, testClusterAPIMachineReconcileLeavesAMachineAloneThatAlreadyHasItsAddress)
}

func testClusterAPIMachineReconcileLeavesAMachineAloneThatAlreadyHasItsAddress(t *testing.T, role machineIPRole) {
	t.Helper()

	f := newMachineIPFixtureWithoutInPlaceUpdates(t, role)

	// The bootstrap data already has the address.
	data := string(f.currentBootstrap(t))
	updated, _, err := upsertLinkConfigInMachineConfig([]byte(data), fakeNodeInterface, role.cidr())
	if err != nil {
		t.Fatal(err)
	}
	mutateObject(t, f, f.secret, func(s *corev1.Secret) { s.Data = map[string][]byte{"value": updated} })

	counter := f.countWrites(t)

	for i := range 3 {
		result, err := f.reconcile(t.Context(), t)
		if err != nil || result.RequeueAfter != 0 {
			t.Fatalf("reconcile %d: expected nothing to do, got result=%v err=%v", i+1, result, err)
		}
	}

	if !f.machineExists(t) {
		t.Fatal("a machine that has its address must not be deleted")
	}

	for write := range counter.snapshot() {
		if strings.Contains(write, "Secret") || strings.Contains(write, "Machine") {
			t.Fatalf("expected nothing to be patched or deleted, got %v", counter.snapshot())
		}
	}

	f.requireNodeContacts(t, 0, "without in-place updates")
}

// TestClusterAPIMachineReconcileWithoutInPlaceUpdatesIgnoresUpdateMarkers makes sure the
// update markers do nothing unless in-place updates are enabled: the node is not
// contacted and no polling starts.
func TestClusterAPIMachineReconcileWithoutInPlaceUpdatesIgnoresUpdateMarkers(t *testing.T) {
	t.Parallel()

	forEachMachineIPRole(t, testClusterAPIMachineReconcileWithoutInPlaceUpdatesIgnoresUpdateMarkers)
}

func testClusterAPIMachineReconcileWithoutInPlaceUpdatesIgnoresUpdateMarkers(t *testing.T, role machineIPRole) {
	t.Helper()

	f := newMachineIPFixtureWithoutInPlaceUpdates(t, role)
	f.setUpdateInProgress(t, true)

	// The claim already exists with a recorded hash from a time the flag was on.
	claim := f.storedClaim(t)
	claim.Status = dockyardskubevirtv1.DockyardsIPAMClaimStatus{Phase: ipamClaimPhaseReady, Reason: "ConfigurationApplied", AppliedConfigHash: "old"}
	if err := f.reconciler.Status().Update(t.Context(), claim); err != nil {
		t.Fatal(err)
	}

	if _, err := f.reconcile(t.Context(), t); err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	f.requireNodeContacts(t, 0, "with update markers and the flag off")

	if got := len(f.node.applied()); got != 0 {
		t.Fatalf("the node must not be configured, got %d applies", got)
	}

}

// TestClusterAPIMachineReconcileTrustsLiveObjectsOverTheCache makes the cached Machine out
// of date, as it can be just after a machine starts or an update begins. The
// shortcut then cannot say the machine is current, and the live objects decide
// instead: a machine whose configuration is recorded as applied is still left
// alone.
func TestClusterAPIMachineReconcileTrustsLiveObjectsOverTheCache(t *testing.T) {
	t.Parallel()

	forEachMachineIPRole(t, testClusterAPIMachineReconcileTrustsLiveObjectsOverTheCache)
}

func testClusterAPIMachineReconcileTrustsLiveObjectsOverTheCache(t *testing.T, role machineIPRole) {
	t.Helper()

	f := newMachineIPFixtureFor(t, role)

	if _, err := f.reconcile(t.Context(), t); err != nil {
		t.Fatal(err)
	}
	f.requireClaimApplied(t)
	f.requireNodeContacts(t, 1, "after the first reconcile")

	base, ok := f.reconciler.Client.(client.WithWatch)
	if !ok {
		t.Fatalf("expected a client with watch, got %T", f.reconciler.Client)
	}

	// The cache still shows a machine that has not started.
	f.reconciler.Client = interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if err := c.Get(ctx, key, obj, opts...); err != nil {
				return err
			}

			if machine, isMachine := obj.(*clusterv1.Machine); isMachine {
				machine.Status.NodeRef = clusterv1.MachineNodeReference{}
			}

			return nil
		},
	})

	// Seen through the cache the machine has not started, so the shortcut does not
	// apply and the live Machine, which has a node, is used to decide. Its
	// configuration is recorded as applied, so nothing is done.
	result, err := f.reconcile(t.Context(), t)
	if err != nil || result.RequeueAfter != 0 {
		t.Fatalf("expected nothing to do, got result=%v err=%v", result, err)
	}

	f.requireNodeContacts(t, 1, "with a stale cache")
}
