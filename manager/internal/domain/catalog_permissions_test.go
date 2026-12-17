package domain

import "testing"

func TestBuildCatalogUnionCombinesCompatibleWritePermissions(t *testing.T) {
	for _, writableSource := range []string{"a", "b"} {
		t.Run("writable_"+writableSource, func(t *testing.T) {
			catalogs := []SourceCatalog{}
			for _, id := range []string{"b", "a"} {
				node := variable("DATA.Buildings.11UBE.Fire", DataTypeUInt32)
				node.Writable = id == writableSource
				catalogs = append(catalogs, SourceCatalog{SourceID: id, GroupID: "g", State: CatalogReady, Nodes: []CatalogNode{node}})
			}
			union, err := BuildCatalogUnion(catalogs)
			if err != nil {
				t.Fatal(err)
			}
			if !union.Groups["g"]["DATA.Buildings.11UBE.Fire"].Writable || len(union.Conflicts) != 0 {
				t.Fatalf("compatible permission union = %+v", union)
			}
			for _, catalog := range catalogs {
				if union.SourceStates[catalog.SourceID] != CatalogReady ||
					union.SourceNodes[catalog.SourceID][catalog.Nodes[0].Key.Identifier].Writable != catalog.Nodes[0].Writable {
					t.Fatalf("source permission changed: %+v", union.SourceNodes)
				}
			}
		})
	}
	readOnly := variable("DATA.ReadOnly", DataTypeUInt32)
	union, err := BuildCatalogUnion([]SourceCatalog{
		{SourceID: "a", GroupID: "g", Nodes: []CatalogNode{readOnly}},
		{SourceID: "b", GroupID: "g", Nodes: []CatalogNode{readOnly}},
	})
	if err != nil || union.Groups["g"][readOnly.Key.Identifier].Writable {
		t.Fatalf("read-only sources became writable: %+v, %v", union, err)
	}
}
