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

// Package portconfig reads OvsDpdkPortConfig objects and protects the ones in
// use on this node with a node-specific finalizer.
package portconfig

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/retry"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	ovsdpdkdrav1alpha1 "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/api/ovsdpdkdra/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/consts"
)

// ErrTerminating is returned when a port config is being deleted and can
// therefore no longer be used by a new port.
var ErrTerminating = errors.New("port config is being deleted")

// finalizerNamePrefix is the prefix of the per-node finalizer. The driver runs
// as a DaemonSet, so each node protects a port config independently: deletion
// only completes once every node that uses it has removed its own finalizer.
const finalizerNamePrefix = consts.GroupName + "/node-"

// FinalizerForNode returns the finalizer this node puts on the port configs it
// uses. Node names are DNS subdomains and may be longer than a qualified name
// allows, so names that do not fit are replaced by a hash of the node name.
func FinalizerForNode(nodeName string) string {
	finalizer := finalizerNamePrefix + nodeName
	if len(validation.IsQualifiedName(finalizer)) == 0 {
		return finalizer
	}
	sum := sha256.Sum256([]byte(nodeName))
	return finalizerNamePrefix + hex.EncodeToString(sum[:8])
}

// IsNodeFinalizer reports whether finalizer is the per-node finalizer of some
// node, as returned by FinalizerForNode.
func IsNodeFinalizer(finalizer string) bool {
	return strings.HasPrefix(finalizer, finalizerNamePrefix)
}

// Client reads OvsDpdkPortConfig objects and manages this node's finalizer on
// them.
type Client struct {
	// reader serves Get calls and is normally backed by the manager cache.
	reader client.Reader
	// apiReader bypasses the cache. Finalizer updates read through it so that
	// a conflict retry does not spin on a stale cached object.
	apiReader client.Reader
	writer    client.Writer
	finalizer string
	log       klog.Logger
}

// New creates a Client for the given node. reader is the cached client used
// for lookups, apiReader reads directly from the API server, and writer
// applies the finalizer updates.
func New(reader client.Reader, apiReader client.Reader, writer client.Writer, nodeName string) *Client {
	return &Client{
		reader:    reader,
		apiReader: apiReader,
		writer:    writer,
		finalizer: FinalizerForNode(nodeName),
		log:       klog.Background().WithName("portconfig"),
	}
}

// Finalizer returns the finalizer name used by this node.
func (c *Client) Finalizer() string {
	return c.finalizer
}

// GetPortConfig returns the named OvsDpdkPortConfig.
func (c *Client) GetPortConfig(ctx context.Context, namespace, name string) (*ovsdpdkdrav1alpha1.OvsDpdkPortConfig, error) {
	cfg := &ovsdpdkdrav1alpha1.OvsDpdkPortConfig{}
	key := k8stypes.NamespacedName{Namespace: namespace, Name: name}
	if err := c.reader.Get(ctx, key, cfg); err != nil {
		if errors.As(err, new(*cache.ErrCacheNotStarted)) {
			// The kubelet plugin starts serving before the manager, and thus
			// its cache, is started. This is transient: the kubelet retries
			// the prepare.
			return nil, fmt.Errorf("port config cache not ready yet, retry: %w", err)
		}
		return nil, err
	}
	return cfg, nil
}

// AddNodeFinalizer adds this node's finalizer to the named port config, so
// that it cannot be removed while a port on this node uses it. It returns
// ErrTerminating when the object is already being deleted, in which case it
// must not be used by a new port.
func (c *Client) AddNodeFinalizer(ctx context.Context, namespace, name string) error {
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		cfg := &ovsdpdkdrav1alpha1.OvsDpdkPortConfig{}
		key := k8stypes.NamespacedName{Namespace: namespace, Name: name}
		if err := c.apiReader.Get(ctx, key, cfg); err != nil {
			return err
		}
		if controllerutil.ContainsFinalizer(cfg, c.finalizer) {
			return nil
		}
		if cfg.DeletionTimestamp != nil {
			return ErrTerminating
		}
		controllerutil.AddFinalizer(cfg, c.finalizer)
		return c.writer.Update(ctx, cfg)
	})
	if err != nil {
		return fmt.Errorf("add finalizer %q to OvsDpdkPortConfig %s/%s: %w", c.finalizer, namespace, name, err)
	}
	c.log.V(1).Info("Protected OvsDpdkPortConfig with node finalizer",
		"namespace", namespace, "name", name, "finalizer", c.finalizer)
	return nil
}

// RemoveNodeFinalizer removes this node's finalizer from the named port
// config, letting a pending deletion complete once all other nodes have done
// the same. A port config that no longer exists is not an error.
func (c *Client) RemoveNodeFinalizer(ctx context.Context, namespace, name string) error {
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		cfg := &ovsdpdkdrav1alpha1.OvsDpdkPortConfig{}
		key := k8stypes.NamespacedName{Namespace: namespace, Name: name}
		if err := c.apiReader.Get(ctx, key, cfg); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		if !controllerutil.RemoveFinalizer(cfg, c.finalizer) {
			return nil
		}
		return c.writer.Update(ctx, cfg)
	})
	if err != nil {
		return fmt.Errorf("remove finalizer %q from OvsDpdkPortConfig %s/%s: %w", c.finalizer, namespace, name, err)
	}
	c.log.V(1).Info("Released OvsDpdkPortConfig node finalizer",
		"namespace", namespace, "name", name, "finalizer", c.finalizer)
	return nil
}

// RemoveFinalizers removes the given finalizers from the named port config,
// whichever node they belong to. It is used to drop the finalizers of nodes
// that no longer exist, which would otherwise block the deletion forever. A
// port config that no longer exists is not an error.
func (c *Client) RemoveFinalizers(ctx context.Context, namespace, name string, finalizers []string) error {
	err := retry.RetryOnConflict(retry.DefaultBackoff, func() error {
		cfg := &ovsdpdkdrav1alpha1.OvsDpdkPortConfig{}
		key := k8stypes.NamespacedName{Namespace: namespace, Name: name}
		if err := c.apiReader.Get(ctx, key, cfg); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		changed := false
		for _, finalizer := range finalizers {
			if controllerutil.RemoveFinalizer(cfg, finalizer) {
				changed = true
			}
		}
		if !changed {
			return nil
		}
		return c.writer.Update(ctx, cfg)
	})
	if err != nil {
		return fmt.Errorf("remove finalizers %q from OvsDpdkPortConfig %s/%s: %w", finalizers, namespace, name, err)
	}
	return nil
}
