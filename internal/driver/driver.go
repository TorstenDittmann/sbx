// Package driver is the sandbox backend interface.
//
// API, auth, quotas, and the TTL reaper sit above this package and do not
// care how a sandbox is actually isolated. v0.1 ships a Docker driver and a
// gVisor driver (Docker with the runsc runtime). Later backends — Kata,
// Firecracker, Kubernetes — implement the same interface. Those backends can
// satisfy exec and files by dialing an in-guest agent; the Docker driver does
// the work through the engine API because both runc and runsc already expose
// exec and a writable workspace.
package driver

import (
	"context"
	"errors"
	"io"
	"time"
)

// ErrNotFound means the backend has no such sandbox.
var ErrNotFound = errors.New("not found")

// ErrRuntimeUnavailable means the requested runtime is not registered.
var ErrRuntimeUnavailable = errors.New("runtime unavailable")

// ErrImage means the backend could not resolve or pull an image.
var ErrImage = errors.New("image unavailable")

// ErrImageInUse means a container still uses the image, so it was kept.
var ErrImageInUse = errors.New("image in use")

// State is the lifecycle state reported by a driver.
type State string

const (
	StateRunning State = "running"
	StatePaused  State = "paused"
	StateStopped State = "stopped"
	StateUnknown State = "unknown"
)

// NetMode is the sandbox network policy.
type NetMode string

const (
	NetNone  NetMode = "none"
	NetFull  NetMode = "full"
	NetAllow NetMode = "allow"
)

// NetPolicy is the egress policy for one sandbox on a connected network.
// Allow and Deny hold domains, IPs, and CIDRs. The driver resolves domains.
type NetPolicy struct {
	Allow         []string
	Deny          []string
	BlockPrivate  bool
	BlockMetadata bool
	PrivateAllow  []string
	DNS           []string
	EgressKbps    int
	MaxConns      int
}

// Caps describes optional backend features.
type Caps struct {
	Pause          bool
	Snapshot       bool
	NetPolicy      bool
	IsolationLevel string
	// Exec is true when the backend can run a command.
	Exec bool
	// PTY, Watch, and Preview need the in-sandbox agent.
	PTY     bool
	Files   bool
	Watch   bool
	Preview bool
	// Networks lists the modes Create accepts.
	Networks []NetMode
	// Requirements are host dependencies (docker, kvm, ...).
	Requirements []string
}

// Info is one row of GET /v1/backends.
type Info struct {
	Name         string
	Available    bool
	Detail       string
	Isolation    string
	Pause        bool
	Snapshot     bool
	Exec         bool
	PTY          bool
	Files        bool
	Watch        bool
	Preview      bool
	Networks     []string
	Requirements []string
}

// Reporter is implemented by drivers that can say whether they are usable.
type Reporter interface {
	Report(ctx context.Context) Info
}

// Known is the backend ladder, in order.
func Known() []string {
	return []string{"docker", "gvisor", "kata", "firecracker"}
}

// Describe turns capabilities into an API row. available and detail come from a probe.
func Describe(name string, caps Caps, available bool, detail string) Info {
	nets := make([]string, 0, len(caps.Networks))
	for _, n := range caps.Networks {
		nets = append(nets, string(n))
	}
	reqs := caps.Requirements
	if reqs == nil {
		reqs = []string{}
	}
	return Info{
		Name: name, Available: available, Detail: detail, Isolation: caps.IsolationLevel,
		Pause: caps.Pause, Snapshot: caps.Snapshot, Exec: caps.Exec, PTY: caps.PTY,
		Files: caps.Files, Watch: caps.Watch, Preview: caps.Preview,
		Networks: nets, Requirements: reqs,
	}
}

// Mount attaches a named volume at a path inside the sandbox.
type Mount struct {
	Source string
	Target string
}

// SandboxSpec is the desired sandbox. ID is assigned by sbx, not the backend.
type SandboxSpec struct {
	ID       string
	Image    string
	CPU      float64
	MemoryMB int
	DiskMB   int
	PIDs     int
	Env      map[string]string
	Network  NetMode
	Policy   NetPolicy
	Labels   map[string]string
	Workdir  string
	Mounts   []Mount
	// Registry, when set, is the credential Image is pulled with.
	Registry *RegistryAuth
	// ForcePull pulls Image even when the daemon already has it, so the
	// registry checks Registry (or its absence) before a cached copy is used.
	ForcePull bool
}

// VolumeOps creates and deletes named volumes that outlive a sandbox.
type VolumeOps interface {
	CreateVolume(ctx context.Context, name string) error
	DeleteVolume(ctx context.Context, name string) error
}

// Handle is returned once the sandbox is running.
type Handle struct {
	ID          string
	RuntimeName string
}

// Status is a point-in-time view of one sandbox. OOMKilled and ExitCode are
// only meaningful once State is StateStopped, and only Inspect fills them.
type Status struct {
	ID        string
	SandboxID string
	State     State
	Image     string
	OOMKilled bool
	ExitCode  int
}

// EventKind is a runtime event a backend reports on its own.
type EventKind string

const (
	// EventOOM means the kernel OOM-killed a process in the sandbox. The
	// sandbox itself may still be running.
	EventOOM EventKind = "oom"
	// EventDie means the sandbox's main process exited.
	EventDie EventKind = "die"
)

// Event is one runtime event. ID is the backend handle (container ID).
type Event struct {
	Kind      EventKind
	ID        string
	SandboxID string
	ExitCode  int
}

// EventSource is implemented by backends that push runtime events. Watch
// blocks until ctx ends or the stream breaks; the caller reconnects.
type EventSource interface {
	WatchEvents(ctx context.Context, emit func(Event)) error
}

// ExecRequest runs a process inside a sandbox. Cmd is an argv, not a shell line.
type ExecRequest struct {
	Cmd            []string
	Cwd            string
	Env            map[string]string
	TimeoutSeconds int
	Stdin          io.Reader
}

// ExecResult is a finished process. Stdout and Stderr are empty when the
// caller consumed the stream via ExecStream.
type ExecResult struct {
	ExitCode  int
	Stdout    []byte
	Stderr    []byte
	Duration  time.Duration
	Truncated bool
}

// StreamKind identifies one chunk of an exec stream.
type StreamKind string

const (
	StreamStdout StreamKind = "stdout"
	StreamStderr StreamKind = "stderr"
)

// ExecChunk is one piece of multiplexed output.
type ExecChunk struct {
	Kind StreamKind
	Data []byte
}

// FileType is a directory listing entry kind.
type FileType string

const (
	FileFile FileType = "file"
	FileDir  FileType = "dir"
	FileLink FileType = "symlink"
)

// FileEntry is one directory entry.
type FileEntry struct {
	Name    string
	Path    string
	Type    FileType
	Size    int64
	Mode    uint32
	ModTime time.Time
}

// NetEnforcer installs and refreshes per-sandbox egress rules.
type NetEnforcer interface {
	ApplyNetPolicy(ctx context.Context, containerID string, spec SandboxSpec) error
	DropNetPolicy(ctx context.Context, containerID string) error
	RefreshNetPolicies(ctx context.Context) error
}

// Driver manages sandboxes for one isolation backend.
type Driver interface {
	Name() string
	Capabilities() Caps
	Ping(ctx context.Context) error
	EnsureImage(ctx context.Context, ref string) error
	Create(ctx context.Context, spec SandboxSpec) (Handle, error)
	Delete(ctx context.Context, id string) error
	Inspect(ctx context.Context, id string) (Status, error)
	List(ctx context.Context) ([]Status, error)
	Pause(ctx context.Context, id string) error
	Resume(ctx context.Context, id string) error
	Exec(ctx context.Context, id string, req ExecRequest) (ExecResult, error)
	ExecStream(ctx context.Context, id string, req ExecRequest, emit func(ExecChunk) error) (ExecResult, error)
	ListFiles(ctx context.Context, id, path string) ([]FileEntry, error)
	ReadFile(ctx context.Context, id, path string, max int) ([]byte, error)
	WriteFile(ctx context.Context, id, path string, content []byte, mode uint32) error
	RemoveFile(ctx context.Context, id, path string) error
}

// BuildSpec is an image build. Base is the image to start from. Each Run
// entry is a shell script executed with /bin/sh -c as root, in order. Tag is
// the reference the result is stored under.
type BuildSpec struct {
	Tag            string
	Base           string
	Run            []string
	TimeoutSeconds int
	// Registry and ForcePull apply to Base, as in SandboxSpec.
	Registry  *RegistryAuth
	ForcePull bool
	// Network is where RUN steps run: BuildNetSandbox (also the zero value),
	// BuildNetNone, or BuildNetBridge.
	Network string
}

// Build networks. See config.BuildConfig.Network.
const (
	BuildNetSandbox = "sandbox"
	BuildNetNone    = "none"
	BuildNetBridge  = "bridge"
)

// Builder is implemented by drivers that can build and cache images.
type Builder interface {
	HasImage(ctx context.Context, ref string) (bool, error)
	BuildImage(ctx context.Context, spec BuildSpec) error
	// PullImage pulls ref with auth even when the daemon has it. It checks
	// that a caller may still read an image a cached build started from.
	PullImage(ctx context.Context, ref string, auth *RegistryAuth) error
}

// SnapshotSpec commits a running sandbox to an image. Base is the image the
// sandbox started from, so the result can drop env the sandbox added on top
// of it. Workspace copies /workspace into the image; it is false when a
// volume is mounted there.
type SnapshotSpec struct {
	Tag       string
	Base      string
	Workspace bool
	// Origin is the image the sandbox was first created from. When Base is
	// an earlier snapshot of the same sandbox, a driver may build from
	// Origin instead of stacking on Base, so repeated hibernation does not
	// pile up layers and old copies of /workspace.
	Origin string
}

// Snapshotter is implemented by drivers that can commit a sandbox to an
// image. A driver that embeds one still reports Caps.Snapshot honestly, so
// callers check both.
type Snapshotter interface {
	Snapshot(ctx context.Context, id string, spec SnapshotSpec) error
}

// BuiltImage is an image a Builder made. Ref is its repo:tag.
type BuiltImage struct {
	Ref     string
	Created time.Time
	Size    int64
}

// ImageCollector is implemented by Builders that can list and remove the
// images they built, so unused ones can be garbage collected.
type ImageCollector interface {
	// ListBuiltImages returns every tag in repo that a build produced.
	ListBuiltImages(ctx context.Context, repo string) ([]BuiltImage, error)
	// RemoveImage untags ref and deletes its layers if nothing else uses
	// them. A missing image is success; one a container uses returns
	// ErrImageInUse.
	RemoveImage(ctx context.Context, ref string) error
}

// Stats is a point-in-time resource sample for one sandbox. CPUPercent is
// nil when the driver could not take two samples. DiskUsedBytes and
// DiskTotalBytes describe /workspace and are -1 when unknown.
type Stats struct {
	CPUSeconds       float64
	CPUPercent       *float64
	MemoryBytes      int64
	MemoryLimitBytes int64
	DiskUsedBytes    int64
	DiskTotalBytes   int64
	NetRxBytes       int64
	NetTxBytes       int64
	PIDs             int64
}

// StatsReader is implemented by drivers that can report resource usage.
// full asks for the slower fields: a sampled CPU percentage and disk usage.
// A cheap sample (full=false) is what /metrics takes on every scrape.
type StatsReader interface {
	Stats(ctx context.Context, id string, full bool) (Stats, error)
}
