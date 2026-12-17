package app

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"rcd_manager/internal/domain"
)

const deactivationStateConfig = `[[state_inputs]]
name="CENTRAL_STATE"
mode="fixed"
[[state_inputs.targets]]
source_id="a"
port_id="/dev/ttya"
device_id="1"
`

func TestDeactivateCalculationRecoversCollidingSourceSamplesAndHeartbeat(t *testing.T) {
	r, _ := deviceRuntime(t)
	version := activateTestCalculation(t, r, deactivationStateConfig)
	r.mu.RLock()
	catalog := r.catalogs["a"].Clone()
	r.mu.RUnlock()
	collision := testNode("CENTRAL_STATE")
	collision.DataType = domain.DataTypeUInt32
	catalog.Nodes = append(catalog.Nodes, collision)
	catalog.Topology.Ports[0].Devices[0].NodeIDs = append(catalog.Topology.Ports[0].Devices[0].NodeIDs, collision.Key.Identifier)
	r.OnCatalog(catalog)
	if source, err := r.source("a"); err != nil || source.CatalogState != domain.CatalogConflict {
		t.Fatalf("collision not established: %+v, %v", source, err)
	}
	if err := r.DeactivateCalculation(context.Background(), version.Revision); err != nil {
		t.Fatal(err)
	}
	assertRecovered := func() {
		t.Helper()
		source, err := r.source("a")
		r.mu.RLock()
		catalogState, status, indexState := r.catalogs["a"].State, r.statuses["a"], r.index.union.SourceStates["a"]
		r.mu.RUnlock()
		if err != nil || !source.CatalogState.Selectable() || !catalogState.Selectable() ||
			!status.Catalog.Selectable() || !indexState.Selectable() || status.LastError != "" {
			t.Fatalf("recovered source is inconsistent: source=%+v catalog=%s status=%+v index=%s err=%v", source, catalogState, status, indexState, err)
		}
	}
	assertRecovered()
	if err := r.openSession("recovered"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if i == 1 {
			r.OnLowerStatus(connectedStatus("a", 1))
			assertRecovered()
		}
		for name, sample := range map[string]domain.Sample{
			"P1":            {Type: domain.DataTypeDouble, Value: float64(42 + i), StatusCode: domain.StatusGood, Epoch: 1},
			"CENTRAL_STATE": {Type: domain.DataTypeUInt32, Value: uint32(6 + i), StatusCode: domain.StatusGood, Epoch: 1},
		} {
			r.OnSample("a", testKey(name), sample)
			if got := r.ReadSample("recovered", testKey(name)); got.Value != sample.Value || got.StatusCode != domain.StatusGood {
				t.Fatalf("new lower sample rejected after deactivation: %s = %+v", name, got)
			}
		}
	}
	r.persistDirtyCatalogs(context.Background())
	persisted, err := r.repo.LoadSourceCatalog(context.Background(), "a")
	if err != nil || !persisted.State.Selectable() || persisted.QuarantineReason != "" {
		t.Fatalf("recovered catalog not persisted: %+v, %v", persisted, err)
	}
}

func TestDeactivateCalculationPreservesExplicitCatalogQuarantine(t *testing.T) {
	r, _ := deviceRuntime(t)
	version := activateTestCalculation(t, r, deactivationStateConfig)
	status := connectedStatus("b", 1)
	status.Catalog = domain.CatalogConflict
	status.LastError = "invalid lower device topology: rejected manifest"
	r.OnLowerStatus(status)
	assertSourceQuarantined(t, r, "b")
	if err := r.DeactivateCalculation(context.Background(), version.Revision); err != nil {
		t.Fatal(err)
	}
	assertSourceQuarantined(t, r, "b")
}

func TestDeactivateCalculationKeepsActiveStateWhenPersistenceFails(t *testing.T) {
	r, _ := deviceRuntime(t)
	version := activateTestCalculation(t, r, deactivationStateConfig)
	if err := r.openSession("unchanged"); err != nil {
		t.Fatal(err)
	}
	plan, _ := r.calculations.definition()
	index, catalogs, statuses := r.index, cloneCatalogMap(r.catalogs), cloneStatuses(r.statuses)
	groups, sources, sessions := r.routes.Groups(), r.routes.Sources(), r.routes.Sessions()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := r.DeactivateCalculation(ctx, version.Revision); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected database cancellation, got %v", err)
	}
	actualPlan, actualVersion := r.calculations.definition()
	if actualPlan != plan || actualVersion.Revision != version.Revision || r.index != index ||
		!reflect.DeepEqual(r.catalogs, catalogs) || !reflect.DeepEqual(r.statuses, statuses) ||
		!reflect.DeepEqual(r.routes.Groups(), groups) || !reflect.DeepEqual(r.routes.Sources(), sources) ||
		!reflect.DeepEqual(r.routes.Sessions(), sessions) {
		t.Fatal("failed persistence changed active runtime state")
	}
	active, err := r.repo.LoadActiveCalculation(context.Background())
	if err != nil || active.Revision != version.Revision {
		t.Fatalf("failed deactivation archived the active definition: %+v, %v", active, err)
	}
}

func TestDeactivateCalculationValidatesRoutesBeforeArchiving(t *testing.T) {
	r, _ := deviceRuntime(t)
	version := activateTestCalculation(t, r, deactivationStateConfig)
	if err := r.openSession("route-gate"); err != nil {
		t.Fatal(err)
	}
	plan, _ := r.calculations.definition()
	index, catalogs, statuses := r.index, cloneCatalogMap(r.catalogs), cloneStatuses(r.statuses)
	armed := false
	var reservation domain.PendingCommand
	if err := r.SetCatalogHandlers(func(_ domain.CatalogUnion, groups []domain.Group, _ []domain.Source) error {
		if !armed {
			return nil
		}
		// Force a route transition rejection after DeactivateCalculation captures
		// its candidate, using only the in-memory table and no lower transport.
		group, _ := groupByID(groups, "device-one")
		if _, err := r.routes.SetDefault(group.ID, "b", group.Revision); err != nil {
			return err
		}
		var err error
		reservation, err = r.routes.BeginCommand("route-gate", group.ID, "fixture", "test")
		return err
	}, nil); err != nil {
		t.Fatal(err)
	}
	armed = true
	if err := r.DeactivateCalculation(context.Background(), version.Revision); !errors.Is(err, domain.ErrGroupPending) {
		t.Fatalf("expected route validation failure, got %v", err)
	}
	defer func() {
		_, _ = r.routes.FinishCommand(reservation.ID, domain.CommandFailed, domain.StatusBadTimeout, "fixture finished")
	}()
	actualPlan, actualVersion := r.calculations.definition()
	if actualPlan != plan || actualVersion.Revision != version.Revision || r.index != index ||
		!reflect.DeepEqual(r.catalogs, catalogs) || !reflect.DeepEqual(r.statuses, statuses) {
		t.Fatal("route rejection changed the active runtime state")
	}
	if selected, _ := r.routes.DefaultSource("device-one"); selected != "b" || r.routes.PendingCount("device-one") != 1 {
		t.Fatal("rejected candidate replaced the current route state")
	}
	active, err := r.repo.LoadActiveCalculation(context.Background())
	if err != nil || active.Revision != version.Revision || active.State != "active" {
		t.Fatalf("route rejection archived the active definition: %+v, %v", active, err)
	}
}
