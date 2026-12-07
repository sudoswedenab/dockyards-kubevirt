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
	"errors"
	"net/netip"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

func TestNewIPRange(t *testing.T) {
	t.Parallel()

	t.Run("test ipv4 prefix 27", func(t *testing.T) {
		prefix := netip.MustParsePrefix("10.71.22.160/27")
		rangeConfig, err := newIPRange(prefix, 4)
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}

		if got, want := rangeConfig.controlPlaneStart.String(), "10.71.22.162"; got != want {
			t.Fatalf("unexpected controlPlaneStart: got %q, want %q", got, want)
		}

		if got, want := rangeConfig.controlPlaneEnd.String(), "10.71.22.165"; got != want {
			t.Fatalf("unexpected controlPlaneEnd: got %q, want %q", got, want)
		}

		if got, want := rangeConfig.workerStart.String(), "10.71.22.166"; got != want {
			t.Fatalf("unexpected workerStart: got %q, want %q", got, want)
		}

		if got, want := rangeConfig.workerEnd.String(), "10.71.22.190"; got != want {
			t.Fatalf("unexpected workerEnd: got %q, want %q", got, want)
		}
	})

	t.Run("test ipv6 prefix 64", func(t *testing.T) {
		prefix := netip.MustParsePrefix("2001:db8::/64")
		rangeConfig, err := newIPRange(prefix, 3)
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}

		if got, want := rangeConfig.controlPlaneStart.String(), "2001:db8::2"; got != want {
			t.Fatalf("unexpected controlPlaneStart: got %q, want %q", got, want)
		}

		if got, want := rangeConfig.controlPlaneEnd.String(), "2001:db8::4"; got != want {
			t.Fatalf("unexpected controlPlaneEnd: got %q, want %q", got, want)
		}

		if got, want := rangeConfig.workerStart.String(), "2001:db8::5"; got != want {
			t.Fatalf("unexpected workerStart: got %q, want %q", got, want)
		}

		if got, want := rangeConfig.workerEnd.String(), "2001:db8::ffff:ffff:ffff:ffff"; got != want {
			t.Fatalf("unexpected workerEnd: got %q, want %q", got, want)
		}
	})

	t.Run("test ipv6 prefix 48", func(t *testing.T) {
		prefix := netip.MustParsePrefix("2001:db8:123::/48")
		rangeConfig, err := newIPRange(prefix, 1)
		if err != nil {
			t.Fatalf("expected no error, got %v", err)
		}

		if got, want := rangeConfig.controlPlaneStart.String(), "2001:db8:123::2"; got != want {
			t.Fatalf("unexpected controlPlaneStart: got %q, want %q", got, want)
		}

		if got, want := rangeConfig.controlPlaneEnd.String(), "2001:db8:123::2"; got != want {
			t.Fatalf("unexpected controlPlaneEnd: got %q, want %q", got, want)
		}

		if got, want := rangeConfig.workerStart.String(), "2001:db8:123::3"; got != want {
			t.Fatalf("unexpected workerStart: got %q, want %q", got, want)
		}

		if got, want := rangeConfig.workerEnd.String(), "2001:db8:123:ffff:ffff:ffff:ffff:ffff"; got != want {
			t.Fatalf("unexpected workerEnd: got %q, want %q", got, want)
		}
	})
}

func TestNextAvailableIPRoleSeparation(t *testing.T) {
	t.Parallel()

	rangeConfig, err := newIPRange(netip.MustParsePrefix("10.71.22.160/27"), 4)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	inUse := map[netip.Addr]struct{}{}

	cp1, err := nextAvailableIP(true, inUse, rangeConfig)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if got, want := cp1.String(), "10.71.22.162"; got != want {
		t.Fatalf("unexpected first cp ip: got %q, want %q", got, want)
	}

	inUse[cp1] = struct{}{}

	worker1, err := nextAvailableIP(false, inUse, rangeConfig)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if got, want := worker1.String(), "10.71.22.166"; got != want {
		t.Fatalf("unexpected first worker ip: got %q, want %q", got, want)
	}

	inUse[worker1] = struct{}{}
	worker2, err := nextAvailableIP(false, inUse, rangeConfig)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if got, want := worker2.String(), "10.71.22.167"; got != want {
		t.Fatalf("expected next free worker ip, got %q want %q", got, want)
	}
}

func TestNextAvailableIPReusesAddressWhenClaimDisappears(t *testing.T) {
	t.Parallel()

	rangeConfig, err := newIPRange(netip.MustParsePrefix("10.71.22.160/27"), 4)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	inUse := map[netip.Addr]struct{}{}

	worker1, err := nextAvailableIP(false, inUse, rangeConfig)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	inUse[worker1] = struct{}{}
	worker2, err := nextAvailableIP(false, inUse, rangeConfig)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if got, want := worker2.String(), "10.71.22.167"; got != want {
		t.Fatalf("unexpected second worker ip: got %q, want %q", got, want)
	}

	delete(inUse, worker1)

	reused, err := nextAvailableIP(false, inUse, rangeConfig)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if got, want := reused.String(), worker1.String(); got != want {
		t.Fatalf("expected disappeared claim ip to be reused, got %q want %q", got, want)
	}
}

func TestControlPlaneReserveExhaustion(t *testing.T) {
	t.Parallel()

	const controlPlaneReserved = 4

	rangeConfig, err := newIPRange(netip.MustParsePrefix("10.71.22.160/27"), controlPlaneReserved)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	inUse := map[netip.Addr]struct{}{}

	for i := range controlPlaneReserved {
		ip, allocErr := nextAvailableIP(true, inUse, rangeConfig)
		if allocErr != nil {
			t.Fatalf("expected allocation to succeed on slot %d: %v", i, allocErr)
		}

		inUse[ip] = struct{}{}
	}

	_, err = nextAvailableIP(true, inUse, rangeConfig)
	if !errors.Is(err, errNoControlPlaneIPsAvailable) {
		t.Fatalf("expected errNoControlPlaneIPsAvailable, got %v", err)
	}
}

func TestNewIPv4RangeHonorsDynamicControlPlaneReserve(t *testing.T) {
	t.Parallel()

	rangeConfig, err := newIPRange(netip.MustParsePrefix("10.71.22.160/27"), 2)
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if got, want := rangeConfig.controlPlaneEnd.String(), "10.71.22.163"; got != want {
		t.Fatalf("unexpected controlPlaneEnd for reserve=2: got %q, want %q", got, want)
	}

	if got, want := rangeConfig.workerStart.String(), "10.71.22.164"; got != want {
		t.Fatalf("unexpected workerStart for reserve=2: got %q, want %q", got, want)
	}
}

func TestUpsertLinkConfigPatch(t *testing.T) {
	t.Parallel()

	patches := []string{}
	result, changed, err := upsertLinkConfigPatch(patches, "eth1", "10.71.22.171/27")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if !changed {
		t.Fatal("expected patch list to change")
	}
	if len(result) != 1 {
		t.Fatalf("expected 1 patch, got %d", len(result))
	}

	_, changed, err = upsertLinkConfigPatch(result, "eth1", "10.71.22.171/27")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if changed {
		t.Fatal("expected idempotent upsert to not change")
	}
}

func TestUpsertLinkConfigPatchPreservesRoutes(t *testing.T) {
	t.Parallel()

	patches := []string{`apiVersion: v1alpha1
kind: LinkConfig
name: eth1
routes:
  - destination: 0.0.0.0/0
    gateway: 10.71.22.161
addresses:
  - address: 10.71.22.172/27
`}

	result, changed, err := upsertLinkConfigPatch(patches, "eth1", "10.71.22.173/27")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if !changed {
		t.Fatal("expected patch list to change")
	}

	if len(result) != 1 {
		t.Fatalf("expected 1 patch, got %d", len(result))
	}

	doc := map[string]any{}
	if err := yaml.Unmarshal([]byte(result[0]), &doc); err != nil {
		t.Fatalf("failed to unmarshal patch: %v", err)
	}

	routes, found, err := unstructured.NestedSlice(doc, "routes")
	if err != nil || !found || len(routes) != 1 {
		t.Fatalf("expected routes to be preserved")
	}

	addressEntries, found, err := unstructured.NestedSlice(doc, "addresses")
	if err != nil || !found || len(addressEntries) != 1 {
		t.Fatalf("expected exactly one address")
	}

	addr := addressEntries[0].(map[string]any)
	if got, ok := addr["address"].(string); !ok || got != "10.71.22.173/27" {
		t.Fatalf("unexpected updated address: %v", addr["address"])
	}
}

func TestUpsertLinkConfigPatchPreservesUnmanagedAddresses(t *testing.T) {
	t.Parallel()

	patches := []string{`apiVersion: v1alpha1
kind: LinkConfig
name: eth1
addresses:
  - address: 10.71.22.172/27
  - address: 192.168.10.5/24
`}

	result, changed, err := upsertLinkConfigPatch(patches, "eth1", "10.71.22.173/27")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if !changed {
		t.Fatal("expected patch list to change")
	}

	doc := map[string]any{}
	if err := yaml.Unmarshal([]byte(result[0]), &doc); err != nil {
		t.Fatalf("failed to unmarshal patch: %v", err)
	}

	addressEntries, found, err := unstructured.NestedSlice(doc, "addresses")
	if err != nil || !found || len(addressEntries) != 2 {
		t.Fatalf("expected exactly two addresses")
	}

	actual := map[string]bool{}
	for _, entry := range addressEntries {
		addr := entry.(map[string]any)
		actual[addr["address"].(string)] = true
	}

	if !actual["10.71.22.173/27"] {
		t.Fatalf("expected managed address to be updated")
	}

	if !actual["192.168.10.5/24"] {
		t.Fatalf("expected unmanaged address to be preserved")
	}
}

func TestUpsertLinkConfigPatchPreservesExplicitUp(t *testing.T) {
	t.Parallel()

	patches := []string{`apiVersion: v1alpha1
kind: LinkConfig
name: eth1
up: false
addresses:
  - address: 10.71.22.172/27
`}

	result, _, err := upsertLinkConfigPatch(patches, "eth1", "10.71.22.173/27")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	doc := map[string]any{}
	if err := yaml.Unmarshal([]byte(result[0]), &doc); err != nil {
		t.Fatalf("failed to unmarshal patch: %v", err)
	}

	up, found, err := unstructured.NestedBool(doc, "up")
	if err != nil || !found {
		t.Fatalf("expected up value")
	}

	if up {
		t.Fatalf("expected explicit up=false to be preserved")
	}
}

func TestUpsertLinkConfigInBootstrapData(t *testing.T) {
	t.Parallel()

	bootstrapData := []byte(`version: v1alpha1
machine:
  kubelet:
    nodeIP:
      validSubnets:
        - 10.71.22.160/27
---
apiVersion: v1alpha1
kind: LinkConfig
name: eth1
routes:
  - destination: 100.110.0.1/32
    gateway: 10.71.22.161
addresses:
  - address: 10.71.22.172/27
`)

	updated, changed, err := upsertLinkConfigInBootstrapData(bootstrapData, "eth1", "10.71.22.173/27")
	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if !changed {
		t.Fatalf("expected bootstrap data to change")
	}

	documents, err := decodeYAMLDocuments(updated)
	if err != nil {
		t.Fatalf("failed to decode updated data: %v", err)
	}

	if len(documents) != 2 {
		t.Fatalf("expected 2 YAML documents, got %d", len(documents))
	}

	linkConfig := documents[1]
	routes, found, err := unstructured.NestedSlice(linkConfig, "routes")
	if err != nil || !found || len(routes) != 1 {
		t.Fatalf("expected routes to be preserved")
	}

	addresses, found, err := unstructured.NestedSlice(linkConfig, "addresses")
	if err != nil || !found || len(addresses) != 1 {
		t.Fatalf("expected one managed address")
	}

	entry := addresses[0].(map[string]any)
	if entry["address"] != "10.71.22.173/27" {
		t.Fatalf("unexpected managed address: %v", entry["address"])
	}
}
