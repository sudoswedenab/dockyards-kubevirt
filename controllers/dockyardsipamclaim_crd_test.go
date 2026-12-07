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
	"os"
	"reflect"
	"testing"

	dockyardskubevirtv1 "github.com/sudoswedenab/dockyards-kubevirt/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// fillAllFields sets every field of the struct pointed to by target to a
// non-zero value. It fails on a field kind it does not know, so a new kind of
// field in an API type cannot slip past the tests unnoticed.
func fillAllFields(t *testing.T, target any) {
	t.Helper()

	value := reflect.ValueOf(target).Elem()
	for i := range value.NumField() {
		field := value.Field(i)
		name := value.Type().Field(i).Name

		switch field.Kind() {
		case reflect.String:
			field.SetString("value-of-" + name)
		case reflect.Bool:
			field.SetBool(true)
		case reflect.Int64:
			field.SetInt(42)
		default:
			t.Fatalf("field %s has kind %s, which fillAllFields does not handle", name, field.Kind())
		}
	}
}

// TestDockyardsIPAMClaimCRDMatchesTheGoType installs the CRD manifest that is
// deployed, not a stand-in, and checks every field of the Go type survives a
// round trip through a real API server. A field that is missing from the schema
// is silently pruned, which for the applied config hash would mean the controller
// never sees what it recorded.
func TestDockyardsIPAMClaimCRDMatchesTheGoType(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("no kubebuilder assets configured")
	}

	env := envtest.Environment{
		CRDDirectoryPaths:     []string{"../config/base/dockyardsipamclaim-crd.yaml"},
		ErrorIfCRDPathMissing: true,
	}

	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest with the IPAM claim CRD: %v", err)
	}

	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})

	scheme := runtime.NewScheme()
	if err := dockyardskubevirtv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}

	claim := &dockyardskubevirtv1.DockyardsIPAMClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-a", Namespace: "default"},
	}
	fillAllFields(t, &claim.Spec)

	if err := c.Create(t.Context(), claim); err != nil {
		t.Fatalf("create claim: %v", err)
	}

	stored := &dockyardskubevirtv1.DockyardsIPAMClaim{}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(claim), stored); err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(stored.Spec, claim.Spec) {
		t.Fatalf("the API server changed the spec, so the CRD is missing a field:\n sent: %+v\n kept: %+v", claim.Spec, stored.Spec)
	}

	if !reflect.DeepEqual(stored.Status, dockyardskubevirtv1.DockyardsIPAMClaimStatus{}) {
		t.Fatalf("a new claim must start without status, got %+v", stored.Status)
	}

	// Status is written through its own subresource, as the controller does.
	fillAllFields(t, &stored.Status)
	wantStatus := stored.Status

	if err := c.Status().Update(t.Context(), stored); err != nil {
		t.Fatalf("update claim status: %v", err)
	}

	reread := &dockyardskubevirtv1.DockyardsIPAMClaim{}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(claim), reread); err != nil {
		t.Fatal(err)
	}

	if !reflect.DeepEqual(reread.Status, wantStatus) {
		t.Fatalf("the API server changed the status, so the CRD is missing a field:\n sent: %+v\n kept: %+v", wantStatus, reread.Status)
	}

	// The status subresource is enabled: writing status through the main resource
	// must be ignored.
	reread.Status.Phase = "changed-through-the-main-resource"
	if err := c.Update(t.Context(), reread); err != nil {
		t.Fatalf("update claim: %v", err)
	}

	final := &dockyardskubevirtv1.DockyardsIPAMClaim{}
	if err := c.Get(t.Context(), client.ObjectKeyFromObject(claim), final); err != nil {
		t.Fatal(err)
	}

	if final.Status.Phase != wantStatus.Phase {
		t.Fatalf("status was written through the main resource, so the status subresource is not enabled: %q", final.Status.Phase)
	}
}
