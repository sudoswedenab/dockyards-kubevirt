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
	"net"
	"testing"
	"time"

	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
)

// deadAddress returns a host:port that nothing serves, like an address the node
// has lost: connections are accepted and dropped at once.
//
// The port stays held until the test ends. Releasing it and handing out the
// number would let another test's fake node take it over, so the "lost" address
// could turn out to be a live node that a parallel test stops at any moment.
func deadAddress(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}

			_ = connection.Close()
		}
	}()

	return listener.Addr().String()
}

// TestProductionTalosClientReachesTheNodeThroughItsRemainingAddress covers the
// situation the repair exists for. The external address is what the node lost,
// yet the Machine still lists it, so the client is given an endpoint that cannot
// be reached next to one that can. Reads and the apply must still succeed, in
// whatever order the endpoints come.
func TestProductionTalosClientReachesTheNodeThroughItsRemainingAddress(t *testing.T) {
	t.Parallel()

	node := startFakeTalosNode(t, generateTalosMachineConfig(t, machine.TypeControlPlane))
	talosConfig := talosTestConfig(t)

	lost := deadAddress(t)

	tests := map[string][]string{
		"lost address first":          {lost, node.address},
		"lost address last":           {node.address, lost},
		"several lost addresses":      {lost, deadAddress(t), node.address},
		"lost address in the middle":  {deadAddress(t), node.address, lost},
		"only the remaining address":  {node.address},
		"remaining address repeated":  {node.address, node.address},
		"lost address between others": {lost, node.address, deadAddress(t)},
	}

	for name, endpoints := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()

			talosClient, err := newTalosMachineClient(ctx, endpoints, talosConfig)
			if err != nil {
				t.Fatalf("create client: %v", err)
			}
			defer talosClient.Close()

			// Several calls, since the client may spread them over the endpoints.
			var active []byte
			for i := range 8 {
				active, err = talosClient.ActiveMachineConfiguration(ctx)
				if err != nil {
					t.Fatalf("read %d of the active configuration: %v", i+1, err)
				}
			}

			if _, err := talosClient.ApplyConfiguration(ctx, &machineapi.ApplyConfigurationRequest{
				Data: active,
				Mode: machineapi.ApplyConfigurationRequest_NO_REBOOT,
			}); err != nil {
				t.Fatalf("apply: %v", err)
			}
		})
	}
}

// TestProductionTalosClientWithOnlyLostAddressesFailsAsTransient is the control
// for the test above: when no endpoint can be reached the call fails, and the
// failure is one the repair retries instead of giving up on.
func TestProductionTalosClientWithOnlyLostAddressesFailsAsTransient(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()

	talosClient, err := newTalosMachineClient(ctx, []string{deadAddress(t), deadAddress(t)}, talosTestConfig(t))
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	defer talosClient.Close()

	_, err = talosClient.ActiveMachineConfiguration(ctx)
	if err == nil {
		t.Fatal("expected an error when no endpoint is reachable")
	}

	if !isTransientTalosError(err) {
		t.Fatalf("expected a transient error, got %v", err)
	}
}
