package opc

import (
	"fmt"
	"rcd_manager/internal/domain"
)

func publishedPointIdentifiers(ids []string) []string {
	result := make([]string, len(ids))
	for i, id := range ids {
		result[i] = domain.PublishedIdentifier(domain.NodeKey{NamespaceURI: BusinessNamespaceURI, Identifier: id})
	}
	return result
}

// Include retired nodes: they still occupy their public NodeIds until restart.
// Caller holds s.mu (read or write).
func (s *UpstreamServer) validatePublishedNamesLocked(desired map[string]domain.CatalogNode) error {
	owners := map[string]string{"Devices": "reserved Devices", "Methods": "reserved Methods"}
	claim := func(name, owner string) error {
		if previous, exists := owners[name]; exists && previous != owner {
			return fmt.Errorf("published OPC name %q conflicts between %q and %q", name, previous, owner)
		}
		owners[name] = owner
		return nil
	}
	add := func(spec domain.CatalogNode) error {
		name := domain.PublishedIdentifier(spec.Key)
		if err := claim(name, spec.Key.Identifier); err != nil {
			return err
		}
		if spec.Class == domain.NodeClassMethod {
			for _, suffix := range []string{"_Input", "_Output"} {
				if err := claim(name+suffix, "method argument of "+spec.Key.Identifier+suffix); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, entry := range s.business {
		if err := add(entry.spec); err != nil {
			return err
		}
	}
	for _, spec := range desired {
		if err := add(spec); err != nil {
			return err
		}
	}
	return nil
}
