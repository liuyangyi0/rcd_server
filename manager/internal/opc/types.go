package opc

import (
	"context"
	"errors"
	"strings"
	"time"

	"rcd_manager/internal/domain"
)

const (
	BusinessNamespaceURI    = "urn:SerialServer"
	TopologyNamespaceURI    = "urn:SerialServer:topology"
	ApplicationNamespaceURI = "urn:RcdManager:rcd_manager"
	ManagementNamespaceURI  = "urn:RcdManager:management"
	DefaultMonitorBatchSize = 500
	// The current Rust lower caps an OPC Session timeout at 60 seconds and does
	// not treat Publish traffic as Session activity. Probe well inside that cap.
	DefaultSessionProbeInterval         = 20 * time.Second
	SynchronizationFireDescription      = "UInt32（0..255）：楼宇 5 字节 Fire 状态第 0 字节（byte 0）。参考值：10(0x0A)=正常；1(0x01)=红色报警/红色报警闪；5(0x05)=黄色报警/黄色报警闪；6(0x06)=故障报警/故障报警闪；9(0x09)=闭锁。常亮与闪烁及细因需结合同名 Fire_01（后 4 字节）。发送仅接受 0..255。"
	SynchronizationFireExtraDescription = "UInt32（大端）：楼宇 5 字节 Fire 状态后 4 字节（bytes[1..5]）。参考值：正常=0x85000600(2231371264)；红色报警=0x88000700(2281703168)；红色报警闪=0xC8000700(3355444992)；黄色报警=0x86000C00(2248150016)；黄色报警闪=0xA6000C00(2785020928)；故障报警=0x82001200(2181042688)；故障报警闪=0xC2001200(3254784512)；闭锁=0x85000400(2231370752)。"
)

var ErrLowerUnavailable = errors.New("lower OPC source is unavailable")

// Original inter-unit document names are forwarded as typed state inputs.
// Read-only nodes are still rejected by the selected catalog's access check.
// Retain recognition of old communication versions during rolling upgrades.
func IsSynchronizationInput(key domain.NodeKey) bool {
	return key.NamespaceURI == BusinessNamespaceURI && (strings.HasPrefix(key.Identifier, "DATA.") || key.Identifier == "TransmitSnapshot" || strings.HasPrefix(key.Identifier, "RcdSync."))
}

type ConnectionState string

const (
	ConnectionDisconnected ConnectionState = "Disconnected"
	ConnectionConnecting   ConnectionState = "Connecting"
	ConnectionConnected    ConnectionState = "Connected"
)

type SessionState string

const (
	SessionInactive SessionState = "Inactive"
	SessionActive   SessionState = "Active"
)

type SubscriptionState string

const (
	SubscriptionInactive SubscriptionState = "Inactive"
	SubscriptionCreating SubscriptionState = "Creating"
	SubscriptionActive   SubscriptionState = "Active"
)

// LowerStatus is an immutable status snapshot for one downstream source.
type LowerStatus struct {
	SourceID           string
	Connection         ConnectionState
	Session            SessionState
	Subscription       SubscriptionState
	Catalog            domain.CatalogState
	Epoch              uint64
	ReconnectCount     uint64
	PointCount         int
	SubscriptionCount  int
	ConnectedAt        time.Time
	DisconnectedAt     time.Time
	LastDataAt         time.Time
	LastProbeAt        time.Time
	LastProbeLatencyMs int64
	LastError          string
	UpdatedAt          time.Time
}

type LowerProbeStage struct {
	Name       string
	OK         bool
	Message    string
	DurationMS int64
}

type LowerProbeResult struct {
	EndpointCount  int
	NamespaceCount int
	VariableCount  int
	MethodCount    int
	DurationMS     int64
	Stages         []LowerProbeStage
	Error          string
	TestedAt       time.Time
}

type PointStatistics struct {
	Good  int
	Bad   int
	Total int
}

type LowerSink interface {
	OnLowerStatus(LowerStatus)
	OnCatalog(domain.SourceCatalog)
	OnSample(sourceID string, key domain.NodeKey, sample domain.Sample)
}

// LowerStationVersionSink receives the lower's lightweight version revision
// invalidation. It is intentionally separate from OnSample so this management
// node can never enter the business KKS cache.
type LowerStationVersionSink interface {
	OnStationVersionRevision(sourceID, revision string, epoch uint64)
}

type NopLowerSink struct{}

func (NopLowerSink) OnLowerStatus(LowerStatus)                      {}
func (NopLowerSink) OnCatalog(domain.SourceCatalog)                 {}
func (NopLowerSink) OnSample(string, domain.NodeKey, domain.Sample) {}

type LowerConfig struct {
	LocalEndpoint        string
	LocalHostIP          string
	ExpectedGatewayID    string
	Source               domain.Source
	Password             string
	CertificateFile      string
	PrivateKeyFile       string
	PublishingInterval   time.Duration
	SamplingInterval     time.Duration
	MonitorBatchSize     int
	ConnectTimeout       time.Duration
	OperationTimeout     time.Duration
	AckProbeTimeout      time.Duration
	SessionProbeInterval time.Duration
	MinReconnectBackoff  time.Duration
	MaxReconnectBackoff  time.Duration
}

type LowerClient interface {
	Run(context.Context) error
	Read(context.Context, domain.NodeKey) (domain.Sample, error)
	Write(context.Context, domain.NodeKey, any) (domain.StatusCode, error)
	Call(context.Context, domain.NodeKey, string) (string, domain.StatusCode, error)
	Status() LowerStatus
}

// LegacyCommandClient fences subscription delivery while establishing the
// pre-write ACK baseline. ready resets the coordinator's provisional ACKs;
// false means its original reservation expired and no write may be sent.
type LegacyCommandClient interface {
	WriteLegacyCommandAtEpoch(context.Context, domain.NodeKey, any, uint64, func() bool) (domain.StatusCode, error)
}

// EpochPinnedLowerClient is implemented by supervisors that can bind a command
// to the exact downstream connection epoch captured when routing began.
type EpochPinnedLowerClient interface {
	WriteAtEpoch(context.Context, domain.NodeKey, any, uint64) (domain.StatusCode, error)
	CallAtEpoch(context.Context, domain.NodeKey, string, uint64) (string, domain.StatusCode, error)
}

// SampleRefresher is implemented by supervisors that can perform a
// non-disruptive batched Read of currently subscribed variable nodes (for
// example, to backfill samples dropped while a source was temporarily isolated
// by a peer catalog conflict).
type SampleRefresher interface {
	RefreshSamples(ctx context.Context, emit func(domain.NodeKey, domain.Sample)) error
}

// UpstreamBackend is implemented by the manager runtime. Command methods must
// pin the selected SourceID before making a lower OPC request.
type UpstreamBackend interface {
	OpenSession(sessionID string) error
	CloseSession(sessionID string)
	TouchSession(sessionID string) error
	ReadSample(sessionID string, key domain.NodeKey) domain.Sample
	WriteCommand(ctx context.Context, sessionID string, key domain.NodeKey, value any) (domain.StatusCode, error)
	CallCommand(ctx context.Context, sessionID string, key domain.NodeKey, hexData string) (string, domain.StatusCode, error)
	SelectSource(sessionID, groupID, sourceID string, expectedRevision uint64) (domain.GroupRoute, error)
	SetDefaultSource(groupID, sourceID string, expectedRevision uint64) (domain.Group, error)
	Session(sessionID string) (domain.Session, error)
	Groups() []domain.Group
	Sources() []domain.Source
	LowerStatus(sourceID string) (LowerStatus, bool)
	SourcePointStatistics(sourceID string) PointStatistics
	GroupForNode(identifier string) (string, bool)
	PendingCount(groupID string) int
}

// StationVersionBackend is optional so existing adapters and older test
// backends remain source-compatible. Values are physical-source metadata and
// are never resolved through an upstream Session route.
type StationVersionBackend interface {
	StationVersions(sourceID string) (domain.SourceStationVersions, bool)
}

// StationVersionCapabilityBackend lets an active old lower explicitly
// quarantine a cached snapshot created by a newer build. Unknown capability
// state is distinct from a confirmed unsupported current connection epoch.
type StationVersionCapabilityBackend interface {
	StationVersionSupport(sourceID string) (known, supported bool)
}

type CalculationMetadata struct {
	RoutingMode              string
	ActiveRevision           uint64
	ConfigHash               string
	RuleCount                uint32
	GoodCount                uint32
	BadCount                 uint32
	DefaultRouteRevision     uint64
	LastEvaluationAt         time.Time
	LastEvaluationDurationMS float64
	PendingRestart           bool
	CalculationNodeIDs       []string
}

type CalculationBackend interface {
	CalculationMetadata() CalculationMetadata
}

// GroupCommandBackend exposes unambiguous logical-device commands without
// changing the legacy physical-port NodeIds. Implementations must retain the
// same per-source physical-port lock used by the legacy command handlers.
type GroupCommandBackend interface {
	ReadGroupCommand(sessionID, groupID string) domain.Sample
	WriteGroupCommand(ctx context.Context, sessionID, groupID string, value any) (domain.StatusCode, error)
	CallGroupCommand(ctx context.Context, sessionID, groupID, hexData string) (string, domain.StatusCode, error)
}
