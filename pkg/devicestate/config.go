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

package devicestate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	resourceapi "k8s.io/api/resource/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/klog/v2"

	ovsportv1alpha1 "github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/api/ovsport/v1alpha1"
	"github.com/k8snetworkplumbingwg/dra-driver-ovsdpdk/pkg/consts"
)

// claimPortConfigRefs holds the per-request and default OvsDpdkPortConfig
// names referenced by a claim.
type claimPortConfigRefs struct {
	byRequest  map[string]string
	defaultRef string
}

// getRef returns the name of the OvsDpdkPortConfig to apply to the given
// request, or an empty string when the claim references none, in which case
// the port is created with the driver defaults.
func (c *claimPortConfigRefs) getRef(request string) string {
	if name, ok := c.byRequest[request]; ok {
		return name
	}
	return c.defaultRef
}

// parseClaimConfigs extracts the OvsPortConfigReference entries from the
// allocation config for this driver.
func parseClaimConfigs(configs []resourceapi.DeviceAllocationConfiguration) (*claimPortConfigRefs, error) {
	logger := klog.Background().WithName("parseClaimConfigs")

	result := &claimPortConfigRefs{
		byRequest: make(map[string]string),
	}

	for _, cfg := range configs {
		var ref ovsportv1alpha1.OvsPortConfigReference

		if cfg.Opaque == nil || cfg.Opaque.Driver != consts.DriverName {
			continue
		}

		if cfg.Source == resourceapi.AllocationConfigSourceClass {
			logger.Info("Ignoring class-sourced config: not yet implemented")
			continue
		} else if cfg.Source != resourceapi.AllocationConfigSourceClaim {
			return nil, fmt.Errorf("unknown config source: %v", cfg.Source)
		}

		dec := json.NewDecoder(bytes.NewReader(cfg.Opaque.Parameters.Raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&ref); err != nil {
			return nil, fmt.Errorf("unmarshal OvsPortConfigReference: %w", err)
		}

		if ref.Kind != ovsportv1alpha1.KindOvsPortConfigReference {
			return nil, fmt.Errorf("unexpected kind %q in claim config: want %q", ref.Kind, ovsportv1alpha1.KindOvsPortConfigReference)
		}
		if ref.APIVersion != ovsportv1alpha1.APIVersion {
			return nil, fmt.Errorf("unexpected apiVersion %q in claim config: want %q", ref.APIVersion, ovsportv1alpha1.APIVersion)
		}

		if err := validatePortConfigReference(&ref); err != nil {
			return nil, fmt.Errorf("OvsPortConfigReference validation failed: %w", err)
		}

		// Empty Requests means "applies to all".
		if len(cfg.Requests) == 0 {
			result.defaultRef = ref.Name
		} else {
			for _, req := range cfg.Requests {
				result.byRequest[req] = ref.Name
			}
		}
	}
	return result, nil
}

// validatePortConfigReference checks that the reference names an object that
// could exist, so that a typo is reported as a config error rather than as a
// lookup failure.
func validatePortConfigReference(ref *ovsportv1alpha1.OvsPortConfigReference) error {
	if ref.Name == "" {
		return fmt.Errorf("name is required")
	}
	if errs := validation.IsDNS1123Subdomain(ref.Name); len(errs) > 0 {
		return fmt.Errorf("invalid name %q: %s", ref.Name, strings.Join(errs, "; "))
	}
	return nil
}
