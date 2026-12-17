package domain

import (
	"fmt"
	"sort"
	"strings"
)

type CatalogConflictKind string

const (
	ConflictDuplicateNode    CatalogConflictKind = "DuplicateNode"
	ConflictCrossGroup       CatalogConflictKind = "CrossGroupDuplicate"
	ConflictTypeMismatch     CatalogConflictKind = "TypeMismatch"
	ConflictMethodSignature  CatalogConflictKind = "MethodSignature"
	ConflictCommandVariable  CatalogConflictKind = "CommandVariable"
	ConflictUpstreamRejected CatalogConflictKind = "UpstreamRejected"
)

type CatalogConflictDetail struct {
	Kind       CatalogConflictKind `json:"kind"`
	GroupID    string              `json:"group_id"`
	Identifier string              `json:"identifier"`
	SourceIDs  []string            `json:"source_ids"`
	Message    string              `json:"message"`
}

func (c CatalogConflictDetail) Clone() CatalogConflictDetail {
	c.SourceIDs = append([]string(nil), c.SourceIDs...)
	return c
}

type CatalogUnion struct {
	Groups           map[string]map[string]CatalogNode `json:"groups"`
	SourceStates     map[string]CatalogState           `json:"source_states"`
	SourceTopologies map[string]*SourceTopology        `json:"source_topologies,omitempty"`
	SourceNodes      map[string]map[string]CatalogNode `json:"source_nodes,omitempty"`
	Conflicts        []CatalogConflictDetail           `json:"conflicts"`
}

type nodeOwner struct {
	node          CatalogNode
	sourceIDs     []string
	conflictIndex int
}

// BuildCatalogUnion builds the canonical per-group point set. A duplicate node
// identifier across groups is a configuration error. Conflicts inside one group
// are retained for diagnostics and every implicated source becomes unselectable.
func BuildCatalogUnion(catalogs []SourceCatalog) (CatalogUnion, error) {
	result := CatalogUnion{
		Groups:           make(map[string]map[string]CatalogNode),
		SourceStates:     make(map[string]CatalogState),
		SourceTopologies: make(map[string]*SourceTopology),
		SourceNodes:      make(map[string]map[string]CatalogNode),
	}
	groupByIdentifier := make(map[string]string)
	owners := make(map[string]map[string]*nodeOwner)
	ordered := append([]SourceCatalog(nil), catalogs...)
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].GroupID == ordered[j].GroupID {
			return ordered[i].SourceID < ordered[j].SourceID
		}
		return ordered[i].GroupID < ordered[j].GroupID
	})

	for _, catalog := range ordered {
		if strings.TrimSpace(catalog.SourceID) == "" {
			return CatalogUnion{}, &FieldError{Field: "source_id", Message: "must not be empty"}
		}
		if strings.TrimSpace(catalog.GroupID) == "" {
			return CatalogUnion{}, &FieldError{Field: "group_id", Message: "must not be empty"}
		}
		if _, duplicate := result.SourceStates[catalog.SourceID]; duplicate {
			return CatalogUnion{}, fmt.Errorf("source %q: %w", catalog.SourceID, ErrAlreadyExists)
		}
		state := catalog.State
		if state == "" {
			state = CatalogDiscovering
		}
		result.SourceStates[catalog.SourceID] = state
		if catalog.Topology != nil {
			result.SourceTopologies[catalog.SourceID] = catalog.Topology.Clone()
		}
		result.SourceNodes[catalog.SourceID] = make(map[string]CatalogNode, len(catalog.Nodes))
		if result.Groups[catalog.GroupID] == nil {
			result.Groups[catalog.GroupID] = make(map[string]CatalogNode)
			owners[catalog.GroupID] = make(map[string]*nodeOwner)
		}

		seen := make(map[string]CatalogNode)
		commandVariables := make(map[string]bool)
		if catalog.Topology != nil {
			for _, port := range catalog.Topology.Ports {
				commandVariables[port.SendNodeID] = true
			}
		} else {
			for _, node := range catalog.Nodes {
				if node.Class == NodeClassMethod && strings.HasSuffix(node.Key.Identifier, "_SendCommand") {
					commandVariables[strings.TrimSuffix(node.Key.Identifier, "_SendCommand")+"_Send"] = true
				}
			}
		}
		nodes := append([]CatalogNode(nil), catalog.Nodes...)
		sort.SliceStable(nodes, func(i, j int) bool { return nodes[i].Key.Identifier < nodes[j].Key.Identifier })
		for _, node := range nodes {
			result.SourceNodes[catalog.SourceID][node.Key.Identifier] = node.Clone()
			groupID := catalog.NodeGroup(node)
			if result.Groups[groupID] == nil {
				result.Groups[groupID] = make(map[string]CatalogNode)
				owners[groupID] = make(map[string]*nodeOwner)
			}
			identifier := node.Key.Identifier
			if strings.TrimSpace(identifier) == "" {
				markConflict(&result, CatalogConflictDetail{
					Kind: ConflictDuplicateNode, GroupID: groupID,
					SourceIDs: []string{catalog.SourceID}, Message: "empty node identifier",
				})
				continue
			}
			if otherGroup, ok := groupByIdentifier[identifier]; ok && otherGroup != groupID {
				return CatalogUnion{}, &CrossGroupDuplicateError{
					Identifier: identifier, FirstGroup: otherGroup, OtherGroup: groupID,
				}
			}
			groupByIdentifier[identifier] = groupID

			if previous, duplicate := seen[identifier]; duplicate {
				kind := ConflictDuplicateNode
				if !sameShape(previous, node) {
					kind = ConflictTypeMismatch
				}
				markConflict(&result, CatalogConflictDetail{
					Kind: kind, GroupID: groupID, Identifier: identifier,
					SourceIDs: []string{catalog.SourceID}, Message: "source contains duplicate node identifier",
				})
				continue
			}
			seen[identifier] = node

			if node.Class == NodeClassMethod && !validCommandMethod(node) {
				markConflict(&result, CatalogConflictDetail{
					Kind: ConflictMethodSignature, GroupID: groupID, Identifier: identifier,
					SourceIDs: []string{catalog.SourceID}, Message: "method must have HexData String input and Result String output",
				})
				continue
			}
			if node.Class == NodeClassVariable && (commandVariables[identifier] || node.Kind == "command" || (node.Writable && strings.HasSuffix(identifier, "_Send"))) && !validCommandVariable(node) {
				markConflict(&result, CatalogConflictDetail{
					Kind: ConflictCommandVariable, GroupID: groupID, Identifier: identifier,
					SourceIDs: []string{catalog.SourceID}, Message: "_Send variable must be a writable scalar String",
				})
				continue
			}

			owner := owners[groupID][identifier]
			if owner == nil {
				owners[groupID][identifier] = &nodeOwner{node: node, sourceIDs: []string{catalog.SourceID}, conflictIndex: -1}
				result.Groups[groupID][identifier] = node.Clone()
				continue
			}
			if owner.conflictIndex >= 0 {
				result.Conflicts[owner.conflictIndex].SourceIDs = append(result.Conflicts[owner.conflictIndex].SourceIDs, catalog.SourceID)
			} else if !sameShape(owner.node, node) {
				ids := append(append([]string{}, owner.sourceIDs...), catalog.SourceID)
				owner.conflictIndex = len(result.Conflicts)
				markConflict(&result, CatalogConflictDetail{
					Kind: ConflictTypeMismatch, GroupID: groupID, Identifier: identifier,
					SourceIDs: ids, Message: "same-name nodes have incompatible class, type, rank, or method signature",
				})
			} else if node.Writable {
				// The public node covers every compatible source. Keep its access
				// permissive enough for any selected source; the write backend still
				// checks that Session's actual source node before dispatching.
				merged := result.Groups[groupID][identifier]
				merged.Writable = true
				result.Groups[groupID][identifier] = merged
			}
			owner.sourceIDs = append(owner.sourceIDs, catalog.SourceID)
		}
	}

	for i := range result.Conflicts {
		sort.Strings(result.Conflicts[i].SourceIDs)
		result.Conflicts[i].SourceIDs = uniqueStrings(result.Conflicts[i].SourceIDs)
		for _, sourceID := range result.Conflicts[i].SourceIDs {
			result.SourceStates[sourceID] = CatalogConflict
		}
	}
	sort.SliceStable(result.Conflicts, func(i, j int) bool {
		left, right := result.Conflicts[i], result.Conflicts[j]
		if left.GroupID != right.GroupID {
			return left.GroupID < right.GroupID
		}
		if left.Identifier != right.Identifier {
			return left.Identifier < right.Identifier
		}
		return left.Kind < right.Kind
	})
	return result, nil
}

func markConflict(result *CatalogUnion, conflict CatalogConflictDetail) {
	result.Conflicts = append(result.Conflicts, conflict)
}

func sameShape(a, b CatalogNode) bool {
	if a.Class != b.Class || a.DataType != b.DataType || a.ValueRank != b.ValueRank {
		return false
	}
	if a.Class != NodeClassMethod {
		return true
	}
	return sameArguments(a.InputArguments, b.InputArguments) && sameArguments(a.OutputArguments, b.OutputArguments)
}

func sameArguments(a, b []Argument) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func validCommandMethod(node CatalogNode) bool {
	if !strings.HasSuffix(node.Key.Identifier, "_SendCommand") || len(node.InputArguments) != 1 || len(node.OutputArguments) != 1 {
		return false
	}
	in, out := node.InputArguments[0], node.OutputArguments[0]
	return in.Name == "HexData" && in.DataType == DataTypeString && in.ValueRank == -1 &&
		out.Name == "Result" && out.DataType == DataTypeString && out.ValueRank == -1
}

func validCommandVariable(node CatalogNode) bool {
	return node.DataType == DataTypeString && node.ValueRank == -1 && node.Writable
}

func uniqueStrings(values []string) []string {
	if len(values) < 2 {
		return values
	}
	out := values[:1]
	for _, value := range values[1:] {
		if value != out[len(out)-1] {
			out = append(out, value)
		}
	}
	return out
}
