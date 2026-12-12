package serve

import (
	"context"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	appmemory "github.com/term-llm/term-llm/internal/app/memory"
	"github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/app/serve/authorship"
	"github.com/term-llm/term-llm/internal/app/serve/browserauth"
	"github.com/term-llm/term-llm/internal/app/serve/csp"
	"github.com/term-llm/term-llm/internal/app/serve/mentionsearch"
	"github.com/term-llm/term-llm/internal/app/serve/modelcatalog"
	"github.com/term-llm/term-llm/internal/app/serve/notification"
	"github.com/term-llm/term-llm/internal/app/serve/sharing"
	serveshell "github.com/term-llm/term-llm/internal/app/serve/shell"
	"github.com/term-llm/term-llm/internal/app/serve/widgetweb"
	"github.com/term-llm/term-llm/internal/app/uploads"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/filetrack"
	"github.com/term-llm/term-llm/internal/linkeddevices"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/restart"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/skills"
	"github.com/term-llm/term-llm/internal/tools"
)

type serveServer struct {
	responseActiveNow func() time.Time // Optional stopwatch clock for deterministic tests.
	fileChangesComponent
	branchComponent
	commitComponent
	authors                  authorship.Directory
	admissionInstanceOnce    sync.Once
	admissionInstanceID      string
	uploadHandler            uploads.ReferenceHandler
	linkedUploads            uploads.LinkedUploads
	reloadRunsUnregister     func()
	browserAuth              *browserauth.Handler
	reloadHTTPOnce           sync.Once
	reloadHTTP               *restart.HTTPTransport
	cfg                      serveServerConfig
	sessionMgr               *serveSessionManager
	jobsV2                   *jobsV2Manager
	cfgRef                   *config.Config
	providerCreds            llm.ProviderCredentialCache
	store                    session.Store
	sessionStore             runtime.SessionStoreOverrides
	memoryPaths              appmemory.Paths
	mediaPublisher           *serveMediaPublisher
	linkedDevices            *linkeddevices.ServeHost
	approvalDefault          tools.ApprovalMode
	sharing                  sharing.Endpoints
	projectsEnabled          bool
	bootstrapProjectID       string
	startupDir               string
	projectStatusMu          sync.Mutex
	projectStatuses          map[string]projectStatusCacheEntry
	server                   *http.Server
	listener                 net.Listener
	shutdownCh               chan struct{}
	shutdownOnce             sync.Once
	modelsMu                 sync.Mutex
	modelsProviders          map[string]core.Provider // keyed by provider name
	modelsCache              modelcatalog.RowCache
	responseToSession        sync.Map // response_id (string) → session_id (string)
	sessionToResponse        sync.Map // session_id (string) → latest response_id (string)
	restoringWebRuns         bool
	agentWakeMu              sync.Mutex
	agentWakeActive          map[string]bool
	agentWakeSignals         map[string]uint64
	agentWakeWG              sync.WaitGroup
	agentWakeRetryDelays     []time.Duration // test seam; nil → production retry backoff schedule
	responseRunsOnce         sync.Once
	responseRuns             *responseRunManager
	agentOwner               *runtime.AgentHostOwner
	childRunsOnce            sync.Once
	childRuns                *childRunRegistry
	responseOwnerOnce        sync.Once
	responseLifecycleOnce    sync.Once
	responseLifecycleCancel  context.CancelFunc
	responseLifecycleWG      sync.WaitGroup
	responseOwnerInstanceID  string
	attentionDiagnostics     serveAttentionDiagnostics
	eventBrokerMu            sync.Mutex
	eventBroker              *serveEventBroker
	eventWatcherMu           sync.Mutex
	eventWatcherCancel       context.CancelFunc
	eventWatcherWG           sync.WaitGroup
	completionPushWake       chan struct{}
	completionPushWG         sync.WaitGroup
	transcriptIndexerOnce    sync.Once
	transcriptIndexer        session.TranscriptIndexer
	baseSystemPrompt         string
	skillsSetup              *skills.Setup
	skillsConfig             *config.SkillsConfig
	skillsCacheMu            sync.Mutex
	skillsByDir              map[string]serveSkillsCacheEntry
	mentionSearch            mentionsearch.Search
	runtimeFactory           func(ctx context.Context, request serveRuntimeRequest) (*serveRuntime, error)
	agentRuntimeFactory      func(ctx context.Context, request serveRuntimeRequest) (*serveRuntime, error)
	titleProviderFactory     func(*config.Config) (core.Provider, error)
	autoTitleProviderFactory func(string) (core.Provider, error)

	autoTitleMu              sync.Mutex
	autoTitleFlights         map[string]struct{}
	autoTitleAttempts        map[string]serveAutoTitleAttempt
	autoTitleSlots           chan struct{}
	autoTitleCtx             context.Context
	autoTitleCancel          context.CancelFunc
	autoTitleWG              sync.WaitGroup
	autoTitleStopping        bool
	pathNotesProviderFactory func(providerName, model string) (core.Provider, error)
	widgetEndpoints          widgetweb.Endpoints
	notifications            notification.Endpoints
	extensions               *serveExtensions
	csp                      *csp.Host // nil: report-only, reports discarded
	indexHTMLMu              sync.Mutex
	cachedIndexHTML          []byte
	worktreeRootOnce         sync.Once
	worktreeRoot             string
	worktreeRootErr          error
	fileTrackStoreFn         func() *filetrack.Store // test seam; nil → process-wide store from config
	worktreeRootFn           func() (string, error)  // test seam; nil → os.Getwd
	rootMutationAdmitted     func()                  // test seam; called while the exclusive root lease is held
	shellEndpoints           serveshell.Endpoints
	serveSkillRuns
	serveMCPWeb
	serveLiveComponent
}

// fileTrackStore returns the file-change history store, or nil when file
// tracking is disabled.
func (s *serveServer) fileTrackStore() *filetrack.Store {
	if s.fileTrackStoreFn != nil {
		return s.fileTrackStoreFn()
	}
	return runtime.FileTrackingStore(s.cfgRef)
}

func (s *serveServer) verboseLog(format string, args ...any) {
	if s.cfg.verbose {
		log.Printf("[verbose] "+format, args...)
	}
}
