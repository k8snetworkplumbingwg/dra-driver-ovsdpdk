/*
 * Copyright 2026 Red Hat, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package controllers

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	"k8s.io/klog/v2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	ovsdpdkdrav1alpha1 "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/api/ovsdpdkdra/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/devicestate"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/portconfig"
	dratypes "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/types"
)

const (
	// portConfigRetryQueueSize bounds the finalizer releases waiting to be
	// retried before the controller picks them up.
	portConfigRetryQueueSize = 128

	// Reasons and action of the Events emitted on OvsDpdkPortConfig objects.
	portConfigApplyFailedReason = "ApplyFailed"
	portConfigAppliedReason     = "Applied"
	portConfigApplyAction       = "ApplyToPorts"
)

// OvsDpdkPortConfigReconciler reconciles OvsDpdkPortConfig objects, in every
// namespace. It keeps this node's finalizer in step with the port configs the
// node's prepared ports use, and applies spec changes to those ports in
// place.
type OvsDpdkPortConfigReconciler struct {
	client.Client
	log                klog.Logger
	nodeName           string
	portConfigs        *portconfig.Client
	deviceStateManager *devicestate.DeviceState
	recorder           events.EventRecorder
}

// NewOvsDpdkPortConfigReconciler creates a new OvsDpdkPortConfigReconciler.
// c is the cached manager client, portConfigs the port config client of this
// node and recorder the recorder of the Events emitted on port configs.
func NewOvsDpdkPortConfigReconciler(
	c client.Client,
	nodeName string,
	portConfigs *portconfig.Client,
	deviceStateManager *devicestate.DeviceState,
	recorder events.EventRecorder,
) *OvsDpdkPortConfigReconciler {
	return &OvsDpdkPortConfigReconciler{
		Client:             c,
		log:                klog.Background().WithName("OvsDpdkPortConfigReconciler"),
		nodeName:           nodeName,
		portConfigs:        portConfigs,
		deviceStateManager: deviceStateManager,
		recorder:           recorder,
	}
}

// Reconcile syncs this node's finalizer on the port config and re-applies the
// configuration to the OVS ports created from it.
//
// A port config that is being deleted keeps the finalizer of every node that
// still has a port using it; the node drops its own as soon as the last of
// those ports is unprepared, so the deletion completes on its own once the
// workloads are gone. The finalizers of nodes that no longer exist are
// dropped by whichever node reconciles the object.
func (r *OvsDpdkPortConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	r.log.V(1).Info("Starting reconcile", "request", req.NamespacedName)

	ref := dratypes.PortConfigRef{Namespace: req.Namespace, Name: req.Name}

	cfg := &ovsdpdkdrav1alpha1.OvsDpdkPortConfig{}
	switch err := r.Get(ctx, req.NamespacedName, cfg); {
	case apierrors.IsNotFound(err):
		// Gone for good: nothing left to protect or to apply.
		return ctrl.Result{}, nil
	case err != nil:
		r.log.Error(err, "Failed to get OvsDpdkPortConfig", "portConfig", ref)
		return ctrl.Result{}, err
	}

	if err := r.deviceStateManager.SyncPortConfigFinalizer(ctx, cfg); err != nil {
		if errors.Is(err, portconfig.ErrTerminating) {
			// The object started being deleted before this node could protect
			// it. Preparation of the ports that need it fails, so there is
			// nothing to retry here.
			r.log.V(1).Info("OvsDpdkPortConfig is being deleted, not protecting it", "portConfig", ref)
		} else {
			r.log.Error(err, "Failed to sync node finalizer", "portConfig", ref)
			return ctrl.Result{}, err
		}
	}

	if cfg.DeletionTimestamp != nil {
		if err := r.removeStaleNodeFinalizers(ctx, cfg); err != nil {
			r.log.Error(err, "Failed to remove the finalizers of removed nodes", "portConfig", ref)
			return ctrl.Result{}, err
		}
		if r.deviceStateManager.PortConfigInUse(ref) {
			r.log.Info("OvsDpdkPortConfig is being deleted but is still in use on this node; "+
				"deletion stays blocked until its ports are released", "portConfig", ref)
		}
		// Do not apply the spec of an object on its way out.
		return ctrl.Result{}, nil
	}

	updated, err := r.deviceStateManager.ReconcilePorts(ctx, ref)
	if err != nil {
		r.log.Error(err, "Failed to apply port config to OVS ports", "portConfig", ref)
		r.recorder.Eventf(cfg, nil, corev1.EventTypeWarning, portConfigApplyFailedReason, portConfigApplyAction,
			"Failed to apply the port config to the OVS ports of node %s: %v", r.nodeName, err)
		return ctrl.Result{}, err
	}
	if updated > 0 {
		r.recorder.Eventf(cfg, nil, corev1.EventTypeNormal, portConfigAppliedReason, portConfigApplyAction,
			"Updated %d OVS port(s) of node %s in place", updated, r.nodeName)
	}

	return ctrl.Result{}, nil
}

// removeStaleNodeFinalizers removes from a port config being deleted the
// finalizers of the nodes that no longer exist. Such a node cannot release its
// finalizer itself, which would otherwise block the deletion forever.
func (r *OvsDpdkPortConfigReconciler) removeStaleNodeFinalizers(ctx context.Context, cfg *ovsdpdkdrav1alpha1.OvsDpdkPortConfig) error {
	own := r.portConfigs.Finalizer()
	var candidates []string
	for _, finalizer := range cfg.Finalizers {
		if finalizer != own && portconfig.IsNodeFinalizer(finalizer) {
			candidates = append(candidates, finalizer)
		}
	}
	if len(candidates) == 0 {
		return nil
	}

	// Node metadata is served by the cache shared with the resource policy
	// controller. Finalizers may hold a hash of the node name, so map every
	// existing node to its finalizer rather than parsing the finalizers.
	nodes := &metav1.PartialObjectMetadataList{}
	nodes.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("NodeList"))
	if err := r.List(ctx, nodes); err != nil {
		return fmt.Errorf("list nodes: %w", err)
	}
	existing := make(map[string]struct{}, len(nodes.Items))
	ownFound := false
	for i := range nodes.Items {
		existing[portconfig.FinalizerForNode(nodes.Items[i].Name)] = struct{}{}
		if nodes.Items[i].Name == r.nodeName {
			ownFound = true
		}
	}
	if !ownFound {
		// This node exists, so the node list is not trustworthy yet: do not
		// mistake the nodes missing from it for removed ones.
		return fmt.Errorf("node %q is missing from the cached node list", r.nodeName)
	}

	var stale []string
	for _, finalizer := range candidates {
		if _, ok := existing[finalizer]; !ok {
			stale = append(stale, finalizer)
		}
	}
	if len(stale) == 0 {
		return nil
	}

	for _, finalizer := range stale {
		r.log.Info("Removing the finalizer of a node that no longer exists",
			"portConfig", klog.KObj(cfg), "finalizer", finalizer)
	}
	return r.portConfigs.RemoveFinalizers(ctx, cfg.Namespace, cfg.Name, stale)
}

// terminatingPortConfigRequests returns a request for every port config being
// deleted that holds the finalizer of another node. It is called when a node
// goes away, as its finalizers can then be removed.
func (r *OvsDpdkPortConfigReconciler) terminatingPortConfigRequests(ctx context.Context, _ client.Object) []reconcile.Request {
	list := &ovsdpdkdrav1alpha1.OvsDpdkPortConfigList{}
	if err := r.List(ctx, list); err != nil {
		r.log.Error(err, "Failed to list OvsDpdkPortConfigs after a node removal")
		return nil
	}

	own := r.portConfigs.Finalizer()
	var requests []reconcile.Request
	for i := range list.Items {
		cfg := &list.Items[i]
		if cfg.DeletionTimestamp == nil {
			continue
		}
		for _, finalizer := range cfg.Finalizers {
			if finalizer != own && portconfig.IsNodeFinalizer(finalizer) {
				requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(cfg)})
				break
			}
		}
	}
	return requests
}

// SetupWithManager registers the reconciler with the controller-runtime manager.
func (r *OvsDpdkPortConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	// The device state asks for a port config to be reconciled again when it
	// fails to release this node's finalizer: no watch event would otherwise
	// bring a terminating object back.
	retryCh := make(chan event.GenericEvent, portConfigRetryQueueSize)
	r.deviceStateManager.SetPortConfigRetryHandler(func(ref dratypes.PortConfigRef) {
		select {
		case retryCh <- event.GenericEvent{
			Object: &ovsdpdkdrav1alpha1.OvsDpdkPortConfig{
				ObjectMeta: metav1.ObjectMeta{Name: ref.Name, Namespace: ref.Namespace},
			},
		}:
		default:
			r.log.Info("Port config retry queue full, dropping finalizer release retry", "portConfig", ref)
		}
	})

	// A node going away may unblock the deletion of the port configs it
	// protected.
	nodeMetadata := &metav1.PartialObjectMetadata{}
	nodeMetadata.SetGroupVersionKind(corev1.SchemeGroupVersion.WithKind("Node"))
	nodeDeleted := predicate.Funcs{
		CreateFunc:  func(event.CreateEvent) bool { return false },
		UpdateFunc:  func(event.UpdateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return true },
		GenericFunc: func(event.GenericEvent) bool { return false },
	}

	return ctrl.NewControllerManagedBy(mgr).
		Named("ovsdpdkportconfig").
		For(&ovsdpdkdrav1alpha1.OvsDpdkPortConfig{}).
		Watches(nodeMetadata,
			handler.EnqueueRequestsFromMapFunc(r.terminatingPortConfigRequests),
			builder.WithPredicates(nodeDeleted)).
		WatchesRawSource(source.Channel(retryCh, &handler.EnqueueRequestForObject{})).
		Complete(r)
}
