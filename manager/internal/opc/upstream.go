package opc

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	awserver "github.com/awcullen/opcua/server"
	awu "github.com/awcullen/opcua/ua"

	"rcd_manager/internal/domain"
)

type UpstreamConfig struct {
	EndpointURL        string
	ListenAddress      string
	CertificateFile    string
	PrivateKeyFile     string
	Username           string
	Password           string
	CommandTimeout     time.Duration
	MaxSessions        uint32
	MaxSubscriptions   uint32
	MaxWorkerThreads   int
	InsecureSkipVerify bool
}

type businessEntry struct {
	spec     domain.CatalogNode
	node     awserver.Node
	retired  atomic.Bool
	writable atomic.Bool
}

// The discovery lists are deliberately served through stable holders. Every
// VariableNode for one list family loads the same immutable snapshot, so a hot
// catalog update cannot publish a new fingerprint while its count or array is
// still backed by the previous catalog.
type groupPointSnapshot struct {
	revision    uint64
	fingerprint string
	identifiers []string
}

type groupPointSnapshotStore struct {
	current atomic.Pointer[groupPointSnapshot]
}

type memberCoverageSnapshot struct {
	revision         uint64
	expectedPoints   uint32
	providedPoints   uint32
	missingPoints    uint32
	completeCoverage bool
	coverageKnown    bool
	fingerprint      string
	providedIDs      []string
	missingIDs       []string
}

type memberCoverageSnapshotStore struct {
	current atomic.Pointer[memberCoverageSnapshot]
}

type memberCoverageSnapshotKey struct {
	groupID  string
	sourceID string
}

const (
	forceSessionRefreshBatchSize      = 500
	managementMaxArrayLength          = 131_072
	upstreamMinimumSamplingIntervalMS = 50.0
)

type UpstreamServer struct {
	cfg     UpstreamConfig
	backend UpstreamBackend
	server  *awserver.Server

	mu                      sync.RWMutex
	business                map[string]*businessEntry
	management              map[string]awserver.Node
	managementGroups        map[string]awserver.Node
	managementSources       map[string]awserver.Node
	sourceVersionTreeHashes map[string]string
	sourceVersionTreeRoots  map[string]awserver.Node
	memberTreeHashes        map[string]string
	memberTreeNodeIDs       map[string]map[string]awu.NodeID
	memberTreeRouteIDs      map[string][]awu.NodeID
	groupCatalogRevisions   map[string]*atomic.Uint64
	groupPointSnapshots     map[string]*groupPointSnapshotStore
	memberCoverageSnapshots map[memberCoverageSnapshotKey]*memberCoverageSnapshotStore
	groupNodeIDs            map[string][]awu.NodeID
	businessNS              uint16
	managementNS            uint16
	devicesID               awu.NodeID
	methodsID               awu.NodeID
	managerRootID           awu.NodeID
	groupsRootID            awu.NodeID
	sourcesRootID           awu.NodeID
	calculationsRootID      awu.NodeID
}

type upstreamCatalogPlan struct {
	desired      map[string]domain.CatalogNode
	groupForNode map[string]string
}

func NewUpstreamServer(cfg UpstreamConfig, backend UpstreamBackend) (*UpstreamServer, error) {
	if backend == nil {
		return nil, errors.New("upstream backend is required")
	}
	if strings.TrimSpace(cfg.EndpointURL) == "" {
		return nil, errors.New("upstream endpoint URL is required")
	}
	if cfg.CertificateFile == "" || cfg.PrivateKeyFile == "" {
		return nil, errors.New("upstream certificate and private key are required")
	}
	if cfg.CommandTimeout <= 0 {
		cfg.CommandTimeout = 5 * time.Second
	}
	if cfg.MaxSessions == 0 {
		cfg.MaxSessions = 10
	}
	if cfg.MaxWorkerThreads == 0 {
		cfg.MaxWorkerThreads = 16
	}
	if cfg.Username == "" {
		cfg.Username = "user1"
	}
	if cfg.Password == "" {
		cfg.Password = "pwd"
	}

	application := awu.ApplicationDescription{
		ApplicationURI:  ApplicationNamespaceURI,
		ProductURI:      "urn:RcdManager",
		ApplicationName: awu.NewLocalizedText("RCD OPC Manager", "zh-CN"),
		ApplicationType: awu.ApplicationTypeServer,
		DiscoveryURLs:   []string{cfg.EndpointURL},
	}
	serverCapabilities := awu.NewServerCapabilities()
	// Atomic synchronization snapshots carry a complete typed field map.
	// Business handlers still enforce their own (usually smaller) bounds.
	serverCapabilities.MaxStringLength = 64 * 1024
	serverCapabilities.MaxArrayLength = managementMaxArrayLength
	serverCapabilities.MinSupportedSampleRate = upstreamMinimumSamplingIntervalMS
	adapter := &UpstreamServer{
		cfg: cfg, backend: backend,
		business:                make(map[string]*businessEntry),
		management:              make(map[string]awserver.Node),
		managementGroups:        make(map[string]awserver.Node),
		managementSources:       make(map[string]awserver.Node),
		sourceVersionTreeHashes: make(map[string]string),
		sourceVersionTreeRoots:  make(map[string]awserver.Node),
		memberTreeHashes:        make(map[string]string),
		memberTreeNodeIDs:       make(map[string]map[string]awu.NodeID),
		memberTreeRouteIDs:      make(map[string][]awu.NodeID),
		groupCatalogRevisions:   make(map[string]*atomic.Uint64),
		groupPointSnapshots:     make(map[string]*groupPointSnapshotStore),
		memberCoverageSnapshots: make(map[memberCoverageSnapshotKey]*memberCoverageSnapshotStore),
		groupNodeIDs:            make(map[string][]awu.NodeID),
	}
	opts := []awserver.Option{
		awserver.WithServerCapabilities(serverCapabilities),
		awserver.WithMaxSessionCount(cfg.MaxSessions),
		awserver.WithMaxSubscriptionCount(cfg.MaxSubscriptions),
		awserver.WithMaxWorkerThreads(cfg.MaxWorkerThreads),
		awserver.WithTransportLimits(65536, 16*1024*1024, 256),
		awserver.WithAnonymousIdentity(true),
		awserver.WithSecurityPolicyNone(true),
		awserver.WithRolePermissions(controlRolePermissions()),
		awserver.WithAuthenticateUserNameIdentityFunc(func(identity awu.UserNameIdentity, _, _ string) error {
			userOK := subtle.ConstantTimeCompare([]byte(identity.UserName), []byte(cfg.Username)) == 1
			passOK := subtle.ConstantTimeCompare([]byte(identity.Password), []byte(cfg.Password)) == 1
			if !userOK || !passOK {
				return awu.BadUserAccessDenied
			}
			return nil
		}),
		awserver.WithEndpointProfiles(
			awserver.EndpointProfile{
				SecurityPolicyURI: awu.SecurityPolicyURINone,
				SecurityMode:      awu.MessageSecurityModeNone,
				AllowAnonymous:    true,
			},
			awserver.EndpointProfile{
				SecurityPolicyURI: awu.SecurityPolicyURIBasic256Sha256,
				SecurityMode:      awu.MessageSecurityModeSignAndEncrypt,
				AllowAnonymous:    true,
				AllowUserName:     true,
			},
		),
		awserver.WithSessionScopedWriteHandlers(true),
		awserver.WithSessionEventHandler(adapter.handleSessionEvent),
	}
	if strings.TrimSpace(cfg.ListenAddress) != "" {
		opts = append(opts, awserver.WithListenAddress(cfg.ListenAddress))
	}
	if cfg.InsecureSkipVerify {
		opts = append(opts, awserver.WithInsecureSkipVerify())
	}
	srv, err := awserver.New(application, cfg.CertificateFile, cfg.PrivateKeyFile, cfg.EndpointURL, opts...)
	if err != nil {
		return nil, err
	}
	adapter.server = srv
	adapter.businessNS = srv.NamespaceManager().Add(BusinessNamespaceURI)
	adapter.managementNS = srv.NamespaceManager().Add(ManagementNamespaceURI)
	if adapter.businessNS != 2 || adapter.managementNS != 3 {
		return nil, fmt.Errorf("unexpected namespace indexes: business=%d management=%d", adapter.businessNS, adapter.managementNS)
	}
	if err := adapter.addRoots(); err != nil {
		return nil, err
	}
	return adapter, nil
}

func controlRolePermissions() []awu.RolePermissionType {
	permissions := append([]awu.RolePermissionType(nil), awserver.DefaultRolePermissions...)
	control := awu.PermissionTypeBrowse | awu.PermissionTypeRead | awu.PermissionTypeWrite |
		awu.PermissionTypeReadHistory | awu.PermissionTypeReceiveEvents | awu.PermissionTypeCall
	for i := range permissions {
		if permissions[i].RoleID == awu.ObjectIDWellKnownRoleAnonymous || permissions[i].RoleID == awu.ObjectIDWellKnownRoleAuthenticatedUser {
			permissions[i].Permissions = control
		}
	}
	return permissions
}

func (s *UpstreamServer) Listen() (net.Listener, error) {
	listenAddress := strings.TrimSpace(s.server.ListenAddress())
	if listenAddress == "" {
		baseURL, err := url.Parse(s.server.EndpointURL())
		if err != nil {
			return nil, fmt.Errorf("parse OPC endpoint URL %q: %w", s.server.EndpointURL(), err)
		}
		listenAddress = net.JoinHostPort("", baseURL.Port())
	}
	ln, err := net.Listen("tcp", listenAddress)
	if err != nil {
		return nil, fmt.Errorf("listen OPC %s: %w", listenAddress, err)
	}
	return ln, nil
}

func (s *UpstreamServer) Serve(ctx context.Context, ln net.Listener) error {
	if ln == nil {
		return awu.BadResourceUnavailable
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			_ = ln.Close()
			return err
		}
		if ctx.Done() != nil {
			done := make(chan struct{})
			defer close(done)
			go func() {
				select {
				case <-ctx.Done():
					_ = s.Close()
				case <-done:
				}
			}()
		}
	}
	return s.server.Serve(ln)
}

func (s *UpstreamServer) ListenAndServe() error {
	ln, err := s.Listen()
	if err != nil {
		return err
	}
	return s.Serve(context.Background(), ln)
}

func (s *UpstreamServer) Close() error {
	return s.server.Close()
}

func (s *UpstreamServer) NamespaceURIs() []string {
	return append([]string(nil), s.server.NamespaceUris()...)
}

// ReconcileCatalog adds live nodes and marks removed nodes BadOutOfService.
// Marked nodes are physically removed only when the process restarts.
func (s *UpstreamServer) ReconcileCatalog(catalog domain.CatalogUnion, groups []domain.Group, sources []domain.Source) error {
	plan, err := s.validateCatalog(catalog, groups, sources)
	if err != nil {
		return err
	}
	desired, groupForNode := plan.desired, plan.groupForNode

	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.validatePublishedNamesLocked(desired); err != nil {
		return err
	}
	// Recheck hot shapes under the mutation lock in case another reconciliation
	// completed after the dry-run.
	for identifier, spec := range desired {
		if existing := s.business[identifier]; existing != nil &&
			(existing.spec.Class != spec.Class || existing.spec.DataType != spec.DataType || existing.spec.ValueRank != spec.ValueRank) {
			return fmt.Errorf("cannot hot-change shape of node %q", identifier)
		}
	}
	type businessRollbackState struct {
		retired  bool
		writable bool
	}
	prevBusiness := make(map[string]businessRollbackState, len(s.business))
	for identifier, entry := range s.business {
		prevBusiness[identifier] = businessRollbackState{
			retired:  entry.retired.Load(),
			writable: entry.spec.Writable,
		}
	}
	addedBusiness := make([]string, 0)
	rollbackBusiness := func() {
		ns := s.server.NamespaceManager()
		for _, identifier := range addedBusiness {
			if entry := s.business[identifier]; entry != nil && entry.node != nil {
				_ = ns.DeleteNode(entry.node, true)
			}
			delete(s.business, identifier)
		}
		for identifier, prev := range prevBusiness {
			entry := s.business[identifier]
			if entry == nil {
				continue
			}
			entry.retired.Store(prev.retired)
			if node, ok := entry.node.(*awserver.VariableNode); ok && entry.spec.Writable != prev.writable {
				if !prev.writable {
					entry.writable.Store(false)
				}
				access := awu.AccessLevelsCurrentRead
				if prev.writable {
					access |= awu.AccessLevelsCurrentWrite
				}
				node.SetAccessLevel(access)
				entry.writable.Store(prev.writable)
				entry.spec.Writable = prev.writable
			}
		}
	}

	for identifier, entry := range s.business {
		_, exists := desired[identifier]
		entry.retired.Store(!exists)
	}
	for identifier, spec := range desired {
		if existing := s.business[identifier]; existing != nil {
			existing.retired.Store(spec.Retired)
			if node, ok := existing.node.(*awserver.VariableNode); ok && existing.spec.Writable != spec.Writable {
				// Withdraw permission before publishing read-only access. Grant it
				// only after the attribute is updated; the handler stays installed.
				if !spec.Writable {
					existing.writable.Store(false)
				}
				access := awu.AccessLevelsCurrentRead
				if spec.Writable {
					access |= awu.AccessLevelsCurrentWrite
				}
				node.SetAccessLevel(access)
				existing.writable.Store(spec.Writable)
				existing.spec.Writable = spec.Writable
			}
			continue
		}
		entry, err := s.addBusinessNodeLocked(spec)
		if err != nil {
			rollbackBusiness()
			return err
		}
		entry.retired.Store(spec.Retired)
		s.business[identifier] = entry
		addedBusiness = append(addedBusiness, identifier)
	}

	if err := s.reconcileManagementLocked(catalog, groups, sources); err != nil {
		rollbackBusiness()
		return err
	}
	s.groupNodeIDs = make(map[string][]awu.NodeID, len(catalog.Groups))
	for identifier, groupID := range groupForNode {
		if entry := s.business[identifier]; entry != nil && entry.spec.Class == domain.NodeClassVariable {
			s.groupNodeIDs[groupID] = append(s.groupNodeIDs[groupID], entry.node.NodeID())
		}
	}
	for _, group := range groups {
		for _, name := range []string{"SelectedSourceId", "SelectionRevision", "Send"} {
			s.groupNodeIDs[group.ID] = append(s.groupNodeIDs[group.ID], awu.NewNodeIDString(s.managementNS, "Groups/"+group.ID+"/"+name))
		}
		if _, ok := s.backend.(RedundancyBackend); ok {
			s.groupNodeIDs[group.ID] = append(s.groupNodeIDs[group.ID], awu.NewNodeIDString(s.managementNS, "Groups/"+group.ID+"/AutomaticSelection"))
		}
	}
	for _, group := range groups {
		s.groupNodeIDs[group.ID] = append(s.groupNodeIDs[group.ID], s.memberTreeRouteIDs[group.ID]...)
	}
	// A legacy command variable is shared by the devices on its physical port.
	// Its ACK view can become ambiguous when any of those device routes changes.
	commandsByPort := make(map[string][]awu.NodeID)
	for identifier, spec := range desired {
		if spec.Kind == "command" && spec.Class == domain.NodeClassVariable {
			commandsByPort[spec.PortID] = append(commandsByPort[spec.PortID], s.business[identifier].node.NodeID())
		}
	}
	for _, source := range sources {
		for _, binding := range source.GroupBindings {
			s.groupNodeIDs[binding.GroupID] = append(s.groupNodeIDs[binding.GroupID], commandsByPort[binding.PortID]...)
		}
	}
	for groupID, nodes := range s.groupNodeIDs {
		unique := make(map[awu.NodeID]struct{}, len(nodes))
		filtered := nodes[:0]
		for _, node := range nodes {
			if _, exists := unique[node]; !exists {
				unique[node] = struct{}{}
				filtered = append(filtered, node)
			}
		}
		sort.Slice(filtered, func(i, j int) bool { return fmt.Sprint(filtered[i]) < fmt.Sprint(filtered[j]) })
		s.groupNodeIDs[groupID] = filtered
	}
	return nil
}

// ValidateCatalog performs every deterministic address-space check without
// changing nodes. Runtime calls this before committing a hot catalog/config
// version to SQLite or its in-memory route table.
func (s *UpstreamServer) ValidateCatalog(catalog domain.CatalogUnion, groups []domain.Group, sources []domain.Source) error {
	_, err := s.validateCatalog(catalog, groups, sources)
	return err
}

// IncompatibleCatalogNodes returns a map of node identifier -> rejection reason
// for every node in catalog that cannot be published into the running upstream
// address space (such as hot-incompatible shape changes against already-created
// business nodes, unsupported types, or reserved names).
func (s *UpstreamServer) IncompatibleCatalogNodes(catalog domain.CatalogUnion) map[string]string {
	incompatible := make(map[string]string)
	desired := make(map[string]domain.CatalogNode)
	groupForNode := make(map[string]string)
	reserved := map[string]struct{}{"Devices": {}, "Methods": {}}
	methodArgReserved := make(map[string]struct{})

	for groupID, nodes := range catalog.Groups {
		for identifier, node := range nodes {
			if identifier == "" || node.Key.Identifier != identifier {
				incompatible[identifier] = fmt.Sprintf("catalog node identifier mismatch for %q", identifier)
				continue
			}
			if node.Key.NamespaceURI != BusinessNamespaceURI {
				incompatible[identifier] = fmt.Sprintf("node %q uses unsupported namespace %q", identifier, node.Key.NamespaceURI)
				continue
			}
			if _, conflict := reserved[identifier]; conflict {
				incompatible[identifier] = fmt.Sprintf("node %q conflicts with a reserved address-space node", identifier)
				continue
			}
			if existingGroup, exists := groupForNode[identifier]; exists && existingGroup != groupID {
				incompatible[identifier] = fmt.Sprintf("node %q appears in groups %q and %q", identifier, existingGroup, groupID)
				continue
			}
			switch node.Class {
			case domain.NodeClassVariable:
				if _, err := awcullenDataType(node.DataType); err != nil {
					incompatible[identifier] = fmt.Sprintf("node %q: %v", identifier, err)
					continue
				}
			case domain.NodeClassMethod:
				if !validProxyMethod(node) {
					incompatible[identifier] = fmt.Sprintf("method %q does not match HexData String -> Result String", identifier)
					continue
				}
				methodArgReserved[identifier+"_Input"] = struct{}{}
				methodArgReserved[identifier+"_Output"] = struct{}{}
			default:
				incompatible[identifier] = fmt.Sprintf("unsupported node class %q", node.Class)
				continue
			}
			desired[identifier] = node
			groupForNode[identifier] = groupID
		}
	}
	for identifier := range desired {
		if _, conflict := methodArgReserved[identifier]; conflict {
			incompatible[identifier] = fmt.Sprintf("node %q conflicts with a method argument node", identifier)
		}
	}
	s.mu.RLock()
	for identifier, spec := range desired {
		if _, already := incompatible[identifier]; already {
			continue
		}
		if existing := s.business[identifier]; existing != nil &&
			(existing.spec.Class != spec.Class || existing.spec.DataType != spec.DataType || existing.spec.ValueRank != spec.ValueRank) {
			incompatible[identifier] = fmt.Sprintf("cannot hot-change shape of node %q", identifier)
		}
	}
	s.mu.RUnlock()
	return incompatible
}

func (s *UpstreamServer) validateCatalog(catalog domain.CatalogUnion, groups []domain.Group, sources []domain.Source) (upstreamCatalogPlan, error) {
	desired := make(map[string]domain.CatalogNode)
	groupForNode := make(map[string]string)
	reserved := map[string]struct{}{"Devices": {}, "Methods": {}}
	for groupID, nodes := range catalog.Groups {
		pointCount := 0
		for identifier, node := range nodes {
			if identifier == "" || node.Key.Identifier != identifier {
				return upstreamCatalogPlan{}, fmt.Errorf("catalog node identifier mismatch for %q", identifier)
			}
			if node.Key.NamespaceURI != BusinessNamespaceURI {
				return upstreamCatalogPlan{}, fmt.Errorf("node %q uses unsupported namespace %q", identifier, node.Key.NamespaceURI)
			}
			if _, conflict := reserved[identifier]; conflict {
				return upstreamCatalogPlan{}, fmt.Errorf("node %q conflicts with a reserved address-space node", identifier)
			}
			if existingGroup, exists := groupForNode[identifier]; exists && existingGroup != groupID {
				return upstreamCatalogPlan{}, fmt.Errorf("node %q appears in groups %q and %q", identifier, existingGroup, groupID)
			}
			desired[identifier] = node
			groupForNode[identifier] = groupID
			switch node.Class {
			case domain.NodeClassVariable:
				if _, err := awcullenDataType(node.DataType); err != nil {
					return upstreamCatalogPlan{}, fmt.Errorf("node %q: %w", identifier, err)
				}
			case domain.NodeClassMethod:
				if !validProxyMethod(node) {
					return upstreamCatalogPlan{}, fmt.Errorf("method %q does not match HexData String -> Result String", identifier)
				}
				reserved[identifier+"_Input"] = struct{}{}
				reserved[identifier+"_Output"] = struct{}{}
			default:
				return upstreamCatalogPlan{}, fmt.Errorf("unsupported node class %q", node.Class)
			}
			if memberCoveragePoint(node) {
				pointCount++
			}
		}
		if pointCount > managementMaxArrayLength {
			return upstreamCatalogPlan{}, fmt.Errorf("group %q has %d data points; maximum is %d", groupID, pointCount, managementMaxArrayLength)
		}
	}
	for identifier := range desired {
		if _, conflict := reserved[identifier]; conflict {
			return upstreamCatalogPlan{}, fmt.Errorf("node %q conflicts with a method argument node", identifier)
		}
	}
	groupIDs := make(map[string]struct{}, len(groups))
	for _, group := range groups {
		if group.ID == "" {
			return upstreamCatalogPlan{}, errors.New("management group id is required")
		}
		if _, exists := groupIDs[group.ID]; exists {
			return upstreamCatalogPlan{}, fmt.Errorf("duplicate management group %q", group.ID)
		}
		groupIDs[group.ID] = struct{}{}
	}
	sourceIDs := make(map[string]struct{}, len(sources))
	for _, source := range sources {
		if _, exists := groupIDs[source.GroupID]; !exists {
			return upstreamCatalogPlan{}, fmt.Errorf("source %q references missing group %q", source.ID, source.GroupID)
		}
		for _, binding := range source.GroupBindings {
			if _, exists := groupIDs[binding.GroupID]; !exists {
				return upstreamCatalogPlan{}, fmt.Errorf("source %q device binding references missing group %q", source.ID, binding.GroupID)
			}
		}
		if _, exists := sourceIDs[source.ID]; exists {
			return upstreamCatalogPlan{}, fmt.Errorf("duplicate management source %q", source.ID)
		}
		sourceIDs[source.ID] = struct{}{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for identifier, spec := range desired {
		if existing := s.business[identifier]; existing != nil &&
			(existing.spec.Class != spec.Class || existing.spec.DataType != spec.DataType || existing.spec.ValueRank != spec.ValueRank) {
			return upstreamCatalogPlan{}, fmt.Errorf("cannot hot-change shape of node %q", identifier)
		}
	}
	if err := s.validatePublishedNamesLocked(desired); err != nil {
		return upstreamCatalogPlan{}, err
	}
	return upstreamCatalogPlan{desired: desired, groupForNode: groupForNode}, nil
}

func (s *UpstreamServer) ForceSessionRefresh(sessionID, groupID string) int {
	s.mu.RLock()
	nodes := append([]awu.NodeID(nil), s.groupNodeIDs[groupID]...)
	s.mu.RUnlock()
	id := awu.ParseNodeID(sessionID)
	if id == nil {
		return 0
	}
	return forceSessionRefreshBatches(nodes, func(batch []awu.NodeID) int {
		return s.server.ForceResampleSessionNodes(id, batch)
	})
}

func (s *UpstreamServer) NotifyCommandResult(sessionID string, key domain.NodeKey, sample domain.Sample) {
	id := awu.ParseNodeID(sessionID)
	if id == nil {
		return
	}
	var ns uint16
	switch key.NamespaceURI {
	case "urn:SerialServer":
		ns = 2
	case "urn:RcdManager:management":
		ns = s.managementNS
	default:
		return
	}
	s.server.QueueSessionNodeValue(id, awu.NewNodeIDString(ns, domain.PublishedIdentifier(key)), sampleToDataValue(sample, domain.DataTypeString, awu.ValueRankScalar, time.Now()))
}

// ForceCalculationRefresh publishes central calculation changes to every
// upstream Session. Calculation routing is global, so unlike a group route
// switch the same changed NodeIds must be resampled for all Sessions.
func (s *UpstreamServer) ForceCalculationRefresh(identifiers []string) int {
	if len(identifiers) == 0 {
		return 0
	}
	nodes := make([]awu.NodeID, 0, len(identifiers))
	s.mu.RLock()
	for _, identifier := range identifiers {
		if entry := s.business[identifier]; entry != nil && entry.spec.Class == domain.NodeClassVariable {
			nodes = append(nodes, entry.node.NodeID())
		}
	}
	s.mu.RUnlock()
	total := 0
	for _, session := range s.server.Sessions() {
		id := session.SessionID
		total += forceSessionRefreshBatches(nodes, func(batch []awu.NodeID) int {
			return s.server.ForceResampleSessionNodes(id, batch)
		})
	}
	return total
}

func forceSessionRefreshBatches(nodes []awu.NodeID, refresh func([]awu.NodeID) int) int {
	total := 0
	for start := 0; start < len(nodes); start += forceSessionRefreshBatchSize {
		end := min(start+forceSessionRefreshBatchSize, len(nodes))
		total += refresh(nodes[start:end])
	}
	return total
}

func (s *UpstreamServer) Sessions() []awserver.SessionSnapshot {
	return s.server.Sessions()
}

// UpstreamSessionInfo enriches an awcullen SessionSnapshot with live session
// security/identity metadata and subscription/monitored-item counts.
type UpstreamSessionInfo struct {
	Snapshot           awserver.SessionSnapshot
	Attached           bool
	SecurityPolicy     string
	SecurityMode       string
	AuthMechanism      string
	UserID             string
	SubscriptionCount  int
	MonitoredItemCount int
	TimeoutMs          float64
}

func (s *UpstreamServer) SessionInfos() []UpstreamSessionInfo {
	snapshots := s.server.Sessions()
	sm := s.server.SessionManager()
	subm := s.server.SubscriptionManager()
	result := make([]UpstreamSessionInfo, 0, len(snapshots))
	for _, snap := range snapshots {
		info := UpstreamSessionInfo{
			Snapshot:       snap,
			Attached:       snap.SecureChannelID != 0,
			SecurityPolicy: shortSecurityPolicy(snap.SecurityPolicyURI),
			SecurityMode:   snap.SecurityMode.String(),
			TimeoutMs:      snap.Timeout,
		}
		if sm != nil {
			if sess, ok := sm.GetBySessionID(snap.SessionID); ok && sess != nil {
				info.AuthMechanism, info.UserID = sessionUserIdentityInfo(sess.UserIdentity())
				if subm != nil {
					subs := subm.GetBySession(sess)
					info.SubscriptionCount = len(subs)
					for _, sub := range subs {
						info.MonitoredItemCount += sub.ItemCount()
					}
				}
			}
		}
		result = append(result, info)
	}
	return result
}

// SessionClientInfo returns the client session name and remote peer address for
// one session using only the Server.Sessions() snapshot, avoiding any lock or
// iteration over SubscriptionManager.
func (s *UpstreamServer) SessionClientInfo(sessionID string) (clientName, remoteAddr string, ok bool) {
	if sessionID == "" {
		return "", "", false
	}
	for _, snap := range s.server.Sessions() {
		if fmt.Sprint(snap.SessionID) == sessionID {
			return snap.SessionName, snap.RemoteAddress, true
		}
	}
	return "", "", false
}

func shortSecurityPolicy(uri string) string {
	return strings.TrimSpace(strings.TrimPrefix(uri, "http://opcfoundation.org/UA/SecurityPolicy#"))
}

func sessionUserIdentityInfo(identity any) (mechanism, userID string) {
	switch ui := identity.(type) {
	case awu.UserNameIdentity:
		return "UserName", ui.UserName
	case awu.X509Identity:
		return "X509", "<certificate>"
	case awu.IssuedIdentity:
		return "Issued", "<issued>"
	default:
		return "Anonymous", "<anonymous>"
	}
}

func (s *UpstreamServer) SubscriptionCount() int {
	return s.server.SubscriptionManager().Len()
}

func (s *UpstreamServer) SubscriptionDiagnostics() []awu.SubscriptionDiagnosticsDataType {
	result := make([]awu.SubscriptionDiagnosticsDataType, 0)
	for _, sub := range s.server.SubscriptionManager().Subscriptions() {
		result = append(result, sub.DiagnosticsSnapshot())
	}
	return result
}

func (s *UpstreamServer) handleSessionEvent(event awserver.SessionEvent) {
	sessionID := fmt.Sprint(event.Session.SessionID)
	kind := sessionEventKindText(event.Kind)
	level := slog.LevelInfo
	if event.Kind == awserver.SessionDetached || (event.Kind == awserver.SessionClosed && event.Reason == awserver.SessionCloseReasonTimeout) {
		level = slog.LevelWarn
	}
	attrs := []any{
		"event", kind,
		"session_id", sessionID,
		"session_name", event.Session.SessionName,
		"client_application_uri", event.Session.ClientApplicationURI,
		"remote_address", event.Session.RemoteAddress,
		"channel_id", event.Session.SecureChannelID,
		"old_channel_id", event.OldChannelID,
		"endpoint_url", event.Session.EndpointURL,
		"security_policy", event.Session.SecurityPolicyURI,
		"security_mode", event.Session.SecurityMode.String(),
		"session_timeout_ms", event.Session.Timeout,
		"session_created_at", event.Session.CreatedAt,
		"last_access_at", event.Session.LastAccess,
	}
	if event.Kind == awserver.SessionClosed {
		attrs = append(attrs, "close_reason", sessionCloseReasonText(event.Reason))
	}
	slog.Log(context.Background(), level, "OPC Session lifecycle", attrs...)

	var err error
	switch event.Kind {
	case awserver.SessionActivated, awserver.SessionAttached:
		err = s.backend.OpenSession(sessionID)
	case awserver.SessionDetached:
		err = s.backend.TouchSession(sessionID)
	case awserver.SessionClosed:
		s.backend.CloseSession(sessionID)
	}
	if err != nil {
		if event.Kind == awserver.SessionDetached && (errors.Is(err, domain.ErrSessionClosed) || errors.Is(err, domain.ErrNotFound)) {
			slog.Debug("OPC Session detach raced with session close",
				"event", kind,
				"session_id", sessionID,
				"remote_address", event.Session.RemoteAddress,
				"error", err,
			)
			return
		}
		slog.Error("OPC Session lifecycle synchronization failed",
			"event", kind,
			"session_id", sessionID,
			"remote_address", event.Session.RemoteAddress,
			"error", err,
		)
	}
}

func sessionEventKindText(kind awserver.SessionEventKind) string {
	switch kind {
	case awserver.SessionCreated:
		return "created"
	case awserver.SessionActivated:
		return "activated"
	case awserver.SessionAttached:
		return "attached"
	case awserver.SessionDetached:
		return "detached"
	case awserver.SessionClosed:
		return "closed"
	default:
		return fmt.Sprintf("unknown_%d", kind)
	}
}

func sessionCloseReasonText(reason awserver.SessionCloseReason) string {
	switch reason {
	case awserver.SessionCloseReasonNone:
		return "none"
	case awserver.SessionCloseReasonClient:
		return "client"
	case awserver.SessionCloseReasonTimeout:
		return "timeout"
	case awserver.SessionCloseReasonServerShutdown:
		return "server_shutdown"
	default:
		return fmt.Sprintf("unknown_%d", reason)
	}
}

func (s *UpstreamServer) commandContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), s.cfg.CommandTimeout)
}
