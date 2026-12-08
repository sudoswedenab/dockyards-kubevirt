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
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	bootstrapv1 "github.com/siderolabs/cluster-api-bootstrap-provider-talos/api/v1alpha3"
	controlplanev1 "github.com/siderolabs/cluster-api-control-plane-provider-talos/api/v1alpha3"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	configres "github.com/siderolabs/talos/pkg/machinery/resources/config"
	dockyardsv1 "github.com/sudoswedenab/dockyards-backend/api/v1alpha3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"

	dockyardskubevirtv1 "github.com/sudoswedenab/dockyards-kubevirt/api/v1alpha1"
)

const (
	defaultExternalNodeInterface = "eth1"
	controlPlaneReserveSurge     = 1
	externalIPRepairInterval     = 5 * time.Second
	externalIPRetryInterval      = 10 * time.Second
	// externalIPTalosTimeout bounds creating the Talos client and reading the
	// active configuration. It is short so an unreachable node fails fast and
	// does not block the reconciler, which handles one Machine at a time.
	externalIPTalosTimeout = 10 * time.Second
	// externalIPTalosApplyTimeout bounds ApplyConfiguration, which can take
	// longer on a loaded node. Applying is idempotent, so a timeout is safe to
	// retry: the next pass reads the active configuration and sees the result.
	externalIPTalosApplyTimeout = 30 * time.Second

	ipamClaimNameSuffix = "-external-node-ip"

	ipamClaimPhasePending = "Pending"
	ipamClaimPhaseReady   = "Ready"
	ipamClaimPhaseFailed  = "Failed"

	// ipamClaimReasonConfigurationApplied is the reason of a claim whose address is
	// applied to the running machine.
	ipamClaimReasonConfigurationApplied = "ConfigurationApplied"

	talosInPlaceConfigHashAnnotation = "bootstrap.cluster.x-k8s.io/in-place-config-hash"
	pendingHooksAnnotation           = "runtime.cluster.x-k8s.io/pending-hooks"
	updateMachineHookName            = "UpdateMachine"
)

var (
	errNoWorkerIPsAvailable       = errors.New("no worker IPs available")
	errNoControlPlaneIPsAvailable = errors.New("no control plane IPs available")
	errControlPlaneRefUnavailable = errors.New("control plane reference unavailable")
)

// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;patch;update;watch
// +kubebuilder:rbac:groups=bootstrap.cluster.x-k8s.io,resources=talosconfigs,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machines,verbs=delete;get;list;watch
// +kubebuilder:rbac:groups=dockyards.io,resources=clusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=kubevirt.dockyards.io,resources=ipamclaims,verbs=create;get;list;patch;update;watch
// +kubebuilder:rbac:groups=kubevirt.dockyards.io,resources=ipamclaims/status,verbs=get;patch;update

type ClusterAPIMachineReconciler struct {
	client.Client
	APIReader      client.Reader
	newTalosClient talosMachineClientFactory

	// EnableInPlaceUpdates turns on repairing a running machine's external
	// address in place, which Cluster API in-place updates need. Without it a
	// machine whose bootstrap data gets the address late is replaced, as it always
	// was.
	EnableInPlaceUpdates bool
}

type talosMachineClient interface {
	ApplyConfiguration(context.Context, *machineapi.ApplyConfigurationRequest, ...grpc.CallOption) (*machineapi.ApplyConfigurationResponse, error)
	ActiveMachineConfiguration(context.Context) ([]byte, error)
	Close() error
}

type talosMachineClientFactory func(context.Context, []string, []byte) (talosMachineClient, error)

func (r *ClusterAPIMachineReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := ctrl.LoggerFrom(ctx)

	var machine clusterv1.Machine
	if err := r.Get(ctx, req.NamespacedName, &machine); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if machine.Spec.ClusterName == "" {
		return ctrl.Result{}, nil
	}

	clusterKey := types.NamespacedName{Namespace: machine.Namespace, Name: machine.Spec.ClusterName}

	var dockyardsCluster dockyardsv1.Cluster
	if err := r.Get(ctx, clusterKey, &dockyardsCluster); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	config, err := r.getExternalNodeConfig(&dockyardsCluster)
	if err != nil {
		return ctrl.Result{}, err
	}
	if config == nil {
		return ctrl.Result{}, nil
	}

	controlPlaneReplicas, err := r.desiredControlPlaneReplicas(ctx, clusterKey)
	if err != nil {
		if errors.Is(err, errControlPlaneRefUnavailable) {
			logger.Info("unable to determine control plane replicas", "machine", machine.Name, "cluster", clusterKey.Name, "error", err)

			return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
		}

		return ctrl.Result{}, err
	}

	clusterRange, err := newIPRange(config.Subnet, controlPlaneReplicas+controlPlaneReserveSurge)
	if err != nil {
		return ctrl.Result{}, err
	}

	isControlPlane := machineIsControlPlane(&machine)

	if !machine.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	claim, err := r.ensureDockyardsIPAMClaim(ctx, &machine, clusterKey.Name, config.Interface, config.Subnet, isControlPlane)
	if err != nil {
		return ctrl.Result{}, err
	}

	if claim.Spec.Address == "" {
		if statusErr := r.setClaimStatus(ctx, claim, ipamClaimPhasePending, "AllocatingAddress", "waiting for address allocation"); statusErr != nil {
			return ctrl.Result{}, statusErr
		}
	}

	ip, err := r.ensureClaimAddress(ctx, claim, clusterRange)
	if err != nil {
		if statusErr := r.setClaimStatus(ctx, claim, ipamClaimPhaseFailed, "AddressAllocationFailed", err.Error()); statusErr != nil {
			return ctrl.Result{}, statusErr
		}

		if errors.Is(err, errNoControlPlaneIPsAvailable) || errors.Is(err, errNoWorkerIPsAvailable) {
			logger.Info("unable to allocate IP", "machine", machine.Name, "cluster", clusterKey.Name, "error", err)

			return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
		}

		return ctrl.Result{}, err
	}

	if !r.EnableInPlaceUpdates {
		return r.reconcileBootstrapDataWithoutInPlaceUpdates(ctx, &machine, claim, clusterKey, config, ip, isControlPlane)
	}

	talosConfigRef := machine.Spec.Bootstrap.ConfigRef
	if !talosConfigRef.IsDefined() || talosConfigRef.Kind != "TalosConfig" {
		if statusErr := r.setClaimStatus(ctx, claim, ipamClaimPhaseReady, "AddressAllocated", fmt.Sprintf("allocated address %s", ip)); statusErr != nil {
			return ctrl.Result{}, statusErr
		}

		return ctrl.Result{}, nil
	}

	// A machine that needs nothing is the common case, and is decided from the
	// cache alone: no live reads and no call to the node.
	desiredAddress := fmt.Sprintf("%s/%d", ip, config.Subnet.Bits())
	if r.inPlaceConfigurationIsCurrent(ctx, &machine, claim, talosConfigRef.Name, config.Interface, desiredAddress) {
		return ctrl.Result{}, nil
	}

	var talosConfig bootstrapv1.TalosConfig
	talosConfigKey := types.NamespacedName{Namespace: machine.Namespace, Name: talosConfigRef.Name}
	reader := r.apiReader()
	if err := reader.Get(ctx, talosConfigKey, &talosConfig); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}

		return ctrl.Result{}, err
	}

	if talosConfig.Status.DataSecretName == nil {
		if statusErr := r.setClaimStatus(ctx, claim, ipamClaimPhasePending, "WaitingForBootstrapData", "waiting for Talos bootstrap data to be generated"); statusErr != nil {
			return ctrl.Result{}, statusErr
		}

		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	latestMachine := &clusterv1.Machine{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(&machine), latestMachine); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	bootstrapDataSecret := &corev1.Secret{}
	bootstrapDataSecretKey := types.NamespacedName{Namespace: machine.Namespace, Name: *talosConfig.Status.DataSecretName}
	if err := reader.Get(ctx, bootstrapDataSecretKey, bootstrapDataSecret); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}

		return ctrl.Result{}, err
	}

	bootstrapData, ok := bootstrapDataSecret.Data["value"]
	if !ok || len(bootstrapData) == 0 {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	updatedBootstrapData, changed, err := upsertLinkConfigInMachineConfig(bootstrapData, config.Interface, desiredAddress)
	if err != nil {
		return ctrl.Result{}, err
	}

	if changed {
		secretPatch := client.MergeFromWithOptions(bootstrapDataSecret.DeepCopy(), client.MergeFromWithOptimisticLock{})
		bootstrapDataSecret.Data["value"] = updatedBootstrapData

		if err := r.Patch(ctx, bootstrapDataSecret, secretPatch); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{RequeueAfter: time.Second}, nil
			}

			return ctrl.Result{}, err
		}
	}

	if !latestMachine.Status.NodeRef.IsDefined() {
		if statusErr := r.setClaimStatus(ctx, claim, ipamClaimPhaseReady, "BootstrapConfigurationReady", fmt.Sprintf("address %s is configured in bootstrap data", ip)); statusErr != nil {
			return ctrl.Result{}, statusErr
		}

		return ctrl.Result{}, nil
	}

	// Only an in-place update, or configuration that has not been applied yet,
	// needs the node. The cached check above can be out of date, so decide again
	// from the live objects.
	appliedHash := inPlaceAppliedConfigHash(config.Interface, desiredAddress, bootstrapDataSecret.Annotations[talosInPlaceConfigHashAnnotation], updatedBootstrapData)
	if !hasCAPIUpdateInProgress(latestMachine, &talosConfig) && claimRecordsAppliedConfig(claim, appliedHash) {
		return ctrl.Result{}, nil
	}

	result, err := r.applyInPlaceConfiguration(ctx, latestMachine, &talosConfig, bootstrapDataSecret, claim, updatedBootstrapData, config.Interface, desiredAddress, clusterKey)
	if err != nil {
		return r.handleApplyError(ctx, claim, latestMachine.Name, result, err)
	}

	return result, nil
}

// handleApplyError records a failed attempt to configure a running machine on its
// claim and decides whether it is retried.
//
// Transient Talos API errors are always retried. While a CAPI update is pending
// (RequeueAfter is set) every error is retried, since the node configuration is
// expected to change underneath us. Anything else is permanent and is returned,
// which the controller runtime logs as an error.
func (r *ClusterAPIMachineReconciler) handleApplyError(
	ctx context.Context,
	claim *dockyardskubevirtv1.DockyardsIPAMClaim,
	machineName string,
	result ctrl.Result,
	applyErr error,
) (ctrl.Result, error) {
	var transientErr *transientTalosError

	retry := errors.As(applyErr, &transientErr) || result.RequeueAfter > 0

	phase, reason := ipamClaimPhaseFailed, "ConfigurationApplyFailed"
	if retry {
		phase, reason = ipamClaimPhasePending, "RetryingIPConfiguration"
	}

	statusErr := r.setClaimStatus(ctx, claim, phase, reason, applyErr.Error())
	if statusErr != nil {
		return ctrl.Result{}, fmt.Errorf("%w (also failed to update IPAM claim status: %v)", applyErr, statusErr)
	}

	if !retry {
		return result, applyErr
	}

	// Expected while a node reboots or an update is pending, so this is not an error.
	ctrl.LoggerFrom(ctx).Info("retrying external IP repair", "machine", machineName, "reason", applyErr.Error())

	if result.RequeueAfter == 0 {
		result.RequeueAfter = externalIPRetryInterval
	}

	return result, nil
}

// transientTalosError marks an error from the Talos API that is expected to
// resolve by itself, such as an unreachable or restarting node.
type transientTalosError struct {
	err error
}

func (e *transientTalosError) Error() string {
	return e.err.Error()
}

func (e *transientTalosError) Unwrap() error {
	return e.err
}

func isTransientTalosError(err error) bool {
	if err == nil {
		return false
	}

	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}

	if s, ok := status.FromError(err); ok {
		switch s.Code() {
		case codes.Unavailable, codes.DeadlineExceeded:
			return true
		}
	}

	var netErr net.Error

	return errors.As(err, &netErr)
}

// wrapTalosError marks err as transient when it is a retryable Talos API
// error and otherwise returns it unchanged.
func wrapTalosError(err error) error {
	if isTransientTalosError(err) {
		return &transientTalosError{err: err}
	}

	return err
}

// claimRecordsAppliedConfig reports whether the claim says the configuration with
// this hash has been applied to the running machine.
func claimRecordsAppliedConfig(claim *dockyardskubevirtv1.DockyardsIPAMClaim, hash string) bool {
	return claim.Status.Phase == ipamClaimPhaseReady &&
		claim.Status.Reason == ipamClaimReasonConfigurationApplied &&
		claim.Status.AppliedConfigHash == hash
}

// inPlaceConfigurationIsCurrent reports, from the cache alone, that a running
// machine needs nothing: no in-place update is marked, and the claim records that
// the configuration the bootstrap data holds now has been applied.
//
// It is a shortcut and only ever says yes when it is sure. Anything unexpected,
// such as a missing object or an address that is not in the bootstrap data yet,
// means no, and the full check runs.
func (r *ClusterAPIMachineReconciler) inPlaceConfigurationIsCurrent(
	ctx context.Context,
	machine *clusterv1.Machine,
	claim *dockyardskubevirtv1.DockyardsIPAMClaim,
	talosConfigName,
	interfaceName,
	addressWithPrefix string,
) bool {
	if !machine.Status.NodeRef.IsDefined() || claim.Status.AppliedConfigHash == "" {
		return false
	}

	var talosConfig bootstrapv1.TalosConfig
	if err := r.Get(ctx, types.NamespacedName{Namespace: machine.Namespace, Name: talosConfigName}, &talosConfig); err != nil {
		return false
	}

	if talosConfig.Status.DataSecretName == nil || hasCAPIUpdateInProgress(machine, &talosConfig) {
		return false
	}

	var secret corev1.Secret
	if err := r.Get(ctx, types.NamespacedName{Namespace: machine.Namespace, Name: *talosConfig.Status.DataSecretName}, &secret); err != nil {
		return false
	}

	updated, changed, err := upsertLinkConfigInMachineConfig(secret.Data["value"], interfaceName, addressWithPrefix)
	if err != nil || changed {
		return false
	}

	return claimRecordsAppliedConfig(claim, inPlaceAppliedConfigHash(interfaceName, addressWithPrefix, secret.Annotations[talosInPlaceConfigHashAnnotation], updated))
}

// reconcileBootstrapDataWithoutInPlaceUpdates is what happened to a machine before
// in-place updates, and is what still happens while they are not enabled. The
// allocated address goes into the bootstrap data a machine boots with. A machine
// that is already running has missed it, and is deleted so that it is replaced by
// one that boots with it.
func (r *ClusterAPIMachineReconciler) reconcileBootstrapDataWithoutInPlaceUpdates(
	ctx context.Context,
	machine *clusterv1.Machine,
	claim *dockyardskubevirtv1.DockyardsIPAMClaim,
	clusterKey types.NamespacedName,
	config *externalNodeConfig,
	ip netip.Addr,
	isControlPlane bool,
) (ctrl.Result, error) {
	if statusErr := r.setClaimStatus(
		ctx,
		claim,
		ipamClaimPhaseReady,
		"AddressAllocated",
		fmt.Sprintf("allocated address %s", ip),
	); statusErr != nil {
		return ctrl.Result{}, statusErr
	}

	talosConfigRef := machine.Spec.Bootstrap.ConfigRef
	if !talosConfigRef.IsDefined() || talosConfigRef.Kind != "TalosConfig" {
		return ctrl.Result{}, nil
	}

	var talosConfig bootstrapv1.TalosConfig
	talosConfigKey := types.NamespacedName{Namespace: machine.Namespace, Name: talosConfigRef.Name}
	if err := r.Get(ctx, talosConfigKey, &talosConfig); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	if talosConfig.Status.DataSecretName == nil {
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	bootstrapDataSecret := &corev1.Secret{}
	bootstrapDataSecretKey := types.NamespacedName{Namespace: machine.Namespace, Name: *talosConfig.Status.DataSecretName}
	if err := r.Get(ctx, bootstrapDataSecretKey, bootstrapDataSecret); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	bootstrapData, ok := bootstrapDataSecret.Data["value"]
	if !ok {
		return ctrl.Result{}, nil
	}

	desiredAddress := fmt.Sprintf("%s/%d", ip, config.Subnet.Bits())
	updatedBootstrapData, changed, err := upsertLinkConfigInMachineConfig(bootstrapData, config.Interface, desiredAddress)
	if err != nil {
		return ctrl.Result{}, err
	}

	if !changed {
		return ctrl.Result{}, nil
	}

	secretPatch := client.MergeFrom(bootstrapDataSecret.DeepCopy())
	bootstrapDataSecret.Data["value"] = updatedBootstrapData

	if err := r.Patch(ctx, bootstrapDataSecret, secretPatch); err != nil {
		return ctrl.Result{}, err
	}

	if machine.Status.NodeRef.IsDefined() {
		if err := r.reconcileLatePatchMachine(ctx, machine, clusterKey.Name, isControlPlane); err != nil {
			return ctrl.Result{}, err
		}

		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	return ctrl.Result{}, nil
}

func (r *ClusterAPIMachineReconciler) reconcileLatePatchMachine(ctx context.Context, machine *clusterv1.Machine, clusterName string, isControlPlane bool) error {
	deletingRoleMachine, err := r.hasDeletingMachineInRole(ctx, machine.Namespace, clusterName, isControlPlane, machine.Name)
	if err != nil {
		return err
	}

	if deletingRoleMachine {
		return nil
	}

	return r.Delete(ctx, machine)
}

func (r *ClusterAPIMachineReconciler) hasDeletingMachineInRole(ctx context.Context, namespace, clusterName string, isControlPlane bool, exceptName string) (bool, error) {
	var machineList clusterv1.MachineList

	err := r.List(
		ctx,
		&machineList,
		client.InNamespace(namespace),
		client.MatchingLabels{clusterv1.ClusterNameLabel: clusterName},
	)
	if err != nil {
		return false, err
	}

	for i := range machineList.Items {
		m := &machineList.Items[i]
		if m.Name == exceptName {
			continue
		}

		if m.DeletionTimestamp.IsZero() {
			continue
		}

		if machineIsControlPlane(m) == isControlPlane {
			return true, nil
		}
	}

	return false, nil
}

func (r *ClusterAPIMachineReconciler) apiReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}

	return r.Client
}

func hasCAPIUpdateInProgress(objects ...metav1.Object) bool {
	for _, object := range objects {
		if object == nil {
			continue
		}

		annotations := object.GetAnnotations()
		if _, ok := annotations[clusterv1.UpdateInProgressAnnotation]; ok {
			return true
		}

		for hook := range strings.SplitSeq(annotations[pendingHooksAnnotation], ",") {
			if strings.TrimSpace(hook) == updateMachineHookName {
				return true
			}
		}
	}

	return false
}

func (r *ClusterAPIMachineReconciler) applyInPlaceConfiguration(
	ctx context.Context,
	machine *clusterv1.Machine,
	talosConfig *bootstrapv1.TalosConfig,
	bootstrapSecret *corev1.Secret,
	claim *dockyardskubevirtv1.DockyardsIPAMClaim,
	bootstrapData []byte,
	interfaceName,
	addressWithPrefix string,
	clusterKey types.NamespacedName,
) (ctrl.Result, error) {
	reader := r.apiReader()
	latestMachine := &clusterv1.Machine{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(machine), latestMachine); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	latestTalosConfig := &bootstrapv1.TalosConfig{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(talosConfig), latestTalosConfig); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !latestMachine.DeletionTimestamp.IsZero() {
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	result := ctrl.Result{}
	if hasCAPIUpdateInProgress(latestMachine, latestTalosConfig) {
		// CABPT may reapply regenerated config without the allocated address. Keep checking
		// the active config until the update finishes, even if we repaired it before.
		result.RequeueAfter = externalIPRepairInterval
	}

	configHash := inPlaceAppliedConfigHash(interfaceName, addressWithPrefix, bootstrapSecret.Annotations[talosInPlaceConfigHashAnnotation], bootstrapData)
	endpoints := talosMachineEndpoints(latestMachine)
	if len(endpoints) == 0 {
		if err := r.setClaimStatus(ctx, claim, ipamClaimPhasePending, "WaitingForMachineAddress", "waiting for a Talos API address on the running machine"); err != nil {
			return ctrl.Result{}, err
		}

		if result.RequeueAfter == 0 {
			result.RequeueAfter = 10 * time.Second
		}

		return result, nil
	}

	talosConfigSecret := &corev1.Secret{}
	talosConfigSecretKey := types.NamespacedName{Namespace: clusterKey.Namespace, Name: clusterKey.Name + "-talosconfig"}
	if err := reader.Get(ctx, talosConfigSecretKey, talosConfigSecret); err != nil {
		return ctrl.Result{}, fmt.Errorf("get talosconfig secret %s/%s: %w", talosConfigSecretKey.Namespace, talosConfigSecretKey.Name, err)
	}
	talosConfigData, ok := talosConfigSecret.Data["talosconfig"]
	if !ok || len(talosConfigData) == 0 {
		return ctrl.Result{}, fmt.Errorf("talosconfig secret %s/%s has no talosconfig data", talosConfigSecretKey.Namespace, talosConfigSecretKey.Name)
	}

	factory := r.newTalosClient
	if factory == nil {
		factory = newTalosMachineClient
	}
	talosCtx, cancel := context.WithTimeout(ctx, externalIPTalosTimeout)
	defer cancel()
	node, err := factory(talosCtx, endpoints, talosConfigData)
	if err != nil {
		return result, wrapTalosError(fmt.Errorf("create Talos API client for machine %s/%s: %w", latestMachine.Namespace, latestMachine.Name, err))
	}
	defer node.Close() // best effort; ApplyConfiguration's result is authoritative

	activeConfig, err := node.ActiveMachineConfiguration(talosCtx)
	if err != nil {
		return result, wrapTalosError(fmt.Errorf("read active Talos configuration from machine %s/%s: %w", latestMachine.Namespace, latestMachine.Name, err))
	}

	updatedActiveConfig, changed, err := upsertLinkConfigInMachineConfig(activeConfig, interfaceName, addressWithPrefix)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("update active Talos LinkConfig for machine %s/%s: %w", latestMachine.Namespace, latestMachine.Name, err)
	}

	if changed {
		if err := r.setClaimStatus(ctx, claim, ipamClaimPhasePending, "ApplyingConfiguration", fmt.Sprintf("applying address %s to the running machine", addressWithPrefix)); err != nil {
			return ctrl.Result{}, err
		}
		applyCtx, applyCancel := context.WithTimeout(ctx, externalIPTalosApplyTimeout)
		defer applyCancel()

		if _, err := node.ApplyConfiguration(applyCtx, &machineapi.ApplyConfigurationRequest{
			Data: updatedActiveConfig,
			Mode: machineapi.ApplyConfigurationRequest_NO_REBOOT,
		}); err != nil {
			return result, wrapTalosError(fmt.Errorf("apply in-place Talos configuration to machine %s/%s: %w", latestMachine.Namespace, latestMachine.Name, err))
		}
		ctrl.LoggerFrom(ctx).Info("restored external node IP", "machine", latestMachine.Name, "interface", interfaceName, "address", addressWithPrefix)
	}

	if err := r.setClaimAppliedConfig(ctx, claim, configHash, addressWithPrefix); err != nil {
		return ctrl.Result{}, err
	}

	return result, nil
}

func newTalosMachineClient(ctx context.Context, endpoints []string, configData []byte) (talosMachineClient, error) {
	cfg, err := talosconfig.FromBytes(configData)
	if err != nil {
		return nil, fmt.Errorf("parse talosconfig: %w", err)
	}

	client, err := talosclient.New(ctx,
		talosclient.WithDefaultGRPCDialOptions(),
		talosclient.WithEndpoints(endpoints...),
		talosclient.WithConfig(cfg),
	)
	if err != nil {
		return nil, err
	}

	return &talosMachineClientAdapter{client: client}, nil
}

type talosMachineClientAdapter struct {
	client *talosclient.Client
}

func (c *talosMachineClientAdapter) ApplyConfiguration(ctx context.Context, request *machineapi.ApplyConfigurationRequest, options ...grpc.CallOption) (*machineapi.ApplyConfigurationResponse, error) {
	return c.client.ApplyConfiguration(ctx, request, options...)
}

func (c *talosMachineClientAdapter) ActiveMachineConfiguration(ctx context.Context) ([]byte, error) {
	active, err := c.client.COSI.Get(ctx, resource.NewMetadata(
		configres.NamespaceName,
		configres.MachineConfigType,
		configres.ActiveID,
		resource.VersionUndefined,
	))
	if err != nil {
		return nil, err
	}

	machineConfig, ok := active.(*configres.MachineConfig)
	if !ok {
		return nil, fmt.Errorf("unexpected active machine configuration type %T", active)
	}

	data, err := machineConfig.Provider().Bytes()
	if err != nil {
		return nil, err
	}

	return data, nil
}

func (c *talosMachineClientAdapter) Close() error {
	return c.client.Close()
}

func talosMachineEndpoints(machine *clusterv1.Machine) []string {
	seen := make(map[string]struct{}, len(machine.Status.Addresses))
	endpoints := make([]string, 0, len(machine.Status.Addresses))
	for _, address := range machine.Status.Addresses {
		if address.Type != clusterv1.MachineInternalIP && address.Type != clusterv1.MachineExternalIP {
			continue
		}

		parsed, err := netip.ParseAddr(strings.TrimSpace(address.Address))
		if err != nil {
			continue
		}

		endpoint := parsed.String()
		if _, ok := seen[endpoint]; ok {
			continue
		}

		seen[endpoint] = struct{}{}
		endpoints = append(endpoints, endpoint)
	}

	return endpoints
}

func inPlaceAppliedConfigHash(interfaceName, addressWithPrefix, sourceConfigHash string, bootstrapData []byte) string {
	input := []byte(interfaceName + "\x00" + addressWithPrefix + "\x00" + sourceConfigHash + "\x00")
	input = append(input, bootstrapData...)
	hash := sha256.Sum256(input)

	return fmt.Sprintf("%x", hash)
}

func (r *ClusterAPIMachineReconciler) getExternalNodeConfig(cluster *dockyardsv1.Cluster) (*externalNodeConfig, error) {
	subnetRaw := cluster.Spec.Advanced.Kubevirt.Talos.ExternalNodeIPv4Subnet
	if subnetRaw == "" {
		return nil, nil
	}

	subnet, err := netip.ParsePrefix(subnetRaw)
	if err != nil {
		return nil, fmt.Errorf("invalid externalNodeIPv4Subnet %q: %w", subnetRaw, err)
	}

	if !subnet.Addr().Is4() {
		return nil, fmt.Errorf("externalNodeIPv4Subnet %q is not IPv4", subnetRaw)
	}

	interfaceName := cluster.Spec.Advanced.Kubevirt.Talos.ExternalNodeInterface

	if interfaceName == "" {
		interfaceName = defaultExternalNodeInterface
	}

	return &externalNodeConfig{Subnet: subnet.Masked(), Interface: interfaceName}, nil
}

func (r *ClusterAPIMachineReconciler) desiredControlPlaneReplicas(ctx context.Context, clusterKey types.NamespacedName) (int, error) {
	cluster := &clusterv1.Cluster{}
	if err := r.Get(ctx, clusterKey, cluster); err != nil {
		if apierrors.IsNotFound(err) {
			return 0, fmt.Errorf("%w: cluster %s/%s not found", errControlPlaneRefUnavailable, clusterKey.Namespace, clusterKey.Name)
		}

		return 0, err
	}

	if !cluster.Spec.ControlPlaneRef.IsDefined() {
		return 0, fmt.Errorf("%w: cluster %s/%s has no controlPlaneRef", errControlPlaneRefUnavailable, cluster.Namespace, cluster.Name)
	}

	if cluster.Spec.ControlPlaneRef.Kind != "TalosControlPlane" {
		return 0, fmt.Errorf(
			"%w: cluster %s/%s controlPlaneRef kind %q is unsupported",
			errControlPlaneRefUnavailable,
			cluster.Namespace,
			cluster.Name,
			cluster.Spec.ControlPlaneRef.Kind,
		)
	}

	controlPlaneNamespace := cluster.Namespace

	controlPlane := &controlplanev1.TalosControlPlane{}
	controlPlaneKey := types.NamespacedName{Name: cluster.Spec.ControlPlaneRef.Name, Namespace: controlPlaneNamespace}

	if err := r.Get(ctx, controlPlaneKey, controlPlane); err != nil {
		if apierrors.IsNotFound(err) {
			return 0, fmt.Errorf(
				"%w: taloscontrolplane %s/%s not found",
				errControlPlaneRefUnavailable,
				controlPlaneKey.Namespace,
				controlPlaneKey.Name,
			)
		}

		return 0, err
	}

	replicas := int(controlPlane.Spec.GetReplicas())
	if replicas < 1 {
		return 0, fmt.Errorf(
			"%w: taloscontrolplane %s/%s has invalid replicas=%d",
			errControlPlaneRefUnavailable,
			controlPlaneKey.Namespace,
			controlPlaneKey.Name,
			replicas,
		)
	}

	return replicas, nil
}

func (r *ClusterAPIMachineReconciler) ensureDockyardsIPAMClaim(
	ctx context.Context,
	machine *clusterv1.Machine,
	clusterName,
	ifName string,
	subnet netip.Prefix,
	controlPlane bool,
) (*dockyardskubevirtv1.DockyardsIPAMClaim, error) {
	claimKey := types.NamespacedName{Namespace: machine.Namespace, Name: machineIPAMClaimName(machine.Name)}
	claim := &dockyardskubevirtv1.DockyardsIPAMClaim{}
	err := r.Get(ctx, claimKey, claim)
	if apierrors.IsNotFound(err) {
		claim = &dockyardskubevirtv1.DockyardsIPAMClaim{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: machine.Namespace,
				Name:      machineIPAMClaimName(machine.Name),
				OwnerReferences: []metav1.OwnerReference{
					machineOwnerReference(machine),
				},
			},
			Spec: dockyardskubevirtv1.DockyardsIPAMClaimSpec{
				ClusterName:  clusterName,
				MachineName:  machine.Name,
				Interface:    ifName,
				Subnet:       subnet.String(),
				ControlPlane: controlPlane,
			},
		}

		if err := r.Create(ctx, claim); err != nil {
			return nil, err
		}

		return claim, nil
	}

	if err != nil {
		return nil, err
	}

	patch := client.MergeFrom(claim.DeepCopy())
	changed := false

	if claim.Spec.ClusterName != clusterName {
		claim.Spec.ClusterName = clusterName
		changed = true
	}

	if claim.Spec.MachineName != machine.Name {
		claim.Spec.MachineName = machine.Name
		changed = true
	}

	if claim.Spec.Interface != ifName {
		claim.Spec.Interface = ifName
		changed = true
	}

	if claim.Spec.Subnet != subnet.String() {
		claim.Spec.Subnet = subnet.String()
		changed = true
	}

	if claim.Spec.ControlPlane != controlPlane {
		claim.Spec.ControlPlane = controlPlane
		changed = true
	}

	if !machineOwnerReferenceExists(claim.OwnerReferences, machine.UID) {
		claim.OwnerReferences = []metav1.OwnerReference{machineOwnerReference(machine)}
		changed = true
	}

	if changed {
		if err := r.Patch(ctx, claim, patch); err != nil {
			return nil, err
		}
	}

	return claim, nil
}

func (r *ClusterAPIMachineReconciler) ensureClaimAddress(ctx context.Context, claim *dockyardskubevirtv1.DockyardsIPAMClaim, subnet ipRange) (netip.Addr, error) {
	if claim.Spec.Address != "" {
		ip, err := netip.ParseAddr(claim.Spec.Address)
		if err != nil {
			return netip.Addr{}, fmt.Errorf("invalid dockyards ipam claim address %q: %w", claim.Spec.Address, err)
		}

		if !ip.Is4() {
			return netip.Addr{}, fmt.Errorf("invalid non-ipv4 address in dockyards ipam claim: %q", claim.Spec.Address)
		}

		return ip, nil
	}

	ip, err := r.allocateClaimAddress(ctx, claim.Namespace, claim.Name, claim.Spec.ClusterName, claim.Spec.ControlPlane, subnet)
	if err != nil {
		return netip.Addr{}, err
	}

	patch := client.MergeFrom(claim.DeepCopy())
	claim.Spec.Address = ip.String()

	if err := r.Patch(ctx, claim, patch); err != nil {
		return netip.Addr{}, err
	}

	return ip, nil
}

func (r *ClusterAPIMachineReconciler) setClaimStatus(
	ctx context.Context,
	claim *dockyardskubevirtv1.DockyardsIPAMClaim,
	phase,
	reason,
	message string,
) error {
	if claim.Status.Phase == phase &&
		claim.Status.Reason == reason &&
		claim.Status.Message == message &&
		claim.Status.ObservedGeneration == claim.Generation {
		return nil
	}

	claimPatch := client.MergeFrom(claim.DeepCopy())
	claim.Status.Phase = phase
	claim.Status.Reason = reason
	claim.Status.Message = message
	claim.Status.ObservedGeneration = claim.Generation

	return r.Status().Patch(ctx, claim, claimPatch)
}

func (r *ClusterAPIMachineReconciler) setClaimAppliedConfig(ctx context.Context, claim *dockyardskubevirtv1.DockyardsIPAMClaim, hash, addressWithPrefix string) error {
	message := fmt.Sprintf("address %s is applied to the running machine", addressWithPrefix)
	if claim.Status.Phase == ipamClaimPhaseReady &&
		claim.Status.Reason == ipamClaimReasonConfigurationApplied &&
		claim.Status.Message == message &&
		claim.Status.ObservedGeneration == claim.Generation &&
		claim.Status.AppliedConfigHash == hash {
		return nil
	}

	claimPatch := client.MergeFromWithOptions(claim.DeepCopy(), client.MergeFromWithOptimisticLock{})
	claim.Status.Phase = ipamClaimPhaseReady
	claim.Status.Reason = ipamClaimReasonConfigurationApplied
	claim.Status.Message = message
	claim.Status.ObservedGeneration = claim.Generation
	claim.Status.AppliedConfigHash = hash

	return r.Status().Patch(ctx, claim, claimPatch)
}

func (r *ClusterAPIMachineReconciler) allocateClaimAddress(
	ctx context.Context,
	namespace,
	exceptClaimName,
	clusterName string,
	controlPlane bool,
	subnet ipRange,
) (netip.Addr, error) {
	var claimList dockyardskubevirtv1.DockyardsIPAMClaimList
	err := r.List(ctx, &claimList, client.InNamespace(namespace))
	if err != nil {
		return netip.Addr{}, err
	}

	inUse := map[netip.Addr]struct{}{}
	for _, claim := range claimList.Items {
		if claim.Name == exceptClaimName {
			continue
		}

		if claim.Spec.ClusterName != clusterName || claim.Spec.Address == "" {
			continue
		}

		ip, err := netip.ParseAddr(claim.Spec.Address)
		if err != nil {
			return netip.Addr{}, fmt.Errorf("invalid address %q in dockyards ipam claim %s/%s: %w", claim.Spec.Address, claim.Namespace, claim.Name, err)
		}

		if !ip.Is4() {
			return netip.Addr{}, fmt.Errorf("non-ipv4 address %q in dockyards ipam claim %s/%s", claim.Spec.Address, claim.Namespace, claim.Name)
		}

		inUse[ip] = struct{}{}
	}

	return nextAvailableIP(controlPlane, inUse, subnet)
}

func nextAvailableIP(controlPlane bool, inUse map[netip.Addr]struct{}, subnet ipRange) (netip.Addr, error) {
	if controlPlane {
		for addr := subnet.controlPlaneStart; addr.Compare(subnet.controlPlaneEnd) != 1; addr = addr.Next() {
			if _, exists := inUse[addr]; exists {
				continue
			}

			return addr, nil
		}

		return netip.Addr{}, errNoControlPlaneIPsAvailable
	}

	for addr := subnet.workerStart; addr.Compare(subnet.workerEnd) != 1; addr = addr.Next() {
		if _, exists := inUse[addr]; exists {
			continue
		}

		return addr, nil
	}

	return netip.Addr{}, errNoWorkerIPsAvailable
}

func (r *ClusterAPIMachineReconciler) dockyardsClusterToMachines(ctx context.Context, obj client.Object) []ctrl.Request {
	cluster, ok := obj.(*dockyardsv1.Cluster)
	if !ok {
		return nil
	}

	var machineList clusterv1.MachineList
	err := r.List(
		ctx,
		&machineList,
		client.InNamespace(cluster.Namespace),
		client.MatchingLabels{clusterv1.ClusterNameLabel: cluster.Name},
	)
	if err != nil {
		return nil
	}

	requests := make([]ctrl.Request, 0, len(machineList.Items))
	for i := range machineList.Items {
		machine := &machineList.Items[i]
		requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(machine)})
	}

	return requests
}

func (r *ClusterAPIMachineReconciler) SetupWithManager(m ctrl.Manager) error {
	scheme := m.GetScheme()

	_ = bootstrapv1.AddToScheme(scheme)
	_ = clusterv1.AddToScheme(scheme)
	_ = controlplanev1.AddToScheme(scheme)
	_ = dockyardskubevirtv1.AddToScheme(scheme)
	_ = dockyardsv1.AddToScheme(scheme)

	return ctrl.NewControllerManagedBy(m).
		For(&clusterv1.Machine{}).
		Watches(
			&dockyardsv1.Cluster{},
			handler.EnqueueRequestsFromMapFunc(r.dockyardsClusterToMachines),
		).
		Complete(r)
}

func machineIsControlPlane(machine *clusterv1.Machine) bool {
	_, ok := machine.Labels[clusterv1.MachineControlPlaneLabel]

	return ok
}

func machineIPAMClaimName(machineName string) string {
	return machineName + ipamClaimNameSuffix
}

type externalNodeConfig struct {
	Subnet    netip.Prefix
	Interface string
}

func machineOwnerReference(machine *clusterv1.Machine) metav1.OwnerReference {
	controller := false
	blockOwnerDeletion := false

	return metav1.OwnerReference{
		APIVersion:         clusterv1.GroupVersion.String(),
		Kind:               "Machine",
		Name:               machine.Name,
		UID:                machine.UID,
		Controller:         &controller,
		BlockOwnerDeletion: &blockOwnerDeletion,
	}
}

func machineOwnerReferenceExists(ownerReferences []metav1.OwnerReference, uid types.UID) bool {
	for _, ownerReference := range ownerReferences {
		if ownerReference.UID == uid {
			return true
		}
	}

	return false
}

type ipRange struct {
	controlPlaneStart netip.Addr
	controlPlaneEnd   netip.Addr
	workerStart       netip.Addr
	workerEnd         netip.Addr
}

func newIPRange(prefix netip.Prefix, controlPlaneReserved int) (ipRange, error) {
	if controlPlaneReserved < 1 {
		controlPlaneReserved = 1
	}

	networkAddr := prefix.Addr()

	usable := big.NewInt(0).SetBit(big.NewInt(0), networkAddr.BitLen()-prefix.Bits(), 1)
	usable.Sub(usable, big.NewInt(1))

	// The last address of an IPv4 prefix is reserved for broadcast and not usable.
	if networkAddr.Is4() {
		usable.Sub(usable, big.NewInt(1))
	}

	// There is no support for adding addresses together in the standard library.
	// The address is converted to a byte slice to allow integer arithmetic.
	b := networkAddr.AsSlice()
	end := big.NewInt(0).SetBytes(b)
	end.Add(end, usable)

	workerEnd, ok := netip.AddrFromSlice(end.Bytes())
	if !ok {
		return ipRange{}, fmt.Errorf("unexpected result parsing bytes as address")
	}

	// First usable address of prefix is assumed to be reserved for a gateway.
	// Is only calculated to get the address after the first usable one.
	firstUsable := networkAddr.Next()

	// Control plane range starts after the first usable address.
	controlPlaneStart := firstUsable.Next()
	b = controlPlaneStart.AsSlice()
	end = new(big.Int).SetBytes(b)
	end.Add(end, new(big.Int).SetUint64(uint64(controlPlaneReserved-1)))

	controlPlaneEnd, ok := netip.AddrFromSlice(end.Bytes())
	if !ok {
		return ipRange{}, fmt.Errorf("unexpected result parsing bytes as address")
	}

	workerStart := controlPlaneEnd.Next()

	if workerStart.Compare(workerEnd) == 1 {
		return ipRange{}, fmt.Errorf("subnet %q too small for reserved gateway and control-plane addresses", prefix)
	}

	return ipRange{
		controlPlaneStart: controlPlaneStart,
		controlPlaneEnd:   controlPlaneEnd,
		workerStart:       workerStart,
		workerEnd:         workerEnd,
	}, nil
}

func upsertLinkConfigPatch(patches []string, interfaceName, addressWithPrefix string) ([]string, bool, error) {
	updated := slices.Clone(patches)
	for i := range updated {
		document := map[string]any{}
		if err := yaml.Unmarshal([]byte(updated[i]), &document); err != nil {
			continue
		}

		kind, _, err := unstructured.NestedString(document, "kind")
		if err != nil || kind != "LinkConfig" {
			continue
		}

		name, _, err := unstructured.NestedString(document, "name")
		if err != nil || name != interfaceName {
			continue
		}

		updatedDoc, changed, err := setLinkConfigAddress(document, interfaceName, addressWithPrefix)
		if err != nil {
			return nil, false, err
		}

		if !changed {
			return patches, false, nil
		}

		raw, err := yaml.Marshal(updatedDoc)
		if err != nil {
			return nil, false, err
		}

		updated[i] = string(raw)

		return updated, true, nil
	}

	newDoc := map[string]any{}
	updatedDoc, _, err := setLinkConfigAddress(newDoc, interfaceName, addressWithPrefix)
	if err != nil {
		return nil, false, err
	}

	raw, err := yaml.Marshal(updatedDoc)
	if err != nil {
		return nil, false, err
	}

	updated = append(updated, string(raw))

	return updated, true, nil
}

func upsertLinkConfigInMachineConfig(data []byte, interfaceName, addressWithPrefix string) ([]byte, bool, error) {
	documents, err := decodeYAMLDocuments(data)
	if err != nil {
		return nil, false, err
	}

	stringDocs := make([]string, 0, len(documents))
	for _, doc := range documents {
		raw, err := yaml.Marshal(doc)
		if err != nil {
			return nil, false, err
		}

		stringDocs = append(stringDocs, string(raw))
	}

	updatedDocs, changed, err := upsertLinkConfigPatch(stringDocs, interfaceName, addressWithPrefix)
	if err != nil {
		return nil, false, err
	}

	if !changed {
		return data, false, nil
	}

	updatedData, err := encodeYAMLDocuments(updatedDocs)
	if err != nil {
		return nil, false, err
	}

	return updatedData, true, nil
}

func decodeYAMLDocuments(data []byte) ([]map[string]any, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	result := []map[string]any{}

	for {
		document := map[string]any{}
		err := decoder.Decode(&document)
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return nil, err
		}

		if len(document) == 0 {
			continue
		}

		result = append(result, document)
	}

	return result, nil
}

func encodeYAMLDocuments(documents []string) ([]byte, error) {
	buffer := bytes.NewBuffer(nil)
	encoder := yaml.NewEncoder(buffer)

	for _, document := range documents {
		decoded := map[string]any{}
		if err := yaml.Unmarshal([]byte(document), &decoded); err != nil {
			return nil, err
		}

		if err := encoder.Encode(decoded); err != nil {
			return nil, err
		}
	}

	if err := encoder.Close(); err != nil {
		return nil, err
	}

	return buffer.Bytes(), nil
}

func setLinkConfigAddress(doc map[string]any, interfaceName, addressWithPrefix string) (map[string]any, bool, error) {
	desiredPrefix, err := netip.ParsePrefix(addressWithPrefix)
	if err != nil {
		return nil, false, err
	}

	addresses, found, err := unstructured.NestedSlice(doc, "addresses")
	if err != nil {
		return nil, false, err
	}
	if !found {
		addresses = nil
	}

	hadUp := false
	up := true
	if value, upFound, err := unstructured.NestedBool(doc, "up"); err == nil && upFound {
		hadUp = true
		up = value
	} else if err != nil {
		return nil, false, err
	}

	changed := false
	managedSubnet := desiredPrefix.Masked()

	nextAddresses := make([]any, 0, len(addresses)+1)
	foundDesired := false

	for _, entry := range addresses {
		addrMap, ok := entry.(map[string]any)
		if !ok {
			nextAddresses = append(nextAddresses, entry)

			continue
		}

		valueRaw, ok := addrMap["address"]
		if !ok {
			nextAddresses = append(nextAddresses, entry)

			continue
		}

		value, ok := valueRaw.(string)
		if !ok {
			nextAddresses = append(nextAddresses, entry)

			continue
		}

		existingPrefix, err := netip.ParsePrefix(value)
		if err != nil {
			nextAddresses = append(nextAddresses, entry)

			continue
		}

		if existingPrefix == desiredPrefix {
			foundDesired = true
			nextAddresses = append(nextAddresses, entry)

			continue
		}

		if existingPrefix.Bits() == desiredPrefix.Bits() && managedSubnet.Contains(existingPrefix.Addr()) {
			changed = true

			continue
		}

		nextAddresses = append(nextAddresses, entry)
	}

	if !foundDesired {
		nextAddresses = append(nextAddresses, map[string]any{"address": addressWithPrefix})
		changed = true
	}

	if !hadUp {
		up = true
		changed = true
	}

	if apiVersion, found, _ := unstructured.NestedString(doc, "apiVersion"); !found || apiVersion != "v1alpha1" {
		changed = true
	}

	if kind, found, _ := unstructured.NestedString(doc, "kind"); !found || kind != "LinkConfig" {
		changed = true
	}

	if name, found, _ := unstructured.NestedString(doc, "name"); !found || name != interfaceName {
		changed = true
	}

	if err := unstructured.SetNestedField(doc, "v1alpha1", "apiVersion"); err != nil {
		return nil, false, err
	}

	if err := unstructured.SetNestedField(doc, "LinkConfig", "kind"); err != nil {
		return nil, false, err
	}

	if err := unstructured.SetNestedField(doc, interfaceName, "name"); err != nil {
		return nil, false, err
	}

	if err := unstructured.SetNestedField(doc, up, "up"); err != nil {
		return nil, false, err
	}

	if err := unstructured.SetNestedSlice(doc, nextAddresses, "addresses"); err != nil {
		return nil, false, err
	}

	return doc, changed, nil
}
