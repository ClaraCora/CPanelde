package route

import (
	"context"
	"os"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/common/process"
	"github.com/sagernet/sing-box/common/taskmonitor"
	C "github.com/sagernet/sing-box/constant"
	"github.com/sagernet/sing-box/log"
	"github.com/sagernet/sing-box/option"
	R "github.com/sagernet/sing-box/route/rule"
	"github.com/sagernet/sing/common"
	E "github.com/sagernet/sing/common/exceptions"
	"github.com/sagernet/sing/common/task"
	"github.com/sagernet/sing/contrab/freelru"
	"github.com/sagernet/sing/contrab/maphash"
	"github.com/sagernet/sing/service"
	"github.com/sagernet/sing/service/pause"
)

var _ adapter.Router = (*Router)(nil)

type Router struct {
	rulesAccess                  sync.RWMutex
	rulesScope                   *adapter.Scope
	ruleReaders                  *sync.WaitGroup
	ctx                          context.Context
	logger                       log.ContextLogger
	inbound                      adapter.InboundManager
	outbound                     adapter.OutboundManager
	dns                          adapter.DNSRouter
	dnsTransport                 adapter.DNSTransportManager
	connection                   adapter.ConnectionManager
	network                      adapter.NetworkManager
	httpClientManager            adapter.HTTPClientManager
	rules                        []adapter.Rule
	needFindProcess              bool
	ruleSetNeedFindProcess       atomic.Bool
	ruleSetNeedFindProcessAccess sync.Mutex
	hasUpdatableRuleSet          bool
	needFindNeighbor             bool
	leaseFiles                   []string
	ruleSets                     []adapter.RuleSet
	ruleSetMap                   map[string]adapter.RuleSet
	ruleSetUpdater               *R.RuleSetUpdater
	processSearcher              process.Searcher
	processCache                 *freelru.Cache[processCacheKey, processCacheEntry]
	neighborResolver             adapter.NeighborResolver
	pauseManager                 pause.Manager
	trackers                     []adapter.ConnectionTracker
	platformInterface            adapter.PlatformInterface
}

func NewRouter(ctx context.Context, logFactory log.Factory, options option.RouteOptions, dnsOptions option.DNSOptions) *Router {
	platformInterface := service.FromContext[adapter.PlatformInterface](ctx)
	return &Router{
		ctx:               ctx,
		ruleReaders:       new(sync.WaitGroup),
		logger:            logFactory.NewLogger("router"),
		inbound:           service.FromContext[adapter.InboundManager](ctx),
		outbound:          service.FromContext[adapter.OutboundManager](ctx),
		dns:               service.FromContext[adapter.DNSRouter](ctx),
		dnsTransport:      service.FromContext[adapter.DNSTransportManager](ctx),
		connection:        service.FromContext[adapter.ConnectionManager](ctx),
		network:           service.FromContext[adapter.NetworkManager](ctx),
		httpClientManager: service.FromContext[adapter.HTTPClientManager](ctx),
		rules:             make([]adapter.Rule, 0, len(options.Rules)),
		ruleSetMap:        make(map[string]adapter.RuleSet),
		needFindProcess:   hasRule(options.Rules, isProcessRule) || hasDNSRule(dnsOptions.Rules, isProcessDNSRule) || options.FindProcess || C.IsAndroid && platformInterface != nil,
		needFindNeighbor:  hasRule(options.Rules, isNeighborRule) || hasDNSRule(dnsOptions.Rules, isNeighborDNSRule) || hasLocalNeighborDNSServer(dnsOptions.Servers) || options.FindNeighbor,
		leaseFiles:        options.DHCPLeaseFiles,
		pauseManager:      service.FromContext[pause.Manager](ctx),
		platformInterface: platformInterface,
	}
}

func (r *Router) Initialize(rules []option.Rule, ruleSets []option.RuleSet) error {
	for i, options := range rules {
		err := R.ValidateNoNestedRuleActions(options)
		if err != nil {
			return E.Cause(err, "parse rule[", i, "]")
		}
		rule, err := R.NewRule(r.ctx, r.logger, options, true)
		if err != nil {
			return E.Cause(err, "parse rule[", i, "]")
		}
		r.rules = append(r.rules, rule)
	}
	for i, options := range ruleSets {
		for _, tag := range options.Tag {
			if _, exists := r.ruleSetMap[tag]; exists {
				return E.New("duplicate rule-set tag: ", tag)
			}
			ruleSet, err := R.NewRuleSet(r.ctx, r.logger, tag, options)
			if err != nil {
				return E.Cause(err, "parse rule-set[", i, "]")
			}
			r.ruleSets = append(r.ruleSets, ruleSet)
			r.ruleSetMap[tag] = ruleSet
			if options.Type != C.RuleSetTypeInline {
				r.hasUpdatableRuleSet = true
			}
		}
	}
	return nil
}

func (r *Router) ValidateRuleActions() error {
	return r.validateRuleActions(r.rules)
}

func (r *Router) validateRuleActions(rules []adapter.Rule) error {
	for i, rule := range rules {
		var outboundTag, serverTag string
		switch action := rule.Action().(type) {
		case *R.RuleActionRoute:
			outboundTag = action.Outbound
		case *R.RuleActionBypass:
			outboundTag = action.Outbound
		case *R.RuleActionResolve:
			serverTag = action.Server
		}
		if outboundTag != "" {
			if _, loaded := r.outbound.Outbound(outboundTag); !loaded {
				return E.New("rule[", i, "]: outbound not found: ", outboundTag)
			}
		}
		if serverTag != "" {
			if _, loaded := r.dnsTransport.Transport(serverTag); !loaded {
				return E.New("rule[", i, "]: DNS server not found: ", serverTag)
			}
		}
	}
	return nil
}

func (r *Router) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	monitor := taskmonitor.New(r.logger, C.StartTimeout)
	switch stage {
	case adapter.StartStateInitialize:
		r.rulesScope = adapter.NewScope(scope.Context(), r.logger)
		scope.Add(r.closeRules)
		for _, ruleSet := range r.ruleSets {
			r.rulesScope.Add(ruleSet.Close)
		}
		if r.needFindNeighbor {
			if r.platformInterface != nil && r.platformInterface.UsePlatformNeighborResolver() {
				monitor.Start("initialize neighbor resolver")
				resolver := newPlatformNeighborResolver(r.logger, r.platformInterface)
				err := resolver.Start()
				monitor.Finish()
				if err != nil {
					r.logger.Error(E.Cause(err, "start neighbor resolver"))
				} else {
					r.neighborResolver = resolver
					scope.Add(resolver.Close)
				}
			} else {
				monitor.Start("initialize neighbor resolver")
				resolver, err := newNeighborResolver(r.logger, r.leaseFiles)
				monitor.Finish()
				if err != nil {
					if err != os.ErrInvalid {
						r.logger.Error(E.Cause(err, "create neighbor resolver"))
					}
				} else {
					err = resolver.Start()
					if err != nil {
						r.logger.Error(E.Cause(err, "start neighbor resolver"))
					} else {
						r.neighborResolver = resolver
						scope.Add(resolver.Close)
					}
				}
			}
		}
	case adapter.StartStateStart:
		var startContext *adapter.HTTPStartContext
		if len(r.ruleSets) > 0 {
			monitor.Start("initialize rule-set")
			startContext = adapter.NewHTTPStartContext()
			var ruleSetStartGroup task.Group
			for i, ruleSet := range r.ruleSets {
				ruleSetInPlace := ruleSet
				ruleSetStartGroup.Append0(func(ctx context.Context) error {
					err := ruleSetInPlace.StartContext(ctx, startContext)
					if err != nil {
						return E.Cause(err, "initialize rule-set[", i, "]")
					}
					return nil
				})
			}
			ruleSetStartGroup.Concurrency(5)
			ruleSetStartGroup.FastFail()
			err := ruleSetStartGroup.Run(r.ctx)
			monitor.Finish()
			if err != nil {
				return err
			}
		}
		if startContext != nil {
			startContext.Close()
		}
		r.ruleSetUpdater = R.NewRuleSetUpdater(r.ctx, r.ruleSets)
		if r.ruleSetUpdater != nil {
			r.rulesScope.Add(r.ruleSetUpdater.Close)
		}
		r.network.Initialize(r.ruleSets)
		for _, ruleSet := range r.ruleSets {
			ruleSet.RegisterCallback(func(adapter.RuleSet) {
				r.updateRuleSetNeedFindProcess()
			})
		}
		r.updateRuleSetNeedFindProcess()
		if r.NeedFindProcess() || r.hasUpdatableRuleSet {
			if r.platformInterface != nil && r.platformInterface.UsePlatformConnectionOwnerFinder() {
				r.processSearcher = newPlatformSearcher(r.platformInterface)
			} else {
				monitor.Start("initialize process searcher")
				searcher, err := process.NewSearcher(process.Config{
					Logger:         r.logger,
					PackageManager: r.network.PackageManager(),
				})
				monitor.Finish()
				if err != nil {
					if err != os.ErrInvalid {
						r.logger.Warn(E.Cause(err, "create process searcher"))
					}
				} else {
					r.processSearcher = searcher
				}
			}
		}
		if r.processSearcher != nil {
			scope.Add(r.processSearcher.Close)
			processCache := common.Must1(freelru.New[processCacheKey, processCacheEntry](256, maphash.NewHasher[processCacheKey]().Hash32, true))
			processCache.SetLifetime(200 * time.Millisecond)
			r.processCache = processCache
		}
		for i, rule := range r.rules {
			r.rulesScope.Add(rule.Close)
			monitor.Start("initialize rule[", i, "]")
			err := rule.Start()
			monitor.Finish()
			if err != nil {
				return E.Cause(err, "initialize rule[", i, "]")
			}
		}
	case adapter.StartStatePostStart:
		if r.ruleSetUpdater != nil {
			r.ruleSetUpdater.Start()
		}
		return nil
	case adapter.StartStateStarted:
		for _, ruleSet := range r.ruleSets {
			ruleSet.Cleanup()
		}
		runtime.GC()
	}
	return nil
}

func (r *Router) RuleSet(tag string) (adapter.RuleSet, bool) {
	r.rulesAccess.RLock()
	defer r.rulesAccess.RUnlock()
	ruleSet, loaded := r.ruleSetMap[tag]
	return ruleSet, loaded
}

func (r *Router) Rules() []adapter.Rule {
	r.rulesAccess.RLock()
	defer r.rulesAccess.RUnlock()
	return slices.Clone(r.rules)
}

func (r *Router) AppendTracker(tracker adapter.ConnectionTracker) {
	r.trackers = append(r.trackers, tracker)
}

func (r *Router) NeedFindProcess() bool {
	return r.needFindProcess || r.ruleSetNeedFindProcess.Load()
}

func (r *Router) updateRuleSetNeedFindProcess() {
	r.rulesAccess.RLock()
	defer r.rulesAccess.RUnlock()
	r.ruleSetNeedFindProcessAccess.Lock()
	defer r.ruleSetNeedFindProcessAccess.Unlock()
	r.ruleSetNeedFindProcess.Store(slices.ContainsFunc(r.ruleSets, func(ruleSet adapter.RuleSet) bool {
		return ruleSet.Metadata().ContainsProcessRule
	}))
}

type ruleSetView struct {
	adapter.Router
	sets map[string]adapter.RuleSet
}

func (v *ruleSetView) RuleSet(tag string) (adapter.RuleSet, bool) {
	set, ok := v.sets[tag]
	return set, ok
}

// acquireRules pins just the selected generation while a match is in progress.
// Slow sniffing or name resolution must not hold the lock that publishes the next one.
func (r *Router) acquireRules() ([]adapter.Rule, *sync.WaitGroup) {
	r.rulesAccess.RLock()
	defer r.rulesAccess.RUnlock()
	r.ruleReaders.Add(1)
	return r.rules, r.ruleReaders
}

func (r *Router) closeRules() error {
	r.rulesAccess.Lock()
	scope, readers := r.rulesScope, r.ruleReaders
	r.rulesScope = nil
	r.rules = nil
	r.ruleSets = nil
	r.ruleSetMap = nil
	r.ruleReaders = new(sync.WaitGroup)
	r.rulesAccess.Unlock()
	readers.Wait()
	return scope.Close()
}

func (r *Router) UpdateRules(rules []option.Rule, sets []option.RuleSet) (err error) {
	// Build against the candidate registry. Failed validation leaves the running
	// generation and its rule-set references untouched.
	view := &ruleSetView{Router: r, sets: make(map[string]adapter.RuleSet)}
	ctx := service.ContextWith[adapter.Router](service.ExtendContext(r.ctx), view)
	scope := adapter.NewScope(ctx, r.logger)
	defer func() {
		if err != nil {
			_ = scope.Close()
		}
	}()
	newRules := make([]adapter.Rule, 0, len(rules))
	newSets := make([]adapter.RuleSet, 0, len(sets))
	startCtx := adapter.NewHTTPStartContext()
	defer startCtx.Close()
	for i, opts := range sets {
		for _, tag := range opts.Tag {
			if _, found := view.sets[tag]; found {
				return E.New("duplicate rule-set tag: ", tag)
			}
			set, err := R.NewRuleSet(scope.Context(), r.logger, tag, opts)
			if err != nil {
				return E.Cause(err, "parse rule-set[", i, "]")
			}
			scope.Add(set.Close)
			view.sets[tag] = set
			newSets = append(newSets, set)
		}
	}
	var group task.Group
	for _, set := range newSets {
		group.Append0(func(ctx context.Context) error {
			if err := set.StartContext(ctx, startCtx); err != nil {
				return E.Cause(err, "initialize rule-set ", set.Name())
			}
			return nil
		})
	}
	group.Concurrency(5)
	group.FastFail()
	if len(newSets) != 0 {
		if err := group.Run(scope.Context()); err != nil {
			return err
		}
	}
	for i, opts := range rules {
		if err := R.ValidateNoNestedRuleActions(opts); err != nil {
			return E.Cause(err, "parse rule[", i, "]")
		}
		rule, err := R.NewRule(scope.Context(), r.logger, opts, true)
		if err != nil {
			return E.Cause(err, "parse rule[", i, "]")
		}
		scope.Add(rule.Close)
		if err := rule.Start(); err != nil {
			return E.Cause(err, "initialize rule[", i, "]")
		}
		newRules = append(newRules, rule)
	}
	if err := r.validateRuleActions(newRules); err != nil {
		return err
	}
	for _, set := range newSets {
		set.RegisterCallback(func(adapter.RuleSet) { r.updateRuleSetNeedFindProcess() })
		set.Cleanup()
	}
	updater := R.NewRuleSetUpdater(scope.Context(), newSets)
	if updater != nil {
		scope.Add(updater.Close)
	}
	r.rulesAccess.Lock()
	oldScope, oldReaders := r.rulesScope, r.ruleReaders
	if oldScope == nil {
		r.rulesAccess.Unlock()
		return os.ErrClosed
	}
	r.rulesScope = scope
	r.rules = newRules
	r.ruleSets = newSets
	r.ruleSetMap = view.sets
	r.ruleReaders = new(sync.WaitGroup)
	if updater != nil {
		updater.Start()
	}
	r.rulesAccess.Unlock()
	r.network.Initialize(newSets)
	r.updateRuleSetNeedFindProcess()
	oldReaders.Wait()
	if closeErr := oldScope.Close(); closeErr != nil {
		r.logger.Warn(E.Cause(closeErr, "close previous routing rules"))
	}
	return nil
}

func (r *Router) NeedFindNeighbor() bool {
	return r.needFindNeighbor
}

func (r *Router) NeighborResolver() adapter.NeighborResolver {
	return r.neighborResolver
}

func (r *Router) ResetNetwork() {
	r.httpClientManager.ResetNetwork()
	r.dns.ResetNetwork()
	if r.processCache != nil {
		r.processCache.Purge()
	}
	if r.processSearcher != nil {
		r.processSearcher.ResetCache()
	}
}
