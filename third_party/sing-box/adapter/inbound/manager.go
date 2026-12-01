package inbound

import (
	"context"
	"os"
	"slices"
	"sync"

	"github.com/sagernet/sing-box/adapter"
	"github.com/sagernet/sing-box/log"
	E "github.com/sagernet/sing/common/exceptions"
)

var _ adapter.InboundManager = (*Manager)(nil)

type Manager struct {
	scope        *adapter.Scope
	registry     adapter.InboundRegistry
	endpoint     adapter.EndpointManager
	access       sync.Mutex
	inbounds     []adapter.Inbound
	inboundByTag map[string]adapter.Inbound
}

func NewManager(registry adapter.InboundRegistry, endpoint adapter.EndpointManager) *Manager {
	return &Manager{
		registry:     registry,
		endpoint:     endpoint,
		inboundByTag: make(map[string]adapter.Inbound),
	}
}

func (m *Manager) Start(stage adapter.StartStage, scope *adapter.Scope) error {
	m.access.Lock()
	m.scope = scope
	inbounds := slices.Clone(m.inbounds)
	m.access.Unlock()
	for _, inbound := range inbounds {
		name := "inbound/" + inbound.Type() + "[" + inbound.Tag() + "]"
		err := scope.Start(name, inbound, stage)
		if err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) Inbounds() []adapter.Inbound {
	m.access.Lock()
	defer m.access.Unlock()
	return slices.Clone(m.inbounds)
}

func (m *Manager) Get(tag string) (adapter.Inbound, bool) {
	m.access.Lock()
	inbound, found := m.inboundByTag[tag]
	m.access.Unlock()
	if found {
		return inbound, true
	}
	return m.endpoint.Get(tag)
}

func (m *Manager) Create(ctx context.Context, router adapter.Router, logger log.ContextLogger, tag string, outboundType string, options any) error {
	inbound, err := m.registry.Create(ctx, router, logger, tag, outboundType, options)
	if err != nil {
		return err
	}
	m.access.Lock()
	scope := m.scope
	m.access.Unlock()
	if scope != nil {
		for _, stage := range adapter.ListStartStages {
			if err := scope.Start("inbound/"+inbound.Type()+"["+tag+"]", inbound, stage); err != nil {
				scope.Stop(inbound)
				return err
			}
		}
	}
	m.access.Lock()
	old, loaded := m.inboundByTag[tag]
	if loaded {
		if scope == nil {
			m.access.Unlock()
			return E.New("duplicate inbound tag: ", tag)
		}
		m.inbounds = slices.DeleteFunc(m.inbounds, func(it adapter.Inbound) bool { return it == old })
	}

	m.inbounds = append(m.inbounds, inbound)
	m.inboundByTag[tag] = inbound
	m.access.Unlock()
	if loaded {
		return scope.Stop(old)
	}
	return nil
}

func (m *Manager) Remove(tag string) error {
	m.access.Lock()
	old, found := m.inboundByTag[tag]
	if !found {
		m.access.Unlock()
		return os.ErrNotExist
	}
	scope := m.scope

	delete(m.inboundByTag, tag)
	m.inbounds = slices.DeleteFunc(m.inbounds, func(it adapter.Inbound) bool { return it == old })
	m.access.Unlock()
	if scope != nil {
		return scope.Stop(old)
	}
	return nil
}
