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
	"errors"
	"sync/atomic"
	"testing"

	dockyardskubevirtv1 "github.com/sudoswedenab/dockyards-kubevirt/api/v1alpha1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// The repair is made of steps that can each fail on their own: patching the
// bootstrap Secret, applying to the node and recording the result on the claim.
// These tests fail one step at a time and check the next reconcile finishes the
// job without repeating work that already succeeded.

func (f *machineIPFixture) requireClaimApplied(t *testing.T) {
	t.Helper()

	claim := f.storedClaim(t)
	if claim.Status.Phase != ipamClaimPhaseReady || claim.Status.Reason != "ConfigurationApplied" || claim.Status.AppliedConfigHash == "" {
		t.Fatalf("expected a Ready claim with an applied hash, got %+v", claim.Status)
	}
}

func (f *machineIPFixture) bootstrapResourceVersion(t *testing.T) string {
	t.Helper()

	secret := &corev1.Secret{}
	if err := f.reconciler.Get(t.Context(), client.ObjectKeyFromObject(f.secret), secret); err != nil {
		t.Fatal(err)
	}

	return secret.ResourceVersion
}

// TestClusterAPIMachineReconcileAfterTheNodeAppliedButTheAnswerWasLost covers a timeout
// that hits after the node accepted the configuration. The next reconcile must
// find the address already in place instead of applying again.
func TestClusterAPIMachineReconcileAfterTheNodeAppliedButTheAnswerWasLost(t *testing.T) {
	t.Parallel()

	forEachMachineIPRole(t, testClusterAPIMachineReconcileAfterTheNodeAppliedButTheAnswerWasLost)
}

func testClusterAPIMachineReconcileAfterTheNodeAppliedButTheAnswerWasLost(t *testing.T, role machineIPRole) {
	t.Helper()

	f := newMachineIPFixtureFor(t, role)
	f.node.loseApplyAnswer(status.Error(codes.DeadlineExceeded, "the answer never arrived"))

	result, err := f.reconcile(t.Context(), t)
	if err != nil || result.RequeueAfter != externalIPRetryInterval {
		t.Fatalf("expected a retry without an error, got result=%v err=%v", result, err)
	}

	claim := f.storedClaim(t)
	if claim.Status.Phase != ipamClaimPhasePending || claim.Status.Reason != "RetryingIPConfiguration" || claim.Status.AppliedConfigHash != "" {
		t.Fatalf("expected a Pending claim that is being retried, got %+v", claim.Status)
	}

	if got := len(f.node.applied()); got != 1 {
		t.Fatalf("expected one apply, got %d", got)
	}

	// The node did apply it, which the next reconcile can see for itself.
	f.node.loseApplyAnswer(nil)

	result, err = f.reconcile(t.Context(), t)
	if err != nil || result.RequeueAfter != 0 {
		t.Fatalf("expected a clean reconcile, got result=%v err=%v", result, err)
	}

	if got := len(f.node.applied()); got != 1 {
		t.Fatalf("the address was already in place, but the node was configured again: %d applies", got)
	}

	f.requireClaimApplied(t)
}

// TestClusterAPIMachineReconcileWhenRecordingTheResultFails covers the claim status write
// failing after the node was configured. The next reconcile must record the
// result without configuring the node a second time.
func TestClusterAPIMachineReconcileWhenRecordingTheResultFails(t *testing.T) {
	t.Parallel()

	forEachMachineIPRole(t, testClusterAPIMachineReconcileWhenRecordingTheResultFails)
}

func testClusterAPIMachineReconcileWhenRecordingTheResultFails(t *testing.T, role machineIPRole) {
	t.Helper()

	f := newMachineIPFixtureFor(t, role)

	base, ok := f.reconciler.Client.(client.WithWatch)
	if !ok {
		t.Fatalf("expected a client with watch, got %T", f.reconciler.Client)
	}

	recordingFailures := atomic.Int32{}
	recordingFailures.Store(1)

	f.reconciler.Client = interceptor.NewClient(base, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			claim, isClaim := obj.(*dockyardskubevirtv1.DockyardsIPAMClaim)
			if isClaim && claim.Status.Reason == "ConfigurationApplied" && recordingFailures.Add(-1) >= 0 {
				return errors.New("the API server is unavailable")
			}

			return c.SubResource(subResourceName).Patch(ctx, obj, patch, opts...)
		},
	})

	_, err := f.reconcile(t.Context(), t)
	if err == nil {
		t.Fatal("expected the failure to be returned so the reconcile is retried")
	}

	if got := len(f.node.applied()); got != 1 {
		t.Fatalf("expected the node to be configured once, got %d applies", got)
	}

	if f.storedClaim(t).Status.AppliedConfigHash != "" {
		t.Fatal("the result could not be recorded, but a hash is stored")
	}

	if _, err := f.reconcile(t.Context(), t); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}

	if got := len(f.node.applied()); got != 1 {
		t.Fatalf("the node was already configured, but it was configured again: %d applies", got)
	}

	f.requireClaimApplied(t)
}

// TestClusterAPIMachineReconcileAfterTheNodeWasUnreachable covers the node call failing
// after the bootstrap Secret was already patched. Retrying must not patch the
// Secret again.
func TestClusterAPIMachineReconcileAfterTheNodeWasUnreachable(t *testing.T) {
	t.Parallel()

	forEachMachineIPRole(t, testClusterAPIMachineReconcileAfterTheNodeWasUnreachable)
}

func testClusterAPIMachineReconcileAfterTheNodeWasUnreachable(t *testing.T, role machineIPRole) {
	t.Helper()

	f := newMachineIPFixtureFor(t, role)
	f.node.failApply(status.Error(codes.Unavailable, "the node is rebooting"))

	if result, err := f.reconcile(t.Context(), t); err != nil || result.RequeueAfter != externalIPRetryInterval {
		t.Fatalf("expected a retry without an error, got result=%v err=%v", result, err)
	}

	if !f.bootstrapHasAddress(t) {
		t.Fatal("the bootstrap data must hold the address before the node is contacted")
	}

	patched := f.bootstrapResourceVersion(t)

	f.node.failApply(nil)

	if _, err := f.reconcile(t.Context(), t); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}

	if f.bootstrapResourceVersion(t) != patched {
		t.Fatal("the bootstrap Secret was patched again although it already had the address")
	}

	f.requireClaimApplied(t)
}
